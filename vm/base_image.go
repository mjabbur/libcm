package vm

import (
	"fmt"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// BaseImage holds an immutable, sealed VM base image (core JS stdlib, well-known
// prototypes/constructors, pre-interned hot atoms, and stdlib native table).
//
// A single BaseImage is safe for concurrent use by multiple goroutines calling
// NewFromBase, which clones the sealed arena prefix in microseconds without
// re-initializing the JS standard library.
type BaseImage struct {
	arena                  *arena.Arena
	atoms                  hotAtoms
	natives                []nativeEntry
	protos                 []*compiler.FuncProto
	hostSlotCount          uint32
	hostSlotNames          []string
	hasNonExtensible       bool
	arrayProtoIndexDirty   bool
	abiFingerprints        [3][32]byte
	stdlibNativeCount      uint32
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
	arrayIterNativeID      int32
	collectionIDs          collectionMethodIDs
	mapIterNativeID        int32
	setIterNativeID        int32
}

// ArenaBytes returns the size in bytes of the sealed base-image arena prefix.
func (img *BaseImage) ArenaBytes() uint32 {
	if img == nil || img.arena == nil {
		return 0
	}
	return img.arena.UsedBytes()
}

// BuildBaseImage initializes a fresh VM with the core JS standard library,
// pre-interned hot atoms, and well-known prototypes/constructors, then seals
// its arena via SealBaseImage() for fast cloning via NewFromBase.
func BuildBaseImage(cfg libcm.Config) (*BaseImage, error) {
	return BuildBaseImageWithInit(cfg, nil)
}

// BuildBaseImageWithInit initializes a fresh VM with the core JS standard library,
// runs optional custom initialization (e.g., registering stateless HostSlotIDs,
// pre-evaluating static JS preludes, or freezing built-in prototypes), verifies the
// VM has no pending execution or async state, collects garbage, and seals the
// resulting arena and proto/native tables into an immutable BaseImage.
func BuildBaseImageWithInit(cfg libcm.Config, initFn func(*VM) error) (*BaseImage, error) {
	v, err := New(cfg)
	if err != nil {
		return nil, err
	}
	if initFn != nil {
		if err := initFn(v); err != nil {
			return nil, err
		}
		if err := v.validateSealableBaseState(); err != nil {
			return nil, err
		}
	}

	// Ensure no pending or live promises survive into the sealed image because
	// ResetFromBase clears per-VM promise tables.
	v.topPromiseID = -1
	v.lastResult = value.Undefined()
	if err := v.collectGC(); err != nil {
		return nil, err
	}
	for _, pr := range v.promises {
		if pr != nil && (pr.state == promisePending || pr.objOff != arena.NullOffset) {
			return nil, fmt.Errorf("libcm: base image init left live promise (id=%d state=%d)", pr.id, pr.state)
		}
	}
	v.arena.SealBaseImage()

	nCount := v.nativeCount()
	nativesCopy := make([]nativeEntry, nCount)
	for i := 0; i < nCount; i++ {
		nativesCopy[i], _ = v.nativeAt(i)
	}
	v.stdlibNativeCount = uint32(nCount)

	pCount := v.protoCount()
	var protosCopy []*compiler.FuncProto
	if pCount > 0 {
		protosCopy = make([]*compiler.FuncProto, pCount)
		for i := 0; i < pCount; i++ {
			protosCopy[i] = v.protoByID(uint32(i))
		}
	}

	var slotNamesCopy []string
	if len(v.hostSlotNames) > 0 {
		slotNamesCopy = make([]string, len(v.hostSlotNames))
		copy(slotNamesCopy, v.hostSlotNames)
	}

	// Clear any cached base ABI fingerprints from defaultStdlibTemplate before
	// computing this image's exact ABI fingerprints (including base protos & slots).
	v.hasBaseABIFP = false
	var abiFPs [3][32]byte
	for m := compiler.CompileMode(0); int(m) < len(abiFPs); m++ {
		abiFPs[m] = v.computeABIFingerprint(m, uint32(pCount))
	}

	return &BaseImage{
		arena:                  v.arena,
		atoms:                  v.atoms,
		natives:                nativesCopy,
		protos:                 protosCopy,
		hostSlotCount:          uint32(len(slotNamesCopy)),
		hostSlotNames:          slotNamesCopy,
		hasNonExtensible:       v.hasNonExtensible,
		arrayProtoIndexDirty:   v.arrayProtoIndexDirty,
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
		arrayIterNativeID:      v.arrayIterNativeID,
		collectionIDs:          v.collectionIDs,
		mapIterNativeID:        v.mapIterNativeID,
		setIterNativeID:        v.setIterNativeID,
	}, nil
}

func (vm *VM) validateSealableBaseState() error {
	if (vm.status != StatusReady && vm.status != StatusDone) ||
		vm.exited ||
		len(vm.frames) != 0 ||
		len(vm.stack) != 0 ||
		len(vm.suspended) != 0 ||
		len(vm.pendingHostCalls) != 0 ||
		vm.PendingMicrotaskCount() != 0 ||
		vm.nestingDepth != 0 {
		return fmt.Errorf("libcm: base image init left VM in non-sealable state (status=%s frames=%d stack=%d pendingHostCalls=%d suspended=%d microtasks=%d exited=%v)",
			vm.status, len(vm.frames), len(vm.stack), len(vm.pendingHostCalls), len(vm.suspended), vm.PendingMicrotaskCount(), vm.exited)
	}
	return nil
}

func validateBaseImageConfig(img *BaseImage, cfg libcm.Config) (uint32, error) {
	if img == nil || img.arena == nil {
		return 0, fmt.Errorf("libcm: nil base image")
	}
	if err := cfg.Validate(); err != nil {
		return 0, err
	}

	targetLimit := cfg.MemoryLimitBytes &^ 7
	if targetLimit < arena.MinMemoryLimit {
		return 0, fmt.Errorf("%w: configured memory limit %d < minimum %d",
			libcm.ErrOutOfMemory, cfg.MemoryLimitBytes, arena.MinMemoryLimit)
	}
	if targetLimit < img.arena.UsedBytes() {
		return 0, fmt.Errorf("%w: configured memory limit %d < base image size %d",
			libcm.ErrOutOfMemory, cfg.MemoryLimitBytes, img.arena.UsedBytes())
	}
	return targetLimit, nil
}

func (vm *VM) applyBaseImageFields(img *BaseImage, cfg libcm.Config) {
	vm.cfg = cfg
	vm.fuelUsed = 0
	vm.fuelLimit = cfg.FuelLimit
	vm.nowFn = defaultNowFn
	vm.baseNatives = img.natives
	if len(vm.natives) > 0 {
		clear(vm.natives)
		vm.natives = vm.natives[:0]
	}
	vm.baseProtos = img.protos
	if len(vm.protos) > 0 {
		clear(vm.protos)
		vm.protos = vm.protos[:0]
	}
	vm.hostSlotNames = img.hostSlotNames
	if nSlots := int(img.hostSlotCount); nSlots > 0 {
		if cap(vm.hostSlots) >= nSlots {
			vm.hostSlots = vm.hostSlots[:nSlots]
			clear(vm.hostSlots)
		} else {
			vm.hostSlots = make([]HostFunc, nSlots)
		}
	} else if len(vm.hostSlots) > 0 {
		clear(vm.hostSlots)
		vm.hostSlots = vm.hostSlots[:0]
	}
	vm.hasNonExtensible = img.hasNonExtensible
	vm.arrayProtoIndexDirty = img.arrayProtoIndexDirty
	vm.atoms = img.atoms
	vm.baseABIFP = img.abiFingerprints
	vm.hasBaseABIFP = true
	vm.moduleResolver = cfg.ModuleResolver
	vm.topPromiseID = -1
	vm.lastResult = value.Undefined()
	vm.stdlibNativeCount = img.stdlibNativeCount
	vm.boundNativeID = img.boundNativeID
	vm.resolveNativeID = img.resolveNativeID
	vm.rejectNativeID = img.rejectNativeID
	vm.finallyPassNativeID = img.finallyPassNativeID
	vm.revokeProxyNativeID = img.revokeProxyNativeID
	vm.capExecNativeID = img.capExecNativeID
	vm.combElemNativeID = img.combElemNativeID
	vm.promiseThenNativeID = img.promiseThenNativeID
	vm.promiseResolveNativeID = img.promiseResolveNativeID
	vm.promiseSpeciesNativeID = img.promiseSpeciesNativeID
	vm.reExecNativeID = img.reExecNativeID
	vm.reFlagsGetNativeID = img.reFlagsGetNativeID
	vm.reFlagGetNativeIDs = img.reFlagGetNativeIDs
	vm.reSymReplaceNativeID = img.reSymReplaceNativeID
	vm.arrayIterNativeID = img.arrayIterNativeID
	vm.collectionIDs = img.collectionIDs
	vm.mapIterNativeID = img.mapIterNativeID
	vm.setIterNativeID = img.setIterNativeID
}

// NewFromBase creates a new VM by cloning the sealed BaseImage arena and copying
// its hot-atom offsets and stdlib native table, bypassing stdlib initialization.
func NewFromBase(img *BaseImage, cfg libcm.Config, opts ...Option) (*VM, error) {
	return NewFromBaseWithMinCap(img, cfg, 0, opts...)
}

// NewFromBaseWithMinCap creates a new VM by cloning the sealed BaseImage arena
// with at least minBufCap bytes of backing arena capacity (clamped to cfg.MemoryLimitBytes).
// Snapshot restore uses this when BindHost is provided so the cloned arena buffer
// can be reused in place during final atomic commit without a second ~100 KiB allocation.
func NewFromBaseWithMinCap(img *BaseImage, cfg libcm.Config, minBufCap uint32, opts ...Option) (*VM, error) {
	targetLimit, err := validateBaseImageConfig(img, cfg)
	if err != nil {
		return nil, err
	}

	cloned, err := img.arena.CloneWithLimitAndMinCap(targetLimit, minBufCap)
	if err != nil {
		return nil, err
	}

	v := &VM{
		arena:   cloned,
		gcEpoch: 1,
	}
	v.hot = &v.hotBuf
	v.applyBaseImageFields(img, cfg)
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

// RestoreFromBase creates a VM directly from a BaseImage's metadata and a
// validated SnapshotState without cloning the ~100 KiB base arena bytes.
// Use when no host-binding callback needs to inspect or mutate a fresh base arena
// prior to RestoreIdleState.
func RestoreFromBase(img *BaseImage, cfg libcm.Config, state *SnapshotState, scriptSource string, compileOpts *compiler.CompileOptions, opts ...Option) (*VM, error) {
	if _, err := validateBaseImageConfig(img, cfg); err != nil {
		return nil, err
	}
	v := &VM{
		gcEpoch: 1,
	}
	v.hot = &v.hotBuf
	v.applyBaseImageFields(img, cfg)
	if err := v.RestoreIdleState(state, scriptSource, compileOpts); err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

// ResetFromBase resets an existing VM to match img and cfg, reusing its arena
// buffer and internal slices when capacity permits for zero-allocation steady-state
// sandbox reuse.
func (vm *VM) ResetFromBase(img *BaseImage, cfg libcm.Config) error {
	if vm == nil {
		return fmt.Errorf("libcm: nil vm")
	}
	targetLimit, err := validateBaseImageConfig(img, cfg)
	if err != nil {
		return err
	}

	if vm.arena == nil {
		cloned := img.arena.Clone()
		if targetLimit != cloned.LimitBytes() {
			if err := cloned.SetLimit(targetLimit); err != nil {
				return err
			}
		}
		vm.arena = cloned
	} else if err := vm.arena.ResetFromBase(img.arena, targetLimit); err != nil {
		return err
	}

	vm.clearArrayBatch()
	vm.heapScratch = 0
	vm.promiseOOM = false
	vm.frames = resetBuffer(vm.frames, 256)
	vm.stack = resetBuffer(vm.stack, 1024)
	vm.localsBuf = resetBuffer(vm.localsBuf, 1024)
	vm.tryStack = resetBuffer(vm.tryStack, 256)
	vm.pending = resetBuffer(vm.pending, 256)

	vm.protos = resetBuffer(vm.protos, 512)

	vm.clearUnitCache()
	clear(vm.regexCache)
	clear(vm.regexOrder)
	vm.regexOrder = vm.regexOrder[:0]
	vm.regexCacheBytes = 0

	vm.pinnedVals = resetBuffer(vm.pinnedVals, 256)
	vm.pinnedOffs = resetBuffer(vm.pinnedOffs, 256)
	vm.pinVals = resetBuffer(vm.pinVals, 256)
	vm.pinOffs = resetBuffer(vm.pinOffs, 256)
	vm.nativeArgTop = 0
	vm.gcRootsBuf = resetBuffer(vm.gcRootsBuf, 512)
	// Maps have no cap accessor. GC does not retain large remap maps.
	vm.gcRemapValPtrs = resetMap(vm.gcRemapValPtrs, 256)
	vm.gcRemapOffPtrs = resetMap(vm.gcRemapOffPtrs, 256)
	vm.gcRemapCombinators = resetMap(vm.gcRemapCombinators, 512)
	vm.gcPinnedPIDs = resetMap(vm.gcPinnedPIDs, 512)

	vm.stepCount = 0
	if vm.prof != nil {
		vm.prof.reset()
	}
	if vm.hot == nil {
		vm.hot = &vm.hotBuf
	}
	vm.bumpGCEpoch()
	vm.resetHotPredictors()
	vm.resetRegExpScratch()
	vm.trimCollSlabPool()
	if vm.collIdxFreeLen > 0 {
		clear(vm.collIdxFree[:vm.collIdxFreeLen])
		vm.collIdxFreeLen = 0
	}
	vm.codeValidated = resetBuffer(vm.codeValidated, 512)
	vm.arrayProtoIndexDirty = false
	vm.hasNonExtensible = false
	vm.resetPromiseRecords()
	vm.nextPromiseID = 0 // A base image has no live promises or resolvers.
	vm.restoredFromSnapshot = false
	vm.resetMicrotasks()
	vm.microtasks = resetBuffer(vm.microtasks, 512)
	vm.resetSuspendedFrames()
	vm.pendingHostCalls = resetBuffer(vm.pendingHostCalls, 128)
	vm.pendingRejectCheck = resetBuffer(vm.pendingRejectCheck, 512)
	vm.onUnhandledRejection = nil
	vm.nextHostCallID = 0
	vm.exited = false
	vm.exitCode = 0
	vm.nestingDepth = 0
	vm.ClearInterrupt()

	vm.status = StatusReady
	vm.scriptHash = [32]byte{}
	vm.lastSrc = ""
	vm.scriptHashValid = false
	vm.scriptMode = 0
	vm.scriptProtoBase = 0
	vm.hasScript = false

	vm.modules = resetMap(vm.modules, 128)
	vm.modList = resetBuffer(vm.modList, 128)
	vm.modBoxGetters = resetBuffer(vm.modBoxGetters, 512)
	vm.protoModuleIDs = resetMap(vm.protoModuleIDs, 512)
	vm.nextAsyncEvalOrder = 0
	vm.moduleSourceResolver = nil

	vm.applyBaseImageFields(img, cfg)
	return nil
}

func defaultNowFn() time.Time {
	return time.Unix(0, 0).UTC()
}
