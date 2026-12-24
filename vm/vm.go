// Package vm implements the stackless arena-backed JavaScript/TypeScript VM,
// deterministic fuel metering, safepoint GC rooting, exception handling,
// closures, and core JS standard library for libcm.
package vm

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/internal/jsregexp"
	"github.com/mjabbur/libcm/value"
)

// RuntimeError represents an uncaught guest JavaScript runtime exception.
// It wraps libcm.ErrRuntime so errors.Is(err, libcm.ErrRuntime) is true.
type RuntimeError struct {
	Name    string
	Message string
	Stack   string
	Thrown  value.Value
}

func (e *RuntimeError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s: %s", libcm.ErrRuntime.Error(), e.Name)
	}
	return fmt.Sprintf("%s: %s: %s", libcm.ErrRuntime.Error(), e.Name, e.Message)
}

func (e *RuntimeError) Unwrap() error {
	return libcm.ErrRuntime
}

// interruptError wraps libcm.ErrInterrupted together with an optional host-supplied cause
// so both errors.Is(err, libcm.ErrInterrupted) and errors.Is(err, cause) hold.
type interruptError struct {
	cause error
}

func (e *interruptError) Error() string {
	return libcm.ErrInterrupted.Error() + ": " + e.cause.Error()
}

func (e *interruptError) Unwrap() []error {
	return []error{libcm.ErrInterrupted, e.cause}
}

// Option configures optional VM behavior.
type Option func(*VM)

// WithNowFn injects a deterministic clock function used by Date.now() and new Date().
func WithNowFn(fn func() time.Time) Option {
	return func(v *VM) {
		if fn != nil {
			v.nowFn = fn
		}
	}
}

// ModuleResolver is an alias for libcm.ModuleResolver.
type ModuleResolver = libcm.ModuleResolver

// WithModuleResolver configures a host-injected ES module resolver on the VM.
func WithModuleResolver(fn ModuleResolver) Option {
	return func(v *VM) {
		v.moduleResolver = fn
	}
}

// SetModuleResolver sets or clears the host-injected ES module resolver on the VM.
// Passing nil restores fail-closed behavior for ES modules.
func (vm *VM) SetModuleResolver(fn ModuleResolver) {
	vm.moduleResolver = fn
}

// ModuleSourceResolver resolves a source-phase ES module import (`import source x from ...`
// or `import.source(...)`) for a specifier relative to a referrer.
// Returning found=true with an %AbstractModuleSource% object (allocated via vm.NewModuleSource)
// caches and binds the ModuleSource record under resolvedID; returning found=false falls through
// to ModuleResolver (where SourceTextModule/JSON/text/bytes modules report SyntaxError per
// ES262 GetModuleSource, and unresolvable specifiers report the resolver error).
type ModuleSourceResolver func(v *VM, specifier, referrer string) (resolvedID string, sourceObj value.Value, found bool, err error)

// WithModuleSourceResolver injects a host resolver for ES source-phase imports.
func WithModuleSourceResolver(fn ModuleSourceResolver) Option {
	return func(v *VM) {
		v.moduleSourceResolver = fn
	}
}

// SetModuleSourceResolver sets or clears the host-injected source-phase module resolver on the VM.
func (vm *VM) SetModuleSourceResolver(fn ModuleSourceResolver) {
	vm.moduleSourceResolver = fn
}

// AbstractModuleSource returns the realm's %AbstractModuleSource% intrinsic constructor.
// Per ES262, it is not exposed on globalThis.
func (vm *VM) AbstractModuleSource() value.Value {
	off := vm.getWellKnown(wkAbstractModuleSourceCtor)
	if off == arena.NullOffset {
		return value.Undefined()
	}
	return value.ObjectRef(off)
}

// NewModuleSource allocates a new %AbstractModuleSource% instance with
// [[Prototype]] = %AbstractModuleSource%.prototype and
// [[ModuleSourceClassName]] = className.
func (vm *VM) NewModuleSource(className string) (value.Value, error) {
	protoOff := vm.getWellKnown(wkAbstractModuleSourceProto)
	objOff, err := vm.allocObject(protoOff)
	if err != nil {
		return value.Undefined(), err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	clsAtom, err := vm.internString(className)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotModuleSourceClassName, value.StringRef(clsAtom)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

// WithUnhandledRejectionHandler registers a callback invoked at microtask
// checkpoints whenever a rejected Promise has no rejection handler attached.
// Each rejected Promise is reported at most once (preserved across snapshots).
func WithUnhandledRejectionHandler(fn func(vm *VM, reason value.Value)) Option {
	return func(v *VM) {
		v.onUnhandledRejection = fn
	}
}

// Object cell header flags (stored in the 16-bit CellHeader flags field of KindObject / KindArray).
const (
	objFlagFrozen      uint16 = 1 << 0
	objFlagNativeFn    uint16 = arena.ObjectFlagNativeFn
	objFlagMap         uint16 = 1 << 2
	objFlagSet         uint16 = 1 << 3
	objFlagRegExp      uint16 = 1 << 4
	objFlagDate        uint16 = 1 << 5
	objFlagError       uint16 = 1 << 6
	objFlagIter        uint16 = 1 << 7
	objFlagPromise     uint16 = 1 << 8
	objFlagGenerator   uint16 = 1 << 9
	objFlagArrayBuffer uint16 = 1 << 10
	objFlagTypedArray  uint16 = 1 << 11
	objFlagDataView    uint16 = 1 << 12
	objFlagURL         uint16 = 1 << 13
	objFlagURLParams   uint16 = 1 << 14
	objFlagAsyncGen    uint16 = 1 << 15

	// Array-only cell flags (KindArray only uses objFlagFrozen on bit 0).
	arrFlagNonExtensible       uint16 = 1 << 1
	arrFlagConcatSpreadableSet uint16 = 1 << 2
	arrFlagConcatSpreadableVal uint16 = 1 << 3
	arrFlagLengthNonWritable   uint16 = 1 << 4

	// Proxy-only cell flags (stored in KindProxy CellHeader flags; bit 0 kept 0 so objFlagFrozen never collides).
	proxyFlagCallable    uint16 = arena.ProxyFlagCallable
	proxyFlagConstructor uint16 = 1 << 2

	// Closure-only cell flags (KindClosure only uses objFlagFrozen on bit 0).
	closureFlagMetaInit uint16 = 1 << 1 // own `length` and `name` materialized into propTable
)

// Well-known prototype & constructor slots stored inside the KindValueArray rooted at arena.RootUser0.
const (
	wkNumberProto uint32 = iota
	wkBooleanProto
	wkTypeErrorProto
	wkRangeErrorProto
	wkSyntaxErrorProto
	wkReferenceErrorProto
	wkMapProto
	wkSetProto
	wkRegExpProto
	wkDateProto
	wkObjectCtor
	wkArrayCtor
	wkFunctionCtor
	wkStringCtor
	wkNumberCtor
	wkBooleanCtor
	wkErrorCtor
	wkTypeErrorCtor
	wkRangeErrorCtor
	wkSyntaxErrorCtor
	wkReferenceErrorCtor
	wkMapCtor
	wkSetCtor
	wkRegExpCtor
	wkDateCtor
	wkJSONObj
	wkMathObj
	wkConsoleObj
	wkPromiseProto
	wkPromiseCtor
	wkGeneratorProto
	wkSymbolProto
	wkSymbolCtor
	wkSymbolRegistry
	wkSymIterator
	wkSymAsyncIterator
	wkSymToStringTag
	wkSymToPrimitive
	wkSymHasInstance
	wkSymIsConcatSpreadable
	wkSymSpecies
	wkArgumentsIterFn
	// Phase A2: BigInt, AggregateError, AsyncGenerator, Binary Data, Web APIs
	wkBigIntProto
	wkBigIntCtor
	wkAggregateErrorProto
	wkAggregateErrorCtor
	wkAsyncGeneratorProto
	wkArrayBufferProto
	wkArrayBufferCtor
	wkTypedArrayProto
	wkUint8ArrayProto
	wkUint8ClampedArrayProto
	wkInt8ArrayProto
	wkInt16ArrayProto
	wkUint16ArrayProto
	wkInt32ArrayProto
	wkUint32ArrayProto
	wkFloat32ArrayProto
	wkFloat64ArrayProto
	wkDataViewProto
	wkDataViewCtor
	wkTextEncoderProto
	wkTextEncoderCtor
	wkTextDecoderProto
	wkTextDecoderCtor
	wkURLProto
	wkURLCtor
	wkURLSearchParamsProto
	wkURLSearchParamsCtor
	// Phase A3.1: WeakMap, WeakSet, WeakRef, FinalizationRegistry, Proxy, Reflect
	wkWeakMapProto
	wkWeakMapCtor
	wkWeakSetProto
	wkWeakSetCtor
	wkWeakRefProto
	wkWeakRefCtor
	wkFinalizationRegistryProto
	wkFinalizationRegistryCtor
	wkProxyCtor
	wkReflectObj
	// Wave 1C: URIError, EvalError, Float16Array, TypedArray intrinsic, Iterator, AsyncIterator
	wkURIErrorProto
	wkURIErrorCtor
	wkEvalErrorProto
	wkEvalErrorCtor
	wkFloat16ArrayProto
	wkTypedArrayCtor
	wkIteratorProto
	wkIteratorCtor
	wkAsyncIteratorProto
	wkIterNextFn
	wkAsyncIterNextFn
	wkIterReturnFn
	// Wave 3A: Symbol.unscopables, BigInt64Array, BigUint64Array
	wkSymUnscopables
	wkBigInt64ArrayProto
	wkBigUint64ArrayProto
	// Wave 4D: %ThrowTypeError% singleton
	wkThrowTypeErrorFn
	// Wave 5B: %Object.prototype.toString% and concrete iterator prototypes
	wkObjToStringFn
	wkArrayIteratorProto
	wkStringIteratorProto
	wkMapIteratorProto
	wkSetIteratorProto
	wkArrayIterNextFn
	wkArrayValuesFn
	wkStringIterNextFn
	wkMapIterNextFn
	wkSetIterNextFn
	// Wave 5D: GeneratorFunction / AsyncGeneratorFunction / AsyncFunction prototypes
	wkGeneratorFunctionProto
	wkAsyncGeneratorFunctionProto
	wkAsyncFunctionProto
	// Wave 6B: %WrapForValidIteratorPrototype%, %IteratorHelperPrototype%, %RegExpStringIteratorPrototype%, Symbol.match/matchAll
	wkWrapForValidIteratorProto
	wkIteratorHelperProto
	wkWrapIterNextFn
	wkRegExpStringIteratorProto
	wkSymMatch
	wkSymMatchAll
	// Wave 6D: Symbol.replace/search/split
	wkSymReplace
	wkSymSearch
	wkSymSplit
	// Wave 4: Lazy WeakMap for Proxy [[PrivateElements]]
	wkProxyPrivs
	// Phase 2A: %AbstractModuleSource% intrinsic
	wkAbstractModuleSourceProto
	wkAbstractModuleSourceCtor
	// Phase 2B: explicit resource management intrinsics.
	wkSymDispose
	wkSymAsyncDispose
	wkSuppressedErrorProto
	wkSuppressedErrorCtor
	wkDisposableStackProto
	wkDisposableStackCtor
	wkAsyncDisposableStackProto
	wkAsyncDisposableStackCtor
	wkCount
)

// Internal hidden property keys (prefixed with NUL byte so they are never enumerable or JSON-visible).
const (
	slotNativeID              = "\x00nid"
	slotMapEntries            = "\x00entries"
	slotSetEntries            = "\x00entries"
	slotRegexSource           = "\x00source"
	slotRegexFlags            = "\x00flags"
	slotDateMs                = "\x00ms"
	slotIterKind              = "\x00ikind"
	slotIterTarget            = "\x00itarget"
	slotIterIndex             = "\x00iidx"
	slotIterExtra             = "\x00iextra"
	slotIterNext              = "\x00inext"
	slotFuncName              = "\x00fname"
	slotFuncLength            = "\x00flen"
	slotBoundTarget           = "\x00btarget"
	slotBoundThis             = "\x00bthis"
	slotBoundArgs             = "\x00bargs"
	slotPromiseID             = "\x00pid"
	slotPromiseObj            = "\x00pobj"
	slotAlreadyResolved       = "\x00ares"
	slotGenID                 = "\x00gid"
	slotAsyncGenQueue         = "\x00agq"
	slotBufData               = "\x00bdata"
	slotBufMaxLen             = "\x00bmax"
	slotBufImmutable          = "\x00bimm"
	slotViewBuf               = "\x00vbuf"
	slotViewOff               = "\x00voff"
	slotViewLen               = "\x00vlen"
	slotViewKind              = "\x00vkind"
	slotURLHref               = "\x00uhref"
	slotURLParams             = "\x00uparams"
	slotURLParamsOwner        = "\x00uowner"
	slotWeakData              = arena.WeakDataSlotName
	slotRevokeProxy           = "\x00rproxy"
	slotNonExtensible         = "\x00noext"
	slotPrimitiveVal          = "\x00prim"
	slotArguments             = "\x00args"
	slotErrorStack            = "\x00estack"
	slotModuleSourceClassName = "\x00mscls"
)

// Iterator kinds stored in slotIterKind.
const (
	iterKindArray int32 = iota + 1
	iterKindString
	iterKindMapEntries
	iterKindMapKeys
	iterKindMapValues
	iterKindSetValues
	iterKindSetEntries
	iterKindKeysArray
	iterKindMatchAll
	iterKindGenerator
	iterKindCustom
	iterKindTypedArray
	iterKindAsyncFromSync
	iterKindURLParamsEntries
	iterKindURLParamsKeys
	iterKindURLParamsValues
	iterKindArrayLike
	iterKindArrayKeys
	iterKindArrayEntries
	iterKindTypedArrayKeys
	iterKindTypedArrayEntries
	iterKindIterMap
	iterKindIterFilter
	iterKindIterTake
	iterKindIterDrop
	iterKindIterFlatMap
	iterKindAsyncDelegate
	iterKindWrap
	iterKindConcat
	iterKindRegExpMatchAll
	iterKindIterChunks
	iterKindIterWindows
)

const (
	maxRegexCacheEntries = 256
	maxRegexPatternBytes = jsregexp.MaxPatternBytes
	maxRegexCacheBytes   = 4 * 1024 * 1024
	maxRepeatBytes       = 64 * 1024
)

type regexCacheKey struct {
	flags   string
	pattern string
}

type regexCacheEntry struct {
	prog   *jsregexp.Program
	errMsg string
	bytes  int
}

// NativeKind classifies a registered native function for snapshot binding verification.
type NativeKind uint8

const (
	NativeStdlib NativeKind = iota
	NativeHostSync
	NativeHostAsync
)

type nativeFn func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error)

type nativeEntry struct {
	name             string
	kind             NativeKind
	isCtor           bool
	handlesNewTarget bool
	length           int32
	slotIDPlus1      uint32 // 0 = regular native; slotID+1 = HostSlotID trampoline
	fn               nativeFn
}

type callFrame struct {
	// First 64-byte cache line: hottest frame-entry and inner-dispatch fields.
	proto       *compiler.FuncProto
	locals      []value.Value // local slots (captured slots hold InternalRef(KindBoxCell))
	pc          int
	baseSP      int    // operand stack height on frame entry
	closureOff  uint32 // KindClosure arena offset (NullOffset for top-level script)
	constsOff   uint32 // KindValueArray of materialized constants for proto
	uvOff       uint32 // cached KindValueArray of upvalues (NullOffset if none)
	protoBaseID uint32 // base offset in vm.protos for this unit (childID = protoBaseID + child.ProtoID)

	// Cold / return / constructor / suspend fields.
	baseLP     int         // start index in vm.localsBuf (-1 for standalone/non-pooled locals slice)
	thisVal    value.Value // bound `this`
	newObj     value.Value // newly allocated object for `new fn(...)`
	newTarget  value.Value // constructor passed to `new` (for derived class super() prototype)
	suspendID  int32       // >= 0 if running an async or generator SuspendedFrame, -1 otherwise
	isNew      bool
	tailNewObj value.Value // [[Construct]] result carried across a proper tail call
}

type tryHandler struct {
	frameIdx  int
	sp        int
	catchPC   int // -1 if absent or already entered catch
	finallyPC int // -1 if absent
}

type compKind uint8

const (
	compNone compKind = iota
	compReturn
	compThrow
	compJump
)

type pendingCompletion struct {
	frameIdx       int
	finallyPC      int // identifies the exact finally block activation in frameIdx
	kind           compKind
	val            value.Value
	targetPC       int // destination PC for compJump (break/continue)
	remainingTries int // remaining outer tryHandlers to unwind for compJump
	stackPops      int // extra operand stack slots to pop after unwinding for compJump
}

// hotAtoms stores pre-interned arena offsets for frequently accessed property
// names and internal slots, eliminating per-op string allocation and interning.
type hotAtoms struct {
	empty               uint32
	length              uint32
	size                uint32
	source              uint32
	flags               uint32
	global              uint32
	ignoreCase          uint32
	multiline           uint32
	sticky              uint32
	lastIndex           uint32
	name                uint32
	message             uint32
	stack               uint32
	prototype           uint32
	constructor         uint32
	slotNativeID        uint32
	slotBoundTarget     uint32
	slotBoundThis       uint32
	slotBoundArgs       uint32
	slotRegexSource     uint32
	slotRegexFlags      uint32
	slotMapEntries      uint32
	slotSetEntries      uint32
	slotDateMs          uint32
	slotIterKind        uint32
	slotIterTarget      uint32
	slotIterIndex       uint32
	slotPromiseID       uint32
	slotAlreadyResolved uint32
	slotGenID           uint32
	slotAsyncGenQueue   uint32
	slotBufData         uint32
	slotViewBuf         uint32
	slotViewOff         uint32
	slotViewLen         uint32
	slotViewKind        uint32
	slotURLHref         uint32
	slotURLParams       uint32
	slotURLParamsOwner  uint32
	this                uint32
}

type cachedUnit struct {
	unit       *compiler.CompiledUnit
	bytes      uint64
	protoID    uint16
	registered bool
}

// jsThrowSignal is an internal Go error sentinel indicating a guest JS exception was thrown.
type jsThrowSignal struct {
	val value.Value
}

func (s jsThrowSignal) Error() string { return "js throw" }

type tmplCacheEntry struct {
	id         uint16
	extraSlots uint8 // cached extraArrowSlots (0, 2, or 3); 0xFF = uncached
	_          uint8
	epoch      uint32
	tmplOff    uint32
	constsOff  uint32
	fnProto    uint32
}

type nativeIDCacheEntry struct {
	fn      nativeFn
	off     uint32
	epoch   uint32
	nid     int32
	special bool
}

type litPredictEntry struct {
	protoKey uint32
	pc       uint32
	count    uint8
}

// Only arena offsets (not Go pointers); the epoch makes these weak caches.
type literalTemplate struct {
	seq                 uint64
	epoch, protoKey, pc uint32
	capVal              uint32
	keys                [8]uint32
	costs               [8]uint16
	slots               [8]uint8
	count               uint8
}

type openLitState struct {
	tplSeq   uint64
	epoch    uint32
	objOff   uint32
	ptOff    uint32
	protoKey uint32
	pc       uint32
	capVal   uint32
	count    uint8
	want     uint8
	tplIdx   uint8
	matched  bool
}

type propICEntry struct {
	siteKey uint64 // (uint64(protoKey) << 32) | uint64(pc)
	envKey  uint64 // (uint64(epoch) << 32) | uint64(constsOff)
	atom    uint32
	slot    uint32
}

type methodICEntry struct {
	mutationEpoch uint64
	gcEpoch       uint32
	proto         uint32
	atom          uint32
	nid           int32
	callee        value.Value
}

type collHotEntry struct {
	gcEpoch uint32
	objOff  uint32
	vaOff   uint32
	stride  uint32
	idx     *collHashIdx
}

type strIntCacheEntry struct {
	strOff uint32
	resOff uint32
	n      uint8
	cost   uint8
}

type globalICEntry struct {
	nameOff uint32
	gcEpoch uint32
	slot    uint16
}

type reProgHotEntry struct {
	prog    *jsregexp.Program
	reOff   uint32
	gcEpoch uint32
	liSlot  uint32
	patFuel uint32
}

type vmHotCaches struct {
	fnProtoCache           uint32
	fnProtoEpoch           uint32
	rootObjectProtoOff     uint32
	rootArrayProtoOff      uint32
	rootProtosEpoch        uint32
	toJSONAtom             uint32
	toJSONEpoch            uint32
	primValAtom            uint32
	primValEpoch           uint32
	primValAtomCount       uint32
	noExtAtom              uint32
	noExtEpoch             uint32
	resolveAtom            uint32
	resolveEpoch           uint32
	nextAtom               uint32
	nextEpoch              uint32
	returnAtom             uint32
	returnEpoch            uint32
	returnAtomCount        uint32
	thenAtom               uint32
	thenEpoch              uint32
	execAtom               uint32
	execEpoch              uint32
	indexAtom              uint32
	indexEpoch             uint32
	inputAtom              uint32
	inputEpoch             uint32
	groupsAtom             uint32
	groupsEpoch            uint32
	hasIndicesAtom         uint32
	hasIndicesEpoch        uint32
	dotAllAtom             uint32
	dotAllEpoch            uint32
	unicodeAtom            uint32
	unicodeEpoch           uint32
	unicodeSetsAtom        uint32
	unicodeSetsEpoch       uint32
	tmplCache              [64]tmplCacheEntry
	nativeCache            [64]nativeIDCacheEntry
	litPredict             [128]litPredictEntry
	litTemplates           [128]literalTemplate
	litPlans               [4]literalPlan
	litTplSeq              uint64
	openLit                [4]openLitState
	openLitKeys            [4][8]uint32
	openLitTop             uint8
	litPredictDirty        bool
	propIC                 [256]propICEntry
	globalIC               [8]globalICEntry
	methodIC               [64]methodICEntry
	arrIterNoReturnEpoch   uint64
	arraySpeciesProtoEpoch uint64
	promisePristineEpoch   uint64
	reProtoEpoch           uint64
	arrPushProtoEpoch      uint64
	arrPushEpoch           uint32
	arrPushAtom            uint32
	arrPushProto           uint32
	jsonProtoEpoch         uint64
	jsonProtoGC            uint32
	jsonObjProto           uint32
	jsonArrProto           uint32
	jsonObjProtoNoToJSON   bool
	jsonArrProtoNoToJSON   bool
	methodProtos           [10]uint32
	methodProtoGC          uint32
	arrIterNoReturnGC      uint32
	arraySpeciesGCEpoch    uint32
	arraySpeciesArrProto   uint32
	arraySpeciesArrCtor    uint32
	arraySpeciesSym        uint32
	arraySpeciesAccOff     uint32
	arraySpeciesGetter     uint32
	promisePristineGC      uint32
	reProtoGCEpoch         uint32
	promiseProtoPristine   bool
	promiseThenPristine    bool
	reProtoExecOK          bool
	reProtoFlagsOK         bool
	reProtoReplaceOK       bool
	reProtoMatchOK         bool
	collHot                [4]collHotEntry
	collHotNext            uint8
	arrIterPristine        bool
	mapIterPristine        bool
	setIterPristine        bool
	iterPristineEpoch      uint64
	iterPristineGC         uint32
	mapIterProto           uint32
	setIterProto           uint32
	arrProtoNoThenEpoch    uint64
	arrProtoNoThenGC       uint32
	arrProtoNoThen         bool
	strIntEpoch            uint32
	strIntCache            [256]strIntCacheEntry
}

const maxRegExpU16CacheLen = 16384

type vmRegExpScratch struct {
	scratch       [2]jsregexp.MatchScratch
	inUse         [2]bool
	replaceBuf    []byte
	chargeFuel    func(uint64) error
	u16CacheOff   uint32
	u16CacheLen   uint32
	u16CacheEpoch uint32
	u16CacheInUse bool
	u16CacheBuf   []uint16
	reProgHot     [8]reProgHotEntry
	reProgHotNext uint8
}

type jsonKeyCacheEntry struct {
	key     [32]byte
	keyLen  uint8
	epoch   uint32
	atomOff uint32
}

type jsonKeyCache struct {
	slots [128]jsonKeyCacheEntry
}

// VM is a stackless, arena-bounded JavaScript/TypeScript virtual machine.
type VM struct {
	arena     *arena.Arena
	cfg       libcm.Config
	fuelUsed  uint64
	fuelLimit uint64
	nowFn     func() time.Time

	frames              []callFrame
	stack               []value.Value
	suspendedLocalSlots int
	heapScratch         uint64
	localsBuf           []value.Value // contiguous pool for callFrame.locals
	tryStack            []tryHandler
	pending             []pendingCompletion

	baseNatives []nativeEntry         // immutable stdlib native table shared with BaseImage (nil when created via New)
	natives     []nativeEntry         // VM-local natives (all entries when baseNatives==nil, or post-base entries at id >= len(baseNatives))
	baseProtos  []*compiler.FuncProto // immutable proto table shared with BaseImage (nil when created via New)
	protos      []*compiler.FuncProto // VM-local protos (all entries when baseProtos==nil, or post-base entries at id >= len(baseProtos))
	atoms       hotAtoms

	// Per-VM host-slot dispatch table (cleared on ResetFromBase so slots fail closed).
	hostSlots     []HostFunc
	hostSlotNames []string

	// Optional VM profiler (nil when never enabled; reused across ResetFromBase).
	prof *vmProfiler

	unitCache       map[unitCacheKey]cachedUnit
	unitCacheOrder  []unitCacheKey
	unitCacheBytes  uint64
	regexCache      map[regexCacheKey]regexCacheEntry
	regexOrder      []regexCacheKey
	regexCacheBytes int

	// Ephemeral GC-aware open-addressed hash indices for Map/Set (cleared on every bumpGCEpoch).
	collIndex      map[uint32]*collHashIdx
	collIndexBytes int
	collSlabPool   [][]uint64
	collPoolBytes  int
	collIdxFree    []*collHashIdx

	// Lazily-allocated reentrant 2-deep RegExp scratch and persistent JSON key-atom cache.
	reScratch *vmRegExpScratch
	jsonKeys  *jsonKeyCache

	// Temporary GC root pins held by Go native helpers across multi-step allocations.
	pinnedVals []*value.Value
	pinnedOffs []*uint32
	// Value-slice GC root pin stack (zero-escape, zero-closure, remapped in-place by collectGC).
	pinVals      []value.Value
	pinOffs      []uint32
	nativeArgBuf [128]value.Value
	nativeArgTop int

	// Reusable GC root scratch buffer and remap dedup scratch maps.
	gcRootsBuf     []uint32
	gcRemapValPtrs map[*value.Value]struct{}
	gcRemapOffPtrs map[*uint32]struct{}
	gcRemapEpoch   uint64

	// Instruction counter for periodic safepoint GC checks and profiling.
	stepCount     uint64
	hot           *vmHotCaches
	codeValidated []bool
	gcEpoch       uint32
	nextPromiseID int32

	// Phase 4A: Promises, microtasks, suspended frames, async host calls & step state.
	reactionSlots          int
	promises               []*promiseRecord // live records in creation order
	freePromiseRecords     *promiseRecord
	freePromiseRecordCount int
	freeCombinators        *promiseCombinator
	freeCombinatorCount    int
	microtasks             []microtask
	microtaskHead          int
	freeAsyncFrames        [32]*SuspendedFrame
	freeAsyncFrameCount    int
	freeAsyncSlots         []int32 // reusable holes left by completed plain async frames

	suspended            []*SuspendedFrame
	pendingHostCalls     []PendingHostCall
	pendingRejectCheck   []int32
	onUnhandledRejection func(vm *VM, reason value.Value)
	lastResult           value.Value
	exitCode             int
	nestingDepth         int
	nextHostCallID       uint32
	topPromiseID         int32
	arrayProtoIndexDirty bool
	hasNonExtensible     bool
	restoredFromSnapshot bool
	promiseOOM           bool
	inPromiseSweepGC     bool
	exited               bool
	hasBaseABIFP         bool
	scriptHashValid      bool

	// Cooperative host interrupt state (thread-safe via atomics).
	interrupted  atomic.Bool
	interruptVal atomic.Pointer[error]

	// Phase 5: Idle-point snapshot metadata & static internal native IDs.
	status                 Status
	stdlibNativeCount      uint32
	baseABIFP              [3][32]byte
	boundNativeID          int32
	resolveNativeID        int32
	rejectNativeID         int32
	finallyPassNativeID    int32
	revokeProxyNativeID    int32
	capExecNativeID        int32
	combElemNativeID       int32
	promiseThenNativeID    int32
	promiseResolveNativeID int32
	promiseSpeciesNativeID int32
	reExecNativeID         int32
	reFlagsGetNativeID     int32
	reFlagGetNativeIDs     [8]int32
	reSymReplaceNativeID   int32
	reSymMatchNativeID     int32
	arrayIterNativeID      int32
	arrayBatch             arrayCallbackBatch
	abortedArrayBatch      arrayCallbackBatch
	collectionIDs          collectionMethodIDs
	mapIterNativeID        int32
	setIterNativeID        int32
	scriptHash             [32]byte
	lastSrc                string
	scriptMode             compiler.CompileMode
	scriptProtoBase        uint32
	hasScript              bool

	// Phase A3.2: ES Module loader, cache & live bindings.
	moduleResolver       ModuleResolver
	moduleSourceResolver ModuleSourceResolver
	modules              map[moduleCacheKey]*moduleRecord
	modList              []*moduleRecord   // insertion order for deterministic GC rooting
	modBoxGetters        []uint32          // module namespace live-binding KindBoxCell offsets indexed by getter slot
	protoModuleIDs       map[uint32]string // VM-local module ID overrides keyed by protoBaseID
	nextAsyncEvalOrder   uint64            // monotonic counter for ES2022 [[AsyncEvaluation]] ordering

	// Inline backing storage for vm.hot placed at the end of VM so hot fields stay packed together.
	hotBuf vmHotCaches
}

var (
	defaultStdlibOnce sync.Once
	defaultStdlibTmpl *BaseImage
	defaultStdlibErr  error
	defaultGCZeal     uint32
)

func init() {
	if raw := os.Getenv("LIBCM_GC_ZEAL"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 32); err == nil && n > 0 {
			defaultGCZeal = uint32(n)
		}
	}
}

func getDefaultStdlibTemplate() (*BaseImage, error) {
	defaultStdlibOnce.Do(func() {
		def := libcm.DefaultConfig()
		def.MemoryLimitBytes = 16 * 1024 * 1024
		def.FuelLimit = math.MaxUint64
		v, err := newRawVM(def)
		if err != nil {
			defaultStdlibErr = err
			return
		}
		if err := v.collectGC(); err != nil {
			defaultStdlibErr = err
			return
		}
		v.arena.SealBaseImage()
		nativesCopy := make([]nativeEntry, len(v.natives))
		copy(nativesCopy, v.natives)
		var abiFPs [3][32]byte
		for m := compiler.CompileMode(0); int(m) < len(abiFPs); m++ {
			abiFPs[m] = v.computeABIFingerprint(m, 0)
		}
		defaultStdlibTmpl = &BaseImage{
			arena:                  v.arena,
			atoms:                  v.atoms,
			natives:                nativesCopy,
			abiFingerprints:        abiFPs,
			stdlibNativeCount:      v.stdlibNativeCount,
			boundNativeID:          v.boundNativeID,
			resolveNativeID:        v.resolveNativeID,
			rejectNativeID:         v.rejectNativeID,
			finallyPassNativeID:    v.finallyPassNativeID,
			revokeProxyNativeID:    v.revokeProxyNativeID,
			capExecNativeID:        v.capExecNativeID,
			combElemNativeID:       v.combElemNativeID,
			promiseThenNativeID:    v.promiseThenNativeID,
			promiseResolveNativeID: v.promiseResolveNativeID,
			promiseSpeciesNativeID: v.promiseSpeciesNativeID,
			reExecNativeID:         v.reExecNativeID,
			reFlagsGetNativeID:     v.reFlagsGetNativeID,
			reFlagGetNativeIDs:     v.reFlagGetNativeIDs,
			reSymReplaceNativeID:   v.reSymReplaceNativeID,
			reSymMatchNativeID:     v.reSymMatchNativeID,
			arrayIterNativeID:      v.arrayIterNativeID,
			collectionIDs:          v.collectionIDs,
			mapIterNativeID:        v.mapIterNativeID,
			setIterNativeID:        v.setIterNativeID,
		}
	})
	return defaultStdlibTmpl, defaultStdlibErr
}

// NewDirect creates a new VM instance directly without constructing or cloning
// the process-wide default stdlib BaseImage template. Use for one-shot CLI
// processes that instantiate a single VM per process to avoid template GC,
// card-table sealing, ABI hashing, and duplicate arena allocation.
func NewDirect(cfg libcm.Config, opts ...Option) (*VM, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	v, err := newRawVMWithArenaCap(cfg, 640*1024, opts...)
	if err != nil {
		return nil, err
	}
	if defaultGCZeal > 0 && v.arena.GCZeal() == 0 {
		v.SetGCZeal(defaultGCZeal)
	}
	return v, nil
}

// New creates a new VM instance with the given Config and initializes the core JS stdlib.
func New(cfg libcm.Config, opts ...Option) (*VM, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if (cfg.MemoryLimitBytes &^ 7) >= 256*1024 {
		tmpl, err := getDefaultStdlibTemplate()
		if err == nil && (cfg.MemoryLimitBytes&^7) >= tmpl.arena.UsedBytes() {
			cloned, cerr := tmpl.arena.CloneWithLimit(cfg.MemoryLimitBytes)
			if cerr != nil {
				return nil, cerr
			}
			v := &VM{
				arena:   cloned,
				gcEpoch: 1,
			}
			v.hot = &v.hotBuf
			v.applyBaseImageFields(tmpl, cfg)
			if defaultGCZeal > 0 {
				v.SetGCZeal(defaultGCZeal)
			}
			for _, opt := range opts {
				if opt != nil {
					opt(v)
				}
			}
			return v, nil
		}
	}
	v, err := newRawVM(cfg, opts...)
	if err != nil {
		return nil, err
	}
	if defaultGCZeal > 0 && v.arena.GCZeal() == 0 {
		v.SetGCZeal(defaultGCZeal)
	}
	return v, nil
}

// SetGCZeal configures the underlying arena's GCZeal debug/test cadence (0 = disabled).
func (vm *VM) SetGCZeal(every uint32) {
	if vm == nil || vm.arena == nil {
		return
	}
	vm.arena.SetGCZeal(every)
}

func newRawVM(cfg libcm.Config, opts ...Option) (*VM, error) {
	return newRawVMWithArenaCap(cfg, 320*1024, opts...)
}

func newRawVMWithArenaCap(cfg libcm.Config, initialCap uint32, opts ...Option) (*VM, error) {
	a, err := arena.NewWithInitialCap(cfg.MemoryLimitBytes, initialCap)
	if err != nil {
		return nil, err
	}
	v := &VM{
		arena:                  a,
		cfg:                    cfg,
		gcEpoch:                1,
		fuelLimit:              math.MaxUint64,
		nowFn:                  defaultNowFn,
		natives:                make([]nativeEntry, 0, 448),
		pinVals:                make([]value.Value, 0, 8),
		pinOffs:                make([]uint32, 0, 8),
		moduleResolver:         cfg.ModuleResolver,
		topPromiseID:           -1,
		promiseSpeciesNativeID: -1,
		reExecNativeID:         -1,
		reFlagsGetNativeID:     -1,
		reFlagGetNativeIDs:     [8]int32{-1, -1, -1, -1, -1, -1, -1, -1},
		reSymReplaceNativeID:   -1,
		reSymMatchNativeID:     -1,
		arrayIterNativeID:      -1,
		mapIterNativeID:        -1,
		setIterNativeID:        -1,
		lastResult:             value.Undefined(),
	}
	v.hot = &v.hotBuf
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	if err := v.initHotAtoms(); err != nil {
		return nil, err
	}
	if err := v.initStdlib(); err != nil {
		return nil, err
	}
	v.fuelLimit = cfg.FuelLimit
	return v, nil
}

func (vm *VM) nativeCount() int {
	return len(vm.baseNatives) + len(vm.natives)
}

func (vm *VM) nativeAt(id int) (nativeEntry, bool) {
	if id < 0 {
		return nativeEntry{}, false
	}
	nBase := len(vm.baseNatives)
	if id < nBase {
		return vm.baseNatives[id], true
	}
	idx := id - nBase
	if idx < len(vm.natives) {
		return vm.natives[idx], true
	}
	return nativeEntry{}, false
}

func (vm *VM) appendNative(entry nativeEntry) int32 {
	id := int32(len(vm.baseNatives) + len(vm.natives))
	vm.natives = append(vm.natives, entry)
	return id
}

func (vm *VM) protoCount() int {
	return len(vm.baseProtos) + len(vm.protos)
}

func (vm *VM) protoByID(id uint32) *compiler.FuncProto {
	nBase := uint32(len(vm.baseProtos))
	if id < nBase {
		return vm.baseProtos[id]
	}
	return vm.protos[id-nBase]
}

func (vm *VM) protoAt(id int) (*compiler.FuncProto, bool) {
	if id < 0 {
		return nil, false
	}
	nBase := len(vm.baseProtos)
	if id < nBase {
		return vm.baseProtos[id], true
	}
	idx := id - nBase
	if idx < len(vm.protos) {
		return vm.protos[idx], true
	}
	return nil, false
}

func (vm *VM) addProto(fn *compiler.FuncProto) (uint16, error) {
	total := len(vm.baseProtos) + len(vm.protos)
	if total >= 65535 {
		return 0, libcm.ErrOutOfMemory
	}
	if cap(vm.protos) == 0 {
		vm.protos = make([]*compiler.FuncProto, 0, 8)
	}
	id := uint16(total)
	vm.protos = append(vm.protos, fn)
	return id, nil
}

func (vm *VM) initHotAtoms() error {
	ptrs := vm.hotAtomPtrs()
	for i, p := range ptrs {
		off, err := vm.internString(hotAtomNames[i])
		if err != nil {
			return err
		}
		*p = off
	}
	return nil
}

func (vm *VM) hotAtomPtrs() [40]*uint32 {
	return [40]*uint32{
		&vm.atoms.empty,
		&vm.atoms.length,
		&vm.atoms.size,
		&vm.atoms.source,
		&vm.atoms.flags,
		&vm.atoms.global,
		&vm.atoms.ignoreCase,
		&vm.atoms.multiline,
		&vm.atoms.sticky,
		&vm.atoms.lastIndex,
		&vm.atoms.name,
		&vm.atoms.message,
		&vm.atoms.stack,
		&vm.atoms.prototype,
		&vm.atoms.constructor,
		&vm.atoms.slotNativeID,
		&vm.atoms.slotBoundTarget,
		&vm.atoms.slotBoundThis,
		&vm.atoms.slotBoundArgs,
		&vm.atoms.slotRegexSource,
		&vm.atoms.slotRegexFlags,
		&vm.atoms.slotMapEntries,
		&vm.atoms.slotSetEntries,
		&vm.atoms.slotDateMs,
		&vm.atoms.slotIterKind,
		&vm.atoms.slotIterTarget,
		&vm.atoms.slotIterIndex,
		&vm.atoms.slotPromiseID,
		&vm.atoms.slotAlreadyResolved,
		&vm.atoms.slotGenID,
		&vm.atoms.slotAsyncGenQueue,
		&vm.atoms.slotBufData,
		&vm.atoms.slotViewBuf,
		&vm.atoms.slotViewOff,
		&vm.atoms.slotViewLen,
		&vm.atoms.slotViewKind,
		&vm.atoms.slotURLHref,
		&vm.atoms.slotURLParams,
		&vm.atoms.slotURLParamsOwner,
		&vm.atoms.this,
	}
}

var hotAtomNames = [40]string{
	"",
	"length",
	"size",
	"source",
	"flags",
	"global",
	"ignoreCase",
	"multiline",
	"sticky",
	"lastIndex",
	"name",
	"message",
	"stack",
	"prototype",
	"constructor",
	slotNativeID,
	slotBoundTarget,
	slotBoundThis,
	slotBoundArgs,
	slotRegexSource,
	slotRegexFlags,
	slotMapEntries,
	slotSetEntries,
	slotDateMs,
	slotIterKind,
	slotIterTarget,
	slotIterIndex,
	slotPromiseID,
	slotAlreadyResolved,
	slotGenID,
	slotAsyncGenQueue,
	slotBufData,
	slotViewBuf,
	slotViewOff,
	slotViewLen,
	slotViewKind,
	slotURLHref,
	slotURLParams,
	slotURLParamsOwner,
	"this",
}

func (vm *VM) lookupHotAtom(name string) (uint32, bool) {
	switch name {
	case "":
		return vm.atoms.empty, true
	case "length":
		return vm.atoms.length, true
	case "size":
		return vm.atoms.size, true
	case "source":
		return vm.atoms.source, true
	case "flags":
		return vm.atoms.flags, true
	case "global":
		return vm.atoms.global, true
	case "ignoreCase":
		return vm.atoms.ignoreCase, true
	case "multiline":
		return vm.atoms.multiline, true
	case "sticky":
		return vm.atoms.sticky, true
	case "lastIndex":
		return vm.atoms.lastIndex, true
	case "name":
		return vm.atoms.name, true
	case "message":
		return vm.atoms.message, true
	case "stack":
		return vm.atoms.stack, true
	case "prototype":
		return vm.atoms.prototype, true
	case "constructor":
		return vm.atoms.constructor, true
	case "this":
		return vm.atoms.this, true
	case slotNativeID:
		return vm.atoms.slotNativeID, true
	case slotBoundTarget:
		return vm.atoms.slotBoundTarget, true
	case slotBoundThis:
		return vm.atoms.slotBoundThis, true
	case slotBoundArgs:
		return vm.atoms.slotBoundArgs, true
	case slotRegexSource:
		return vm.atoms.slotRegexSource, true
	case slotRegexFlags:
		return vm.atoms.slotRegexFlags, true
	case slotMapEntries:
		return vm.atoms.slotMapEntries, true
	case slotDateMs:
		return vm.atoms.slotDateMs, true
	case slotIterKind:
		return vm.atoms.slotIterKind, true
	case slotIterTarget:
		return vm.atoms.slotIterTarget, true
	case slotIterIndex:
		return vm.atoms.slotIterIndex, true
	case slotPromiseID:
		return vm.atoms.slotPromiseID, true
	case slotAlreadyResolved:
		return vm.atoms.slotAlreadyResolved, true
	case slotGenID:
		return vm.atoms.slotGenID, true
	case slotAsyncGenQueue:
		return vm.atoms.slotAsyncGenQueue, true
	case slotBufData:
		return vm.atoms.slotBufData, true
	case slotViewBuf:
		return vm.atoms.slotViewBuf, true
	case slotViewOff:
		return vm.atoms.slotViewOff, true
	case slotViewLen:
		return vm.atoms.slotViewLen, true
	case slotViewKind:
		return vm.atoms.slotViewKind, true
	case slotURLHref:
		return vm.atoms.slotURLHref, true
	case slotURLParams:
		return vm.atoms.slotURLParams, true
	case slotURLParamsOwner:
		return vm.atoms.slotURLParamsOwner, true
	default:
		return arena.NullOffset, false
	}
}

// Arena returns the underlying bounded arena.
func (vm *VM) Arena() *arena.Arena { return vm.arena }

// FuelUsed returns the cumulative fuel consumed by this VM.
func (vm *VM) FuelUsed() uint64 { return vm.fuelUsed }

// FuelLimit returns the configured fuel limit.
func (vm *VM) FuelLimit() uint64 { return vm.fuelLimit }

// ResetFuel resets fuelUsed to 0 and sets a new fuelLimit (if > 0).
func (vm *VM) ResetFuel(limit uint64) {
	vm.fuelUsed = 0
	if limit > 0 {
		vm.fuelLimit = limit
	}
}

// ChargeFuel consumes cost fuel units from the VM budget, returning ErrOutOfFuel
// or ErrInterrupted if the budget is exhausted or the VM was interrupted.
func (vm *VM) ChargeFuel(cost uint64) error {
	return vm.chargeFuel(cost)
}

func (vm *VM) maxGoAllocBytes() int {
	limit := int(vm.cfg.MemoryLimitBytes)
	if limit <= 0 {
		limit = 16 * 1024 * 1024
	}
	return limit
}

// Config returns the VM's configuration.
func (vm *VM) Config() libcm.Config {
	return vm.cfg
}

// resetAfterPanic cleans up transient VM execution and pin stacks after catching
// an unexpected panic at a public API boundary so the VM is left in a consistent state.
func (vm *VM) resetAfterPanic() {
	vm.clearActiveExecution()
	vm.status = StatusDone
	vm.nestingDepth = 0
	vm.nativeArgTop = 0
	vm.heapScratch = 0
	vm.pinVals = vm.pinVals[:0]
	vm.pinOffs = vm.pinOffs[:0]
	clear(vm.pinnedVals[:cap(vm.pinnedVals)])
	vm.pinnedVals = vm.pinnedVals[:0]
	clear(vm.pinnedOffs[:cap(vm.pinnedOffs)])
	vm.pinnedOffs = vm.pinnedOffs[:0]
	if vm.prof != nil {
		vm.prof.stack = vm.prof.stackBuf[:0]
	}
}

// Eval compiles and executes src under opts and returns the resulting arena Value.
func (vm *VM) Eval(src string, opts compiler.CompileOptions) (value.Value, error) {
	if err := vm.Start(src, opts); err != nil {
		return value.Undefined(), err
	}
	status, val, err := vm.Step()
	if err != nil {
		return value.Undefined(), err
	}
	if status == StatusIdle {
		return value.Undefined(), libcm.ErrDeadlock
	}
	return val, nil
}

// EvalJSON compiles and executes src and converts the resulting arena Value
// into a standard Go JSON value (nil, bool, float64, string, []any, map[string]any),
// enforcing Config.MaxJSONDepth and Config.MaxOutputBytes.
func (vm *VM) EvalJSON(src string, opts compiler.CompileOptions) (res any, retErr error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				vm.resetAfterPanic()
				res = nil
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	val, err := vm.Eval(src, opts)
	if err != nil {
		return nil, err
	}
	return vm.ValueToGo(val)
}

func (vm *VM) execUnit(unit *compiler.CompiledUnit) (value.Value, error) {
	if unit == nil || unit.Main == nil {
		return value.Undefined(), nil
	}
	protoID, err := vm.registerProtoTree(unit.Main)
	if err != nil {
		return value.Undefined(), err
	}
	tmplOff := vm.getTemplateOff(protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)

	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.localsBuf = vm.localsBuf[:0]
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]

	topThis := value.ObjectRef(vm.arena.GetRoot(arena.RootGlobalObject))
	if unit.Module != nil {
		topThis = value.Undefined()
	}
	frame, err := vm.initFrame(unit.Main, uint32(protoID)-unit.Main.ProtoID, arena.NullOffset, constsOff, topThis, nil, false, value.Undefined())
	if err != nil {
		return value.Undefined(), err
	}
	vm.frames = append(vm.frames, frame)

	res, err := vm.runLoop(0)
	if err != nil {
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			return value.Undefined(), vm.makeRuntimeError(sig.val)
		}
		return value.Undefined(), err
	}
	return res, nil
}

// ---- Template Registration & Well-Known Roots ----

func (vm *VM) getWellKnown(idx uint32) uint32 {
	arr := vm.arena.GetRoot(arena.RootUser0)
	if arr == arena.NullOffset || idx >= vm.arena.ValueArrayLen(arr) {
		return arena.NullOffset
	}
	v := vm.arena.ValueArrayGet(arr, idx)
	if !v.IsRef() {
		return arena.NullOffset
	}
	return v.RefOffset()
}

func (vm *VM) setWellKnown(idx uint32, off uint32) {
	vm.setWellKnownVal(idx, value.ObjectRef(off))
}

func (vm *VM) setWellKnownVal(idx uint32, v value.Value) {
	arr := vm.arena.GetRoot(arena.RootUser0)
	if arr == arena.NullOffset || idx >= vm.arena.ValueArrayLen(arr) {
		return
	}
	vm.arena.ValueArraySet(arr, idx, v)
}

func (vm *VM) getTemplateOff(protoID uint16) uint32 {
	arr := vm.arena.GetRoot(arena.RootUser1)
	if arr == arena.NullOffset || uint32(protoID) >= vm.arena.ValueArrayLen(arr) {
		return arena.NullOffset
	}
	v := vm.arena.ValueArrayGet(arr, uint32(protoID))
	if !v.IsRef() {
		return arena.NullOffset
	}
	return v.RefOffset()
}

const maxProtoTreeDepth = 512

func (vm *VM) registerProtoTree(fn *compiler.FuncProto) (uint16, error) {
	return vm.registerProtoTreeDepth(fn, 0)
}

func (vm *VM) registerProtoTreeDepth(fn *compiler.FuncProto, depth int) (uint16, error) {
	if depth > maxProtoTreeDepth {
		return 0, fmt.Errorf("%w: maximum function nesting depth exceeded", libcm.ErrSyntax)
	}
	id, err := vm.addProto(fn)
	if err != nil {
		return 0, err
	}

	// Materialize constants into a KindValueArray so OpPushConst is O(1) and GC-traced.
	var constsOff uint32
	po := len(vm.pinOffs)
	if cap(vm.pinOffs) < po+16 {
		grown := make([]uint32, po, po+16)
		copy(grown, vm.pinOffs)
		vm.pinOffs = grown
	}
	vm.pinOffs = append(vm.pinOffs, arena.NullOffset, arena.NullOffset, arena.NullOffset, arena.NullOffset)
	defer vm.popPinOffs(po)

	if len(fn.Consts) > 0 {
		var err error
		constsOff, err = vm.allocValueArray(uint32(len(fn.Consts)))
		if err != nil {
			return 0, err
		}
		vm.pinOffs[po] = constsOff
		for i, c := range fn.Consts {
			switch c.Kind {
			case compiler.ConstString:
				sOff, err := vm.internString(c.Str)
				if err != nil {
					return 0, err
				}
				vm.arena.ValueArraySet(vm.pinOffs[po], uint32(i), value.StringRef(sOff))
			case compiler.ConstFloat64:
				vm.arena.ValueArraySet(vm.pinOffs[po], uint32(i), value.NumberOrInt32(c.Float64))
			case compiler.ConstBigInt:
				biVal, err := vm.allocBigIntFromDecimal(c.Str)
				if err != nil {
					return 0, err
				}
				vm.arena.ValueArraySet(vm.pinOffs[po], uint32(i), biVal)
			case compiler.ConstTemplate:
				vm.arena.ValueArraySet(vm.pinOffs[po], uint32(i), value.Undefined())
			}
		}
		constsOff = vm.pinOffs[po]
	}

	var nameAtom uint32
	if fn.Name != "" {
		var err error
		nameAtom, err = vm.internString(fn.Name)
		if err != nil {
			return 0, err
		}
		vm.pinOffs[po+1] = nameAtom
	}

	// Store child proto IDs in a KindValueArray at ftLinesOff (Int32 values) so OpNewClosure is O(1).
	var childIDsOff uint32
	if len(fn.ChildFuncs) > 0 {
		var err error
		childIDsOff, err = vm.allocValueArray(uint32(len(fn.ChildFuncs)))
		if err != nil {
			return 0, err
		}
		vm.pinOffs[po+2] = childIDsOff
		for i, child := range fn.ChildFuncs {
			cid, err := vm.registerProtoTreeDepth(child, depth+1)
			if err != nil {
				return 0, err
			}
			vm.arena.ValueArraySet(vm.pinOffs[po+2], uint32(i), value.Int32(int32(cid)))
		}
		childIDsOff = vm.pinOffs[po+2]
	}

	constsOff = vm.pinOffs[po]
	nameAtom = vm.pinOffs[po+1]
	tmplOff, err := vm.allocFuncTemplate(nameAtom, arena.NullOffset, constsOff, childIDsOff, fn.ParamCount, fn.LocalCount, uint16(len(fn.Upvalues)), 0)
	if err != nil {
		return 0, err
	}
	vm.arena.SetCellFlags(tmplOff, id)
	vm.pinOffs[po+3] = tmplOff

	// Store tmplOff in RootUser1 table (growing if needed).
	tbl := vm.arena.GetRoot(arena.RootUser1)
	if tbl == arena.NullOffset || uint32(id) >= vm.arena.ValueArrayCap(tbl) {
		newCap := uint32(32)
		if tbl != arena.NullOffset {
			newCap = vm.arena.ValueArrayCap(tbl) * 2
		}
		for newCap <= uint32(id) {
			newCap *= 2
		}
		newTbl, err := vm.allocValueArrayCap(uint32(id)+1, newCap)
		if err != nil {
			return 0, err
		}
		oldTbl := vm.arena.GetRoot(arena.RootUser1)
		if oldTbl != arena.NullOffset {
			oldLen := vm.arena.ValueArrayLen(oldTbl)
			for i := uint32(0); i < oldLen; i++ {
				vm.arena.ValueArraySet(newTbl, i, vm.arena.ValueArrayGet(oldTbl, i))
			}
		}
		vm.arena.SetRoot(arena.RootUser1, newTbl)
		tbl = newTbl
		tmplOff = vm.pinOffs[po+3]
	}
	if uint32(id)+1 > vm.arena.ValueArrayLen(tbl) {
		vm.arena.SetValueArrayLen(tbl, uint32(id)+1)
	}
	vm.arena.ValueArraySet(tbl, uint32(id), value.InternalRef(tmplOff))
	return id, nil
}

// ---- Safepoint GC & Root Pinning ----

func (vm *VM) pinVal(p *value.Value) func() {
	vm.pinnedVals = append(vm.pinnedVals, p)
	return func() {
		vm.pinnedVals = vm.pinnedVals[:len(vm.pinnedVals)-1]
	}
}

func (vm *VM) pinOff(p *uint32) func() {
	vm.pinnedOffs = append(vm.pinnedOffs, p)
	return func() {
		vm.pinnedOffs = vm.pinnedOffs[:len(vm.pinnedOffs)-1]
	}
}

func (vm *VM) popPinVals(saved int) {
	vm.pinVals = vm.pinVals[:saved]
}

func (vm *VM) popPinOffs(saved int) {
	vm.pinOffs = vm.pinOffs[:saved]
}

func (vm *VM) popPins(pv, po int) {
	vm.pinVals = vm.pinVals[:pv]
	vm.pinOffs = vm.pinOffs[:po]
}

func (vm *VM) popFramesTo(depth int) {
	for i := len(vm.frames) - 1; i >= depth; i-- {
		if vm.frames[i].baseLP >= 0 {
			vm.localsBuf = vm.localsBuf[:vm.frames[i].baseLP]
		}
	}
	vm.frames = vm.frames[:depth]
}

// collectGC runs a safepoint mark-compact collection over the arena, rooting
// all live VM operand stack slots, call frames, pending completions, and pinned handles.
func (vm *VM) collectGC() error {
	vm.gcRootsBuf = vm.gcRootsBuf[:0]
	addVal := func(v value.Value) {
		if v.IsRef() {
			vm.gcRootsBuf = append(vm.gcRootsBuf, v.RefOffset())
		}
	}
	addOff := func(off uint32) {
		if off != arena.NullOffset {
			vm.gcRootsBuf = append(vm.gcRootsBuf, off)
		}
	}

	for _, v := range vm.stack {
		addVal(v)
	}
	for _, lv := range vm.localsBuf {
		addVal(lv)
	}
	for i := range vm.frames {
		f := &vm.frames[i]
		addOff(f.closureOff)
		addOff(f.uvOff)
		addOff(f.constsOff)
		addVal(f.thisVal)
		addVal(f.newObj)
		addVal(f.tailNewObj)
		addVal(f.newTarget)
		if f.baseLP < 0 {
			for _, lv := range f.locals {
				addVal(lv)
			}
		}
	}
	for i := range vm.pending {
		addVal(vm.pending[i].val)
	}
	for _, p := range vm.pinnedVals {
		addVal(*p)
	}
	for _, p := range vm.pinnedOffs {
		addOff(*p)
	}
	for _, v := range vm.pinVals {
		addVal(v)
	}
	for i := 0; i < vm.nativeArgTop; i++ {
		addVal(vm.nativeArgBuf[i])
	}
	for _, off := range vm.pinOffs {
		addOff(off)
	}
	atomPtrs := vm.hotAtomPtrs()
	for _, p := range atomPtrs {
		addOff(*p)
	}
	// Phase 4A roots: promises, microtasks, suspended frames, pending host calls, lastResult.
	addVal(vm.lastResult)
	for _, pr := range vm.promises {
		if pr == nil {
			continue
		}
		needsRoot := pr.state == promisePending || pr.id == vm.topPromiseID || (pr.state == promiseRejected && !pr.handled && !pr.reported)
		if needsRoot {
			addOff(pr.objOff)
		}
		if needsRoot || pr.objOff != arena.NullOffset || pr.hasFirstReaction || len(pr.reactions) > 0 {
			addVal(pr.result)
		}
		if pr.hasFirstReaction {
			r := &pr.firstReaction
			addVal(r.onFulfilled)
			addVal(r.onRejected)
			addVal(r.onFinally)
			if r.combinator != nil {
				addOff(r.combinator.resultsArrOff)
			}
		}
		for i := range pr.reactions {
			r := &pr.reactions[i]
			addVal(r.onFulfilled)
			addVal(r.onRejected)
			addVal(r.onFinally)
			if r.combinator != nil {
				addOff(r.combinator.resultsArrOff)
			}
		}
	}
	for i := vm.microtaskHead; i < len(vm.microtasks); i++ {
		mt := &vm.microtasks[i]
		addVal(mt.val)
		addVal(mt.thenable)
		addVal(mt.thenFn)
		addVal(mt.reaction.onFulfilled)
		addVal(mt.reaction.onRejected)
		addVal(mt.reaction.onFinally)
		if mt.reaction.combinator != nil {
			addOff(mt.reaction.combinator.resultsArrOff)
		}
	}
	for _, sf := range vm.suspended {
		if sf == nil || sf.State == SuspendCompleted {
			continue
		}
		if sf.State == SuspendRunning {
			if sf.Kind == SuspendAsyncGenerator || sf.DelegatedIter.IsRef() {
				addVal(sf.DelegatedIter)
			}
			addVal(sf.DelegatedAsyncIter)
			continue
		}
		addOff(sf.ClosureOff)
		addOff(sf.ConstsOff)
		addVal(sf.ThisVal)
		addVal(sf.DelegatedIter)
		addVal(sf.DelegatedAsyncIter)
		for _, lv := range sf.Locals {
			addVal(lv)
		}
		for _, sv := range sf.OperandStack {
			addVal(sv)
		}
		for i := range sf.Pending {
			addVal(sf.Pending[i].val)
		}
	}
	for i := range vm.pendingHostCalls {
		for _, av := range vm.pendingHostCalls[i].Args {
			addVal(av)
		}
	}
	for _, m := range vm.modList {
		if m == nil {
			continue
		}
		addOff(m.nsObjOff)
		addOff(m.nsBoxOff)
		addOff(m.deferredNsObjOff)
		addOff(m.deferredNsBoxOff)
		addOff(m.sourceObjOff)
		addOff(m.sourceBoxOff)
		addOff(m.metaObjOff)
		addOff(m.constsOff)
		addVal(m.evalErrVal)
		addVal(m.evalResult)
		for _, lv := range m.locals {
			addVal(lv)
		}
		for _, bOff := range m.exportBoxList {
			addOff(bOff)
		}
	}
	for _, bOff := range vm.modBoxGetters {
		addOff(bOff)
	}
	reclaimedRefResult := false

	err := vm.arena.Collect(vm.gcRootsBuf, func(remap func(uint32) uint32) {
		remapVal := func(v value.Value) value.Value {
			if !v.IsRef() {
				return v
			}
			return v.WithRefOffset(remap(v.RefOffset()))
		}
		// Remap pointer-pinned slots first and track their addresses so any
		// slot aliasing vm.stack, vm.localsBuf, vm.pinVals, vm.nativeArgBuf,
		// or other VM containers is never remapped twice.
		var smallValPtrs [8]*value.Value
		smallValN := 0
		useValMap := false
		if n := len(vm.pinnedVals); n > 0 {
			if n <= len(smallValPtrs) {
				for _, p := range vm.pinnedVals {
					dup := false
					for i := 0; i < smallValN; i++ {
						if smallValPtrs[i] == p {
							dup = true
							break
						}
					}
					if dup {
						continue
					}
					smallValPtrs[smallValN] = p
					smallValN++
					*p = remapVal(*p)
				}
			} else {
				useValMap = true
				if vm.gcRemapValPtrs == nil {
					vm.gcRemapValPtrs = make(map[*value.Value]struct{}, min(n, 256))
				} else {
					clear(vm.gcRemapValPtrs)
				}
				for _, p := range vm.pinnedVals {
					if _, done := vm.gcRemapValPtrs[p]; done {
						continue
					}
					vm.gcRemapValPtrs[p] = struct{}{}
					*p = remapVal(*p)
				}
			}
		}
		var smallOffPtrs [8]*uint32
		smallOffN := 0
		useOffMap := false
		if n := len(vm.pinnedOffs); n > 0 {
			if n <= len(smallOffPtrs) {
				for _, p := range vm.pinnedOffs {
					dup := false
					for i := 0; i < smallOffN; i++ {
						if smallOffPtrs[i] == p {
							dup = true
							break
						}
					}
					if dup {
						continue
					}
					smallOffPtrs[smallOffN] = p
					smallOffN++
					if *p != arena.NullOffset {
						*p = remap(*p)
					}
				}
			} else {
				useOffMap = true
				if vm.gcRemapOffPtrs == nil {
					vm.gcRemapOffPtrs = make(map[*uint32]struct{}, min(n, 256))
				} else {
					clear(vm.gcRemapOffPtrs)
				}
				for _, p := range vm.pinnedOffs {
					if _, done := vm.gcRemapOffPtrs[p]; done {
						continue
					}
					vm.gcRemapOffPtrs[p] = struct{}{}
					if *p != arena.NullOffset {
						*p = remap(*p)
					}
				}
			}
		}
		remapValSlot := func(p *value.Value) {
			if useValMap {
				if _, done := vm.gcRemapValPtrs[p]; done {
					return
				}
			} else if smallValN > 0 {
				for i := 0; i < smallValN; i++ {
					if smallValPtrs[i] == p {
						return
					}
				}
			}
			*p = remapVal(*p)
		}
		remapOffSlot := func(p *uint32) {
			if useOffMap {
				if _, done := vm.gcRemapOffPtrs[p]; done {
					return
				}
			} else if smallOffN > 0 {
				for i := 0; i < smallOffN; i++ {
					if smallOffPtrs[i] == p {
						return
					}
				}
			}
			if *p != arena.NullOffset {
				*p = remap(*p)
			}
		}
		for i := range vm.stack {
			remapValSlot(&vm.stack[i])
		}
		for i := range vm.localsBuf {
			remapValSlot(&vm.localsBuf[i])
		}
		for i := range vm.frames {
			f := &vm.frames[i]
			remapOffSlot(&f.closureOff)
			remapOffSlot(&f.uvOff)
			remapOffSlot(&f.constsOff)
			remapValSlot(&f.thisVal)
			remapValSlot(&f.newObj)
			remapValSlot(&f.tailNewObj)
			remapValSlot(&f.newTarget)
			if f.baseLP < 0 {
				for j := range f.locals {
					remapValSlot(&f.locals[j])
				}
			}
		}
		for i := range vm.pending {
			remapValSlot(&vm.pending[i].val)
		}
		for i := range vm.pinVals {
			remapValSlot(&vm.pinVals[i])
		}
		for i := 0; i < vm.nativeArgTop; i++ {
			remapValSlot(&vm.nativeArgBuf[i])
		}
		for i := range vm.pinOffs {
			remapOffSlot(&vm.pinOffs[i])
		}
		for _, p := range atomPtrs {
			remapOffSlot(p)
		}
		// Remap Phase 4A roots.
		remapValSlot(&vm.lastResult)
		if len(vm.promises) > 0 || vm.microtaskHead < len(vm.microtasks) {
			vm.gcRemapEpoch++
			remapEpoch := vm.gcRemapEpoch
			remapReaction := func(r *promiseReaction) {
				remapValSlot(&r.onFulfilled)
				remapValSlot(&r.onRejected)
				remapValSlot(&r.onFinally)
				if r.combinator != nil && r.combinator.gcRemapEpoch != remapEpoch {
					r.combinator.gcRemapEpoch = remapEpoch
					remapOffSlot(&r.combinator.resultsArrOff)
				}
			}
			if len(vm.promises) > 0 {
				reclaimedAny := false
				// Mark all promise IDs still referenced by internal VM state (combinators,
				// reactions, microtasks, modules, suspended frames, pending host calls) so
				// GC never reclaims a promise record that is still referenced by ID.
				markPID := func(pid int32) {
					if pid < 0 {
						return
					}
					if pr := vm.promiseAt(pid); pr != nil {
						pr.gcPinned = true
					}
				}
				markReactionPIDs := func(r *promiseReaction) {
					markPID(r.childPID)
					if r.combinator != nil {
						markPID(r.combinator.targetPID)
					}
				}
				markPID(vm.topPromiseID)
				for _, m := range vm.modules {
					if m != nil {
						markPID(m.topLevelPromiseID)
					}
				}
				for i := range vm.pendingHostCalls {
					markPID(vm.pendingHostCalls[i].PromiseID)
				}
				for _, sf := range vm.suspended {
					if sf != nil && sf.State != SuspendCompleted {
						markPID(sf.PromiseID)
					}
				}
				for i := vm.microtaskHead; i < len(vm.microtasks); i++ {
					mt := &vm.microtasks[i]
					markPID(mt.promiseID)
					markReactionPIDs(&mt.reaction)
				}
				for _, pr := range vm.promises {
					if pr == nil {
						continue
					}
					if pr.hasFirstReaction {
						markReactionPIDs(&pr.firstReaction)
					}
					for j := range pr.reactions {
						markReactionPIDs(&pr.reactions[j])
					}
				}

				live := vm.promises[:0]
				for _, pr := range vm.promises {
					if pr == nil {
						continue
					}
					remapOffSlot(&pr.objOff)
					pidReferenced := pr.gcPinned
					pr.gcPinned = false
					if !pidReferenced && vm.isPromiseReclaimable(pr) {
						if pr.result.IsRef() {
							reclaimedRefResult = true
						}

						vm.recyclePromiseRecord(pr)
						reclaimedAny = true
						continue
					}
					live = append(live, pr)
					remapValSlot(&pr.result)
					if pr.hasFirstReaction {
						remapReaction(&pr.firstReaction)
					}
					for j := range pr.reactions {
						remapReaction(&pr.reactions[j])
					}
				}
				if reclaimedAny {
					clear(vm.promises[len(live):])
					vm.promises = live
					if len(vm.pendingRejectCheck) > 0 {
						w := 0
						for _, pid := range vm.pendingRejectCheck {
							if vm.promiseAt(pid) != nil {
								vm.pendingRejectCheck[w] = pid
								w++
							}
						}
						vm.pendingRejectCheck = vm.pendingRejectCheck[:w]
					}
				}
			}
			for i := vm.microtaskHead; i < len(vm.microtasks); i++ {
				mt := &vm.microtasks[i]
				remapValSlot(&mt.val)
				remapValSlot(&mt.thenable)
				remapValSlot(&mt.thenFn)
				remapReaction(&mt.reaction)
			}
		}
		for _, sf := range vm.suspended {
			if sf == nil || sf.State == SuspendCompleted {
				continue
			}
			if sf.State == SuspendRunning {
				if sf.Kind == SuspendAsyncGenerator || sf.DelegatedIter.IsRef() {
					remapValSlot(&sf.DelegatedIter)
				}
				remapValSlot(&sf.DelegatedAsyncIter)
				continue
			}
			remapOffSlot(&sf.ClosureOff)
			remapOffSlot(&sf.ConstsOff)
			remapValSlot(&sf.ThisVal)
			remapValSlot(&sf.DelegatedIter)
			remapValSlot(&sf.DelegatedAsyncIter)
			for j := range sf.Locals {
				remapValSlot(&sf.Locals[j])
			}
			for j := range sf.OperandStack {
				remapValSlot(&sf.OperandStack[j])
			}
			for j := range sf.Pending {
				remapValSlot(&sf.Pending[j].val)
			}
		}
		for i := range vm.pendingHostCalls {
			for j := range vm.pendingHostCalls[i].Args {
				remapValSlot(&vm.pendingHostCalls[i].Args[j])
			}
		}
		for _, m := range vm.modList {
			if m == nil {
				continue
			}
			remapOffSlot(&m.nsObjOff)
			remapOffSlot(&m.nsBoxOff)
			remapOffSlot(&m.deferredNsObjOff)
			remapOffSlot(&m.deferredNsBoxOff)
			remapOffSlot(&m.sourceObjOff)
			remapOffSlot(&m.sourceBoxOff)
			remapOffSlot(&m.metaObjOff)
			remapOffSlot(&m.constsOff)
			remapValSlot(&m.evalErrVal)
			remapValSlot(&m.evalResult)
			for j := range m.locals {
				remapValSlot(&m.locals[j])
			}
			for j := range m.exportBoxList {
				remapOffSlot(&m.exportBoxList[j])
			}
			for k, idx := range m.exportBoxIdx {
				m.exportBoxes[k] = m.exportBoxList[idx]
			}
		}
		for i := range vm.modBoxGetters {
			remapOffSlot(&vm.modBoxGetters[i])
		}
		if useValMap {
			if len(vm.gcRemapValPtrs) > 256 {
				vm.gcRemapValPtrs = nil
			} else {
				clear(vm.gcRemapValPtrs)
			}
		}
		if useOffMap {
			if len(vm.gcRemapOffPtrs) > 256 {
				vm.gcRemapOffPtrs = nil
			} else {
				clear(vm.gcRemapOffPtrs)
			}
		}
	})
	if err != nil {
		return err
	}
	vm.bumpGCEpoch()
	if reclaimedRefResult && !vm.inPromiseSweepGC {
		vm.inPromiseSweepGC = true
		err = vm.collectGC()
		vm.inPromiseSweepGC = false
	}
	return err
}

func (vm *VM) bumpGCEpoch() {
	vm.clearCollIndex()
	if vm.hot != nil {
		vm.hot.openLitTop = 0
	}
	if vm.reScratch != nil {
		clear(vm.reScratch.reProgHot[:])
		vm.reScratch.reProgHotNext = 0
	}
	vm.gcEpoch++
	if vm.gcEpoch == 0 {
		vm.gcEpoch = 1
		if vm.hot != nil {
			*vm.hot = vmHotCaches{}
		}
		if vm.jsonKeys != nil {
			*vm.jsonKeys = jsonKeyCache{}
		}
		if vm.reScratch != nil {
			vm.reScratch.u16CacheEpoch = 0
			clear(vm.reScratch.reProgHot[:])
			vm.reScratch.reProgHotNext = 0
		}
	}
}

func (vm *VM) resetHotPredictors() {
	if vm.hot != nil {
		clear(vm.hot.litPredict[:])
		clear(vm.hot.litTemplates[:])
		clear(vm.hot.litPlans[:])
		clear(vm.hot.nativeCache[:])
		vm.hot.openLitTop = 0
		vm.hot.litPredictDirty = false
	}
}

func (vm *VM) cachedRootProtos() (objProto, arrProto uint32) {
	hot := vm.hot
	if hot.rootProtosEpoch == vm.gcEpoch {
		return hot.rootObjectProtoOff, hot.rootArrayProtoOff
	}
	objProto = vm.arena.GetRoot(arena.RootObjectProto)
	arrProto = vm.arena.GetRoot(arena.RootArrayProto)
	if objProto != arena.NullOffset && arrProto != arena.NullOffset {
		hot.rootObjectProtoOff = objProto
		hot.rootArrayProtoOff = arrProto
		hot.rootProtosEpoch = vm.gcEpoch
	}
	return objProto, arrProto
}

func (vm *VM) noteOpenLitProp(objOff, keyOff uint32) {
	hot := vm.hot
	for i := int(hot.openLitTop) - 1; i >= 0; i-- {
		e := &hot.openLit[i]
		if e.epoch == vm.gcEpoch && e.objOff == objOff {
			if e.count < 64 {
				e.count++
			}
			hot.openLitTop = uint8(i + 1)
			pIdx := ((e.protoKey * 2654435761) ^ e.pc) & 127
			p := &hot.litPredict[pIdx]
			if p.protoKey != e.protoKey || p.pc != e.pc || e.count > p.count {
				p.protoKey = e.protoKey
				p.pc = e.pc
				p.count = e.count
				hot.litPredictDirty = true
			}
			if keyOff == arena.NullOffset || e.matched {
				e.matched, e.want = false, 0
			}
			if e.want != 0 && e.count <= e.want {
				hot.openLitKeys[i][e.count-1] = keyOff
				if e.count == e.want {
					vm.learnLiteralTemplate(&hot.litTemplates[pIdx], e, &hot.openLitKeys[i])
					hot.openLitTop = uint8(i)
				}
			}
			return
		}
	}
}

//go:noinline
func (vm *VM) pushOpenLitOverflow(st openLitState) {
	hot := vm.hot
	hot.openLit[0] = hot.openLit[1]
	hot.openLit[1] = hot.openLit[2]
	hot.openLit[2] = hot.openLit[3]
	hot.openLit[3] = st
	hot.openLitKeys[0] = hot.openLitKeys[1]
	hot.openLitKeys[1] = hot.openLitKeys[2]
	hot.openLitKeys[2] = hot.openLitKeys[3]
}

// allocLiteralObjectFast returns the new object (or NullOffset on a miss),
// the resume PC, and steps and fuel beyond the NewObject dispatch itself.
func (vm *VM) allocLiteralObjectFast(protoKey, opPC uint32, fuelRem uint64) (obj uint32, nextPC int, steps, cost uint64) {
	hot := vm.hot
	epoch := vm.gcEpoch
	if fuelRem < 2 || hot.rootProtosEpoch != epoch || len(vm.modList) != 0 || vm.hasNonExtensible || vm.restoredFromSnapshot || vm.interrupted.Load() {
		return arena.NullOffset, 0, 0, 0
	}
	predIdx := ((protoKey * 2654435761) ^ opPC) & 127
	tpl := &hot.litTemplates[predIdx]
	if tpl.count == 0 || tpl.epoch != epoch || tpl.protoKey != protoKey || tpl.pc != opPC {
		return arena.NullOffset, 0, 0, 0
	}
	off, ptOff, ok := vm.arena.TryAllocLiteralObjectWithPT(hot.rootObjectProtoOff, tpl.capVal)
	if !ok {
		return arena.NullOffset, 0, 0, 0
	}
	// Check after allocation: it may have requested a collection. The plan
	// does not allocate or run JS, and checks interruption before commit,
	// so it can span an opcode poll without deferring GC or interrupts.
	if !vm.arena.GCPending() && (vm.prof == nil || vm.prof.mode == ProfileOff) {
		f := &vm.frames[len(vm.frames)-1]
		p := &hot.litPlans[predIdx&3]
		if p.seq != tpl.seq || p.constsOff != f.constsOff {
			vm.prepareLiteralPlan(p, tpl, f)
		}
		if p.endPC != 0 {
			pt := vm.arena.Bytes()[ptOff : ptOff+arena.PtEntriesOff+tpl.capVal*arena.PtEntrySize]
			if cost, ok := vm.fillLiteral(p, tpl, f, pt, fuelRem-2); ok {
				return off, int(p.endPC), uint64(p.steps), cost + 2
			}
			clear(pt[arena.PtEntriesOff:])
		}
	}
	st := openLitState{
		tplSeq:   tpl.seq,
		epoch:    epoch,
		objOff:   off,
		ptOff:    ptOff,
		protoKey: protoKey,
		pc:       opPC,
		capVal:   tpl.capVal,
		want:     tpl.count,
		tplIdx:   uint8(predIdx),
		matched:  true,
	}
	if hot.openLitTop < 4 {
		hot.openLit[hot.openLitTop] = st
		hot.openLitTop++
	} else {
		vm.pushOpenLitOverflow(st)
	}
	return off, int(opPC) + 1, 0, 2
}

//go:noinline
func (vm *VM) allocLiteralObject(protoKey, opPC uint32, proto *compiler.FuncProto) (uint32, error) {
	objProto, _ := vm.cachedRootProtos()
	hot := vm.hot
	predIdx := ((protoKey * 2654435761) ^ opPC) & 127
	pred := hot.litPredict[predIdx]
	tpl := &hot.litTemplates[predIdx]
	epoch := vm.gcEpoch
	var want uint8
	var matched bool
	if len(vm.modList) == 0 && !vm.hasNonExtensible && !vm.restoredFromSnapshot {
		matched = tpl.count != 0 && tpl.epoch == epoch && tpl.protoKey == protoKey && tpl.pc == opPC
		if matched {
			want = tpl.count
		} else if count := proto.LiteralDataCounts[opPC]; count <= 8 {
			want = count
		}
	}

	var off uint32
	var err error
	if matched || (pred.protoKey == protoKey && pred.pc == opPC && pred.count >= 4) {
		capVal := tpl.capVal
		if !matched {
			capVal = arena.PropTableCapForCount(uint32(min(pred.count, 64)))
		}
		ptBytes := arena.PropTableByteSize(capVal)
		if ptBytes < math.MaxUint32-1024 && vm.arena.RemainingBytes() >= ptBytes+1024 {
			off, err = vm.allocObjectWithPropCap(objProto, capVal)
		} else {
			matched = false
			off, err = vm.allocObject(objProto)
		}
	} else {
		off, err = vm.allocObject(objProto)
	}
	if err != nil {
		return arena.NullOffset, err
	}
	isMatched := matched && epoch == vm.gcEpoch
	var ptOff, capVal uint32
	var tplSeq uint64
	if isMatched {
		ptOff = vm.arena.PropTableOffOf(off, arena.KindObject)
		if off <= vm.arena.MaxWatchedPrototype() || ptOff < vm.arena.BaseEnd() {
			isMatched = false
		} else {
			capVal = tpl.capVal
			tplSeq = tpl.seq
		}
	}
	st := openLitState{
		tplSeq:   tplSeq,
		epoch:    vm.gcEpoch,
		objOff:   off,
		ptOff:    ptOff,
		protoKey: protoKey,
		pc:       opPC,
		capVal:   capVal,
		want:     want,
		tplIdx:   uint8(predIdx),
		matched:  isMatched,
	}
	if hot.openLitTop < 4 {
		hot.openLit[hot.openLitTop] = st
		hot.openLitTop++
	} else {
		hot.openLit[0] = hot.openLit[1]
		hot.openLit[1] = hot.openLit[2]
		hot.openLit[2] = hot.openLit[3]
		hot.openLit[3] = st
		hot.openLitKeys[0] = hot.openLitKeys[1]
		hot.openLitKeys[1] = hot.openLitKeys[2]
		hot.openLitKeys[2] = hot.openLitKeys[3]
	}
	return off, nil
}

func (vm *VM) resetRegExpScratch() {
	rs := vm.reScratch
	if rs == nil {
		return
	}
	rs.scratch[0].Reset()
	rs.scratch[1].Reset()
	rs.inUse = [2]bool{}
	if cap(rs.replaceBuf) > 64*1024 {
		rs.replaceBuf = nil
	} else {
		rs.replaceBuf = rs.replaceBuf[:0]
	}
	rs.u16CacheOff = 0
	rs.u16CacheLen = 0
	rs.u16CacheEpoch = 0
	rs.u16CacheInUse = false
	if cap(rs.u16CacheBuf)*2 > 64*1024 {
		rs.u16CacheBuf = nil
	} else {
		rs.u16CacheBuf = rs.u16CacheBuf[:0]
	}
	clear(rs.reProgHot[:])
	rs.reProgHotNext = 0
}

// Interrupt cooperatively interrupts VM execution from any goroutine.
// If err is nil, execution terminates with libcm.ErrInterrupted; otherwise the
// returned error wraps both libcm.ErrInterrupted and err.
func (vm *VM) Interrupt(err error) {
	if vm == nil {
		return
	}
	var wrapped error
	switch {
	case err == nil:
		wrapped = libcm.ErrInterrupted
	case errors.Is(err, libcm.ErrInterrupted):
		wrapped = err
	default:
		wrapped = &interruptError{cause: err}
	}
	vm.interruptVal.Store(&wrapped)
	vm.interrupted.Store(true)
}

// ClearInterrupt resets any pending cooperative interrupt state on the VM.
func (vm *VM) ClearInterrupt() {
	if vm == nil {
		return
	}
	vm.interrupted.Store(false)
	vm.interruptVal.Store(nil)
}

func (vm *VM) interruptErr() error {
	if p := vm.interruptVal.Load(); p != nil && *p != nil {
		return *p
	}
	return libcm.ErrInterrupted
}

// ---- Fuel Metering & GC-Retrying Arena Wrappers ----

//go:noinline
func (vm *VM) chargeFuelSlow(cost uint64) error {
	if vm.promiseOOM {
		return libcm.ErrOutOfMemory
	}
	if vm.interrupted.Load() {
		return vm.interruptErr()
	}
	if next := vm.fuelUsed + cost; next > vm.fuelUsed {
		vm.fuelUsed = next
	} else {
		vm.fuelUsed = math.MaxUint64
	}
	return libcm.ErrOutOfFuel
}

func (vm *VM) chargeFuel(cost uint64) error {
	if vm.promiseOOM || vm.interrupted.Load() || vm.fuelUsed > vm.fuelLimit || cost > vm.fuelLimit-vm.fuelUsed {
		return vm.chargeFuelSlow(cost)
	}
	vm.fuelUsed += cost
	return nil
}

func (vm *VM) allocString(s string) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocString(s)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocString(s)
	}
	return off, err
}

// allocSubStringFromCell allocates a new KindString cell containing bytes
// [byteStart:byteEnd] of the KindString cell at srcOff without copying through a Go string.
// GC-safe: pins srcOff and re-reads its post-compaction bytes on retry.
func (vm *VM) allocSubStringFromCell(srcOff, byteStart, byteEnd uint32) (uint32, error) {
	if byteStart >= byteEnd {
		if err := vm.chargeFuel(1); err != nil {
			return arena.NullOffset, err
		}
		return vm.atoms.empty, nil
	}
	n := byteEnd - byteStart
	if err := vm.chargeFuel(1 + uint64(n)/32); err != nil {
		return arena.NullOffset, err
	}
	b := vm.arena.StringBytes(srcOff)[byteStart:byteEnd]
	off, err := vm.arena.AllocString(unsafe.String(unsafe.SliceData(b), len(b)))
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, srcOff)
		gcErr := vm.collectGC()
		srcOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		b = vm.arena.StringBytes(srcOff)[byteStart:byteEnd]
		off, err = vm.arena.AllocString(unsafe.String(unsafe.SliceData(b), len(b)))
	}
	return off, err
}

func (vm *VM) internString(s string) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(len(s))/32); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.InternString(s)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.InternString(s)
	}
	return off, err
}

func (vm *VM) internStringCell(strOff uint32) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(vm.arena.StringLen(strOff))/32); err != nil {
		return arena.NullOffset, err
	}
	if (vm.arena.CellFlagsOf(strOff) & arena.StrFlagInterned) != 0 {
		return strOff, nil
	}
	if existing, ok := vm.arena.FindInternedCell(strOff); ok {
		return existing, nil
	}
	off, err := vm.arena.InternStringCell(strOff)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, strOff)
		gcErr := vm.collectGC()
		strOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.InternStringCell(strOff)
	}
	return off, err
}

func (vm *VM) allocObject(proto uint32) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocObject(proto)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, proto)
		gcErr := vm.collectGC()
		proto = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocObject(proto)
	}
	return off, err
}

func (vm *VM) allocObjectWithPropCap(proto, propCap uint32) (uint32, error) {
	if propCap == 0 {
		return vm.allocObject(proto)
	}
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	if off, ok := vm.arena.TryAllocLiteralObject(proto, propCap); ok {
		return off, nil
	}
	off, err := vm.arena.AllocObjectWithPropCap(proto, propCap)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, proto)
		gcErr := vm.collectGC()
		proto = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocObjectWithPropCap(proto, propCap)
	}
	return off, err
}

func (vm *VM) allocObjectWithSinglePropFlags(
	proto, propCap, keyAtom uint32,
	val value.Value,
	propFlags uint32,
	objFlags uint16,
) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	if off, ok := vm.arena.TryAllocObjectWithSingleProp(proto, propCap, keyAtom, val, propFlags, objFlags); ok {
		return off, nil
	}
	off, err := vm.arena.AllocObjectWithSinglePropFlags(proto, propCap, keyAtom, val, propFlags, objFlags)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, proto, keyAtom)
		pv := len(vm.pinVals)
		if val.IsRef() {
			vm.pinVals = append(vm.pinVals, val)
		}
		gcErr := vm.collectGC()
		proto = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		vm.pinOffs = vm.pinOffs[:po]
		if len(vm.pinVals) > pv {
			val = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
		}
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocObjectWithSinglePropFlags(proto, propCap, keyAtom, val, propFlags, objFlags)
	}
	return off, err
}

func (vm *VM) setArrayThreeProps(
	arrOff uint32,
	k1 uint32, v1 value.Value,
	k2 uint32, v2 value.Value,
	k3 uint32, v3 value.Value,
) (uint32, bool, error) {
	if err := vm.chargeFuel(3); err != nil {
		return arrOff, false, err
	}
	ok, err := vm.arena.SetArrayThreeProps(arrOff, k1, v1, k2, v2, k3, v3)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, arrOff, k1, k2, k3)
		vm.pinVals = append(vm.pinVals, v1, v2, v3)
		gcErr := vm.collectGC()
		arrOff = vm.pinOffs[po]
		k1 = vm.pinOffs[po+1]
		k2 = vm.pinOffs[po+2]
		k3 = vm.pinOffs[po+3]
		v1 = vm.pinVals[pv]
		v2 = vm.pinVals[pv+1]
		v3 = vm.pinVals[pv+2]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return arrOff, false, gcErr
		}
		ok, err = vm.arena.SetArrayThreeProps(arrOff, k1, v1, k2, v2, k3, v3)
	}
	return arrOff, ok, err
}

func (vm *VM) allocDenseArray(n uint32) (uint32, error) {
	if err := vm.chargeFuel(2 + uint64(n)/8); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocDenseArray(n)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocDenseArray(n)
	}
	return off, err
}

func (vm *VM) allocArray(initialCap uint32) (uint32, error) {
	if err := vm.chargeFuel(2 + uint64(initialCap)/8); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocArray(initialCap)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocArray(initialCap)
	}
	return off, err
}

// allocArrayWithCapHint allocates an empty KindArray whose logical fuel cost
// matches allocArray(logicalCap) while speculatively reserving capHint slots
// when arena space allows. On OOM it falls back to logicalCap so capacity hints
// never change observable fuel or memory boundaries.
func (vm *VM) allocArrayWithCapHint(logicalCap, capHint uint32) (uint32, error) {
	if capHint <= logicalCap {
		return vm.allocArray(logicalCap)
	}
	if err := vm.chargeFuel(2 + uint64(logicalCap)/8); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocArray(capHint)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocArray(capHint)
		if errors.Is(err, libcm.ErrOutOfMemory) {
			off, err = vm.arena.AllocArray(logicalCap)
		}
	}
	return off, err
}

func (vm *VM) allocPairArray(a0, a1 value.Value) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	return vm.allocPairArrayNoFuel(a0, a1)
}

func (vm *VM) allocPairArrayNoFuel(a0, a1 value.Value) (uint32, error) {
	off, err := vm.arena.AllocPairArray(a0, a1)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, a0, a1)
		gcErr := vm.collectGC()
		a0 = vm.pinVals[pv]
		a1 = vm.pinVals[pv+1]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocPairArray(a0, a1)
	}
	return off, err
}

func (vm *VM) allocIterObject(proto, propCap uint32, kind int32, target value.Value, idx int32) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocIterObject(
		proto, propCap,
		vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex,
		value.Int32(kind), target, value.Int32(idx),
		objFlagIter,
	)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, proto)
		vm.pinVals = append(vm.pinVals, target)
		gcErr := vm.collectGC()
		proto = vm.pinOffs[po]
		target = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocIterObject(
			proto, propCap,
			vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex,
			value.Int32(kind), target, value.Int32(idx),
			objFlagIter,
		)
	}
	return off, err
}

func (vm *VM) allocValueArray(length uint32) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(length)/8); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocValueArray(length)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocValueArray(length)
	}
	return off, err
}

func (vm *VM) allocValueArrayCap(length, capacity uint32) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(capacity)/8); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocValueArrayCap(length, capacity)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocValueArrayCap(length, capacity)
	}
	return off, err
}

func (vm *VM) allocBoxCell(val value.Value) (uint32, error) {
	if err := vm.chargeFuel(1); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocBoxCell(val)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		val = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocBoxCell(val)
	}
	return off, err
}

func (vm *VM) allocClosure(template, upvalues, proto uint32) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocClosure(template, upvalues, proto)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, template, upvalues, proto)
		gcErr := vm.collectGC()
		template = vm.pinOffs[po]
		upvalues = vm.pinOffs[po+1]
		proto = vm.pinOffs[po+2]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocClosure(template, upvalues, proto)
	}
	return off, err
}

func (vm *VM) allocFuncTemplate(nameAtom, bytecode, constants, lineTable uint32, params, locals, upvals, flags uint16) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocFuncTemplate(nameAtom, bytecode, constants, lineTable, params, locals, upvals, flags)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, nameAtom, bytecode, constants, lineTable)
		gcErr := vm.collectGC()
		nameAtom = vm.pinOffs[po]
		bytecode = vm.pinOffs[po+1]
		constants = vm.pinOffs[po+2]
		lineTable = vm.pinOffs[po+3]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocFuncTemplate(nameAtom, bytecode, constants, lineTable, params, locals, upvals, flags)
	}
	return off, err
}

func (vm *VM) objectSet(objOff, keyAtom uint32, val value.Value) error {
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	return vm.objectSetNoFuel(objOff, keyAtom, val)
}

func (vm *VM) objectSetNoFuel(objOff, keyAtom uint32, val value.Value) error {
	err := vm.arena.ObjectSet(objOff, keyAtom, val)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, objOff, keyAtom)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		objOff = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return gcErr
		}
		err = vm.arena.ObjectSet(objOff, keyAtom, val)
	}
	if err == nil && (objOff == vm.arena.GetRoot(arena.RootArrayProto) || objOff == vm.arena.GetRoot(arena.RootObjectProto)) && objOff != arena.NullOffset {
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if _, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				vm.arrayProtoIndexDirty = true
			}
		}
	}
	return err
}

func (vm *VM) objectDefineProp(objOff, keyAtom uint32, val value.Value, flags uint32) error {
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	err := vm.arena.ObjectDefineProp(objOff, keyAtom, val, flags)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, objOff, keyAtom)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		objOff = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return gcErr
		}
		err = vm.arena.ObjectDefineProp(objOff, keyAtom, val, flags)
	}
	if err == nil && (objOff == vm.arena.GetRoot(arena.RootArrayProto) || objOff == vm.arena.GetRoot(arena.RootObjectProto)) && objOff != arena.NullOffset {
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if _, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				vm.arrayProtoIndexDirty = true
			}
		}
	}
	return err
}

func (vm *VM) objectDefinePropIfConfigurable(objOff, keyAtom uint32, val value.Value, flags uint32) (bool, error) {
	if err := vm.chargeFuel(1); err != nil {
		return false, err
	}
	ok, err := vm.arena.ObjectDefinePropIfConfigurable(objOff, keyAtom, val, flags)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, objOff, keyAtom)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		objOff = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return false, gcErr
		}
		ok, err = vm.arena.ObjectDefinePropIfConfigurable(objOff, keyAtom, val, flags)
	}
	if err == nil && ok && (objOff == vm.arena.GetRoot(arena.RootArrayProto) || objOff == vm.arena.GetRoot(arena.RootObjectProto)) && objOff != arena.NullOffset {
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if _, isIdx := vm.arena.StringParseArrayIndex(keyAtom); isIdx {
				vm.arrayProtoIndexDirty = true
			}
		}
	}
	return ok, err
}

func (vm *VM) allocSymbol(descAtom uint32, flags uint16) (uint32, error) {
	if err := vm.chargeFuel(1); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocSymbol(descAtom, flags)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, descAtom)
		gcErr := vm.collectGC()
		descAtom = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocSymbol(descAtom, flags)
	}
	return off, err
}

func (vm *VM) allocAccessor(getter, setter uint32) (uint32, error) {
	if err := vm.chargeFuel(1); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocAccessor(getter, setter)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, getter, setter)
		gcErr := vm.collectGC()
		getter = vm.pinOffs[po]
		setter = vm.pinOffs[po+1]
		vm.pinOffs = vm.pinOffs[:po]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		off, err = vm.arena.AllocAccessor(getter, setter)
	}
	return off, err
}

func (vm *VM) objectSetName(objOff uint32, name string, val value.Value) error {
	po := len(vm.pinOffs)
	pv := len(vm.pinVals)
	vm.pinOffs = append(vm.pinOffs, objOff)
	vm.pinVals = append(vm.pinVals, val)
	keyAtom, err := vm.internString(name)
	objOff = vm.pinOffs[po]
	val = vm.pinVals[pv]
	vm.pinOffs = vm.pinOffs[:po]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return err
	}
	return vm.objectSet(objOff, keyAtom, val)
}

func (vm *VM) findKeyAtom(name string) (uint32, bool) {
	if atom, ok := vm.lookupHotAtom(name); ok && atom != arena.NullOffset {
		return atom, true
	}
	return vm.arena.FindInternedString(name)
}

func (vm *VM) objectGetName(objOff uint32, name string) (value.Value, bool) {
	keyAtom, ok := vm.findKeyAtom(name)
	if !ok {
		return value.Undefined(), false
	}
	return vm.arena.ObjectGet(objOff, keyAtom)
}

func (vm *VM) arrayPush(arrOff uint32, val value.Value) (uint32, error) {
	if err := vm.chargeFuel(1); err != nil {
		return 0, err
	}
	n, err := vm.arena.ArrayPush(arrOff, val)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		arrOff = vm.pinOffs[po]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return arena.NullOffset, gcErr
		}
		n, err = vm.arena.ArrayPush(arrOff, val)
	}
	if err == nil && arrOff == vm.arena.GetRoot(arena.RootArrayProto) && arrOff != arena.NullOffset {
		vm.arrayProtoIndexDirty = true
	}
	return n, err
}

func (vm *VM) arraySet(arrOff, idx uint32, val value.Value) error {
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	return vm.arraySetNoFuel(arrOff, idx, val)
}

func (vm *VM) arraySetNoFuel(arrOff, idx uint32, val value.Value) error {
	err := vm.arena.ArraySet(arrOff, idx, val)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		arrOff = vm.pinOffs[po]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return gcErr
		}
		err = vm.arena.ArraySet(arrOff, idx, val)
	}
	if err == nil && arrOff == vm.arena.GetRoot(arena.RootArrayProto) && arrOff != arena.NullOffset {
		vm.arrayProtoIndexDirty = true
	}
	return err
}

func (vm *VM) arrayProtoChainHasIndexProp(arrOff uint32) bool {
	p := vm.arena.ArrayProto(arrOff)
	if p == arena.NullOffset {
		return false
	}
	objProto, arrProto := vm.cachedRootProtos()
	if p == arrProto && vm.arena.ArrayProto(p) == objProto && vm.arena.ObjectProto(objProto) == arena.NullOffset {
		return vm.arrayProtoIndexDirty
	}
	return true
}

// ---- Error Creation Helpers ----

func (vm *VM) newErrorObject(kind string, msg string) (value.Value, error) {
	return vm.newErrorObjectOpts(kind, msg, msg != "", value.Undefined())
}

func (vm *VM) newErrorObjectOpts(kind string, msg string, hasMsg bool, options value.Value) (value.Value, error) {
	uOpts := vm.pinVal(&options)
	defer uOpts()

	var proto uint32
	switch kind {
	case "TypeError":
		proto = vm.getWellKnown(wkTypeErrorProto)
	case "RangeError":
		proto = vm.getWellKnown(wkRangeErrorProto)
	case "SyntaxError":
		proto = vm.getWellKnown(wkSyntaxErrorProto)
	case "ReferenceError":
		proto = vm.getWellKnown(wkReferenceErrorProto)
	case "URIError":
		proto = vm.getWellKnown(wkURIErrorProto)
	case "EvalError":
		proto = vm.getWellKnown(wkEvalErrorProto)
	case "AggregateError":
		proto = vm.getWellKnown(wkAggregateErrorProto)
	default:
		kind = "Error"
		proto = vm.arena.GetRoot(arena.RootErrorProto)
	}
	objOff, err := vm.allocObject(proto)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagError)
	unpin := vm.pinOff(&objOff)
	defer unpin()

	if hasMsg {
		msgOff, err := vm.allocString(msg)
		if err != nil {
			return value.Undefined(), err
		}
		uMsg := vm.pinOff(&msgOff)
		msgAtom, err := vm.internString("message")
		if err != nil {
			uMsg()
			return value.Undefined(), err
		}
		err = vm.objectDefineProp(objOff, msgAtom, value.StringRef(msgOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
		uMsg()
		if err != nil {
			return value.Undefined(), err
		}
	}
	if err := vm.installErrorCause(objOff, options); err != nil {
		return value.Undefined(), err
	}
	stackStr := vm.formatStackTrace(kind, msg)
	stackOff, err := vm.allocString(stackStr)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotErrorStack, value.StringRef(stackOff)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) installErrorCause(objOff uint32, options value.Value) error {
	if !options.IsObject() {
		return nil
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	uOpts := vm.pinVal(&options)
	defer uOpts()

	causeAtom, err := vm.internString("cause")
	if err != nil {
		return err
	}
	uAtom := vm.pinOff(&causeAtom)
	defer uAtom()
	hasCause, err := vm.opIn(value.StringRef(causeAtom), options)
	if err != nil || !hasCause {
		return err
	}
	causeVal, err := vm.getPropertyAtom(options, causeAtom)
	if err != nil {
		return err
	}
	return vm.objectDefineProp(objOff, causeAtom, causeVal, arena.PropFlagWritable|arena.PropFlagConfigurable)
}

func (vm *VM) newAggregateErrorObject(errorsArrOff uint32, msg string) (value.Value, error) {
	return vm.newAggregateErrorObjectOpts(errorsArrOff, msg, msg != "", value.Undefined())
}

func (vm *VM) newAggregateErrorObjectOpts(errorsArrOff uint32, msg string, hasMsg bool, options value.Value) (value.Value, error) {
	uArr := vm.pinOff(&errorsArrOff)
	defer uArr()
	uOpts := vm.pinVal(&options)
	defer uOpts()
	errVal, err := vm.newErrorObjectOpts("AggregateError", msg, hasMsg, options)
	if err != nil {
		return value.Undefined(), err
	}
	uErr := vm.pinVal(&errVal)
	defer uErr()
	errorsAtom, err := vm.internString("errors")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(errVal.RefOffset(), errorsAtom, value.ObjectRef(errorsArrOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return value.Undefined(), err
	}
	return errVal, nil
}

func (vm *VM) formatStackTrace(name, msg string) string {
	var sb strings.Builder
	sb.WriteString(name)
	if msg != "" {
		sb.WriteString(": ")
		sb.WriteString(msg)
	}
	for i := len(vm.frames) - 1; i >= 0; i-- {
		f := &vm.frames[i]
		fnName := "<anonymous>"
		if f.proto != nil && f.proto.Name != "" {
			fnName = f.proto.Name
		}
		line := vm.lookupLine(f.proto, f.pc)
		fmt.Fprintf(&sb, "\n    at %s (line %d)", fnName, line)
	}
	return sb.String()
}

func (vm *VM) lookupLine(proto *compiler.FuncProto, pc int) uint32 {
	if proto == nil || len(proto.LineTable) == 0 {
		return 0
	}
	var line uint32
	for _, entry := range proto.LineTable {
		if int(entry.PC) > pc {
			break
		}
		line = entry.Line
	}
	return line
}

func (vm *VM) throwNewError(kind, msg string) error {
	errVal, err := vm.newErrorObject(kind, msg)
	if err != nil {
		return err
	}
	return jsThrowSignal{val: errVal}
}

func (vm *VM) makeRuntimeError(thrown value.Value) *RuntimeError {
	re := &RuntimeError{
		Name:   "Error",
		Thrown: thrown,
	}
	if thrown.IsObject() && vm.arena.CellKindOf(thrown.RefOffset()) == arena.KindObject {
		off := thrown.RefOffset()
		if nv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.name); ok && !nv.IsUndefined() {
			re.Name = vm.toStringNoAlloc(nv)
		} else if cv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.constructor); ok && cv.IsObject() {
			cOff := cv.RefOffset()
			cKind := vm.arena.CellKindOf(cOff)
			if cKind == arena.KindObject {
				if cn, _, ok2 := vm.lookupProtoChainEntry(cOff, vm.atoms.name); ok2 && cn.IsString() {
					if s := vm.toStringNoAlloc(cn); s != "" {
						re.Name = s
					}
				}
			} else if cKind == arena.KindClosure {
				tmplOff, _, _ := vm.arena.ClosureHandles(cOff)
				nameAtom, _, _, _ := vm.arena.FuncTemplateHandles(tmplOff)
				if nameAtom != arena.NullOffset {
					if s := vm.toStringNoAlloc(value.StringRef(nameAtom)); s != "" {
						re.Name = s
					}
				}
			}
		}
		if mv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.message); ok && !mv.IsUndefined() {
			re.Message = vm.toStringNoAlloc(mv)
		}
		if sv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.stack); ok && !sv.IsUndefined() {
			re.Stack = vm.toStringNoAlloc(sv)
		}
	} else {
		re.Message = vm.toStringNoAlloc(thrown)
	}
	return re
}

func isInternalKey(k string) bool {
	return len(k) > 0 && k[0] == 0
}
