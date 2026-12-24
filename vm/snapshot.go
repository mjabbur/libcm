package vm

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

type restoreProtoCacheKey struct {
	scriptHash [32]byte
	mode       compiler.CompileMode
	filename   string
}

type restoreProtoCacheEntry struct {
	protos     []*compiler.FuncProto
	stackInfos []*snapshotStackInfo
}

var (
	restoreProtoMu    sync.RWMutex
	restoreProtoCache = make(map[restoreProtoCacheKey]restoreProtoCacheEntry, 8)
)

func compileOrCachedProtos(scriptHash [32]byte, scriptSource string, opts compiler.CompileOptions) ([]*compiler.FuncProto, []*snapshotStackInfo, error) {
	key := restoreProtoCacheKey{
		scriptHash: scriptHash,
		mode:       opts.Mode,
		filename:   opts.Filename,
	}
	restoreProtoMu.RLock()
	cached, ok := restoreProtoCache[key]
	restoreProtoMu.RUnlock()
	if ok {
		return cached.protos, cached.stackInfos, nil
	}
	unit, err := compiler.Compile(scriptSource, opts)
	if err != nil {
		return nil, nil, err
	}
	var protos []*compiler.FuncProto
	if unit != nil && unit.Main != nil {
		flattenProtos(unit.Main, &protos)
	}
	var stackInfos []*snapshotStackInfo
	for i, p := range protos {
		if err := validateProtoCode(p.Code); err != nil {
			return nil, nil, fmt.Errorf("%w: proto %d invalid bytecode: %v", libcm.ErrSnapshotCorrupt, i, err)
		}
		p.ComputeFastInvoke()
		if p.IsAsync || p.IsGenerator {
			if info, sErr := snapshotStackDepths(p.Code); sErr == nil {
				if stackInfos == nil {
					stackInfos = make([]*snapshotStackInfo, len(protos))
				}
				stackInfos[i] = info
			}
		}
	}
	entry := restoreProtoCacheEntry{protos: protos, stackInfos: stackInfos}
	restoreProtoMu.Lock()
	if len(restoreProtoCache) >= 32 {
		clear(restoreProtoCache)
	}
	restoreProtoCache[key] = entry
	restoreProtoMu.Unlock()
	return protos, stackInfos, nil
}

// HostFuncSnapshot records a registered host native function binding for verification on restore.
type HostFuncSnapshot struct {
	NativeID int32
	Kind     NativeKind
	Name     string
}

// CombinatorSnapshot captures a shared Promise.all/allSettled/race combinator record.
type CombinatorSnapshot struct {
	TargetPID     int32
	ResultsArrOff uint32
	Remaining     int32
	Settled       bool
}

// ReactionSnapshot captures a single promiseReaction attached to a pending promise.
type ReactionSnapshot struct {
	Kind              uint8
	ChildPID          int32
	AsyncFrameID      int32
	OnFulfilled       value.Value
	OnRejected        value.Value
	OnFinally         value.Value
	CombinatorRef     int32 // -1 if nil, else index into SnapshotState.Combinators
	CombinatorElemIdx uint32
}

// PromiseSnapshot captures a single promiseRecord entry.
type PromiseSnapshot struct {
	Present   bool
	ID        int32
	ObjOff    uint32
	State     uint8
	Result    value.Value
	Handled   bool
	Reported  bool
	Reactions []ReactionSnapshot
}

// TryHandlerSnapshot captures a tryHandler saved inside a SuspendedFrame.
type TryHandlerSnapshot struct {
	FrameIdx  int32
	SP        int32
	CatchPC   int32
	FinallyPC int32
}

// PendingCompletionSnapshot captures a pendingCompletion saved inside a SuspendedFrame.
type PendingCompletionSnapshot struct {
	FrameIdx       int32
	FinallyPC      int32
	Kind           uint8
	Val            value.Value
	TargetPC       int32
	RemainingTries int32
	StackPops      int32
}

// SuspendedFrameSnapshot captures a SuspendedFrame (async function or generator).
type SuspendedFrameSnapshot struct {
	Present       bool
	ID            int32
	Kind          uint8
	State         uint8
	ProtoID       uint16
	ProtoBaseID   uint32
	ClosureOff    uint32
	ConstsOff     uint32
	ThisVal       value.Value
	PC            int32
	Locals        []value.Value
	OperandStack  []value.Value
	TryStack      []TryHandlerSnapshot
	Pending       []PendingCompletionSnapshot
	PromiseID     int32
	InitialCall   bool
	DelegatedIter value.Value
	// Async generator yield* delegation state.
	DelegatedAsyncIter value.Value
	DelegateReqMode    uint8
}

// PendingHostCallSnapshot captures an in-flight async host call awaiting host resolution.
type PendingHostCallSnapshot struct {
	ID        uint32
	Name      string
	Args      []value.Value
	PromiseID int32
}

// SnapshotState holds the complete serializable state of a VM paused at StatusIdle.
type SnapshotState struct {
	ScriptHash        [32]byte
	ABIFingerprint    [32]byte
	ScriptMode        compiler.CompileMode
	ProtoCount        uint32
	ScriptProtoBase   uint32
	StdlibNativeCount uint32
	HostFuncs         []HostFuncSnapshot

	Arena arena.Snapshot

	HotAtoms    [40]uint32
	Combinators []CombinatorSnapshot
	Promises    []PromiseSnapshot
	Suspended   []SuspendedFrameSnapshot
	// Nonzero slot counts denote sparse directories: present entries only,
	// ordered by ID. Zero retains the original positional representation.
	PromiseSlots   int
	SuspendedSlots int
	PendingCalls   []PendingHostCallSnapshot
	NextHostCallID uint32 // next available ID (zero before the first call)
	TopPromiseID   int32
	LastResult     value.Value
	Exited         bool
	ExitCode       int32
	FuelUsed       uint64
	FuelLimit      uint64
	StepCount      uint32
}

func (s *SnapshotState) PromiseSlotCount() int {
	if s.PromiseSlots != 0 {
		return s.PromiseSlots
	}
	return len(s.Promises)
}

func (s *SnapshotState) SuspendedSlotCount() int {
	if s.SuspendedSlots != 0 {
		return s.SuspendedSlots
	}
	return len(s.Suspended)
}

func (s *SnapshotState) promiseSnapshot(id int32) PromiseSnapshot {
	if s.PromiseSlots == 0 {
		if id >= 0 && int(id) < len(s.Promises) {
			return s.Promises[id]
		}
	} else if i, ok := slices.BinarySearchFunc(s.Promises, id, func(p PromiseSnapshot, id int32) int { return cmp.Compare(p.ID, id) }); ok {
		return s.Promises[i]
	}
	return PromiseSnapshot{}
}

func (s *SnapshotState) suspendedSnapshot(id int32) SuspendedFrameSnapshot {
	if s.SuspendedSlots == 0 {
		if id >= 0 && int(id) < len(s.Suspended) {
			return s.Suspended[id]
		}
	} else if i, ok := slices.BinarySearchFunc(s.Suspended, id, func(f SuspendedFrameSnapshot, id int32) int { return cmp.Compare(f.ID, id) }); ok {
		return s.Suspended[i]
	}
	return SuspendedFrameSnapshot{}
}

// ValidateDirectories checks limits and the ID ordering of a sparse state.
func (s *SnapshotState) ValidateDirectories() error {
	if s.PromiseSlots < 0 || s.SuspendedSlots < 0 || s.PromiseSlotCount() > MaxSnapshotPromiseEntries || s.SuspendedSlotCount() > MaxSnapshotSuspendedEntries {
		return fmt.Errorf("%w: invalid async directory count", libcm.ErrSnapshotCorrupt)
	}
	if s.PromiseSlots != 0 {
		prev := int32(-1)
		for _, p := range s.Promises {
			if !p.Present || p.ID <= prev || int(p.ID) >= s.PromiseSlots {
				return fmt.Errorf("%w: invalid sparse promise ID", libcm.ErrSnapshotCorrupt)
			}
			prev = p.ID
		}
	}
	if s.SuspendedSlots != 0 {
		prev := int32(-1)
		for _, f := range s.Suspended {
			if !f.Present || f.ID <= prev || int(f.ID) >= s.SuspendedSlots {
				return fmt.Errorf("%w: invalid sparse frame ID", libcm.ErrSnapshotCorrupt)
			}
			prev = f.ID
		}
	}
	return nil
}

// computeABIFingerprint computes a deterministic SHA-256 digest of the executable
// ABI: bytecode ISA/opcode table + compiler version tag, compile mode, stdlib
// native identities/count, and pre-bound prelude proto bytecode layouts.
func (vm *VM) computeABIFingerprint(scriptMode compiler.CompileMode, preludeProtoCount uint32) [32]byte {
	if preludeProtoCount == uint32(len(vm.baseProtos)) && vm.hasBaseABIFP && int(scriptMode) < len(vm.baseABIFP) {
		return vm.baseABIFP[scriptMode]
	}
	isa := compiler.BytecodeABIDigest()

	limit := int(vm.stdlibNativeCount)
	nTotal := vm.nativeCount()
	if limit > nTotal {
		limit = nTotal
	}
	pCount := int(preludeProtoCount)
	if totalProtos := vm.protoCount(); pCount > totalProtos {
		pCount = totalProtos
	}

	if pCount == 0 {
		total := len(isa) + 1 + 4 + 4
		for i := 0; i < limit; i++ {
			ne, _ := vm.nativeAt(i)
			total += 5 + len(ne.name)
		}
		if total <= 4096 {
			var buf [4096]byte
			pos := copy(buf[:], isa[:])
			buf[pos] = byte(scriptMode)
			pos++
			binary.LittleEndian.PutUint32(buf[pos:pos+4], vm.stdlibNativeCount)
			pos += 4
			for i := 0; i < limit; i++ {
				ne, _ := vm.nativeAt(i)
				buf[pos] = byte(ne.kind)
				binary.LittleEndian.PutUint32(buf[pos+1:pos+5], uint32(len(ne.name)))
				pos += 5
				pos += copy(buf[pos:], ne.name)
			}
			binary.LittleEndian.PutUint32(buf[pos:pos+4], 0)
			pos += 4
			return sha256.Sum256(buf[:pos])
		}
	}

	h := sha256.New()
	var buf [8]byte

	h.Write(isa[:])

	buf[0] = byte(scriptMode)
	h.Write(buf[:1])

	binary.LittleEndian.PutUint32(buf[0:4], vm.stdlibNativeCount)
	h.Write(buf[:4])
	for i := 0; i < limit; i++ {
		ne, _ := vm.nativeAt(i)
		buf[0] = byte(ne.kind)
		binary.LittleEndian.PutUint32(buf[1:5], uint32(len(ne.name)))
		h.Write(buf[:5])
		if len(ne.name) > 0 {
			h.Write(unsafe.Slice(unsafe.StringData(ne.name), len(ne.name)))
		}
	}

	binary.LittleEndian.PutUint32(buf[0:4], uint32(pCount))
	h.Write(buf[:4])
	for i := 0; i < pCount; i++ {
		compiler.HashFuncProto(h, vm.protoByID(uint32(i)))
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// V3 stores dense ID directories, even when most slots are absent. These
// ceilings bound each directory to a few MiB of host memory independently of
// the arena budget and the number of live entries.
const (
	MaxSnapshotPromiseEntries   = 1 << 17
	MaxSnapshotSuspendedEntries = 1 << 15
)

// ExportIdleState captures a deterministic, self-contained SnapshotState from a VM
// paused at StatusIdle. Returns libcm.ErrNotIdle if any active execution state remains.
func (vm *VM) ExportIdleState() (*SnapshotState, error) {
	return vm.exportIdleState(true)
}

// ExportIdleStateView captures a SnapshotState whose Arena.LiveBytes aliases the live
// arena buffer without copying. Callers must consume Arena.LiveBytes before mutating vm.
func (vm *VM) ExportIdleStateView() (*SnapshotState, error) {
	return vm.exportIdleState(false)
}

func (vm *VM) exportIdleState(copyArena bool) (*SnapshotState, error) {
	pendingMT := vm.PendingMicrotaskCount()
	if vm.status != StatusIdle ||
		!vm.hasScript ||
		len(vm.frames) != 0 ||
		len(vm.stack) != 0 ||
		len(vm.tryStack) != 0 ||
		len(vm.pending) != 0 ||
		pendingMT != 0 ||
		vm.arena.HasFinalizers() ||
		len(vm.pinnedVals) != 0 ||
		len(vm.pinnedOffs) != 0 ||
		vm.nativeArgTop != 0 ||
		vm.nestingDepth != 0 {
		return nil, fmt.Errorf("%w: status=%s frames=%d stack=%d microtasks=%d pins=%d/%d depth=%d",
			libcm.ErrNotIdle, vm.status, len(vm.frames), len(vm.stack), pendingMT,
			len(vm.pinnedVals), len(vm.pinnedOffs), vm.nestingDepth)
	}

	if len(vm.modules) > 0 || len(vm.modBoxGetters) > 0 {
		return nil, fmt.Errorf("%w: snapshots are not supported when ES modules are loaded", libcm.ErrSnapshotUnsupported)
	}

	if vm.nextPromiseID > MaxSnapshotPromiseEntries {
		return nil, fmt.Errorf("%w: snapshot promise directory exceeds %d entries", libcm.ErrOutOfMemory, MaxSnapshotPromiseEntries)
	}
	vm.trimSuspendedFrames()
	if len(vm.suspended) > MaxSnapshotSuspendedEntries {
		return nil, fmt.Errorf("%w: snapshot suspended directory exceeds %d entries", libcm.ErrOutOfMemory, MaxSnapshotSuspendedEntries)
	}

	// Capture registered host functions (everything after stdlib natives).
	nTotal := vm.nativeCount()
	hostCount := nTotal - int(vm.stdlibNativeCount)
	var hostFuncs []HostFuncSnapshot
	if hostCount > 0 {
		hostFuncs = make([]HostFuncSnapshot, 0, hostCount)
		for i := int(vm.stdlibNativeCount); i < nTotal; i++ {
			ne, _ := vm.nativeAt(i)
			hostFuncs = append(hostFuncs, HostFuncSnapshot{
				NativeID: int32(i),
				Kind:     ne.kind,
				Name:     ne.name,
			})
		}
	}

	// Capture hot atom offsets in fixed order.
	var hotAtoms [40]uint32
	for i, p := range vm.hotAtomPtrs() {
		hotAtoms[i] = *p
	}

	// Capture promises and deduplicate shared *promiseCombinator pointers deterministically.
	var combinators []CombinatorSnapshot
	var combIndex map[*promiseCombinator]int32
	var promises []PromiseSnapshot
	// V3 indexes records by PID; trailing absent entries preserve the high-water
	// mark without changing the wire format. The runtime table stays sparse.
	if vm.nextPromiseID > 0 {
		promises = make([]PromiseSnapshot, vm.nextPromiseID)
	}
	for _, pr := range vm.promises {
		if pr == nil {
			continue
		}
		ps := PromiseSnapshot{
			Present:  true,
			ID:       pr.id,
			ObjOff:   pr.objOff,
			State:    uint8(pr.state),
			Result:   pr.result,
			Handled:  pr.handled,
			Reported: pr.reported,
		}
		reactionCount := len(pr.reactions)
		if pr.hasFirstReaction {
			reactionCount++
		}
		if reactionCount > 0 {
			ps.Reactions = make([]ReactionSnapshot, 0, reactionCount)
			appendReaction := func(r promiseReaction) {
				combRef := int32(-1)
				if r.combinator != nil {
					if combIndex == nil {
						combIndex = make(map[*promiseCombinator]int32, 4)
					}
					idx, exists := combIndex[r.combinator]
					if !exists {
						idx = int32(len(combinators))
						combIndex[r.combinator] = idx
						combinators = append(combinators, CombinatorSnapshot{
							TargetPID:     r.combinator.targetPID,
							ResultsArrOff: r.combinator.resultsArrOff,
							Remaining:     int32(r.combinator.remaining),
							Settled:       r.combinator.settled,
						})
					}
					combRef = idx
				}
				ps.Reactions = append(ps.Reactions, ReactionSnapshot{
					Kind:              uint8(r.kind),
					ChildPID:          r.childPID,
					AsyncFrameID:      r.asyncFrameID,
					OnFulfilled:       r.onFulfilled,
					OnRejected:        r.onRejected,
					OnFinally:         r.onFinally,
					CombinatorRef:     combRef,
					CombinatorElemIdx: r.combinatorIdx,
				})
			}
			if pr.hasFirstReaction {
				appendReaction(pr.firstReaction)
			}
			for _, r := range pr.reactions {
				appendReaction(r)
			}
		}
		promises[pr.id] = ps
	}

	// Capture suspended frames.
	var suspended []SuspendedFrameSnapshot
	if len(vm.suspended) > 0 {
		suspended = make([]SuspendedFrameSnapshot, len(vm.suspended))
	}
	for i, sf := range vm.suspended {
		if sf == nil {
			continue
		}
		sfs := SuspendedFrameSnapshot{
			Present:            true,
			ID:                 sf.ID,
			Kind:               uint8(sf.Kind),
			State:              uint8(sf.State),
			ProtoID:            sf.ProtoID,
			ProtoBaseID:        sf.ProtoBaseID,
			ClosureOff:         sf.ClosureOff,
			ConstsOff:          sf.ConstsOff,
			ThisVal:            sf.ThisVal,
			PC:                 int32(sf.PC),
			PromiseID:          sf.PromiseID,
			InitialCall:        sf.InitialCall,
			DelegatedIter:      sf.DelegatedIter,
			DelegatedAsyncIter: sf.DelegatedAsyncIter,
			DelegateReqMode:    uint8(sf.DelegateReqMode),
		}
		if len(sf.Locals) > 0 {
			sfs.Locals = make([]value.Value, len(sf.Locals))
			copy(sfs.Locals, sf.Locals)
		}
		if len(sf.OperandStack) > 0 {
			sfs.OperandStack = make([]value.Value, len(sf.OperandStack))
			copy(sfs.OperandStack, sf.OperandStack)
		}
		if len(sf.TryStack) > 0 {
			sfs.TryStack = make([]TryHandlerSnapshot, len(sf.TryStack))
			for j, th := range sf.TryStack {
				sfs.TryStack[j] = TryHandlerSnapshot{
					FrameIdx:  int32(th.frameIdx),
					SP:        int32(th.sp),
					CatchPC:   int32(th.catchPC),
					FinallyPC: int32(th.finallyPC),
				}
			}
		}
		if len(sf.Pending) > 0 {
			sfs.Pending = make([]PendingCompletionSnapshot, len(sf.Pending))
			for j, pc := range sf.Pending {
				sfs.Pending[j] = PendingCompletionSnapshot{
					FrameIdx:       int32(pc.frameIdx),
					FinallyPC:      int32(pc.finallyPC),
					Kind:           uint8(pc.kind),
					Val:            pc.val,
					TargetPC:       int32(pc.targetPC),
					RemainingTries: int32(pc.remainingTries),
					StackPops:      int32(pc.stackPops),
				}
			}
		}
		suspended[i] = sfs
	}

	// Capture pending async host calls.
	var pendingCalls []PendingHostCallSnapshot
	if len(vm.pendingHostCalls) > 0 {
		pendingCalls = make([]PendingHostCallSnapshot, len(vm.pendingHostCalls))
	}
	for i, c := range vm.pendingHostCalls {
		var argsCopy []value.Value
		if len(c.Args) > 0 {
			argsCopy = make([]value.Value, len(c.Args))
			copy(argsCopy, c.Args)
		}
		pendingCalls[i] = PendingHostCallSnapshot{
			ID:        c.ID,
			Name:      c.Name,
			Args:      argsCopy,
			PromiseID: c.PromiseID,
		}
	}

	if !vm.scriptHashValid {
		vm.scriptHash = sha256.Sum256([]byte(vm.lastSrc))
		vm.scriptHashValid = true
	}

	var arenaSnap arena.Snapshot
	if copyArena {
		arenaSnap = vm.arena.ExportSnapshot()
	} else {
		arenaSnap = vm.arena.ExportSnapshotView()
	}

	return &SnapshotState{
		ScriptHash:        vm.scriptHash,
		ABIFingerprint:    vm.computeABIFingerprint(vm.scriptMode, vm.scriptProtoBase),
		ScriptMode:        vm.scriptMode,
		ProtoCount:        uint32(vm.protoCount()),
		ScriptProtoBase:   vm.scriptProtoBase,
		StdlibNativeCount: vm.stdlibNativeCount,
		HostFuncs:         hostFuncs,
		Arena:             arenaSnap,
		HotAtoms:          hotAtoms,
		Combinators:       combinators,
		Promises:          promises,
		Suspended:         suspended,
		PendingCalls:      pendingCalls,
		NextHostCallID:    vm.nextHostCallID,
		TopPromiseID:      vm.topPromiseID,
		LastResult:        vm.lastResult,
		Exited:            vm.exited,
		ExitCode:          int32(vm.exitCode),
		FuelUsed:          vm.fuelUsed,
		FuelLimit:         vm.fuelLimit,
		StepCount:         uint32(vm.stepCount),
	}, nil
}

// RestoreIdleState validates state against scriptSource and the host functions
// already registered on vm, then restores the arena and VM execution state to StatusIdle.
func (vm *VM) RestoreIdleState(state *SnapshotState, scriptSource string, compileOpts *compiler.CompileOptions) error {
	if state == nil {
		return fmt.Errorf("%w: nil snapshot state", libcm.ErrSnapshotCorrupt)
	}
	if err := state.ValidateDirectories(); err != nil {
		return err
	}
	if state.ScriptMode > compiler.ModeAsyncFunction {
		return fmt.Errorf("%w: invalid script mode %d", libcm.ErrSnapshotCorrupt, state.ScriptMode)
	}
	if state.ScriptProtoBase > state.ProtoCount {
		return fmt.Errorf("%w: scriptProtoBase %d > protoCount %d",
			libcm.ErrSnapshotCorrupt, state.ScriptProtoBase, state.ProtoCount)
	}
	if state.FuelLimit == 0 {
		return fmt.Errorf("%w: invalid zero fuel limit", libcm.ErrSnapshotCorrupt)
	}
	if state.FuelUsed > state.FuelLimit {
		return fmt.Errorf("%w: fuelUsed %d > snapshot fuelLimit %d",
			libcm.ErrSnapshotCorrupt, state.FuelUsed, state.FuelLimit)
	}
	effectiveFuelLimit := vm.cfg.FuelLimit
	if effectiveFuelLimit == 0 {
		defFuel := libcm.DefaultConfig().FuelLimit
		if state.FuelLimit < defFuel {
			effectiveFuelLimit = state.FuelLimit
		} else {
			effectiveFuelLimit = defFuel
		}
	}
	if state.FuelUsed > effectiveFuelLimit {
		return fmt.Errorf("%w: fuelUsed %d > effective fuelLimit %d",
			libcm.ErrSnapshotCorrupt, state.FuelUsed, effectiveFuelLimit)
	}

	// 1. Verify script source SHA-256 hash.
	var gotHash [32]byte
	if len(scriptSource) <= 1024 {
		var stackSrc [1024]byte
		n := copy(stackSrc[:], scriptSource)
		gotHash = sha256.Sum256(stackSrc[:n])
	} else {
		h := sha256.New()
		_, _ = io.WriteString(h, scriptSource)
		h.Sum(gotHash[:0])
	}
	if gotHash != state.ScriptHash {
		return fmt.Errorf("%w: script source hash does not match snapshot", libcm.ErrSnapshotMismatch)
	}

	// 2. Verify stdlib native ABI count, pre-bound prelude proto count, compile mode,
	// and full executable ABI fingerprint match.
	if compileOpts != nil && compileOpts.Mode != state.ScriptMode {
		return fmt.Errorf("%w: compile mode override %d != snapshot script mode %d",
			libcm.ErrSnapshotMismatch, compileOpts.Mode, state.ScriptMode)
	}
	if state.StdlibNativeCount != vm.stdlibNativeCount {
		return fmt.Errorf("%w: stdlib native count %d != expected %d",
			libcm.ErrSnapshotMismatch, state.StdlibNativeCount, vm.stdlibNativeCount)
	}
	preProtos := vm.protoCount()
	if uint32(preProtos) != state.ScriptProtoBase {
		return fmt.Errorf("%w: pre-existing proto count %d != snapshot scriptProtoBase %d",
			libcm.ErrSnapshotMismatch, preProtos, state.ScriptProtoBase)
	}
	gotABI := vm.computeABIFingerprint(state.ScriptMode, uint32(preProtos))
	if gotABI != state.ABIFingerprint {
		return fmt.Errorf("%w: executable ABI fingerprint mismatch", libcm.ErrSnapshotMismatch)
	}

	// 3. Recompile scriptSource to rebuild user script protos in identical DFS order without touching the arena.
	opts := compiler.CompileOptions{Mode: state.ScriptMode}
	if compileOpts != nil {
		opts.Filename = compileOpts.Filename
	}
	rebuiltProtos, rebuiltStackInfos, err := compileOrCachedProtos(gotHash, scriptSource, opts)
	if err != nil {
		if errors.Is(err, libcm.ErrSnapshotCorrupt) {
			return err
		}
		return fmt.Errorf("%w: compile script for restore: %v", libcm.ErrSnapshotMismatch, err)
	}
	if uint32(preProtos)+uint32(len(rebuiltProtos)) != state.ProtoCount {
		return fmt.Errorf("%w: total proto count %d != snapshot proto count %d",
			libcm.ErrSnapshotMismatch, preProtos+len(rebuiltProtos), state.ProtoCount)
	}
	for i := 0; i < preProtos; i++ {
		p := vm.protoByID(uint32(i))
		if err := validateProtoCode(p.Code); err != nil {
			return fmt.Errorf("%w: pre-existing proto %d invalid bytecode: %v", libcm.ErrSnapshotCorrupt, i, err)
		}
	}
	// Own one writable local slice at commit. Validation can read the base
	// segment directly instead of flattening/copying both segments.
	newLocalProtos := slices.Concat(vm.protos, rebuiltProtos)
	allProtos := restoreProtoTable{base: vm.baseProtos, local: newLocalProtos}

	// 4. Match & remap host functions by (name, kind) into their exact snapshot NativeID slots.
	var newNatives []nativeEntry
	nBase := len(vm.baseNatives)
	stdlibCount := int(vm.stdlibNativeCount)
	availHost := vm.nativeCount() - stdlibCount
	if nBase == stdlibCount {
		// BaseImage path: stdlib natives stay in immutable vm.baseNatives; newNatives holds only host entries.
		if len(state.HostFuncs) == 0 && availHost == 0 {
			newNatives = vm.natives
		} else if len(state.HostFuncs) <= 16 && availHost <= 16 {
			if len(state.HostFuncs) > 0 {
				newNatives = make([]nativeEntry, 0, len(state.HostFuncs))
			}
			var consumed [16]bool
			for _, hf := range state.HostFuncs {
				if hf.Kind != NativeHostSync && hf.Kind != NativeHostAsync {
					return fmt.Errorf("%w: invalid host function kind %d for %q", libcm.ErrSnapshotCorrupt, hf.Kind, hf.Name)
				}
				expectedID := int32(nBase + len(newNatives))
				if hf.NativeID != expectedID {
					return fmt.Errorf("%w: non-contiguous host native ID %d (expected %d)",
						libcm.ErrSnapshotCorrupt, hf.NativeID, expectedID)
				}
				matchedIdx := -1
				for i := 0; i < availHost; i++ {
					if consumed[i] {
						continue
					}
					ne := vm.natives[i]
					if ne.kind == hf.Kind && ne.name == hf.Name {
						matchedIdx = i
						break
					}
				}
				if matchedIdx < 0 {
					return fmt.Errorf("%w: missing host function %q (kind=%d)", libcm.ErrSnapshotMismatch, hf.Name, hf.Kind)
				}
				consumed[matchedIdx] = true
				newNatives = append(newNatives, vm.natives[matchedIdx])
			}
		} else {
			type hostKey struct {
				name string
				kind NativeKind
			}
			available := make(map[hostKey][]nativeEntry)
			for i := 0; i < availHost; i++ {
				ne := vm.natives[i]
				k := hostKey{name: ne.name, kind: ne.kind}
				available[k] = append(available[k], ne)
			}
			newNatives = make([]nativeEntry, 0, len(state.HostFuncs))
			for _, hf := range state.HostFuncs {
				if hf.Kind != NativeHostSync && hf.Kind != NativeHostAsync {
					return fmt.Errorf("%w: invalid host function kind %d for %q", libcm.ErrSnapshotCorrupt, hf.Kind, hf.Name)
				}
				expectedID := int32(nBase + len(newNatives))
				if hf.NativeID != expectedID {
					return fmt.Errorf("%w: non-contiguous host native ID %d (expected %d)",
						libcm.ErrSnapshotCorrupt, hf.NativeID, expectedID)
				}
				k := hostKey{name: hf.Name, kind: hf.Kind}
				queue := available[k]
				if len(queue) == 0 {
					return fmt.Errorf("%w: missing host function %q (kind=%d)", libcm.ErrSnapshotMismatch, hf.Name, hf.Kind)
				}
				matched := queue[0]
				available[k] = queue[1:]
				newNatives = append(newNatives, matched)
			}
		}
	} else if len(state.HostFuncs) == 0 && availHost == 0 {
		newNatives = vm.natives
	} else if len(state.HostFuncs) <= 16 && availHost <= 16 {
		newNatives = make([]nativeEntry, stdlibCount, stdlibCount+len(state.HostFuncs))
		for i := 0; i < stdlibCount; i++ {
			newNatives[i], _ = vm.nativeAt(i)
		}
		var consumed [16]bool
		for _, hf := range state.HostFuncs {
			if hf.Kind != NativeHostSync && hf.Kind != NativeHostAsync {
				return fmt.Errorf("%w: invalid host function kind %d for %q", libcm.ErrSnapshotCorrupt, hf.Kind, hf.Name)
			}
			if hf.NativeID != int32(len(newNatives)) {
				return fmt.Errorf("%w: non-contiguous host native ID %d (expected %d)",
					libcm.ErrSnapshotCorrupt, hf.NativeID, len(newNatives))
			}
			matchedIdx := -1
			for i := 0; i < availHost; i++ {
				if consumed[i] {
					continue
				}
				ne, _ := vm.nativeAt(stdlibCount + i)
				if ne.kind == hf.Kind && ne.name == hf.Name {
					matchedIdx = i
					break
				}
			}
			if matchedIdx < 0 {
				return fmt.Errorf("%w: missing host function %q (kind=%d)", libcm.ErrSnapshotMismatch, hf.Name, hf.Kind)
			}
			consumed[matchedIdx] = true
			ne, _ := vm.nativeAt(stdlibCount + matchedIdx)
			newNatives = append(newNatives, ne)
		}
	} else {
		type hostKey struct {
			name string
			kind NativeKind
		}
		available := make(map[hostKey][]nativeEntry)
		for i := stdlibCount; i < stdlibCount+availHost; i++ {
			ne, _ := vm.nativeAt(i)
			k := hostKey{name: ne.name, kind: ne.kind}
			available[k] = append(available[k], ne)
		}
		newNatives = make([]nativeEntry, stdlibCount, stdlibCount+len(state.HostFuncs))
		for i := 0; i < stdlibCount; i++ {
			newNatives[i], _ = vm.nativeAt(i)
		}
		for _, hf := range state.HostFuncs {
			if hf.Kind != NativeHostSync && hf.Kind != NativeHostAsync {
				return fmt.Errorf("%w: invalid host function kind %d for %q", libcm.ErrSnapshotCorrupt, hf.Kind, hf.Name)
			}
			if hf.NativeID != int32(len(newNatives)) {
				return fmt.Errorf("%w: non-contiguous host native ID %d (expected %d)",
					libcm.ErrSnapshotCorrupt, hf.NativeID, len(newNatives))
			}
			k := hostKey{name: hf.Name, kind: hf.Kind}
			queue := available[k]
			if len(queue) == 0 {
				return fmt.Errorf("%w: missing host function %q (kind=%d)", libcm.ErrSnapshotMismatch, hf.Name, hf.Kind)
			}
			matched := queue[0]
			available[k] = queue[1:]
			newNatives = append(newNatives, matched)
		}
	}

	// 5. Restore & structurally validate arena, enforcing host/default memory limits.
	targetLimit := vm.cfg.MemoryLimitBytes &^ 7
	if targetLimit == 0 {
		targetLimit = libcm.DefaultConfig().MemoryLimitBytes &^ 7
	}
	// Preflight Go-side directories against the destination budget before
	// allocating any of their runtime counterparts.
	promiseLimit := livePromiseLimit(targetLimit)
	reactionsLimit := reactionLimit(targetLimit)
	localLimit := localsLimit(targetLimit)
	count, reactionSlots, localSlots := 0, 0, 0
	for _, p := range state.Promises {
		if !p.Present {
			continue
		}
		if len(p.Reactions) > reactionsLimit-reactionSlots {
			return fmt.Errorf("%w: promise reactions exceed VM limit", libcm.ErrSnapshotCorrupt)
		}
		reactionSlots += len(p.Reactions)
		count++
		if count > promiseLimit {
			return fmt.Errorf("%w: live promise count exceeds VM limit (%d)", libcm.ErrSnapshotCorrupt, promiseLimit)
		}
	}
	if len(state.Combinators) > reactionsLimit || state.SuspendedSlotCount() > localLimit {
		return fmt.Errorf("%w: combinator or suspended directory exceeds VM limit", libcm.ErrSnapshotCorrupt)
	}
	for _, sf := range state.Suspended {
		if len(sf.Locals) > localLimit-localSlots {
			return fmt.Errorf("%w: suspended locals exceed VM limit", libcm.ErrSnapshotCorrupt)
		}
		localSlots += len(sf.Locals)
	}
	if state.Arena.Top >= 64 && state.Arena.Top <= state.Arena.Limit &&
		(targetLimit < arena.MinMemoryLimit || state.Arena.Top > targetLimit) {
		return fmt.Errorf("%w: configured memory limit %d < snapshot arena top %d",
			libcm.ErrOutOfMemory, targetLimit, state.Arena.Top)
	}
	var stackValidBits [256]uint64
	var stackInternalPTBits [256]uint64
	var stackVMOffs [768]uint32
	var tmpArena arena.Arena
	validBits, internalPTBits, vmOffs, err := arena.ValidateSnapshotInto(&tmpArena, state.Arena, stackValidBits[:], stackInternalPTBits[:], stackVMOffs[:0])
	if err != nil {
		return err
	}
	newArena := &tmpArena
	if targetLimit < arena.MinMemoryLimit || targetLimit < newArena.UsedBytes() {
		return fmt.Errorf("%w: configured memory limit %d < snapshot arena top %d",
			libcm.ErrOutOfMemory, targetLimit, newArena.UsedBytes())
	}

	usedBytes := newArena.UsedBytes()

	validCell := func(off uint32, expectedKind arena.CellKind) bool {
		if expectedKind != arena.KindRoots && off == arena.NullOffset {
			return false
		}
		if (off&7) != 0 || usedBytes < arena.CellHeaderSize || off > usedBytes-arena.CellHeaderSize {
			return false
		}
		if (validBits[off>>9] & (uint64(1) << ((off >> 3) & 63))) == 0 {
			return false
		}
		k := newArena.CellKindOf(off)
		if k == arena.KindInvalid || k > arena.KindProxy {
			return false
		}
		if expectedKind != arena.KindInvalid && k != expectedKind {
			return false
		}
		return true
	}

	// Validate all VM root-slot kinds and required well-known/template array invariants
	// BEFORE any atom-table or arena lookup.
	if err := validateVMRoots(newArena, allProtos, validCell); err != nil {
		return err
	}

	bufMaxLenAtom, okMax := newArena.FindInternedString(slotBufMaxLen)
	if !okMax {
		bufMaxLenAtom = arena.NullOffset
	}
	bufImmutableAtom, okImm := newArena.FindInternedString(slotBufImmutable)
	if !okImm {
		bufImmutableAtom = arena.NullOffset
	}
	// validValRef reports whether v is a well-formed value for slots that may
	// legitimately hold internal handles (suspended-frame locals and operand
	// stacks, disposal state): canonical immediates and sentinels, kind-checked
	// references, and internal references to the permitted cell kinds. Unknown
	// tags, host references, and non-canonical immediate payloads are rejected.
	validValRef := func(v value.Value) bool {
		switch v.Tag() {
		case value.TagNone:
			// Untagged float64; a 0xFFF8 prefix with tag 0 is not a float.
			return v.IsFloat()
		case value.TagUndefined:
			return v == value.Undefined()
		case value.TagNull:
			return v == value.Null()
		case value.TagBool:
			return v == value.Bool(v.AsBool())
		case value.TagInt32:
			return true
		case value.TagHole:
			return v == value.Hole()
		case value.TagTDZ:
			return v == value.TDZ()
		case value.TagString:
			return v.IsString() && validCell(v.RefOffset(), arena.KindString)
		case value.TagSymbol:
			return v.IsSymbol() && validCell(v.RefOffset(), arena.KindSymbol)
		case value.TagBigInt:
			return v.IsBigInt() && validCell(v.RefOffset(), arena.KindBigInt)
		case value.TagObject:
			if !v.IsObject() {
				return false
			}
			off := v.RefOffset()
			if !validCell(off, arena.KindInvalid) {
				return false
			}
			switch newArena.CellKindOf(off) {
			case arena.KindObject, arena.KindArray, arena.KindClosure, arena.KindProxy:
				return true
			}
			return false
		case value.TagInternal:
			if !v.IsInternal() {
				return false
			}
			off := v.RefOffset()
			if !validCell(off, arena.KindInvalid) {
				return false
			}
			switch newArena.CellKindOf(off) {
			case arena.KindValueArray, arena.KindByteArray, arena.KindPropTable, arena.KindBoxCell,
				arena.KindFuncTemplate, arena.KindFrameSlice, arena.KindHostCall, arena.KindAccessor,
				arena.KindWeakMap, arena.KindWeakSet, arena.KindWeakRef, arena.KindFinalizationRegistry:
				return true
			}
			return false
		default:
			// HostRef and unknown tags never appear in restored state.
			return false
		}
	}
	// validJSValue is validValRef restricted to canonical guest-visible
	// JavaScript values: internal sentinels (Hole/TDZ) and internal handles
	// never appear in slots whose contents flow directly into guest or host code.
	validJSValue := func(v value.Value) bool {
		switch v.Tag() {
		case value.TagHole, value.TagTDZ, value.TagInternal:
			return false
		}
		return validValRef(v)
	}

	disposal := restoredDisposal{arena: newArena, validCell: validCell, validRef: validValRef}

	// 6. Validate hot atom offsets point to expected KindString cells and LastResult is a valid ref.
	for i, off := range state.HotAtoms {
		if !validCell(off, arena.KindString) || string(newArena.StringBytes(off)) != hotAtomNames[i] {
			return fmt.Errorf("%w: invalid hotAtom[%d] offset %d", libcm.ErrSnapshotCorrupt, i, off)
		}
	}
	genLinks := snapshotGeneratorLinks{state: state}
	if err := vm.validateRestoredObjects(newArena, vmOffs, internalPTBits, state.HotAtoms, bufMaxLenAtom, bufImmutableAtom, allProtos, validCell, &disposal, vm.combElemNativeID, nBase+len(newNatives), &genLinks); err != nil {
		return err
	}
	if !validJSValue(state.LastResult) {
		return fmt.Errorf("%w: invalid lastResult value reference", libcm.ErrSnapshotCorrupt)
	}

	// 7. Reconstruct shared combinators.
	combs := make([]*promiseCombinator, len(state.Combinators))
	for i, cs := range state.Combinators {
		if cs.Remaining < 0 {
			return fmt.Errorf("%w: combinator[%d] negative remaining count", libcm.ErrSnapshotCorrupt, i)
		}
		if cs.TargetPID < 0 || int(cs.TargetPID) >= state.PromiseSlotCount() || !state.promiseSnapshot(cs.TargetPID).Present {
			return fmt.Errorf("%w: combinator[%d] invalid targetPID %d", libcm.ErrSnapshotCorrupt, i, cs.TargetPID)
		}
		if cs.ResultsArrOff != arena.NullOffset && !validCell(cs.ResultsArrOff, arena.KindArray) {
			return fmt.Errorf("%w: combinator[%d] invalid resultsArrOff %d", libcm.ErrSnapshotCorrupt, i, cs.ResultsArrOff)
		}
		combs[i] = &promiseCombinator{
			targetPID:     cs.TargetPID,
			resultsArrOff: cs.ResultsArrOff,
			remaining:     int(cs.Remaining),
			settled:       cs.Settled,
		}
	}

	// 8. Reconstruct promises.
	pidAtom, _ := newArena.FindInternedString(slotPromiseID)
	nativeIDAtom, _ := newArena.FindInternedString(slotNativeID)

	// The wire table may be sparse; allocate records for present slots only.
	records := make([]promiseRecord, count)
	promises := make([]*promiseRecord, 0, count)
	for i, ps := range state.Promises {
		if !ps.Present {
			continue
		}
		if state.PromiseSlots != 0 {
			i = int(ps.ID)
		}
		if ps.ID != int32(i) {
			return fmt.Errorf("%w: promise[%d] ID %d != index", libcm.ErrSnapshotCorrupt, i, ps.ID)
		}
		if ps.State > uint8(promiseRejected) {
			return fmt.Errorf("%w: promise[%d] invalid state %d", libcm.ErrSnapshotCorrupt, i, ps.State)
		}
		if ps.State == uint8(promisePending) && ps.ObjOff == arena.NullOffset {
			return fmt.Errorf("%w: pending promise[%d] lacks a backing object", libcm.ErrSnapshotCorrupt, i)
		}
		if ps.ObjOff != arena.NullOffset {
			if !validCell(ps.ObjOff, arena.KindObject) {
				return fmt.Errorf("%w: promise[%d] invalid objOff %d", libcm.ErrSnapshotCorrupt, i, ps.ObjOff)
			}
			flags := newArena.CellFlagsOf(ps.ObjOff)
			if flags&objFlagPromise == 0 {
				// The legacy finally continuation keeps a settled result in a
				// record backed by its private native callback, not a Promise.
				id, _ := newArena.ObjectGet(ps.ObjOff, nativeIDAtom)
				if flags&objFlagNativeFn == 0 || !id.IsInt32() || id.AsInt32() != vm.finallyPassNativeID || ps.State == uint8(promisePending) {
					return fmt.Errorf("%w: promise[%d] invalid finallyPass box", libcm.ErrSnapshotCorrupt, i)
				}
			}
			if pid, ok := newArena.ObjectGet(ps.ObjOff, pidAtom); !ok || !pid.IsInt32() || pid.AsInt32() != ps.ID {
				return fmt.Errorf("%w: promise[%d] object PID does not match", libcm.ErrSnapshotCorrupt, i)
			}
		}
		if !validJSValue(ps.Result) {
			return fmt.Errorf("%w: promise[%d] invalid result value reference", libcm.ErrSnapshotCorrupt, i)
		}
		pr := &records[len(promises)]
		*pr = promiseRecord{
			id:       ps.ID,
			objOff:   ps.ObjOff,
			state:    promiseState(ps.State),
			result:   ps.Result,
			handled:  ps.Handled,
			reported: ps.Reported,
		}
		if len(ps.Reactions) > 0 {
			if len(ps.Reactions) > 1 {
				pr.reactions = make([]promiseReaction, len(ps.Reactions)-1)
			}
			for j, rs := range ps.Reactions {
				kind := reactionKind(rs.Kind)
				if kind > reactFromAsync && kind != reactDisposeResources {
					return fmt.Errorf("%w: promise[%d].reaction[%d] invalid kind %d", libcm.ErrSnapshotCorrupt, i, j, rs.Kind)
				}
				if !validValRef(rs.OnFulfilled) || !validValRef(rs.OnRejected) || !validValRef(rs.OnFinally) {
					return fmt.Errorf("%w: promise[%d].reaction[%d] invalid handler reference", libcm.ErrSnapshotCorrupt, i, j)
				}
				var comb *promiseCombinator
				switch kind {
				case reactDisposeResources:
					if ps.State != uint8(promisePending) || rs.ChildPID < 0 || int(rs.ChildPID) >= state.PromiseSlotCount() ||
						!state.promiseSnapshot(rs.ChildPID).Present || state.promiseSnapshot(rs.ChildPID).State != uint8(promisePending) {
						return fmt.Errorf("%w: promise[%d].reaction[%d] invalid disposal promise state", libcm.ErrSnapshotCorrupt, i, j)
					}
					if err := disposal.reaction(rs); err != nil {
						return fmt.Errorf("promise[%d].reaction[%d]: %w", i, j, err)
					}
				case reactAll, reactAllSettled, reactRace, reactAny:
					if rs.CombinatorRef < 0 || int(rs.CombinatorRef) >= len(combs) {
						return fmt.Errorf("%w: promise[%d].reaction[%d] missing/invalid combinator ref %d",
							libcm.ErrSnapshotCorrupt, i, j, rs.CombinatorRef)
					}
					comb = combs[rs.CombinatorRef]
					if kind != reactRace && (comb.resultsArrOff == arena.NullOffset ||
						rs.CombinatorElemIdx >= newArena.ArrayLen(comb.resultsArrOff)) {
						return fmt.Errorf("%w: promise[%d].reaction[%d] invalid combinator results index", libcm.ErrSnapshotCorrupt, i, j)
					}
				case reactAsyncResume:
					if rs.CombinatorRef >= 0 {
						if int(rs.CombinatorRef) >= len(combs) {
							return fmt.Errorf("%w: promise[%d].reaction[%d] combinator ref %d out of range",
								libcm.ErrSnapshotCorrupt, i, j, rs.CombinatorRef)
						}
						comb = combs[rs.CombinatorRef]
					}
					if rs.AsyncFrameID < 0 || int(rs.AsyncFrameID) >= state.SuspendedSlotCount() || !state.suspendedSnapshot(rs.AsyncFrameID).Present {
						return fmt.Errorf("%w: promise[%d].reaction[%d] invalid asyncFrameID %d",
							libcm.ErrSnapshotCorrupt, i, j, rs.AsyncFrameID)
					}
					sf := state.suspendedSnapshot(rs.AsyncFrameID)
					if sf.Kind != uint8(SuspendAsync) && (sf.Kind != uint8(SuspendAsyncGenerator) || sf.PromiseID < 0) {
						return fmt.Errorf("%w: await reaction targets wrong frame kind", libcm.ErrSnapshotCorrupt)
					}
					if err := genLinks.resume(ps, sf); err != nil {
						return err
					}
				case reactAsyncGenYield, reactAsyncGenDelegate, reactAsyncGenThrowClose:
					sf := state.suspendedSnapshot(rs.AsyncFrameID)
					if !sf.Present || sf.Kind != uint8(SuspendAsyncGenerator) || sf.PromiseID < 0 || (kind == reactAsyncGenYield && rs.ChildPID != sf.PromiseID) {
						return fmt.Errorf("%w: async generator reaction and request do not match", libcm.ErrSnapshotCorrupt)
					}
					if err := genLinks.resume(ps, sf); err != nil {
						return err
					}
				case reactFromAsync:
					if rs.CombinatorRef >= 0 || rs.CombinatorElemIdx > fromAsyncStepElem ||
						rs.ChildPID < 0 || !state.promiseSnapshot(rs.ChildPID).Present ||
						!validFromAsyncState(newArena, rs.OnFulfilled, rs.CombinatorElemIdx, validCell) {
						return fmt.Errorf("%w: promise[%d].reaction[%d] invalid Array.fromAsync state", libcm.ErrSnapshotCorrupt, i, j)
					}
				default:
					if rs.CombinatorRef >= 0 {
						if int(rs.CombinatorRef) >= len(combs) {
							return fmt.Errorf("%w: promise[%d].reaction[%d] combinator ref %d out of range",
								libcm.ErrSnapshotCorrupt, i, j, rs.CombinatorRef)
						}
						comb = combs[rs.CombinatorRef]
					}
					if rs.ChildPID < 0 || int(rs.ChildPID) >= state.PromiseSlotCount() || !state.promiseSnapshot(rs.ChildPID).Present {
						return fmt.Errorf("%w: promise[%d].reaction[%d] invalid childPID %d",
							libcm.ErrSnapshotCorrupt, i, j, rs.ChildPID)
					}
				}
				rx := promiseReaction{
					kind:          reactionKind(rs.Kind),
					childPID:      rs.ChildPID,
					asyncFrameID:  rs.AsyncFrameID,
					onFulfilled:   rs.OnFulfilled,
					onRejected:    rs.OnRejected,
					onFinally:     rs.OnFinally,
					combinator:    comb,
					combinatorIdx: rs.CombinatorElemIdx,
				}
				if j == 0 {
					pr.firstReaction = rx
					pr.hasFirstReaction = true
				} else {
					pr.reactions[j-1] = rx
				}
			}
		}
		promises = append(promises, pr)
	}

	// 9. Reconstruct suspended frames.
	suspended := make([]*SuspendedFrame, state.SuspendedSlotCount())
	var codeMaps map[uint16]*protoCodeMap
	var stackDepths map[uint16]*snapshotStackInfo
	for i, sfs := range state.Suspended {
		if !sfs.Present {
			continue
		}
		if state.SuspendedSlots != 0 {
			i = int(sfs.ID)
		}
		if sfs.ID != int32(i) {
			return fmt.Errorf("%w: suspended[%d] ID %d != index", libcm.ErrSnapshotCorrupt, i, sfs.ID)
		}
		if sfs.Kind > uint8(SuspendAsyncGenerator) || sfs.State > uint8(SuspendDelegating) {
			return fmt.Errorf("%w: suspended[%d] invalid kind/state (%d/%d)", libcm.ErrSnapshotCorrupt, i, sfs.Kind, sfs.State)
		}
		if sfs.State == uint8(SuspendRunning) || sfs.State == uint8(SuspendDelegating) {
			return fmt.Errorf("%w: suspended[%d] cannot have active running/delegating state at StatusIdle", libcm.ErrSnapshotCorrupt, i)
		}
		if int(sfs.ProtoID) >= allProtos.count() {
			return fmt.Errorf("%w: suspended[%d] protoID %d out of range (%d)",
				libcm.ErrSnapshotCorrupt, i, sfs.ProtoID, allProtos.count())
		}
		proto := allProtos.at(sfs.ProtoID)
		if int(sfs.ProtoBaseID) >= allProtos.count() || sfs.ProtoBaseID+proto.ProtoID != uint32(sfs.ProtoID) {
			return fmt.Errorf("%w: suspended[%d] protoBaseID %d inconsistent with protoID %d",
				libcm.ErrSnapshotCorrupt, i, sfs.ProtoBaseID, sfs.ProtoID)
		}
		switch SuspendKind(sfs.Kind) {
		case SuspendAsync:
			if !proto.IsAsync || proto.IsGenerator {
				return fmt.Errorf("%w: suspended[%d] async kind mismatches proto %d", libcm.ErrSnapshotCorrupt, i, sfs.ProtoID)
			}
		case SuspendGenerator:
			if !proto.IsGenerator || proto.IsAsync {
				return fmt.Errorf("%w: suspended[%d] generator kind mismatches proto %d", libcm.ErrSnapshotCorrupt, i, sfs.ProtoID)
			}
		case SuspendAsyncGenerator:
			if !proto.IsAsync || !proto.IsGenerator {
				return fmt.Errorf("%w: suspended[%d] async generator kind mismatches proto %d", libcm.ErrSnapshotCorrupt, i, sfs.ProtoID)
			}
		}
		if !validValRef(sfs.ThisVal) || !validValRef(sfs.DelegatedIter) || !validValRef(sfs.DelegatedAsyncIter) {
			return fmt.Errorf("%w: suspended[%d] invalid ThisVal/DelegatedIter reference", libcm.ErrSnapshotCorrupt, i)
		}
		if sfs.DelegateReqMode > uint8(genResumeThrow) {
			return fmt.Errorf("%w: suspended[%d] invalid delegate request mode %d", libcm.ErrSnapshotCorrupt, i, sfs.DelegateReqMode)
		}
		if sfs.State == uint8(SuspendCompleted) {
			if len(sfs.TryStack) > 0 || len(sfs.Pending) > 0 || len(sfs.OperandStack) > 0 || len(sfs.Locals) > 0 ||
				sfs.ClosureOff != arena.NullOffset || sfs.ConstsOff != arena.NullOffset || !sfs.ThisVal.IsUndefined() ||
				!sfs.DelegatedIter.IsUndefined() || !sfs.DelegatedAsyncIter.IsUndefined() || sfs.DelegateReqMode != uint8(genResumeNext) || sfs.PromiseID != -1 {
				return fmt.Errorf("%w: suspended[%d] completed frame cannot retain active stack/handlers", libcm.ErrSnapshotCorrupt, i)
			}
			if err := validateSuspendedPCs(proto, &sfs, i, &codeMaps); err != nil {
				return err
			}
		} else {
			if err := validateSuspendedPCs(proto, &sfs, i, &codeMaps); err != nil {
				return err
			}
			if sfs.State == uint8(SuspendSuspended) {
				var depths *snapshotStackInfo
				if rebuiltStackInfos != nil && int(sfs.ProtoID) >= preProtos {
					if rel := int(sfs.ProtoID) - preProtos; rel < len(rebuiltStackInfos) {
						depths = rebuiltStackInfos[rel]
					}
				}
				if depths == nil && stackDepths != nil {
					depths = stackDepths[sfs.ProtoID]
				}
				if depths == nil {
					var err error
					depths, err = snapshotStackDepths(proto.Code)
					if err != nil {
						return fmt.Errorf("suspended[%d]: %w", i, err)
					}
					if stackDepths == nil {
						stackDepths = make(map[uint16]*snapshotStackInfo)
					}
					stackDepths[sfs.ProtoID] = depths
				}
				if err := depths.validate(&sfs); err != nil {
					return fmt.Errorf("suspended[%d]: %w", i, err)
				}
			}

			if sfs.State == uint8(SuspendStart) {
				if len(sfs.OperandStack) != 0 || len(sfs.TryStack) != 0 || len(sfs.Pending) != 0 {
					return fmt.Errorf("%w: suspended[%d] SuspendStart cannot have non-empty stack/handlers", libcm.ErrSnapshotCorrupt, i)
				}
			}
			if len(sfs.Locals) != int(proto.LocalCount) {
				return fmt.Errorf("%w: suspended[%d] locals length %d != required %d",
					libcm.ErrSnapshotCorrupt, i, len(sfs.Locals), proto.LocalCount)
			}
			if len(sfs.OperandStack) > 65536 {
				return fmt.Errorf("%w: suspended[%d] operand stack length %d exceeds limit",
					libcm.ErrSnapshotCorrupt, i, len(sfs.OperandStack))
			}
			if sfs.ClosureOff == arena.NullOffset && len(proto.Upvalues) != 0 {
				return fmt.Errorf("%w: frame %d missing closure for upvalues", libcm.ErrSnapshotCorrupt, i)
			}
			if sfs.ClosureOff != arena.NullOffset {
				if !validCell(sfs.ClosureOff, arena.KindClosure) {
					return fmt.Errorf("%w: suspended[%d] invalid closureOff %d", libcm.ErrSnapshotCorrupt, i, sfs.ClosureOff)
				}
				clTmpl, _, _ := newArena.ClosureHandles(sfs.ClosureOff)
				if newArena.CellFlagsOf(clTmpl) != sfs.ProtoID {
					return fmt.Errorf("%w: suspended[%d] closure template protoID %d != frame protoID %d",
						libcm.ErrSnapshotCorrupt, i, newArena.CellFlagsOf(clTmpl), sfs.ProtoID)
				}
			}
			if sfs.ConstsOff == arena.NullOffset && len(proto.Consts) != 0 {
				return fmt.Errorf("%w: frame %d missing constants array", libcm.ErrSnapshotCorrupt, i)
			}
			if sfs.ConstsOff != arena.NullOffset {
				if !validCell(sfs.ConstsOff, arena.KindValueArray) {
					return fmt.Errorf("%w: suspended[%d] invalid constsOff %d", libcm.ErrSnapshotCorrupt, i, sfs.ConstsOff)
				}
				if err := validateConstsArray(newArena, sfs.ConstsOff, proto); err != nil {
					return fmt.Errorf("%w: suspended[%d] constsOff: %v", libcm.ErrSnapshotCorrupt, i, err)
				}
			}
			switch SuspendKind(sfs.Kind) {
			case SuspendAsync:
				if sfs.State != uint8(SuspendSuspended) || !genLinks.hasResume(sfs.ID) {
					return fmt.Errorf("%w: async frame %d lacks a pending resume", libcm.ErrSnapshotCorrupt, i)
				}
				if err := genLinks.claimPromise(sfs.PromiseID); err != nil {
					return err
				}
			case SuspendAsyncGenerator:
				if sfs.PromiseID != -1 {
					if !genLinks.hasResume(sfs.ID) {
						return fmt.Errorf("%w: async generator %d lacks a pending resume", libcm.ErrSnapshotCorrupt, i)
					}
					if err := genLinks.claimPromise(sfs.PromiseID); err != nil {
						return err
					}
				}
				if g, ok := genLinks.ownerOf(sfs.ID); !ok || sfs.DelegatedIter != value.ObjectRef(g) {
					return fmt.Errorf("%w: async generator frame %d has the wrong backing object", libcm.ErrSnapshotCorrupt, i)
				}
			case SuspendGenerator:
				if _, ok := genLinks.ownerOf(sfs.ID); !ok {
					return fmt.Errorf("%w: sync generator frame %d lacks an owning object", libcm.ErrSnapshotCorrupt, i)
				}
				if sfs.PromiseID != -1 {
					return fmt.Errorf("%w: sync generator frame %d has a promise", libcm.ErrSnapshotCorrupt, i)
				}
			}

			if err := disposal.frame(proto, &sfs); err != nil {
				return fmt.Errorf("suspended[%d]: %w", i, err)
			}
			for j, lv := range sfs.Locals {
				if !validValRef(lv) || (j < len(proto.CapturedLocals) && proto.CapturedLocals[j] && !snapshotBoxRef(lv, validCell)) {
					return fmt.Errorf("%w: suspended[%d].locals[%d] invalid reference", libcm.ErrSnapshotCorrupt, i, j)
				}
			}
			for j, sv := range sfs.OperandStack {
				if !validValRef(sv) {
					return fmt.Errorf("%w: suspended[%d].stack[%d] invalid reference", libcm.ErrSnapshotCorrupt, i, j)
				}
			}
		}
		sf := &SuspendedFrame{
			ID:                 sfs.ID,
			Kind:               SuspendKind(sfs.Kind),
			State:              SuspendState(sfs.State),
			ProtoID:            sfs.ProtoID,
			ProtoBaseID:        sfs.ProtoBaseID,
			ClosureOff:         sfs.ClosureOff,
			ConstsOff:          sfs.ConstsOff,
			ThisVal:            sfs.ThisVal,
			PC:                 int(sfs.PC),
			PromiseID:          sfs.PromiseID,
			InitialCall:        sfs.InitialCall,
			DelegatedIter:      sfs.DelegatedIter,
			DelegatedAsyncIter: sfs.DelegatedAsyncIter,
			DelegateReqMode:    genResumeMode(sfs.DelegateReqMode),
		}
		if len(sfs.Locals) > 0 {
			sf.Locals = append(sf.inlineLocals[:0], sfs.Locals...)
		}
		if len(sfs.OperandStack) > 0 {
			sf.OperandStack = append(sf.inlineStack[:0], sfs.OperandStack...)
		}
		if len(sfs.TryStack) > 0 {
			sf.TryStack = make([]tryHandler, len(sfs.TryStack))
			for j, th := range sfs.TryStack {
				if th.FrameIdx != 0 {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] non-zero FrameIdx %d",
						libcm.ErrSnapshotCorrupt, i, j, th.FrameIdx)
				}
				if th.SP < 0 || int(th.SP) > len(sfs.OperandStack) {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] SP %d out of range [0,%d]",
						libcm.ErrSnapshotCorrupt, i, j, th.SP, len(sfs.OperandStack))
				}
				sf.TryStack[j] = tryHandler{
					frameIdx:  int(th.FrameIdx),
					sp:        int(th.SP),
					catchPC:   int(th.CatchPC),
					finallyPC: int(th.FinallyPC),
				}
			}
		}
		if len(sfs.Pending) > 0 {
			sf.Pending = make([]pendingCompletion, len(sfs.Pending))
			for j, pc := range sfs.Pending {
				if pc.FrameIdx != 0 {
					return fmt.Errorf("%w: suspended[%d].pending[%d] non-zero FrameIdx %d",
						libcm.ErrSnapshotCorrupt, i, j, pc.FrameIdx)
				}
				if pc.Kind > uint8(compJump) {
					return fmt.Errorf("%w: suspended[%d].pending[%d] invalid kind %d", libcm.ErrSnapshotCorrupt, i, j, pc.Kind)
				}
				if !validValRef(pc.Val) {
					return fmt.Errorf("%w: suspended[%d].pending[%d] invalid Val reference", libcm.ErrSnapshotCorrupt, i, j)
				}
				if pc.RemainingTries < 0 || int(pc.RemainingTries) > len(sfs.TryStack) || pc.StackPops < 0 || int(pc.StackPops) > len(sfs.OperandStack) {
					return fmt.Errorf("%w: suspended[%d].pending[%d] unwind counts out of range", libcm.ErrSnapshotCorrupt, i, j)
				}
				sf.Pending[j] = pendingCompletion{
					frameIdx:       int(pc.FrameIdx),
					finallyPC:      int(pc.FinallyPC),
					kind:           compKind(pc.Kind),
					val:            pc.Val,
					targetPC:       int(pc.TargetPC),
					remainingTries: int(pc.RemainingTries),
					stackPops:      int(pc.StackPops),
				}
			}
		}
		suspended[i] = sf
	}

	// 10. Reconstruct pending host calls.
	if len(state.PendingCalls) > count {
		return fmt.Errorf("%w: more pending host calls than live promises", libcm.ErrSnapshotCorrupt)
	}
	var pendingCalls []PendingHostCall
	if len(state.PendingCalls) > 0 {
		pendingCalls = make([]PendingHostCall, len(state.PendingCalls))
	}
	usePendingMaps := len(state.PendingCalls) > 8
	var callIDs map[uint32]struct{}
	var callPIDs map[int32]struct{}
	var asyncNames map[string]struct{}
	if usePendingMaps {
		callIDs = make(map[uint32]struct{}, len(pendingCalls))
		callPIDs = make(map[int32]struct{}, len(pendingCalls))
		asyncNames = make(map[string]struct{})
		for _, n := range vm.baseNatives {
			if n.kind == NativeHostAsync && n.fn != nil {
				asyncNames[n.name] = struct{}{}
			}
		}
		for _, n := range newNatives {
			if n.kind == NativeHostAsync && n.fn != nil {
				asyncNames[n.name] = struct{}{}
			}
		}
	}

	for i, pc := range state.PendingCalls {
		if usePendingMaps {
			if _, ok := asyncNames[pc.Name]; !ok {
				return fmt.Errorf("%w: pending host call %d does not name a registered async function", libcm.ErrSnapshotCorrupt, i)
			}
		} else {
			foundName := false
			for _, n := range newNatives {
				if n.kind == NativeHostAsync && n.fn != nil && n.name == pc.Name {
					foundName = true
					break
				}
			}
			if !foundName {
				for _, n := range vm.baseNatives {
					if n.kind == NativeHostAsync && n.fn != nil && n.name == pc.Name {
						foundName = true
						break
					}
				}
			}
			if !foundName {
				return fmt.Errorf("%w: pending host call %d does not name a registered async function", libcm.ErrSnapshotCorrupt, i)
			}
		}

		if pc.PromiseID < 0 || int(pc.PromiseID) >= state.PromiseSlotCount() || !state.promiseSnapshot(pc.PromiseID).Present {
			return fmt.Errorf("%w: pendingCall[%d] invalid promiseID %d", libcm.ErrSnapshotCorrupt, i, pc.PromiseID)
		}
		if state.promiseSnapshot(pc.PromiseID).State != uint8(promisePending) {
			return fmt.Errorf("%w: pendingCall[%d] promise %d is settled", libcm.ErrSnapshotCorrupt, i, pc.PromiseID)
		}
		if pc.ID >= state.NextHostCallID {
			return fmt.Errorf("%w: pendingCall[%d] ID %d is not below next host-call ID", libcm.ErrSnapshotCorrupt, i, pc.ID)
		}
		if usePendingMaps {
			if _, exists := callIDs[pc.ID]; exists {
				return fmt.Errorf("%w: duplicate pending host-call ID %d", libcm.ErrSnapshotCorrupt, pc.ID)
			}
			if _, exists := callPIDs[pc.PromiseID]; exists {
				return fmt.Errorf("%w: duplicate pending host-call promise %d", libcm.ErrSnapshotCorrupt, pc.PromiseID)
			}
			callIDs[pc.ID] = struct{}{}
			callPIDs[pc.PromiseID] = struct{}{}
		} else {
			for j := 0; j < i; j++ {
				if state.PendingCalls[j].ID == pc.ID {
					return fmt.Errorf("%w: duplicate pending host-call ID %d", libcm.ErrSnapshotCorrupt, pc.ID)
				}
				if state.PendingCalls[j].PromiseID == pc.PromiseID {
					return fmt.Errorf("%w: duplicate pending host-call promise %d", libcm.ErrSnapshotCorrupt, pc.PromiseID)
				}
			}
		}
		if err := genLinks.claimPromise(pc.PromiseID); err != nil {
			return err
		}
		for j, av := range pc.Args {
			if !validJSValue(av) {
				return fmt.Errorf("%w: pendingCall[%d].args[%d] invalid reference", libcm.ErrSnapshotCorrupt, i, j)
			}
		}
		var argsCopy []value.Value
		if len(pc.Args) > 0 {
			argsCopy = make([]value.Value, len(pc.Args))
			copy(argsCopy, pc.Args)
		}
		pendingCalls[i] = PendingHostCall{
			ID:        pc.ID,
			Name:      pc.Name,
			Args:      argsCopy,
			PromiseID: pc.PromiseID,
		}
	}

	if state.TopPromiseID >= 0 && (int(state.TopPromiseID) >= state.PromiseSlotCount() || !state.promiseSnapshot(state.TopPromiseID).Present) {
		return fmt.Errorf("%w: topPromiseID %d out of range", libcm.ErrSnapshotCorrupt, state.TopPromiseID)
	}

	// 11. Commit validated state atomically onto vm.
	vm.bumpGCEpoch()
	if vm.hot != nil && vm.hot.litPredictDirty {
		vm.resetHotPredictors()
	}
	if vm.arena != nil {
		vm.arena.CommitSnapshot(state.Arena, targetLimit)
	} else {
		committed := arena.NewCommittedSnapshot(state.Arena, targetLimit)
		if defaultGCZeal > 0 {
			committed.SetGCZeal(defaultGCZeal)
		}
		vm.arena = committed
	}
	newArena = vm.arena
	vm.natives = newNatives
	vm.protos = newLocalProtos
	vm.scriptHash = state.ScriptHash
	vm.lastSrc = scriptSource
	vm.scriptHashValid = true
	vm.scriptMode = opts.Mode
	vm.scriptProtoBase = state.ScriptProtoBase
	vm.hasScript = true

	atomPtrs := vm.hotAtomPtrs()
	for i, p := range atomPtrs {
		*p = state.HotAtoms[i]
	}

	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.localsBuf = vm.localsBuf[:0]
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.resetMicrotasks()
	vm.pinnedVals = vm.pinnedVals[:0]
	vm.pinnedOffs = vm.pinnedOffs[:0]
	vm.pinVals = vm.pinVals[:0]
	vm.pinOffs = vm.pinOffs[:0]
	vm.nativeArgTop = 0
	vm.nestingDepth = 0

	arrayProtoDirty := false
	for _, objOff := range [2]uint32{
		newArena.GetRoot(arena.RootArrayProto),
		newArena.GetRoot(arena.RootObjectProto),
	} {
		if objOff == arena.NullOffset {
			continue
		}
		if (newArena.CellKindOf(objOff) == arena.KindArray && newArena.ArrayDenseLen(objOff) > 0) ||
			newArena.HasArrayIndexStringKey(objOff) {
			arrayProtoDirty = true
			break
		}
	}
	vm.arrayProtoIndexDirty = arrayProtoDirty
	_, vm.hasNonExtensible = newArena.FindInternedString(slotNonExtensible)

	vm.discardPromiseRecords()
	vm.promises = promises
	vm.promiseOOM = false
	for _, pr := range promises {
		vm.reactionSlots += cap(pr.reactions)
		if pr.hasFirstReaction {
			vm.reactionSlots++
		}
	}
	vm.nextPromiseID = int32(state.PromiseSlotCount())
	vm.suspended = suspended
	vm.suspendedLocalSlots = localSlots
	vm.freeAsyncSlots = nil
	vm.pendingHostCalls = pendingCalls
	vm.pendingRejectCheck = vm.pendingRejectCheck[:0]
	vm.nextHostCallID = state.NextHostCallID
	vm.topPromiseID = state.TopPromiseID
	vm.lastResult = state.LastResult
	vm.exited = state.Exited
	vm.exitCode = int(state.ExitCode)
	vm.fuelUsed = state.FuelUsed
	vm.fuelLimit = effectiveFuelLimit
	vm.stepCount = uint64(state.StepCount)
	vm.codeValidated = vm.codeValidated[:0]
	vm.restoredFromSnapshot = true

	vm.clearUnitCache()
	if len(vm.regexCache) > 0 {
		clear(vm.regexCache)
	}
	vm.regexOrder = vm.regexOrder[:0]
	vm.regexCacheBytes = 0
	vm.clearCollIndex()
	vm.trimCollSlabPool()
	vm.resetRegExpScratch()

	vm.status = StatusIdle
	return vm.assertIdleInvariant()
}

// Array.fromAsync stores its continuation in a private dense array.
func validFromAsyncState(a *arena.Arena, state value.Value, step uint32, validCell func(uint32, arena.CellKind) bool) bool {
	off := state.RefOffset()
	if !state.IsObject() || !validCell(off, arena.KindArray) || a.ArrayLen(off) < 8 {
		return false
	}
	result, source, mapper := a.ArrayGet(off, 0), a.ArrayGet(off, 1), a.ArrayGet(off, 2)
	arrayLike, index, length, plain := a.ArrayGet(off, 4), a.ArrayGet(off, 5), a.ArrayGet(off, 6), a.ArrayGet(off, 7)
	validSource := source.IsObject() || (arrayLike.AsBool() && !source.IsUndefined() && !source.IsNull() && !source.IsInternal() && !source.IsHole())
	return result.IsObject() && validSource && (mapper.IsUndefined() || isCallableInArena(a, mapper)) &&
		!a.ArrayGet(off, 3).IsInternal() && arrayLike.IsBool() && plain.IsBool() &&
		(!plain.AsBool() || validCell(result.RefOffset(), arena.KindArray)) &&
		index.IsInt32() && index.AsInt32() >= 0 && length.IsInt32() && length.AsInt32() >= 0 &&
		(!arrayLike.AsBool() || index.AsInt32() < length.AsInt32()) &&
		(step == fromAsyncStepMap || (step == fromAsyncStepElem) == arrayLike.AsBool())
}

type restoreProtoTable struct {
	base, local []*compiler.FuncProto
}

func (p restoreProtoTable) count() int { return len(p.base) + len(p.local) }

func (p restoreProtoTable) at(id uint16) *compiler.FuncProto {
	i := int(id)
	if i < len(p.base) {
		return p.base[i]
	}
	return p.local[i-len(p.base)]
}

func (vm *VM) validateRestoredObjects(
	newArena *arena.Arena,
	vmOffs []uint32,
	internalPTBits []uint64,
	hotAtoms [40]uint32,
	bufMaxLenAtom uint32,
	bufImmutableAtom uint32,
	allProtos restoreProtoTable,
	validCell func(uint32, arena.CellKind) bool,
	disposal *restoredDisposal,
	combElemNativeID int32, nativeCount int,
	genLinks *snapshotGeneratorLinks,
) error {
	bufDataAtom := hotAtoms[31]
	nativeIDAtom, _ := newArena.FindInternedString(slotNativeID)
	funcNameAtom, _ := newArena.FindInternedString(slotFuncName)
	var combGateAtom, combStateAtom, combIdxAtom, combModeAtom uint32
	combAtomsLoaded := false
	loadCombAtoms := func() {
		if combAtomsLoaded {
			return
		}
		combAtomsLoaded = true
		combGateAtom, _ = newArena.FindInternedString(combElemGateSlot)
		combStateAtom, _ = newArena.FindInternedString(slotCapabilityState)
		combIdxAtom, _ = newArena.FindInternedString(slotCombinatorIndex)
		combModeAtom, _ = newArena.FindInternedString(slotCombinatorMode)
	}

	var registryOwners map[uint32]struct{}
	var internalBuf [8]arena.PropEntry
	var sum restoredInternalSlotSummary

	parseBufMaxLenVal := func(mv value.Value) (maxLen uint64, ok bool) {
		if mv.IsInt32() {
			n := mv.AsInt32()
			if n < 0 {
				return 0, false
			}
			return uint64(n), true
		}
		if mv.IsNumber() {
			f := mv.AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > float64(maxSafeInteger) {
				return 0, false
			}
			return uint64(f), true
		}
		return 0, false
	}

	readBufMaxLen := func(bufOff uint32) (maxLen uint64, resizable bool, ok bool) {
		if bufMaxLenAtom == arena.NullOffset {
			return 0, false, true
		}
		mv, hasMax := newArena.ObjectGet(bufOff, bufMaxLenAtom)
		if !hasMax {
			return 0, false, true
		}
		n, valid := parseBufMaxLenVal(mv)
		return n, true, valid
	}

	for _, off := range vmOffs {
		kind := newArena.CellKindOf(off)
		if kind == arena.KindFinalizationRegistry {
			// The arena validated the callback's reference, but JS callability
			// also depends on VM-specific object and proxy flags.
			if !isCallableInArena(newArena, newArena.FinRegCallback(off)) {
				return fmt.Errorf("%w: FinalizationRegistry at %d has a non-callable callback", libcm.ErrSnapshotCorrupt, off)
			}
		} else if kind == arena.KindFuncTemplate {
			pid := newArena.CellFlagsOf(off)
			if int(pid) >= allProtos.count() {
				return fmt.Errorf("%w: FuncTemplate at %d protoID %d out of range (%d)",
					libcm.ErrSnapshotCorrupt, off, pid, allProtos.count())
			}
			proto := allProtos.at(pid)
			nameAtom, bytecode, constsOff, linesOff := newArena.FuncTemplateHandles(off)
			if (nameAtom != arena.NullOffset && !validCell(nameAtom, arena.KindString)) ||
				(bytecode != arena.NullOffset && !validCell(bytecode, arena.KindByteArray)) ||
				(constsOff != arena.NullOffset && !validCell(constsOff, arena.KindValueArray)) ||
				(linesOff != arena.NullOffset && !validCell(linesOff, arena.KindValueArray) && !validCell(linesOff, arena.KindByteArray)) {
				return fmt.Errorf("%w: FuncTemplate at %d has invalid handle", libcm.ErrSnapshotCorrupt, off)
			}
			if len(proto.Consts) > 0 {
				if constsOff == arena.NullOffset {
					return fmt.Errorf("%w: FuncTemplate at %d missing constsOff for proto %d", libcm.ErrSnapshotCorrupt, off, pid)
				}
				if err := validateConstsArray(newArena, constsOff, proto); err != nil {
					return fmt.Errorf("%w: FuncTemplate at %d consts: %v", libcm.ErrSnapshotCorrupt, off, err)
				}
			}
			if len(proto.ChildFuncs) > 0 {
				if linesOff == arena.NullOffset || !validCell(linesOff, arena.KindValueArray) ||
					newArena.ValueArrayLen(linesOff) < uint32(len(proto.ChildFuncs)) {
					return fmt.Errorf("%w: FuncTemplate at %d invalid childIDs array for proto %d", libcm.ErrSnapshotCorrupt, off, pid)
				}
				for ci := uint32(0); ci < uint32(len(proto.ChildFuncs)); ci++ {
					cv := newArena.ValueArrayGet(linesOff, ci)
					if !cv.IsInt32() || cv.AsInt32() < 0 || int(cv.AsInt32()) >= allProtos.count() {
						return fmt.Errorf("%w: FuncTemplate at %d invalid childID[%d]", libcm.ErrSnapshotCorrupt, off, ci)
					}
				}
			}
		} else if kind == arena.KindObject || kind == arena.KindArray || kind == arena.KindClosure {
			if kind == arena.KindClosure {
				tmplOff, uvOff, _ := newArena.ClosureHandles(off)
				if !validCell(tmplOff, arena.KindFuncTemplate) {
					return fmt.Errorf("%w: Closure at %d has invalid template %d", libcm.ErrSnapshotCorrupt, off, tmplOff)
				}
				pid := newArena.CellFlagsOf(tmplOff)
				if int(pid) >= allProtos.count() {
					return fmt.Errorf("%w: Closure at %d template protoID %d out of range (%d)", libcm.ErrSnapshotCorrupt, off, pid, allProtos.count())
				}
				proto := allProtos.at(pid)
				if len(proto.Upvalues) > 0 {
					if uvOff == arena.NullOffset || !validCell(uvOff, arena.KindValueArray) ||
						newArena.ValueArrayLen(uvOff) < uint32(len(proto.Upvalues)) {
						return fmt.Errorf("%w: Closure at %d has invalid upvalues array for proto %d", libcm.ErrSnapshotCorrupt, off, pid)
					}
				}
				for j := range proto.Upvalues {
					if !snapshotBoxRef(newArena.ValueArrayGet(uvOff, uint32(j)), validCell) {
						return fmt.Errorf("%w: closure %d upvalue %d is not a box", libcm.ErrSnapshotCorrupt, off, j)
					}
				}
				if proto.IsArrow && uvOff != arena.NullOffset && newArena.ValueArrayLen(uvOff) >= uint32(len(proto.Upvalues))+3 {
					thisBoxVal := newArena.ValueArrayGet(uvOff, uint32(len(proto.Upvalues)))
					if thisBoxVal.IsInternal() && !snapshotBoxRef(thisBoxVal, validCell) {
						return fmt.Errorf("%w: Arrow Closure at %d has non-BoxCell thisBox slot", libcm.ErrSnapshotCorrupt, off)
					}
				}
			}

			// Pass 2 (ValidateSnapshotInto) already validated all non-internal properties
			// and recorded in internalPTBits which KindPropTable cells have '\x00'-prefixed keys.
			ptOff := newArena.PropTableOffOf(off, kind)
			var internalEntries []arena.PropEntry
			if ptOff != arena.NullOffset && (internalPTBits[ptOff>>9]&(uint64(1)<<((ptOff>>3)&63))) != 0 {
				internalEntries = newArena.AppendInternalProperties(ptOff, internalBuf[:0])
			}

			if len(internalEntries) == 0 {
				if kind == arena.KindObject {
					flags := newArena.CellFlagsOf(off)
					if flags&(objFlagNativeFn|objFlagGenerator|objFlagAsyncGen|objFlagArrayBuffer|objFlagTypedArray|objFlagDataView) != 0 {
						if flags&objFlagNativeFn != 0 {
							return fmt.Errorf("%w: invalid native function at %d", libcm.ErrSnapshotCorrupt, off)
						}
						if flags&(objFlagGenerator|objFlagAsyncGen) != 0 {
							return fmt.Errorf("%w: invalid generator slot at %d", libcm.ErrSnapshotCorrupt, off)
						}
						if flags&objFlagArrayBuffer != 0 {
							return fmt.Errorf("%w: Object at %d missing slotBufData", libcm.ErrSnapshotCorrupt, off)
						}
						return fmt.Errorf("%w: View object at %d has invalid slotViewBuf", libcm.ErrSnapshotCorrupt, off)
					}
				}
				continue
			}

			// Fast path for standard stdlib/host native function objects (~200+ in base image)
			// whose only internal slot(s) are slotNativeID (and optionally slotFuncName).
			if kind == arena.KindObject && nativeIDAtom != arena.NullOffset {
				flags := newArena.CellFlagsOf(off)
				if flags&^objFlagFrozen == objFlagNativeFn {
					if len(internalEntries) == 1 && internalEntries[0].KeyOff == nativeIDAtom {
						id := internalEntries[0].Val
						if !id.IsInt32() || id.AsInt32() < 0 || int(id.AsInt32()) >= nativeCount {
							return fmt.Errorf("%w: invalid native function at %d", libcm.ErrSnapshotCorrupt, off)
						}
						if id.AsInt32() != combElemNativeID {
							continue
						}
					} else if len(internalEntries) == 2 && funcNameAtom != arena.NullOffset {
						k0, k1 := internalEntries[0].KeyOff, internalEntries[1].KeyOff
						var id, fn value.Value
						matched := false
						if k0 == nativeIDAtom && k1 == funcNameAtom {
							id, fn, matched = internalEntries[0].Val, internalEntries[1].Val, true
						} else if k1 == nativeIDAtom && k0 == funcNameAtom {
							id, fn, matched = internalEntries[1].Val, internalEntries[0].Val, true
						}
						if matched && fn == value.Bool(true) {
							if !id.IsInt32() || id.AsInt32() < 0 || int(id.AsInt32()) >= nativeCount {
								return fmt.Errorf("%w: invalid native function at %d", libcm.ErrSnapshotCorrupt, off)
							}
							if id.AsInt32() != combElemNativeID {
								continue
							}
						}
					}
				}
			}

			summarizeRestoredInternalSlots(newArena, internalEntries, &sum)

			if sum.hasWeakData {
				cell := sum.weakData.RefOffset()
				if kind != arena.KindObject || !sum.weakData.IsInternal() || sum.weakData != value.InternalRef(cell) || !validCell(cell, arena.KindInvalid) {
					return fmt.Errorf("%w: invalid weak data slot at %d", libcm.ErrSnapshotCorrupt, off)
				}
				switch newArena.CellKindOf(cell) {
				case arena.KindWeakMap, arena.KindWeakSet, arena.KindWeakRef:
				case arena.KindFinalizationRegistry:
					if registryOwners == nil {
						registryOwners = make(map[uint32]struct{})
					}
					if _, shared := registryOwners[cell]; shared {
						return fmt.Errorf("%w: shared FinalizationRegistry data cell %d", libcm.ErrSnapshotCorrupt, cell)
					}
					registryOwners[cell] = struct{}{}
				default:
					return fmt.Errorf("%w: invalid weak data cell %d at %d", libcm.ErrSnapshotCorrupt, cell, off)
				}
			}

			if kind == arena.KindObject {
				if sum.hasSyncStack || sum.hasAsyncStack {
					if sum.hasSyncStack && sum.hasAsyncStack {
						return fmt.Errorf("Object at %d: %w: invalid disposable stack slots", off, libcm.ErrSnapshotCorrupt)
					}
					if sum.hasSyncStack {
						if err := disposal.capability(sum.syncStack, syncStackModes); err != nil {
							return fmt.Errorf("Object at %d: %w", off, err)
						}
					} else {
						if err := disposal.capability(sum.asyncStack, asyncStackModes); err != nil {
							return fmt.Errorf("Object at %d: %w", off, err)
						}
					}
				}
				flags := newArena.CellFlagsOf(off)
				if flags&objFlagNativeFn != 0 {
					if !sum.hasNativeID || !sum.nativeID.IsInt32() || sum.nativeID.AsInt32() < 0 || int(sum.nativeID.AsInt32()) >= nativeCount {
						return fmt.Errorf("%w: invalid native function at %d", libcm.ErrSnapshotCorrupt, off)
					}
					if sum.nativeID.AsInt32() == combElemNativeID {
						loadCombAtoms()
						if err := validCombElem(newArena, off, combGateAtom, combStateAtom, combIdxAtom, combModeAtom, validCell); err != nil {
							return err
						}
					}
				}
				if flags&(objFlagGenerator|objFlagAsyncGen) != 0 {
					if err := genLinks.objectVal(off, flags, sum.genID, sum.hasGenID); err != nil {
						return err
					}
				}

				if sum.hasBufData || (flags&objFlagArrayBuffer) != 0 {
					if !sum.hasBufData {
						return fmt.Errorf("%w: Object at %d missing slotBufData", libcm.ErrSnapshotCorrupt, off)
					}
					detached := sum.bufData.IsNull()
					if !detached && (!sum.bufData.IsInternal() || !validCell(sum.bufData.RefOffset(), arena.KindByteArray)) {
						return fmt.Errorf("%w: Object at %d has invalid slotBufData", libcm.ErrSnapshotCorrupt, off)
					}
					var maxLen uint64
					resizable := sum.hasBufMaxLen
					if resizable {
						var ok bool
						maxLen, ok = parseBufMaxLenVal(sum.bufMaxLen)
						if !ok {
							return fmt.Errorf("%w: ArrayBuffer at %d has invalid slotBufMaxLen", libcm.ErrSnapshotCorrupt, off)
						}
					}
					if resizable && !detached && uint64(newArena.ByteArrayLen(sum.bufData.RefOffset())) > maxLen {
						return fmt.Errorf("%w: ArrayBuffer at %d byteLength exceeds slotBufMaxLen", libcm.ErrSnapshotCorrupt, off)
					}
					if sum.hasBufImm {
						if !sum.bufImmutable.IsBool() || !sum.bufImmutable.AsBool() {
							return fmt.Errorf("%w: ArrayBuffer at %d has invalid slotBufImmutable", libcm.ErrSnapshotCorrupt, off)
						}
						if detached {
							return fmt.Errorf("%w: immutable ArrayBuffer at %d cannot be detached", libcm.ErrSnapshotCorrupt, off)
						}
						if resizable {
							return fmt.Errorf("%w: immutable ArrayBuffer at %d cannot be resizable", libcm.ErrSnapshotCorrupt, off)
						}
					}
				}

				if sum.hasViewBuf || (flags&(objFlagTypedArray|objFlagDataView)) != 0 {
					if !sum.hasViewBuf || !sum.viewBuf.IsObject() || !validCell(sum.viewBuf.RefOffset(), arena.KindObject) {
						return fmt.Errorf("%w: View object at %d has invalid slotViewBuf", libcm.ErrSnapshotCorrupt, off)
					}
					bufOff := sum.viewBuf.RefOffset()
					if (newArena.CellFlagsOf(bufOff) & objFlagArrayBuffer) == 0 {
						return fmt.Errorf("%w: View object at %d slotViewBuf %d is not an ArrayBuffer", libcm.ErrSnapshotCorrupt, off, bufOff)
					}
					baVal, hasBA := newArena.ObjectGet(bufOff, bufDataAtom)
					if !hasBA {
						return fmt.Errorf("%w: View object at %d points to ArrayBuffer %d without slotBufData", libcm.ErrSnapshotCorrupt, off, bufOff)
					}
					bufDetached := baVal.IsNull()
					var bufByteLen uint32
					if !bufDetached {
						if !baVal.IsInternal() || !validCell(baVal.RefOffset(), arena.KindByteArray) {
							return fmt.Errorf("%w: View object at %d points to ArrayBuffer %d without valid ByteArray", libcm.ErrSnapshotCorrupt, off, bufOff)
						}
						bufByteLen = newArena.ByteArrayLen(baVal.RefOffset())
					}
					bufMaxLen, bufResizable, ok := readBufMaxLen(bufOff)
					if !ok {
						return fmt.Errorf("%w: View object at %d points to ArrayBuffer %d with invalid slotBufMaxLen", libcm.ErrSnapshotCorrupt, off, bufOff)
					}

					if !sum.hasViewOff || !sum.viewOff.IsInt32() || sum.viewOff.AsInt32() < 0 || !sum.hasViewLen || !sum.viewLen.IsInt32() || sum.viewLen.AsInt32() < viewLenAuto {
						return fmt.Errorf("%w: View object at %d has invalid slotViewOff/slotViewLen", libcm.ErrSnapshotCorrupt, off)
					}
					viewOff := uint64(uint32(sum.viewOff.AsInt32()))
					rawLen := sum.viewLen.AsInt32()

					var elemSize uint64 = 1
					if (flags&objFlagTypedArray) != 0 || sum.hasViewKind {
						if !sum.hasViewKind || !sum.viewKind.IsInt32() {
							return fmt.Errorf("%w: TypedArray at %d missing/invalid slotViewKind", libcm.ErrSnapshotCorrupt, off)
						}
						k := sum.viewKind.AsInt32()
						if k < taUint8 || k > taBigUint64 {
							return fmt.Errorf("%w: TypedArray at %d invalid kind %d", libcm.ErrSnapshotCorrupt, off, k)
						}
						elemSize = uint64(taSpecByKind(k).elemSize)
					}
					if rawLen >= 0 && !bufDetached {
						viewByteLen := uint64(uint32(rawLen)) * elemSize
						limit := uint64(bufByteLen)
						if bufResizable {
							limit = bufMaxLen
						}
						if viewOff+viewByteLen > limit {
							return fmt.Errorf("%w: View object at %d range [%d+%d] exceeds ArrayBuffer limit %d",
								libcm.ErrSnapshotCorrupt, off, viewOff, viewByteLen, limit)
						}
					}
				}

				if sum.hasAGQ || (flags&objFlagAsyncGen) != 0 {
					if !sum.hasAGQ || !sum.agq.IsInternal() || !validCell(sum.agq.RefOffset(), arena.KindValueArray) {
						return fmt.Errorf("%w: AsyncGenerator at %d has invalid slotAsyncGenQueue", libcm.ErrSnapshotCorrupt, off)
					}
					if newArena.ValueArrayLen(sum.agq.RefOffset())%3 != 0 {
						return fmt.Errorf("%w: AsyncGenerator at %d queue length not divisible by 3", libcm.ErrSnapshotCorrupt, off)
					}
					q := sum.agq.RefOffset()
					for j := uint32(0); j < newArena.ValueArrayLen(q); j += 3 {
						mode := newArena.ValueArrayGet(q, j)
						arg := newArena.ValueArrayGet(q, j+1)
						pid := newArena.ValueArrayGet(q, j+2)
						if !mode.IsInt32() || mode.AsInt32() < 0 || mode.AsInt32() > int32(genResumeThrow) || !pid.IsInt32() ||
							!disposal.jsValue(arg) {
							return fmt.Errorf("%w: invalid async generator queue entry", libcm.ErrSnapshotCorrupt)
						}
						if err := genLinks.claimPromise(pid.AsInt32()); err != nil {
							return err
						}
					}
				}
			}
			if len(internalEntries) > 0 {
				if err := vm.checkRestoredInternalSlots(newArena, off, kind, internalEntries, &sum, validCell); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func flattenProtos(fn *compiler.FuncProto, dst *[]*compiler.FuncProto) {
	*dst = append(*dst, fn)
	for _, child := range fn.ChildFuncs {
		flattenProtos(child, dst)
	}
}

type protoCodeMap struct {
	validBoundary []bool
	prevOp        []compiler.Opcode
	hasPrevOp     []bool
}

func validateProtoCode(code []byte) error {
	n := len(code)
	for pos := 0; pos < n; {
		op := compiler.Opcode(code[pos])
		sz := op.InstSize()
		if sz <= 0 || pos+sz > n {
			return corruptOpErr(pos, op, n)
		}
		pos += sz
	}
	return nil
}

type pcQuery struct {
	pc        int32
	found     bool
	hasPrevOp bool
	prevOp    compiler.Opcode
}

func validateSuspendPrevOp(proto *compiler.FuncProto, sfs *SuspendedFrameSnapshot, i int, hasPrevOp bool, prevOp compiler.Opcode) error {
	if sfs.State == uint8(SuspendStart) {
		validStartPC := sfs.PC == 0 || (proto.HasParamInit && hasPrevOp && prevOp == compiler.OpGenStart)
		if !validStartPC {
			return fmt.Errorf("%w: suspended[%d] SuspendStart invalid PC %d", libcm.ErrSnapshotCorrupt, i, sfs.PC)
		}
	} else if sfs.State == uint8(SuspendSuspended) {
		if !hasPrevOp {
			return fmt.Errorf("%w: suspended[%d] SuspendSuspended PC %d has no preceding suspend opcode", libcm.ErrSnapshotCorrupt, i, sfs.PC)
		}
		switch SuspendKind(sfs.Kind) {
		case SuspendAsync:
			if prevOp != compiler.OpAwait {
				return fmt.Errorf("%w: suspended[%d] async PC %d not preceded by OpAwait", libcm.ErrSnapshotCorrupt, i, sfs.PC)
			}
		case SuspendGenerator:
			if prevOp != compiler.OpYield && prevOp != compiler.OpYieldStar {
				return fmt.Errorf("%w: suspended[%d] generator PC %d not preceded by OpYield/OpYieldStar", libcm.ErrSnapshotCorrupt, i, sfs.PC)
			}
		case SuspendAsyncGenerator:
			if prevOp != compiler.OpAwait && prevOp != compiler.OpYield && prevOp != compiler.OpYieldStar {
				return fmt.Errorf("%w: suspended[%d] async generator PC %d not preceded by suspend opcode", libcm.ErrSnapshotCorrupt, i, sfs.PC)
			}
		}
	}
	return nil
}

func validateSuspendedPCs(proto *compiler.FuncProto, sfs *SuspendedFrameSnapshot, i int, codeMaps *map[uint16]*protoCodeMap) error {
	code := proto.Code
	n := len(code)
	if sfs.PC < 0 || int(sfs.PC) >= n {
		return fmt.Errorf("%w: suspended[%d] PC %d is not a valid instruction boundary", libcm.ErrSnapshotCorrupt, i, sfs.PC)
	}
	maxQueries := 1 + len(sfs.TryStack)*2 + len(sfs.Pending)*2
	if maxQueries <= 16 && (*codeMaps == nil || (*codeMaps)[sfs.ProtoID] == nil) {
		var stackQueries [16]pcQuery
		queries := stackQueries[:0]
		queries = append(queries, pcQuery{pc: sfs.PC})
		for j, th := range sfs.TryStack {
			if th.CatchPC != -1 {
				if th.CatchPC < 0 || int(th.CatchPC) >= n {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] CatchPC %d is not a valid instruction boundary",
						libcm.ErrSnapshotCorrupt, i, j, th.CatchPC)
				}
				queries = append(queries, pcQuery{pc: th.CatchPC})
			}
			if th.FinallyPC != -1 {
				if th.FinallyPC < 0 || int(th.FinallyPC) >= n {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] FinallyPC %d is not a valid instruction boundary",
						libcm.ErrSnapshotCorrupt, i, j, th.FinallyPC)
				}
				queries = append(queries, pcQuery{pc: th.FinallyPC})
			}
		}
		for j, pc := range sfs.Pending {
			if pc.FinallyPC < 0 || int(pc.FinallyPC) >= n {
				return fmt.Errorf("%w: suspended[%d].pending[%d] FinallyPC %d is not a valid instruction boundary",
					libcm.ErrSnapshotCorrupt, i, j, pc.FinallyPC)
			}
			queries = append(queries, pcQuery{pc: pc.FinallyPC})
			if pc.TargetPC < 0 || int(pc.TargetPC) >= n {
				return fmt.Errorf("%w: suspended[%d].pending[%d] TargetPC %d is not a valid instruction boundary",
					libcm.ErrSnapshotCorrupt, i, j, pc.TargetPC)
			}
			queries = append(queries, pcQuery{pc: pc.TargetPC})
		}

		var prevOp compiler.Opcode
		hasPrev := false
		for pos := 0; pos < n; {
			for qi := range queries {
				if int(queries[qi].pc) == pos {
					queries[qi].found = true
					queries[qi].hasPrevOp = hasPrev
					queries[qi].prevOp = prevOp
				}
			}
			op := compiler.Opcode(code[pos])
			sz := op.InstSize()
			if sz <= 0 || pos+sz > n {
				return fmt.Errorf("%w: suspended[%d] proto %d invalid bytecode: truncated instruction at PC %d (op=%s sz=%d len=%d)",
					libcm.ErrSnapshotCorrupt, i, sfs.ProtoID, pos, op, sz, n)
			}
			prevOp = op
			hasPrev = true
			pos += sz
		}

		if !queries[0].found {
			return fmt.Errorf("%w: suspended[%d] PC %d is not a valid instruction boundary", libcm.ErrSnapshotCorrupt, i, sfs.PC)
		}
		if err := validateSuspendPrevOp(proto, sfs, i, queries[0].hasPrevOp, queries[0].prevOp); err != nil {
			return err
		}
		qi := 1
		for j, th := range sfs.TryStack {
			if th.CatchPC != -1 {
				if !queries[qi].found {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] CatchPC %d is not a valid instruction boundary",
						libcm.ErrSnapshotCorrupt, i, j, th.CatchPC)
				}
				qi++
			}
			if th.FinallyPC != -1 {
				if !queries[qi].found {
					return fmt.Errorf("%w: suspended[%d].tryStack[%d] FinallyPC %d is not a valid instruction boundary",
						libcm.ErrSnapshotCorrupt, i, j, th.FinallyPC)
				}
				qi++
			}
		}
		for j, pc := range sfs.Pending {
			if !queries[qi].found {
				return fmt.Errorf("%w: suspended[%d].pending[%d] FinallyPC %d is not a valid instruction boundary",
					libcm.ErrSnapshotCorrupt, i, j, pc.FinallyPC)
			}
			qi++
			if !queries[qi].found {
				return fmt.Errorf("%w: suspended[%d].pending[%d] TargetPC %d is not a valid instruction boundary",
					libcm.ErrSnapshotCorrupt, i, j, pc.TargetPC)
			}
			qi++
		}
		return nil
	}

	var cm *protoCodeMap
	if *codeMaps != nil {
		cm = (*codeMaps)[sfs.ProtoID]
	}
	if cm == nil {
		var err error
		cm, err = buildProtoCodeMap(code)
		if err != nil {
			return fmt.Errorf("%w: suspended[%d] proto %d invalid bytecode: %v", libcm.ErrSnapshotCorrupt, i, sfs.ProtoID, err)
		}
		if *codeMaps == nil {
			*codeMaps = make(map[uint16]*protoCodeMap, 4)
		}
		(*codeMaps)[sfs.ProtoID] = cm
	}
	if !cm.validBoundary[sfs.PC] {
		return fmt.Errorf("%w: suspended[%d] PC %d is not a valid instruction boundary", libcm.ErrSnapshotCorrupt, i, sfs.PC)
	}
	if err := validateSuspendPrevOp(proto, sfs, i, cm.hasPrevOp[sfs.PC], cm.prevOp[sfs.PC]); err != nil {
		return err
	}
	for j, th := range sfs.TryStack {
		if th.CatchPC != -1 && (th.CatchPC < 0 || int(th.CatchPC) >= n || !cm.validBoundary[th.CatchPC]) {
			return fmt.Errorf("%w: suspended[%d].tryStack[%d] CatchPC %d is not a valid instruction boundary",
				libcm.ErrSnapshotCorrupt, i, j, th.CatchPC)
		}
		if th.FinallyPC != -1 && (th.FinallyPC < 0 || int(th.FinallyPC) >= n || !cm.validBoundary[th.FinallyPC]) {
			return fmt.Errorf("%w: suspended[%d].tryStack[%d] FinallyPC %d is not a valid instruction boundary",
				libcm.ErrSnapshotCorrupt, i, j, th.FinallyPC)
		}
	}
	for j, pc := range sfs.Pending {
		if pc.FinallyPC < 0 || int(pc.FinallyPC) >= n || !cm.validBoundary[pc.FinallyPC] {
			return fmt.Errorf("%w: suspended[%d].pending[%d] FinallyPC %d is not a valid instruction boundary",
				libcm.ErrSnapshotCorrupt, i, j, pc.FinallyPC)
		}
		if pc.TargetPC < 0 || int(pc.TargetPC) >= n || !cm.validBoundary[pc.TargetPC] {
			return fmt.Errorf("%w: suspended[%d].pending[%d] TargetPC %d is not a valid instruction boundary",
				libcm.ErrSnapshotCorrupt, i, j, pc.TargetPC)
		}
	}
	return nil
}

func buildProtoCodeMap(code []byte) (*protoCodeMap, error) {
	n := len(code)
	cm := &protoCodeMap{
		validBoundary: make([]bool, n),
		prevOp:        make([]compiler.Opcode, n),
		hasPrevOp:     make([]bool, n),
	}
	for pos := 0; pos < n; {
		cm.validBoundary[pos] = true
		op := compiler.Opcode(code[pos])
		sz := op.InstSize()
		if sz <= 0 || pos+sz > n {
			return nil, fmt.Errorf("truncated instruction at PC %d (op=%s sz=%d len=%d)", pos, op, sz, n)
		}
		next := pos + sz
		if next < n {
			cm.prevOp[next] = op
			cm.hasPrevOp[next] = true
		}
		pos = next
	}
	return cm, nil
}

func validateConstsArray(a *arena.Arena, constsOff uint32, proto *compiler.FuncProto) error {
	want := uint32(len(proto.Consts))
	got := a.ValueArrayLen(constsOff)
	if got < want {
		return fmt.Errorf("consts length %d < required %d", got, want)
	}
	for i, c := range proto.Consts {
		v := a.ValueArrayGet(constsOff, uint32(i))
		switch c.Kind {
		case compiler.ConstString:
			if !v.IsString() {
				return fmt.Errorf("const[%d] expected string", i)
			}
		case compiler.ConstFloat64:
			if !v.IsNumber() {
				return fmt.Errorf("const[%d] expected number", i)
			}
		case compiler.ConstBigInt:
			if !v.IsBigInt() {
				return fmt.Errorf("const[%d] expected bigint", i)
			}
		case compiler.ConstTemplate:
			if !v.IsUndefined() && !v.IsObject() {
				return fmt.Errorf("const[%d] expected undefined or template object", i)
			}
		}
	}
	return nil
}

type snapshotWellKnownSpec struct {
	tag                value.Tag
	kind               arena.CellKind
	callable, optional bool
}

var snapshotWellKnown = [wkCount]snapshotWellKnownSpec{
	wkNumberProto:                 {tag: value.TagObject, kind: arena.KindObject},
	wkBooleanProto:                {tag: value.TagObject, kind: arena.KindObject},
	wkTypeErrorProto:              {tag: value.TagObject, kind: arena.KindObject},
	wkRangeErrorProto:             {tag: value.TagObject, kind: arena.KindObject},
	wkSyntaxErrorProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkReferenceErrorProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkMapProto:                    {tag: value.TagObject, kind: arena.KindObject},
	wkSetProto:                    {tag: value.TagObject, kind: arena.KindObject},
	wkRegExpProto:                 {tag: value.TagObject, kind: arena.KindObject},
	wkDateProto:                   {tag: value.TagObject, kind: arena.KindObject},
	wkObjectCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkArrayCtor:                   {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkFunctionCtor:                {tag: value.TagObject, kind: arena.KindObject, callable: true, optional: true},
	wkStringCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkNumberCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkBooleanCtor:                 {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkErrorCtor:                   {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkTypeErrorCtor:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkRangeErrorCtor:              {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSyntaxErrorCtor:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkReferenceErrorCtor:          {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkMapCtor:                     {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSetCtor:                     {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkRegExpCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkDateCtor:                    {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkJSONObj:                     {tag: value.TagObject, kind: arena.KindObject},
	wkMathObj:                     {tag: value.TagObject, kind: arena.KindObject},
	wkConsoleObj:                  {tag: value.TagObject, kind: arena.KindObject},
	wkPromiseProto:                {tag: value.TagObject, kind: arena.KindObject},
	wkPromiseCtor:                 {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkGeneratorProto:              {tag: value.TagObject, kind: arena.KindObject},
	wkSymbolProto:                 {tag: value.TagObject, kind: arena.KindObject},
	wkSymbolCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSymbolRegistry:              {tag: value.TagObject, kind: arena.KindObject},
	wkSymIterator:                 {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymAsyncIterator:            {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymToStringTag:              {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymToPrimitive:              {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymHasInstance:              {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymIsConcatSpreadable:       {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymSpecies:                  {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkArgumentsIterFn:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkBigIntProto:                 {tag: value.TagObject, kind: arena.KindObject},
	wkBigIntCtor:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkAggregateErrorProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkAggregateErrorCtor:          {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkAsyncGeneratorProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkArrayBufferProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkArrayBufferCtor:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkTypedArrayProto:             {tag: value.TagObject, kind: arena.KindObject},
	wkUint8ArrayProto:             {tag: value.TagObject, kind: arena.KindObject},
	wkUint8ClampedArrayProto:      {tag: value.TagObject, kind: arena.KindObject},
	wkInt8ArrayProto:              {tag: value.TagObject, kind: arena.KindObject},
	wkInt16ArrayProto:             {tag: value.TagObject, kind: arena.KindObject},
	wkUint16ArrayProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkInt32ArrayProto:             {tag: value.TagObject, kind: arena.KindObject},
	wkUint32ArrayProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkFloat32ArrayProto:           {tag: value.TagObject, kind: arena.KindObject},
	wkFloat64ArrayProto:           {tag: value.TagObject, kind: arena.KindObject},
	wkDataViewProto:               {tag: value.TagObject, kind: arena.KindObject},
	wkDataViewCtor:                {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkTextEncoderProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkTextEncoderCtor:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkTextDecoderProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkTextDecoderCtor:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkURLProto:                    {tag: value.TagObject, kind: arena.KindObject},
	wkURLCtor:                     {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkURLSearchParamsProto:        {tag: value.TagObject, kind: arena.KindObject},
	wkURLSearchParamsCtor:         {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkWeakMapProto:                {tag: value.TagObject, kind: arena.KindObject},
	wkWeakMapCtor:                 {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkWeakSetProto:                {tag: value.TagObject, kind: arena.KindObject},
	wkWeakSetCtor:                 {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkWeakRefProto:                {tag: value.TagObject, kind: arena.KindObject},
	wkWeakRefCtor:                 {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkFinalizationRegistryProto:   {tag: value.TagObject, kind: arena.KindObject},
	wkFinalizationRegistryCtor:    {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkProxyCtor:                   {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkReflectObj:                  {tag: value.TagObject, kind: arena.KindObject},
	wkURIErrorProto:               {tag: value.TagObject, kind: arena.KindObject},
	wkURIErrorCtor:                {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkEvalErrorProto:              {tag: value.TagObject, kind: arena.KindObject},
	wkEvalErrorCtor:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkFloat16ArrayProto:           {tag: value.TagObject, kind: arena.KindObject},
	wkTypedArrayCtor:              {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkIteratorProto:               {tag: value.TagObject, kind: arena.KindObject},
	wkIteratorCtor:                {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkAsyncIteratorProto:          {tag: value.TagObject, kind: arena.KindObject},
	wkIterNextFn:                  {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkAsyncIterNextFn:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkIterReturnFn:                {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSymUnscopables:              {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkBigInt64ArrayProto:          {tag: value.TagObject, kind: arena.KindObject},
	wkBigUint64ArrayProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkThrowTypeErrorFn:            {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkObjToStringFn:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkArrayIteratorProto:          {tag: value.TagObject, kind: arena.KindObject},
	wkStringIteratorProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkMapIteratorProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkSetIteratorProto:            {tag: value.TagObject, kind: arena.KindObject},
	wkArrayIterNextFn:             {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkArrayValuesFn:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkStringIterNextFn:            {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkMapIterNextFn:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSetIterNextFn:               {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkGeneratorFunctionProto:      {tag: value.TagObject, kind: arena.KindObject},
	wkAsyncGeneratorFunctionProto: {tag: value.TagObject, kind: arena.KindObject},
	wkAsyncFunctionProto:          {tag: value.TagObject, kind: arena.KindObject},
	wkWrapForValidIteratorProto:   {tag: value.TagObject, kind: arena.KindObject},
	wkIteratorHelperProto:         {tag: value.TagObject, kind: arena.KindObject},
	wkWrapIterNextFn:              {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkRegExpStringIteratorProto:   {tag: value.TagObject, kind: arena.KindObject},
	wkSymMatch:                    {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymMatchAll:                 {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymReplace:                  {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymSearch:                   {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymSplit:                    {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkProxyPrivs:                  {tag: value.TagInternal, kind: arena.KindWeakMap, optional: true},
	wkAbstractModuleSourceProto:   {tag: value.TagObject, kind: arena.KindObject},
	wkAbstractModuleSourceCtor:    {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkSymDispose:                  {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSymAsyncDispose:             {tag: value.TagSymbol, kind: arena.KindSymbol},
	wkSuppressedErrorProto:        {tag: value.TagObject, kind: arena.KindObject},
	wkSuppressedErrorCtor:         {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkDisposableStackProto:        {tag: value.TagObject, kind: arena.KindObject},
	wkDisposableStackCtor:         {tag: value.TagObject, kind: arena.KindObject, callable: true},
	wkAsyncDisposableStackProto:   {tag: value.TagObject, kind: arena.KindObject},
	wkAsyncDisposableStackCtor:    {tag: value.TagObject, kind: arena.KindObject, callable: true},
}

func validateVMRoots(newArena *arena.Arena, allProtos restoreProtoTable, validCell func(uint32, arena.CellKind) bool) error {
	requiredRoots := [...]struct {
		slot arena.RootSlot
		kind arena.CellKind
		name string
	}{
		{arena.RootAtomTable, arena.KindValueArray, "RootAtomTable"},
		{arena.RootGlobalObject, arena.KindObject, "RootGlobalObject"},
		{arena.RootObjectProto, arena.KindObject, "RootObjectProto"},
		{arena.RootArrayProto, arena.KindArray, "RootArrayProto"},
		{arena.RootFunctionProto, arena.KindObject, "RootFunctionProto"},
		{arena.RootStringProto, arena.KindObject, "RootStringProto"},
		{arena.RootErrorProto, arena.KindObject, "RootErrorProto"},
		{arena.RootUser0, arena.KindValueArray, "RootUser0"},
		{arena.RootUser1, arena.KindValueArray, "RootUser1"},
	}
	for _, r := range requiredRoots {
		off := newArena.GetRoot(r.slot)
		if !validCell(off, r.kind) {
			return fmt.Errorf("%w: invalid or missing %s root (off=%d)", libcm.ErrSnapshotCorrupt, r.name, off)
		}
	}
	optionalRoots := [...]struct {
		slot arena.RootSlot
		kind arena.CellKind
		name string
	}{
		{arena.RootPromiseProto, arena.KindObject, "RootPromiseProto"},
		{arena.RootMicrotaskQueue, arena.KindValueArray, "RootMicrotaskQueue"},
		{arena.RootPendingHostCalls, arena.KindValueArray, "RootPendingHostCalls"},
	}
	for _, r := range optionalRoots {
		off := newArena.GetRoot(r.slot)
		if off != arena.NullOffset && !validCell(off, r.kind) {
			return fmt.Errorf("%w: invalid %s root (off=%d)", libcm.ErrSnapshotCorrupt, r.name, off)
		}
	}

	wkArr := newArena.GetRoot(arena.RootUser0)
	if newArena.ValueArrayLen(wkArr) < wkCount {
		return fmt.Errorf("%w: RootUser0 length %d < wkCount %d", libcm.ErrSnapshotCorrupt, newArena.ValueArrayLen(wkArr), wkCount)
	}

	for slot, spec := range snapshotWellKnown {
		val := newArena.ValueArrayGet(wkArr, uint32(slot))
		if spec.optional && (val == 0 || val.IsUndefined() || val.IsNull()) {
			continue
		}
		ref := val.RefOffset()
		if val.Tag() != spec.tag || !validCell(ref, spec.kind) || spec.callable && !isCallableInArena(newArena, val) {
			return fmt.Errorf("%w: invalid RootUser0 slot %d", libcm.ErrSnapshotCorrupt, slot)
		}
	}

	tmplTbl := newArena.GetRoot(arena.RootUser1)
	if newArena.ValueArrayLen(tmplTbl) < uint32(allProtos.count()) {
		return fmt.Errorf("%w: RootUser1 length %d < proto count %d", libcm.ErrSnapshotCorrupt, newArena.ValueArrayLen(tmplTbl), allProtos.count())
	}
	for pid := 0; pid < allProtos.count(); pid++ {
		tv := newArena.ValueArrayGet(tmplTbl, uint32(pid))
		if !tv.IsInternal() || !validCell(tv.RefOffset(), arena.KindFuncTemplate) {
			return fmt.Errorf("%w: RootUser1[%d] is not a valid FuncTemplate", libcm.ErrSnapshotCorrupt, pid)
		}
		if newArena.CellFlagsOf(tv.RefOffset()) != uint16(pid) {
			return fmt.Errorf("%w: RootUser1[%d] template protoID %d != %d", libcm.ErrSnapshotCorrupt, pid, newArena.CellFlagsOf(tv.RefOffset()), pid)
		}
	}
	return nil
}
