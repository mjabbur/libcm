package vm

import (
	"errors"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// SuspendKind distinguishes async function frames from generator frames.
type SuspendKind uint8

const (
	SuspendAsync SuspendKind = iota
	SuspendGenerator
	SuspendAsyncGenerator
)

// SuspendState tracks the lifecycle of a SuspendedFrame.
type SuspendState uint8

const (
	SuspendStart      SuspendState = iota // generator created, before first .next()
	SuspendSuspended                      // suspended at OpAwait / OpYield / OpYieldStar
	SuspendRunning                        // currently active on vm.frames
	SuspendCompleted                      // returned or threw uncaught
	SuspendDelegating                     // actively executing a yield* delegated iterator (GC-rooted in sf)
)

// SuspendedFrame captures the complete arena-safe execution state of a suspended
// async function or generator frame. It stores ProtoID (not raw *compiler.FuncProto
// pointers) so Phase 5 idle-point snapshots can serialize it directly.
type SuspendedFrame struct {
	ID            int32
	Kind          SuspendKind
	State         SuspendState
	ProtoID       uint16
	ProtoBaseID   uint32
	ClosureOff    uint32
	ConstsOff     uint32
	ThisVal       value.Value
	PC            int
	Locals        []value.Value
	OperandStack  []value.Value
	TryStack      []tryHandler
	Pending       []pendingCompletion
	PromiseID     int32       // for SuspendAsync: returned Promise ID (-1 for generator)
	InitialCall   bool        // true during initial synchronous invocation of an async fn
	DelegatedIter value.Value // for SuspendGenerator in yield*: active delegated iterator
	// for SuspendAsyncGenerator in yield*: the active delegated async iterator and
	// the mode of the outer request currently being forwarded to it.
	DelegatedAsyncIter value.Value
	DelegateReqMode    genResumeMode

	inlineLocals [8]value.Value
	inlineStack  [4]value.Value
}

// clearState normalizes a completed SuspendedFrame into a reference-free tombstone,
// releasing all arena handles and slice references so GC compaction can never leave
// stale offsets behind for subsequent snapshot serialization.
func (vm *VM) clearSuspendedState(sf *SuspendedFrame) {
	sf.State = SuspendCompleted
	sf.ClosureOff = arena.NullOffset
	sf.ConstsOff = arena.NullOffset
	sf.ThisVal = value.Undefined()
	vm.setSuspendedLocals(sf, nil)
	sf.OperandStack = nil
	sf.TryStack = nil
	sf.Pending = nil
	sf.DelegatedIter = value.Undefined()
	sf.DelegatedAsyncIter = value.Undefined()
	sf.DelegateReqMode = genResumeNext
	clear(sf.inlineLocals[:])
	clear(sf.inlineStack[:])
}

// genYieldSignal is an internal sentinel returned by runLoop when OpYield or OpYieldStar suspends.
type genYieldSignal struct {
	val         value.Value
	isYieldStar bool
}

func (s genYieldSignal) Error() string { return "generator yield" }

// genStartSignal is an internal sentinel returned by runLoop when OpGenStart
// completes synchronous parameter initialization for a generator or async generator.
type genStartSignal struct{}

func (s genStartSignal) Error() string { return "generator start" }

// asyncSettledSignal is an internal sentinel returned when an async frame exits at stopDepth
// via uncaught throw (rejecting its Promise) or OpAwait during its initial synchronous call.
type asyncSettledSignal struct {
	val value.Value
}

func (s asyncSettledSignal) Error() string { return "async frame settled" }

type genResumeMode uint8

const (
	genResumeNext genResumeMode = iota
	genResumeReturn
	genResumeThrow
)

// captureFrame snapshots vm.frames[frameIdx] and its frame-local operand stack,
// tryStack, and pending completions into sf, then pops the frame from vm.frames.
func (vm *VM) captureFrame(frameIdx int, sf *SuspendedFrame) error {
	f := &vm.frames[frameIdx]
	if err := vm.chargeFrameLocals(len(vm.localsBuf), len(f.locals)); err != nil {
		return err
	}
	sf.PC = f.pc
	sf.ClosureOff = f.closureOff
	sf.ConstsOff = f.constsOff
	sf.ThisVal = f.thisVal
	if f.baseLP >= 0 {
		n := len(f.locals)
		if n > 0 {
			if n <= len(sf.inlineLocals) {
				vm.setSuspendedLocals(sf, sf.inlineLocals[:n])
			} else if cap(sf.Locals) >= n {
				vm.setSuspendedLocals(sf, sf.Locals[:n])
			} else {
				vm.setSuspendedLocals(sf, make([]value.Value, n))
			}
			copy(sf.Locals, f.locals)
		} else {
			vm.setSuspendedLocals(sf, nil)
		}
		vm.localsBuf = vm.localsBuf[:f.baseLP]
	} else {
		vm.setSuspendedLocals(sf, f.locals)
	}

	// Copy frame-local operand stack slice.
	stackLen := len(vm.stack) - f.baseSP
	if stackLen > 0 {
		if stackLen <= len(sf.inlineStack) {
			sf.OperandStack = sf.inlineStack[:stackLen]
		} else if cap(sf.OperandStack) >= stackLen {
			sf.OperandStack = sf.OperandStack[:stackLen]
		} else {
			sf.OperandStack = make([]value.Value, stackLen)
		}
		copy(sf.OperandStack, vm.stack[f.baseSP:])
	} else if len(sf.OperandStack) > 0 {
		sf.OperandStack = sf.OperandStack[:0]
	} else {
		sf.OperandStack = nil
	}
	vm.stack = vm.stack[:f.baseSP]

	// Extract frame-local tryHandlers (storing sp relative to f.baseSP).
	tryStart := len(vm.tryStack)
	for tryStart > 0 && vm.tryStack[tryStart-1].frameIdx == frameIdx {
		tryStart--
	}
	if tryStart < len(vm.tryStack) {
		n := len(vm.tryStack) - tryStart
		sf.TryStack = make([]tryHandler, n)
		for i := 0; i < n; i++ {
			h := vm.tryStack[tryStart+i]
			h.frameIdx = 0
			h.sp -= f.baseSP
			sf.TryStack[i] = h
		}
		vm.tryStack = vm.tryStack[:tryStart]
	} else {
		sf.TryStack = nil
	}

	// Extract frame-local pending completions.
	pendStart := len(vm.pending)
	for pendStart > 0 && vm.pending[pendStart-1].frameIdx == frameIdx {
		pendStart--
	}
	if pendStart < len(vm.pending) {
		n := len(vm.pending) - pendStart
		sf.Pending = make([]pendingCompletion, n)
		for i := 0; i < n; i++ {
			p := vm.pending[pendStart+i]
			p.frameIdx = 0
			sf.Pending[i] = p
		}
		vm.pending = vm.pending[:pendStart]
	} else {
		sf.Pending = nil
	}

	vm.frames = vm.frames[:frameIdx]
	sf.State = SuspendSuspended
	return nil
}

// restoreFrame pushes sf back onto vm.frames and restores its operand stack,
// tryStack, and pending completions. Returns the new frameIdx.
func (vm *VM) restoreFrame(sf *SuspendedFrame) int {
	baseSP := len(vm.stack)
	frameIdx := len(vm.frames)
	proto := vm.protoByID(uint32(sf.ProtoID))
	constsOff := sf.ConstsOff
	if constsOff == arena.NullOffset {
		tmplOff := vm.getTemplateOff(sf.ProtoID)
		if tmplOff != arena.NullOffset {
			_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
		}
	}
	newTarget := value.Undefined()
	newObj := value.Undefined()
	thisVal := sf.ThisVal
	uvOff := arena.NullOffset
	if sf.ClosureOff != arena.NullOffset {
		_, uvOff, _ = vm.arena.ClosureHandles(sf.ClosureOff)
	}
	if proto.IsArrow && uvOff != arena.NullOffset {
		uvLen := vm.arena.ValueArrayLen(uvOff)
		uvBase := uint32(len(proto.Upvalues))
		if uvLen >= uvBase+3 {
			thisBoxVal := vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
			if thisBoxVal.IsInternal() {
				newObj = thisBoxVal
				thisVal = vm.arena.BoxGet(thisBoxVal.RefOffset())
			}
		} else if uvLen >= uvBase+2 {
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		}
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       proto,
		protoBaseID: sf.ProtoBaseID,
		closureOff:  sf.ClosureOff,
		uvOff:       uvOff,
		constsOff:   constsOff,
		pc:          sf.PC,
		baseSP:      baseSP,
		baseLP:      -1,
		thisVal:     thisVal,
		locals:      sf.Locals,
		newObj:      newObj,
		newTarget:   newTarget,
		suspendID:   sf.ID,
	})
	if len(sf.OperandStack) > 0 {
		vm.stack = append(vm.stack, sf.OperandStack...)
		clear(sf.OperandStack)
		sf.OperandStack = sf.OperandStack[:0]
	}
	if len(sf.TryStack) > 0 {
		for _, h := range sf.TryStack {
			h.frameIdx = frameIdx
			h.sp += baseSP
			vm.tryStack = append(vm.tryStack, h)
		}
		sf.TryStack = nil
	}
	if len(sf.Pending) > 0 {
		for _, p := range sf.Pending {
			p.frameIdx = frameIdx
			vm.pending = append(vm.pending, p)
		}
		sf.Pending = nil
	}
	sf.State = SuspendRunning
	return frameIdx
}

// ---- Async Functions ----

// Only plain async frames are private to the VM. Generators keep their
// tombstones because a live iterator can still refer to the old frame ID.
func (vm *VM) allocAsyncFrame() *SuspendedFrame {
	if n := vm.freeAsyncFrameCount; n > 0 {
		sf := vm.freeAsyncFrames[n-1]
		vm.freeAsyncFrames[n-1] = nil
		vm.freeAsyncFrameCount = n - 1
		return sf
	}
	return new(SuspendedFrame)
}

func (vm *VM) addAsyncFrame(sf *SuspendedFrame) int32 {
	for n := len(vm.freeAsyncSlots); n > 0; n-- {
		id := vm.freeAsyncSlots[n-1]
		vm.freeAsyncSlots = vm.freeAsyncSlots[:n-1]
		if int(id) < len(vm.suspended) && vm.suspended[id] == nil {
			vm.suspended[id] = sf
			return id
		}
	}
	id := int32(len(vm.suspended))
	vm.suspended = append(vm.suspended, sf)
	return id
}

func (vm *VM) recycleAsyncFrame(sf *SuspendedFrame) {
	vm.setSuspendedLocals(sf, nil)
	vm.suspended[sf.ID] = nil
	if int(sf.ID)+1 == len(vm.suspended) {
		vm.trimSuspendedFrames()
	} else {
		vm.freeAsyncSlots = append(vm.freeAsyncSlots, sf.ID)
	}
	// This also clears inline locals/stack and drops any overflow backing slices.
	*sf = SuspendedFrame{}
	if n := vm.freeAsyncFrameCount; n < len(vm.freeAsyncFrames) {
		vm.freeAsyncFrames[n] = sf
		vm.freeAsyncFrameCount = n + 1
	}
}

const retainedSuspendedCap = 64

// Only nil entries can be trimmed: even a completed generator's slot may
// still be referenced by its iterator. A plain async frame's sole await
// reaction has already been consumed when the frame completes.
func (vm *VM) trimSuspendedFrames() {
	n := len(vm.suspended)
	for n > 0 && vm.suspended[n-1] == nil {
		n--
	}
	vm.suspended = vm.suspended[:n]
	if cap(vm.suspended) > retainedSuspendedCap && n <= cap(vm.suspended)/4 {
		if n == 0 {
			vm.suspended = nil
		} else {
			shrunk := make([]*SuspendedFrame, n, max(retainedSuspendedCap, n*2))
			copy(shrunk, vm.suspended)
			vm.suspended = shrunk
		}
	}
	// Trimming can invalidate free-slot entries. The allocator skips them;
	// also shed oversized buffers at the same threshold as the directory.
	if cap(vm.freeAsyncSlots) > retainedSuspendedCap && n <= cap(vm.freeAsyncSlots)/4 {
		free := vm.freeAsyncSlots
		vm.freeAsyncSlots = nil
		for _, id := range free {
			if int(id) < n && vm.suspended[id] == nil {
				vm.freeAsyncSlots = append(vm.freeAsyncSlots, id)
			}
		}
	}
}

func (vm *VM) resetSuspendedFrames() {
	vm.suspendedLocalSlots = 0
	if cap(vm.freeAsyncSlots) > retainedSuspendedCap {
		vm.freeAsyncSlots = nil
	} else {
		vm.freeAsyncSlots = vm.freeAsyncSlots[:0]
	}
	if cap(vm.suspended) > retainedSuspendedCap {
		vm.suspended = nil
	} else {
		clear(vm.suspended)
		vm.suspended = vm.suspended[:0]
	}
}

// startAsyncFrame allocates a Promise + SuspendedFrame for an async function call
// and pushes its initial callFrame onto vm.frames.
func (vm *VM) startAsyncFrame(
	proto *compiler.FuncProto,
	protoID uint16,
	protoBaseID uint32,
	closureOff uint32,
	constsOff uint32,
	thisVal value.Value,
	args []value.Value,
) (int32, error) {
	po := len(vm.pinOffs)
	pv := len(vm.pinVals)
	vm.pinOffs = append(vm.pinOffs, closureOff, constsOff)
	vm.pinVals = append(vm.pinVals, thisVal)
	if len(args) > 0 {
		vm.pinVals = append(vm.pinVals, args...)
	}
	defer vm.popPins(pv, po)

	pid, _, err := vm.newPromise()
	if err != nil {
		return -1, err
	}
	closureOff = vm.pinOffs[po]
	constsOff = vm.pinOffs[po+1]
	thisVal = vm.pinVals[pv]
	var pinnedArgs []value.Value
	if len(args) > 0 {
		pinnedArgs = vm.pinVals[pv+1 : pv+1+len(args)]
	}

	frame, err := vm.initFrame(proto, protoBaseID, closureOff, constsOff, thisVal, pinnedArgs, false, value.Undefined())
	if err != nil {
		// If initFrame throws (e.g. stack overflow), reject the promise or propagate fatal error.
		if isFatalVMError(err) {
			return -1, err
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			vm.rejectPromise(pid, sig.val)
			return pid, nil
		}
		return -1, err
	}
	closureOff = vm.pinOffs[po]
	constsOff = vm.pinOffs[po+1]

	sf := vm.allocAsyncFrame()
	sfID := vm.addAsyncFrame(sf)
	*sf = SuspendedFrame{
		ID:            sfID,
		Kind:          SuspendAsync,
		State:         SuspendRunning,
		ProtoID:       protoID,
		ProtoBaseID:   protoBaseID,
		ClosureOff:    closureOff,
		ConstsOff:     constsOff,
		ThisVal:       frame.thisVal,
		PC:            0,
		PromiseID:     pid,
		InitialCall:   true,
		DelegatedIter: value.Undefined(),
	}
	frame.suspendID = sfID
	vm.frames = append(vm.frames, frame)
	return pid, nil
}

// execAwait implements OpAwait: wraps awaitedVal with Promise.resolve, suspends
// the current async frame, and attaches a reactAsyncResume reaction.
// Returns (done, result, err) matching handleReturn semantics for runLoop.
func (vm *VM) execAwait(stopDepth int, awaitedVal value.Value) (bool, value.Value, error) {
	frameIdx := len(vm.frames) - 1
	f := &vm.frames[frameIdx]
	if f.suspendID < 0 || int(f.suspendID) >= len(vm.suspended) {
		return false, value.Undefined(), vm.throwNewError("SyntaxError", "await is only valid in async functions")
	}
	sf := vm.suspended[f.suspendID]
	if sf.Kind != SuspendAsync && sf.Kind != SuspendAsyncGenerator {
		return false, value.Undefined(), vm.throwNewError("SyntaxError", "await is only valid in async functions")
	}

	awaitedPID, _, err := vm.promiseResolveBuiltin(awaitedVal)
	if err != nil {
		return false, value.Undefined(), err
	}

	// Re-fetch frameIdx (unchanged) and capture frame state.
	if err := vm.captureFrame(frameIdx, sf); err != nil {
		return false, value.Undefined(), err
	}

	vm.attachReaction(awaitedPID, promiseReaction{
		kind:         reactAsyncResume,
		asyncFrameID: sf.ID,
	})

	if sf.InitialCall {
		sf.InitialCall = false
		pVal := value.ObjectRef(vm.promiseAt(sf.PromiseID).objOff)
		if len(vm.frames) == stopDepth {
			return true, pVal, nil
		}
		vm.stack = append(vm.stack, pVal)
		return false, value.Undefined(), nil
	}
	// Resumed microtask suspended again: return from runLoop(stopDepth).
	return true, value.Undefined(), nil
}

// resumeAsyncFrame is invoked by the microtask queue when an awaited Promise settles.
func (vm *VM) resumeAsyncFrame(sfID int32, state promiseState, val value.Value) error {
	if int(sfID) < 0 || int(sfID) >= len(vm.suspended) {
		return nil
	}
	sf := vm.suspended[sfID]
	if sf == nil || sf.State != SuspendSuspended || (sf.Kind != SuspendAsync && sf.Kind != SuspendAsyncGenerator) {
		return nil
	}

	stopDepth := len(vm.frames)
	vm.restoreFrame(sf)

	if state == promiseFulfilled {
		vm.stack = append(vm.stack, val)
	} else {
		// Rejections throw into the suspended frame's try/catch/finally.
		caught, settled, _ := vm.handleThrowEx(stopDepth, val)
		if settled {
			return nil
		}
		if !caught {
			// Uncaught rejection already rejected sf.PromiseID inside handleThrowEx.
			return nil
		}
	}

	_, err := vm.runLoop(stopDepth)
	if err != nil {
		if int(sfID) >= len(vm.suspended) || vm.suspended[sfID] != sf {
			return err // completion already detached the frame
		}
		return vm.handleAsyncResumeErr(sf, err)
	}
	return nil
}

// handleAsyncResumeErr routes errors and internal yield/throw signals raised
// when resuming a suspended async or async-generator frame.
func (vm *VM) handleAsyncResumeErr(sf *SuspendedFrame, err error) error {
	if isFatalVMError(err) {
		return err
	}
	if sf.Kind == SuspendAsyncGenerator {
		var ysig genYieldSignal
		if errors.As(err, &ysig) {
			if ysig.isYieldStar {
				return vm.startAsyncGenDelegateStep(sf, genResumeNext, value.Undefined())
			}
			return vm.handleAsyncGenYield(sf, ysig.val)
		}
	}
	var settled asyncSettledSignal
	if errors.As(err, &settled) {
		return nil
	}
	var sig jsThrowSignal
	if errors.As(err, &sig) {
		if sf.Kind == SuspendAsyncGenerator {
			reqPID := sf.PromiseID
			genObj := sf.DelegatedIter
			sf.PromiseID = -1
			vm.clearSuspendedState(sf)
			uGen := vm.pinVal(&genObj)
			if reqPID >= 0 {
				vm.rejectPromise(reqPID, sig.val)
			}
			err := vm.drainAsyncGenQueueObj(genObj, sf)
			uGen()
			return err
		}
		pid := sf.PromiseID
		vm.recycleAsyncFrame(sf)
		vm.rejectPromise(pid, sig.val)
		return nil
	}
	return err
}

// ---- Generators (function* / yield / yield*) ----

// startGeneratorCall initializes a generator SuspendedFrame and returns the
// Generator iterator object without executing the body yet.
func (vm *VM) startGeneratorCall(
	proto *compiler.FuncProto,
	protoID uint16,
	protoBaseID uint32,
	closureOff uint32,
	constsOff uint32,
	thisVal value.Value,
	args []value.Value,
) (value.Value, error) {
	uCl := vm.pinOff(&closureOff)
	defer uCl()
	uCo := vm.pinOff(&constsOff)
	defer uCo()
	uTh := vm.pinVal(&thisVal)
	defer uTh()
	savedVals := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()

	frame, err := vm.initFrame(proto, protoBaseID, closureOff, constsOff, thisVal, args, false, value.Undefined())
	if err != nil {
		return value.Undefined(), err
	}

	pc := 0
	var sfLocals []value.Value
	if proto.HasParamInit {
		stopDepth := len(vm.frames)
		frame.baseSP = len(vm.stack)
		vm.frames = append(vm.frames, frame)
		_, runErr := vm.runLoop(stopDepth)
		var gss genStartSignal
		if errors.As(runErr, &gss) {
			f := vm.frames[stopDepth]
			pc = f.pc
			closureOff = f.closureOff
			constsOff = f.constsOff
			frame.thisVal = f.thisVal
			if len(f.locals) > 0 {
				if err := vm.chargeFrameLocals(len(vm.localsBuf), len(f.locals)); err != nil {
					return value.Undefined(), err
				}
				sfLocals = append([]value.Value(nil), f.locals...)
			}
			vm.stack = vm.stack[:f.baseSP]
			vm.popFramesTo(stopDepth)
		} else if runErr != nil {
			if len(vm.frames) > stopDepth {
				vm.stack = vm.stack[:vm.frames[stopDepth].baseSP]
				vm.popFramesTo(stopDepth)
			}
			return value.Undefined(), runErr
		}
	} else {
		if len(frame.locals) > 0 {
			if err := vm.chargeFrameLocals(len(vm.localsBuf), len(frame.locals)); err != nil {
				vm.localsBuf = vm.localsBuf[:frame.baseLP]
				return value.Undefined(), err
			}
			sfLocals = append([]value.Value(nil), frame.locals...)
		}
		if frame.baseLP >= 0 {
			vm.localsBuf = vm.localsBuf[:frame.baseLP]
		}
	}

	sfID := int32(len(vm.suspended))
	sf := &SuspendedFrame{
		ID:          sfID,
		Kind:        SuspendGenerator,
		State:       SuspendStart,
		ProtoID:     protoID,
		ProtoBaseID: protoBaseID,
		ClosureOff:  closureOff,
		ConstsOff:   constsOff,
		ThisVal:     frame.thisVal,
		PC:          pc,

		PromiseID:          -1,
		DelegatedIter:      value.Undefined(),
		DelegatedAsyncIter: value.Undefined(),
	}
	vm.setSuspendedLocals(sf, sfLocals)
	vm.suspended = append(vm.suspended, sf)

	genProto := vm.getWellKnown(wkGeneratorProto)
	if closureOff != arena.NullOffset {
		pv, err := vm.getPropertyAtom(value.ObjectRef(closureOff), vm.atoms.prototype)
		if err != nil {
			return value.Undefined(), err
		}
		if pv.IsObject() {
			genProto = pv.RefOffset()
		}
	}
	objOff, err := vm.allocObject(genProto)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagGenerator|objFlagIter)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	if err := vm.objectSetName(objOff, slotGenID, value.Int32(sfID)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotIterKind, value.Int32(iterKindGenerator)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) getGeneratorID(v value.Value) (int32, bool) {
	if !v.IsObject() {
		return -1, false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagGenerator) == 0 {
		return -1, false
	}
	gidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotGenID)
	if !ok || !gidVal.IsInt32() {
		return -1, false
	}
	gid := gidVal.AsInt32()
	if int(gid) < 0 || int(gid) >= len(vm.suspended) || vm.suspended[gid] == nil {
		return -1, false
	}
	return gid, true
}

func (vm *VM) makeIterResult(val value.Value, done bool) (value.Value, error) {
	uVal := vm.pinVal(&val)
	defer uVal()
	objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	if err := vm.objectSetName(objOff, "value", val); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, "done", value.Bool(done)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

// execYield implements OpYield inside a generator frame.
func (vm *VM) execYield(yieldedVal value.Value) error {
	frameIdx := len(vm.frames) - 1
	f := &vm.frames[frameIdx]
	if f.suspendID < 0 || int(f.suspendID) >= len(vm.suspended) {
		return vm.throwNewError("SyntaxError", "yield is only valid in generator functions")
	}
	sf := vm.suspended[f.suspendID]
	if sf.Kind != SuspendGenerator && sf.Kind != SuspendAsyncGenerator {
		return vm.throwNewError("SyntaxError", "yield is only valid in generator functions")
	}
	if err := vm.captureFrame(frameIdx, sf); err != nil {
		return err
	}
	return genYieldSignal{val: yieldedVal}
}

// execYieldStar implements OpYieldStar inside a generator frame.
func (vm *VM) execYieldStar(iterable value.Value) error {
	frameIdx := len(vm.frames) - 1
	f := &vm.frames[frameIdx]
	if f.suspendID < 0 || int(f.suspendID) >= len(vm.suspended) {
		return vm.throwNewError("SyntaxError", "yield* is only valid in generator functions")
	}
	sf := vm.suspended[f.suspendID]
	if sf.Kind != SuspendGenerator && sf.Kind != SuspendAsyncGenerator {
		return vm.throwNewError("SyntaxError", "yield* is only valid in generator functions")
	}

	// Async generators delegate to an async iterator so every inner step can be awaited.
	if sf.Kind == SuspendAsyncGenerator {
		it, err := vm.createAsyncIterator(iterable)
		if err != nil {
			return err
		}
		if !vm.isAsyncFromSyncIter(it) {
			uIt := vm.pinVal(&it)
			nextMethod, err := vm.getProp(it, "next")
			uIt()
			if err != nil {
				return err
			}
			it, err = vm.newIteratorObject(iterKindAsyncDelegate, it, 0, nextMethod)
			if err != nil {
				return err
			}
		}
		sf.DelegatedAsyncIter = it
		sf.DelegateReqMode = genResumeNext
		if err := vm.captureFrame(frameIdx, sf); err != nil {
			return err
		}
		return genYieldSignal{isYieldStar: true}
	}

	it, err := vm.createIterator(iterable)
	if err != nil {
		return err
	}
	sf.DelegatedIter = it
	if err := vm.captureFrame(frameIdx, sf); err != nil {
		return err
	}
	return genYieldSignal{isYieldStar: true}
}

// resumeGeneratorStep executes one step of a generator and returns (val, done, err).
func (vm *VM) resumeGeneratorStep(sfID int32, mode genResumeMode, arg value.Value) (value.Value, bool, error) {
	val, rawRes, done, err := vm.resumeGeneratorStepRaw(sfID, mode, arg)
	if err != nil {
		return value.Undefined(), true, err
	}
	if !done && !rawRes.IsUndefined() {
		uR := vm.pinVal(&rawRes)
		v, gErr := vm.getProp(rawRes, "value")
		uR()
		if gErr != nil {
			return value.Undefined(), true, gErr
		}
		return v, false, nil
	}
	return val, done, nil
}

// resumeGeneratorStepRaw executes one step of a generator, returning rawRes
// when yield* delegates to an incomplete custom iterator result object so
// Generator.prototype.{next,return,throw} return it without reading `.value`.
func (vm *VM) resumeGeneratorStepRaw(sfID int32, mode genResumeMode, arg value.Value) (value.Value, value.Value, bool, error) {
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), value.Undefined(), true, err
	}
	if vm.nestingDepth >= int(vm.cfg.MaxCallDepth) {
		return value.Undefined(), value.Undefined(), true, vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	vm.nestingDepth++
	defer func() { vm.nestingDepth-- }()

	sf := vm.suspended[sfID]
	uArg := vm.pinVal(&arg)
	defer uArg()

	if sf.State == SuspendRunning || sf.State == SuspendDelegating {
		return value.Undefined(), value.Undefined(), true, vm.throwNewError("TypeError", "Generator is already running")
	}
	if sf.State == SuspendCompleted {
		switch mode {
		case genResumeThrow:
			return value.Undefined(), value.Undefined(), true, jsThrowSignal{val: arg}
		case genResumeReturn:
			return arg, value.Undefined(), true, nil
		default:
			return value.Undefined(), value.Undefined(), true, nil
		}
	}
	if sf.State == SuspendStart {
		switch mode {
		case genResumeReturn:
			vm.clearSuspendedState(sf)
			return arg, value.Undefined(), true, nil
		case genResumeThrow:
			vm.clearSuspendedState(sf)
			return value.Undefined(), value.Undefined(), true, jsThrowSignal{val: arg}
		case genResumeNext:
			// First .next(v) ignores v and starts from PC=0.
			arg = value.Undefined()
		}
	}

	// Loop handles immediate completion of yield* delegation without recursion.
	for {
		if sf.State == SuspendSuspended && !sf.DelegatedIter.IsUndefined() {
			// Mark outer generator as actively delegating so reentrant .next()/.throw()/.return()
			// throws TypeError per ECMAScript, while remaining GC-rooted in vm.suspended.
			sf.State = SuspendDelegating
			delVal, delRaw, delDone, finishedDelegation, nextMode, nextArg, err := vm.stepDelegatedIter(sf, mode, arg)
			if sf.State == SuspendDelegating {
				sf.State = SuspendSuspended
			}
			if err != nil {
				if isFatalVMError(err) {
					return value.Undefined(), value.Undefined(), true, err
				}
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					// Exception thrown by delegated iterator: throw into outer generator!
					sf.DelegatedIter = value.Undefined()
					mode = genResumeThrow
					arg = sig.val
					goto resumeOuter
				}
				return value.Undefined(), value.Undefined(), true, err
			}
			if !finishedDelegation {
				return delVal, delRaw, delDone, nil
			}
			// Delegation completed: resume outer generator with nextMode/nextArg.
			sf.DelegatedIter = value.Undefined()
			mode = nextMode
			arg = nextArg
		}

	resumeOuter:
		stopDepth := len(vm.frames)
		wasStart := sf.State == SuspendStart
		vm.restoreFrame(sf)

		if !wasStart {
			switch mode {
			case genResumeNext:
				vm.stack = append(vm.stack, arg)
			case genResumeThrow:
				caught, _, _ := vm.handleThrowEx(stopDepth, arg)
				if !caught {
					vm.clearSuspendedState(sf)
					return value.Undefined(), value.Undefined(), true, jsThrowSignal{val: arg}
				}
			case genResumeReturn:
				done, retVal, err := vm.handleReturn(stopDepth, arg)
				if err != nil {
					return value.Undefined(), value.Undefined(), true, err
				}
				if done {
					vm.clearSuspendedState(sf)
					return retVal, value.Undefined(), true, nil
				}
			}
		}

		res, err := vm.runLoop(stopDepth)
		if err != nil {
			var ys genYieldSignal
			if errors.As(err, &ys) {
				if ys.isYieldStar {
					// Start stepping the newly attached delegated iterator.
					mode = genResumeNext
					arg = value.Undefined()
					continue
				}
				return ys.val, value.Undefined(), false, nil
			}
			if isFatalVMError(err) {
				return value.Undefined(), value.Undefined(), true, err
			}
			vm.clearSuspendedState(sf)
			return value.Undefined(), value.Undefined(), true, err
		}

		// Generator returned normally.
		vm.clearSuspendedState(sf)
		return res, value.Undefined(), true, nil
	}
}

// stepDelegatedIter forwards next/return/throw to sf.DelegatedIter during yield*.
// If finishedDelegation is false, (val, rawRes, done) is returned directly to the outer caller.
// If finishedDelegation is true, the outer generator should resume with (nextMode, nextArg).
func (vm *VM) stepDelegatedIter(
	sf *SuspendedFrame,
	mode genResumeMode,
	arg value.Value,
) (val value.Value, rawRes value.Value, done bool, finishedDelegation bool, nextMode genResumeMode, nextArg value.Value, err error) {
	iter := sf.DelegatedIter
	uIt := vm.pinVal(&iter)
	defer uIt()
	uArg := vm.pinVal(&arg)
	defer uArg()

	// Case 1: Delegated iterator is itself a Generator.
	if innerID, ok := vm.getGeneratorID(iter); ok {
		v, r, d, err := vm.resumeGeneratorStepRaw(innerID, mode, arg)
		if err != nil {
			return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		if !d {
			return v, r, false, false, genResumeNext, value.Undefined(), nil
		}
		if mode == genResumeReturn {
			return value.Undefined(), value.Undefined(), true, true, genResumeReturn, v, nil
		}
		return value.Undefined(), value.Undefined(), true, true, genResumeNext, v, nil
	}

	finishCustomStep := func(resObj value.Value, finMode genResumeMode) (value.Value, value.Value, bool, bool, genResumeMode, value.Value, error) {
		if !resObj.IsObject() {
			return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
		}
		uR := vm.pinVal(&resObj)
		defer uR()
		dVal, err := vm.getProp(resObj, "done")
		if err != nil {
			return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		if !vm.isTruthy(dVal) {
			return value.Undefined(), resObj, false, false, genResumeNext, value.Undefined(), nil
		}
		vVal, err := vm.getProp(resObj, "value")
		if err != nil {
			return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		return value.Undefined(), value.Undefined(), true, true, finMode, vVal, nil
	}

	// Case 2: Custom iterator object (not a built-in internal iterator) with .next/.return/.throw.
	if iter.IsObject() && vm.arena.CellKindOf(iter.RefOffset()) == arena.KindObject {
		fl := vm.arena.CellFlagsOf(iter.RefOffset())
		isCustom := (fl & objFlagIter) == 0
		if !isCustom {
			if kVal, ok := vm.arena.ObjectGet(iter.RefOffset(), vm.atoms.slotIterKind); ok && kVal.AsInt32() == iterKindCustom {
				isCustom = true
			}
		}
		if isCustom {
			target := iter
			if kVal, ok := vm.arena.ObjectGet(iter.RefOffset(), vm.atoms.slotIterKind); ok && kVal.AsInt32() == iterKindCustom {
				if t, ok := vm.arena.ObjectGet(iter.RefOffset(), vm.atoms.slotIterTarget); ok {
					target = t
				}
			}
			uT := vm.pinVal(&target)
			defer uT()
			switch mode {
			case genResumeNext:
				nextFn, err := vm.getProp(target, "next")
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				var callArgs []value.Value
				callArgs = []value.Value{arg}
				resObj, err := vm.callValue(nextFn, target, callArgs)
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				return finishCustomStep(resObj, genResumeNext)

			case genResumeReturn:
				retFn, err := vm.getProp(target, "return")
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if retFn.IsUndefined() || retFn.IsNull() {
					return value.Undefined(), value.Undefined(), true, true, genResumeReturn, arg, nil
				}
				resObj, err := vm.callValue(retFn, target, []value.Value{arg})
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				return finishCustomStep(resObj, genResumeReturn)

			case genResumeThrow:
				thrFn, err := vm.getProp(target, "throw")
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if thrFn.IsUndefined() || thrFn.IsNull() {
					// Per ECMAScript §15.5.5, perform IteratorClose(inner, NormalCompletion)
					// propagating any error from getting/calling return(), then throw TypeError.
					retFn, rErr := vm.getProp(target, "return")
					if rErr != nil {
						return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), rErr
					}
					if !retFn.IsUndefined() && !retFn.IsNull() {
						if !vm.isCallable(retFn) {
							return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "Iterator return is not a function")
						}
						retRes, cErr := vm.callValue(retFn, target, nil)
						if cErr != nil {
							return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), cErr
						}
						if !retRes.IsObject() {
							return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
						}
					}
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "The iterator does not provide a 'throw' method")
				}
				resObj, err := vm.callValue(thrFn, target, []value.Value{arg})
				if err != nil {
					return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				return finishCustomStep(resObj, genResumeNext)
			}
		}
	}

	// Case 3: Built-in iterator (array, string, Map, Set).
	switch mode {
	case genResumeNext:
		v, d, err := vm.iterNext(iter)
		if err != nil {
			return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		if !d {
			return v, value.Undefined(), false, false, genResumeNext, value.Undefined(), nil
		}
		return value.Undefined(), value.Undefined(), true, true, genResumeNext, value.Undefined(), nil
	case genResumeReturn:
		return value.Undefined(), value.Undefined(), true, true, genResumeReturn, arg, nil
	case genResumeThrow:
		// Built-in iterators do not provide a 'throw' method; per ECMAScript §15.5.5
		// throw a TypeError into the outer generator.
		return value.Undefined(), value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "The iterator does not provide a 'throw' method")
	}
	return value.Undefined(), value.Undefined(), true, true, genResumeNext, value.Undefined(), nil
}

// initGeneratorStdlib installs Generator.prototype.{next, return, throw}.
func (vm *VM) initGeneratorStdlib() error {
	proto := vm.getWellKnown(wkGeneratorProto)
	uProto := vm.pinOff(&proto)
	defer uProto()

	resumeMethod := func(mode genResumeMode, method string) func(*VM, value.Value, []value.Value, bool) (value.Value, error) {
		return func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			gid, ok := vm.getGeneratorID(thisVal)
			if !ok {
				return value.Undefined(), vm.throwNewError("TypeError", "Generator.prototype."+method+" called on incompatible receiver")
			}
			arg := value.Undefined()
			if len(args) > 0 {
				arg = args[0]
			}
			v, rawRes, done, err := vm.resumeGeneratorStepRaw(gid, mode, arg)
			if err != nil {
				return value.Undefined(), err
			}
			if !done && !rawRes.IsUndefined() {
				return rawRes, nil
			}
			return vm.makeIterResult(v, done)
		}
	}

	if err := vm.setMethodLen(proto, "next", 1, resumeMethod(genResumeNext, "next")); err != nil {
		return err
	}
	if err := vm.setMethodLen(proto, "return", 1, resumeMethod(genResumeReturn, "return")); err != nil {
		return err
	}
	if err := vm.setMethodLen(proto, "throw", 1, resumeMethod(genResumeThrow, "throw")); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Generator")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(proto, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	return vm.initAsyncGeneratorStdlib()
}

// ---- Async Generators (async function* / for await..of) ----

func (vm *VM) startAsyncGeneratorCall(
	proto *compiler.FuncProto,
	protoID uint16,
	protoBaseID uint32,
	closureOff uint32,
	constsOff uint32,
	thisVal value.Value,
	args []value.Value,
) (value.Value, error) {
	uCl := vm.pinOff(&closureOff)
	defer uCl()
	uCo := vm.pinOff(&constsOff)
	defer uCo()
	uTh := vm.pinVal(&thisVal)
	defer uTh()
	savedVals := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()

	frame, err := vm.initFrame(proto, protoBaseID, closureOff, constsOff, thisVal, args, false, value.Undefined())
	if err != nil {
		return value.Undefined(), err
	}

	pc := 0
	var sfLocals []value.Value
	if proto.HasParamInit {
		stopDepth := len(vm.frames)
		frame.baseSP = len(vm.stack)
		vm.frames = append(vm.frames, frame)
		_, runErr := vm.runLoop(stopDepth)
		var gss genStartSignal
		if errors.As(runErr, &gss) {
			f := vm.frames[stopDepth]
			pc = f.pc
			closureOff = f.closureOff
			constsOff = f.constsOff
			frame.thisVal = f.thisVal
			if len(f.locals) > 0 {
				if err := vm.chargeFrameLocals(len(vm.localsBuf), len(f.locals)); err != nil {
					return value.Undefined(), err
				}
				sfLocals = append([]value.Value(nil), f.locals...)
			}
			vm.stack = vm.stack[:f.baseSP]
			vm.popFramesTo(stopDepth)
		} else if runErr != nil {
			if len(vm.frames) > stopDepth {
				vm.stack = vm.stack[:vm.frames[stopDepth].baseSP]
				vm.popFramesTo(stopDepth)
			}
			return value.Undefined(), runErr
		}
	} else {
		if len(frame.locals) > 0 {
			if err := vm.chargeFrameLocals(len(vm.localsBuf), len(frame.locals)); err != nil {
				vm.localsBuf = vm.localsBuf[:frame.baseLP]
				return value.Undefined(), err
			}
			sfLocals = append([]value.Value(nil), frame.locals...)
		}
		if frame.baseLP >= 0 {
			vm.localsBuf = vm.localsBuf[:frame.baseLP]
		}
	}

	sfID := int32(len(vm.suspended))
	sf := &SuspendedFrame{
		ID:          sfID,
		Kind:        SuspendAsyncGenerator,
		State:       SuspendStart,
		ProtoID:     protoID,
		ProtoBaseID: protoBaseID,
		ClosureOff:  closureOff,
		ConstsOff:   constsOff,
		ThisVal:     frame.thisVal,
		PC:          pc,

		PromiseID:          -1,
		DelegatedIter:      value.Undefined(),
		DelegatedAsyncIter: value.Undefined(),
	}
	vm.setSuspendedLocals(sf, sfLocals)
	vm.suspended = append(vm.suspended, sf)

	agProto := vm.getWellKnown(wkAsyncGeneratorProto)
	if closureOff != arena.NullOffset {
		pv, err := vm.getPropertyAtom(value.ObjectRef(closureOff), vm.atoms.prototype)
		if err != nil {
			return value.Undefined(), err
		}
		if pv.IsObject() {
			agProto = pv.RefOffset()
		}
	}
	objOff, err := vm.allocObject(agProto)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagGenerator|objFlagAsyncGen)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	qOff, err := vm.allocValueArray(6)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetValueArrayLen(qOff, 0)
	uQ := vm.pinOff(&qOff)
	defer uQ()

	if err := vm.objectSetName(objOff, slotGenID, value.Int32(sfID)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotAsyncGenQueue, value.InternalRef(qOff)); err != nil {
		return value.Undefined(), err
	}
	sf.DelegatedIter = value.ObjectRef(objOff)
	return value.ObjectRef(objOff), nil
}

func (vm *VM) getAsyncGeneratorID(v value.Value) (int32, bool) {
	if !v.IsObject() {
		return -1, false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagAsyncGen) == 0 {
		return -1, false
	}
	gidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotGenID)
	if !ok || !gidVal.IsInt32() {
		return -1, false
	}
	gid := gidVal.AsInt32()
	if int(gid) < 0 || int(gid) >= len(vm.suspended) || vm.suspended[gid] == nil {
		return -1, false
	}
	return gid, true
}

func (vm *VM) enqueueOrRunAsyncGen(genObj value.Value, sfID int32, mode genResumeMode, arg value.Value) (value.Value, error) {
	uGen := vm.pinVal(&genObj)
	defer uGen()
	uArg := vm.pinVal(&arg)
	defer uArg()

	reqPID, reqPVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&reqPVal)
	defer uP()

	sf := vm.suspended[sfID]
	// If another request is already active (running, awaiting, or awaiting-return), enqueue FIFO in the arena.
	if sf.PromiseID >= 0 || sf.State == SuspendRunning {
		if err := vm.pushAsyncGenQueue(genObj.RefOffset(), mode, arg, reqPID); err != nil {
			return value.Undefined(), err
		}
		return reqPVal, nil
	}

	if sf.State == SuspendCompleted {
		if mode == genResumeReturn {
			sf.PromiseID = reqPID
			if err := vm.startAsyncGenAwaitReturn(genObj, sf, arg); err != nil {
				return value.Undefined(), err
			}
			return reqPVal, nil
		}
		if err := vm.settleCompletedAsyncGen(reqPID, mode, arg); err != nil {
			return value.Undefined(), err
		}
		return reqPVal, nil
	}

	sf.PromiseID = reqPID
	if err := vm.runAsyncGenStep(sfID, mode, arg); err != nil {
		return value.Undefined(), err
	}
	return reqPVal, nil
}

func (vm *VM) settleCompletedAsyncGen(reqPID int32, mode genResumeMode, arg value.Value) error {
	switch mode {
	case genResumeThrow:
		vm.rejectPromise(reqPID, arg)
		return nil
	case genResumeReturn:
		resObj, err := vm.makeIterResult(arg, true)
		if err != nil {
			return err
		}
		vm.fulfillPromise(reqPID, resObj)
		return nil
	default:
		resObj, err := vm.makeIterResult(value.Undefined(), true)
		if err != nil {
			return err
		}
		vm.fulfillPromise(reqPID, resObj)
		return nil
	}
}

func (vm *VM) pushAsyncGenQueue(genOff uint32, mode genResumeMode, arg value.Value, reqPID int32) error {
	uGen := vm.pinOff(&genOff)
	defer uGen()
	uArg := vm.pinVal(&arg)
	defer uArg()

	qv, ok := vm.objectGetName(genOff, slotAsyncGenQueue)
	if !ok || !qv.IsInternal() {
		return nil
	}
	qOff := qv.RefOffset()
	n := vm.arena.ValueArrayLen(qOff)
	if n+3 > vm.arena.ValueArrayCap(qOff) {
		newCap := vm.arena.ValueArrayCap(qOff) * 2
		if newCap < 6 {
			newCap = 6
		}
		uQ := vm.pinOff(&qOff)
		newQ, err := vm.allocValueArray(newCap)
		uQ()
		if err != nil {
			return err
		}
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newQ, i, vm.arena.ValueArrayGet(qOff, i))
		}
		vm.arena.SetValueArrayLen(newQ, n)
		uNewQ := vm.pinOff(&newQ)
		err = vm.objectSetName(genOff, slotAsyncGenQueue, value.InternalRef(newQ))
		uNewQ()
		if err != nil {
			return err
		}
		qOff = newQ
	}
	vm.arena.SetValueArrayLen(qOff, n+3)
	vm.arena.ValueArraySet(qOff, n, value.Int32(int32(mode)))
	vm.arena.ValueArraySet(qOff, n+1, arg)
	vm.arena.ValueArraySet(qOff, n+2, value.Int32(reqPID))
	return nil
}

func (vm *VM) popAsyncGenQueue(genOff uint32) (genResumeMode, value.Value, int32, bool) {
	qv, ok := vm.objectGetName(genOff, slotAsyncGenQueue)
	if !ok || !qv.IsInternal() {
		return 0, value.Undefined(), -1, false
	}
	qOff := qv.RefOffset()
	n := vm.arena.ValueArrayLen(qOff)
	if n < 3 {
		return 0, value.Undefined(), -1, false
	}
	mode := genResumeMode(vm.arena.ValueArrayGet(qOff, 0).AsInt32())
	arg := vm.arena.ValueArrayGet(qOff, 1)
	reqPID := vm.arena.ValueArrayGet(qOff, 2).AsInt32()
	for i := uint32(3); i < n; i++ {
		vm.arena.ValueArraySet(qOff, i-3, vm.arena.ValueArrayGet(qOff, i))
	}
	vm.arena.SetValueArrayLen(qOff, n-3)
	return mode, arg, reqPID, true
}

func (vm *VM) drainAsyncGenQueueObj(genObj value.Value, sf *SuspendedFrame) error {
	if !genObj.IsObject() {
		return nil
	}
	uGen := vm.pinVal(&genObj)
	defer uGen()
	for {
		mode, arg, reqPID, ok := vm.popAsyncGenQueue(genObj.RefOffset())
		if !ok {
			return nil
		}
		if sf.State == SuspendCompleted {
			if mode == genResumeReturn {
				sf.PromiseID = reqPID
				return vm.startAsyncGenAwaitReturn(genObj, sf, arg)
			}
			if err := vm.settleCompletedAsyncGen(reqPID, mode, arg); err != nil {
				return err
			}
			continue
		}
		sf.PromiseID = reqPID
		return vm.runAsyncGenStep(sf.ID, mode, arg)
	}
}

func (vm *VM) runAsyncGenStep(sfID int32, mode genResumeMode, arg value.Value) error {
	sf := vm.suspended[sfID]
	uArg := vm.pinVal(&arg)
	defer uArg()

	if sf.State == SuspendStart {
		if mode == genResumeReturn {
			return vm.startAsyncGenAwaitReturn(sf.DelegatedIter, sf, arg)
		}
		if mode == genResumeThrow {
			reqPID := sf.PromiseID
			genObj := sf.DelegatedIter
			sf.PromiseID = -1
			vm.clearSuspendedState(sf)
			uGen := vm.pinVal(&genObj)
			if err := vm.settleCompletedAsyncGen(reqPID, mode, arg); err != nil {
				uGen()
				return err
			}
			err := vm.drainAsyncGenQueueObj(genObj, sf)
			uGen()
			return err
		}
		stopDepth := len(vm.frames)
		vm.restoreFrame(sf)
		return vm.finishAsyncGenRunLoop(sf, stopDepth)
	}

	// SuspendSuspended (resuming after a yield / yield*)
	if mode == genResumeReturn {
		return vm.unwrapAsyncGenReturn(sf, arg)
	}
	if sf.DelegatedAsyncIter.IsObject() {
		return vm.startAsyncGenDelegateStep(sf, mode, arg)
	}
	return vm.resumeAsyncGenFrame(sf, mode, arg)
}

func (vm *VM) resumeAsyncGenFrame(sf *SuspendedFrame, mode genResumeMode, arg value.Value) error {
	uArg := vm.pinVal(&arg)
	defer uArg()

	stopDepth := len(vm.frames)
	vm.restoreFrame(sf)
	switch mode {
	case genResumeNext:
		vm.stack = append(vm.stack, arg)
	case genResumeReturn:
		done, _, err := vm.handleReturn(stopDepth, arg)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	case genResumeThrow:
		caught, settled, _ := vm.handleThrowEx(stopDepth, arg)
		if settled || !caught {
			return nil
		}
	}
	return vm.finishAsyncGenRunLoop(sf, stopDepth)
}

func (vm *VM) startAsyncGenAwaitReturn(genObj value.Value, sf *SuspendedFrame, arg value.Value) error {
	uGen := vm.pinVal(&genObj)
	defer uGen()
	uArg := vm.pinVal(&arg)
	defer uArg()

	sfID := sf.ID
	reqPID := sf.PromiseID
	sf.DelegatedIter = genObj
	sf.State = SuspendRunning

	valPID, valPVal, err := vm.promiseResolveBuiltin(arg)
	if err != nil {
		if isFatalVMError(err) {
			return err
		}
		errVal, err2 := vm.errorToJSValue(err)
		if err2 != nil {
			return err2
		}
		sf.PromiseID = -1
		vm.clearSuspendedState(sf)
		vm.rejectPromise(reqPID, errVal)
		return vm.drainAsyncGenQueueObj(genObj, sf)
	}
	uValP := vm.pinVal(&valPVal)
	defer uValP()

	onFulOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		s := vm.suspended[sfID]
		g := s.DelegatedIter
		s.PromiseID = -1
		vm.clearSuspendedState(s)
		uG := vm.pinVal(&g)
		v := value.Undefined()
		if len(args) > 0 {
			v = args[0]
		}
		resObj, err := vm.makeIterResult(v, true)
		if err != nil {
			uG()
			return value.Undefined(), err
		}
		vm.fulfillPromise(reqPID, resObj)
		err = vm.drainAsyncGenQueueObj(g, s)
		uG()
		return value.Undefined(), err
	})
	if err != nil {
		return err
	}
	uFul := vm.pinOff(&onFulOff)
	defer uFul()
	onRejOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		s := vm.suspended[sfID]
		g := s.DelegatedIter
		s.PromiseID = -1
		vm.clearSuspendedState(s)
		uG := vm.pinVal(&g)
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		vm.rejectPromise(reqPID, reason)
		err := vm.drainAsyncGenQueueObj(g, s)
		uG()
		return value.Undefined(), err
	})
	if err != nil {
		return err
	}
	uRej := vm.pinOff(&onRejOff)
	defer uRej()

	vm.attachReaction(valPID, promiseReaction{
		kind:        reactThen,
		childPID:    -1,
		onFulfilled: value.ObjectRef(onFulOff),
		onRejected:  value.ObjectRef(onRejOff),
	})
	return nil
}

func (vm *VM) unwrapAsyncGenReturn(sf *SuspendedFrame, arg value.Value) error {
	uArg := vm.pinVal(&arg)
	defer uArg()

	sfID := sf.ID
	valPID, valPVal, err := vm.promiseResolveBuiltin(arg)
	if err != nil {
		if isFatalVMError(err) {
			return err
		}
		errVal, err2 := vm.errorToJSValue(err)
		if err2 != nil {
			return err2
		}
		if sf.DelegatedAsyncIter.IsObject() {
			return vm.startAsyncGenDelegateStep(sf, genResumeThrow, errVal)
		}
		return vm.resumeAsyncGenFrame(sf, genResumeThrow, errVal)
	}
	uValP := vm.pinVal(&valPVal)
	defer uValP()

	onFulOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		s := vm.suspended[sfID]
		v := value.Undefined()
		if len(args) > 0 {
			v = args[0]
		}
		if s.DelegatedAsyncIter.IsObject() {
			return value.Undefined(), vm.startAsyncGenDelegateStep(s, genResumeReturn, v)
		}
		return value.Undefined(), vm.resumeAsyncGenFrame(s, genResumeReturn, v)
	})
	if err != nil {
		return err
	}
	uFul := vm.pinOff(&onFulOff)
	defer uFul()
	onRejOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		s := vm.suspended[sfID]
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		if s.DelegatedAsyncIter.IsObject() {
			return value.Undefined(), vm.startAsyncGenDelegateStep(s, genResumeThrow, reason)
		}
		return value.Undefined(), vm.resumeAsyncGenFrame(s, genResumeThrow, reason)
	})
	if err != nil {
		return err
	}
	uRej := vm.pinOff(&onRejOff)
	defer uRej()

	vm.attachReaction(valPID, promiseReaction{
		kind:        reactThen,
		childPID:    -1,
		onFulfilled: value.ObjectRef(onFulOff),
		onRejected:  value.ObjectRef(onRejOff),
	})
	return nil
}

func (vm *VM) finishAsyncGenRunLoop(sf *SuspendedFrame, stopDepth int) error {
	_, err := vm.runLoop(stopDepth)
	if err == nil {
		return nil
	}
	if isFatalVMError(err) {
		return err
	}
	var ysig genYieldSignal
	if errors.As(err, &ysig) {
		if ysig.isYieldStar {
			return vm.startAsyncGenDelegateStep(sf, genResumeNext, value.Undefined())
		}
		return vm.handleAsyncGenYield(sf, ysig.val)
	}
	var settled asyncSettledSignal
	if errors.As(err, &settled) {
		return nil
	}
	var sig jsThrowSignal
	if errors.As(err, &sig) {
		reqPID := sf.PromiseID
		genObj := sf.DelegatedIter
		sf.PromiseID = -1
		vm.clearSuspendedState(sf)
		uGen := vm.pinVal(&genObj)
		if reqPID >= 0 {
			vm.rejectPromise(reqPID, sig.val)
		}
		err := vm.drainAsyncGenQueueObj(genObj, sf)
		uGen()
		return err
	}
	return err
}

func (vm *VM) handleAsyncGenYield(sf *SuspendedFrame, yieldVal value.Value) error {
	uY := vm.pinVal(&yieldVal)
	defer uY()

	reqPID := sf.PromiseID
	awaitedPID, _, err := vm.promiseResolveValue(yieldVal)
	if err != nil {
		return err
	}
	vm.attachReaction(awaitedPID, promiseReaction{
		kind:         reactAsyncGenYield,
		asyncFrameID: sf.ID,
		childPID:     reqPID,
	})
	return nil
}

func (vm *VM) finishAsyncGenYield(sfID int32, reqPID int32, state promiseState, val value.Value) error {
	if int(sfID) < 0 || int(sfID) >= len(vm.suspended) || vm.suspended[sfID] == nil {
		return nil
	}
	sf := vm.suspended[sfID]
	if state == promiseRejected {
		genObj := sf.DelegatedIter
		sf.PromiseID = -1
		vm.clearSuspendedState(sf)
		uGen := vm.pinVal(&genObj)
		if reqPID >= 0 {
			vm.rejectPromise(reqPID, val)
		}
		err := vm.drainAsyncGenQueueObj(genObj, sf)
		uGen()
		return err
	}
	resObj, err := vm.makeIterResult(val, false)
	if err != nil {
		return err
	}
	if reqPID >= 0 {
		vm.fulfillPromise(reqPID, resObj)
	}
	sf.PromiseID = -1
	return vm.drainAsyncGenQueueObj(sf.DelegatedIter, sf)
}

// ---- Async generator yield* Delegation ----

// startAsyncGenDelegateStep forwards one outer request (next/return/throw) to the
// async iterator an async generator is delegating to and awaits the inner result.
func (vm *VM) startAsyncGenDelegateStep(sf *SuspendedFrame, mode genResumeMode, arg value.Value) error {
	stepVal, err := vm.asyncDelegateStep(sf, mode, arg)
	if err != nil {
		if errors.Is(err, errAsyncDelegatePendingClose) {
			return nil
		}
		return vm.rethrowIntoAsyncGen(sf, err)
	}
	uStep := vm.pinVal(&stepVal)
	defer uStep()

	stepPID, _, err := vm.promiseResolveValue(stepVal)
	if err != nil {
		return err
	}
	// A pending .return() stays in force until the inner iterator finishes, even if
	// its .return() yielded an intermediate value to the consumer.
	if mode != genResumeNext || sf.DelegateReqMode != genResumeReturn {
		sf.DelegateReqMode = mode
	}
	vm.attachReaction(stepPID, promiseReaction{
		kind:         reactAsyncGenDelegate,
		asyncFrameID: sf.ID,
	})
	return nil
}

var errAsyncDelegatePendingClose = errors.New("async delegate pending close")

func (vm *VM) finishAsyncGenThrowClose(sfID int32, state promiseState, val value.Value) error {
	if int(sfID) < 0 || int(sfID) >= len(vm.suspended) || vm.suspended[sfID] == nil {
		return nil
	}
	sf := vm.suspended[sfID]
	if sf.Kind != SuspendAsyncGenerator || sf.State != SuspendSuspended {
		return nil
	}
	if state == promiseRejected {
		return vm.throwIntoAsyncGen(sf, val)
	}
	return vm.rethrowIntoAsyncGen(sf, vm.throwNewError("TypeError", "The iterator does not provide a 'throw' method"))
}

// asyncDelegateStep invokes the delegated iterator method selected by mode. A
// missing .return()/.throw() is reported the way IteratorClose requires: .return()
// completes the delegation with the request value, .throw() closes and throws a TypeError.
func (vm *VM) asyncDelegateStep(sf *SuspendedFrame, mode genResumeMode, arg value.Value) (value.Value, error) {
	iter := sf.DelegatedAsyncIter
	uIter := vm.pinVal(&iter)
	defer uIter()
	uArg := vm.pinVal(&arg)
	defer uArg()

	name := "next"
	switch mode {
	case genResumeReturn:
		name = "return"
	case genResumeThrow:
		name = "throw"
	}

	// Sync iterables are wrapped by createAsyncIterator as iterKindAsyncFromSync
	// internal iterators: delegate directly to the underlying sync iterator.
	if vm.isAsyncFromSyncIter(iter) {
		syncIter, _ := vm.objectGetName(iter.RefOffset(), slotIterTarget)
		cachedNext, _ := vm.objectGetName(iter.RefOffset(), slotIterExtra)
		return vm.asyncFromSyncStep(syncIter, name, cachedNext, arg, true)
	}

	var cachedNext value.Value
	if vm.isAsyncDelegateRecord(iter) {
		cachedNext, _ = vm.objectGetName(iter.RefOffset(), slotIterExtra)
		iter, _ = vm.objectGetName(iter.RefOffset(), slotIterTarget)
	}

	var method value.Value
	if mode == genResumeNext && !cachedNext.IsUndefined() {
		method = cachedNext
	} else {
		atom, err := vm.internString(name)
		if err != nil {
			return value.Undefined(), err
		}
		method, err = vm.getPropertyAtom(iter, atom)
		if err != nil {
			return value.Undefined(), err
		}
	}
	if mode == genResumeNext || (!method.IsUndefined() && !method.IsNull()) {
		if !vm.isCallable(method) {
			return value.Undefined(), vm.throwNewError("TypeError", "Async iterator method is not a function")
		}
		return vm.callValue(method, iter, []value.Value{arg})
	}
	if mode == genResumeReturn {
		// Per ES262 YieldExpression : yield* step 7.c.iii:
		// If return is undefined, await received.[[Value]] then return Completion(received).
		sfID := sf.ID
		valPID, valPVal, err := vm.promiseResolveBuiltin(arg)
		if err != nil {
			return value.Undefined(), err
		}
		uValP := vm.pinVal(&valPVal)
		defer uValP()
		onFulOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			s := vm.suspended[sfID]
			v := value.Undefined()
			if len(args) > 0 {
				v = args[0]
			}
			s.DelegatedAsyncIter = value.Undefined()
			s.DelegateReqMode = genResumeNext
			return value.Undefined(), vm.resumeAsyncGenFrame(s, genResumeReturn, v)
		})
		if err != nil {
			return value.Undefined(), err
		}
		uFul := vm.pinOff(&onFulOff)
		defer uFul()
		onRejOff, err := vm.registerNative("", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			s := vm.suspended[sfID]
			reason := value.Undefined()
			if len(args) > 0 {
				reason = args[0]
			}
			return value.Undefined(), vm.throwIntoAsyncGen(s, reason)
		})
		if err != nil {
			return value.Undefined(), err
		}
		uRej := vm.pinOff(&onRejOff)
		defer uRej()
		vm.attachReaction(valPID, promiseReaction{
			kind:        reactThen,
			childPID:    -1,
			onFulfilled: value.ObjectRef(onFulOff),
			onRejected:  value.ObjectRef(onRejOff),
		})
		return value.Undefined(), errAsyncDelegatePendingClose
	}
	// Missing .throw(): per ES262 15.5.5, perform AsyncIteratorClose before throwing TypeError.
	retAtom, err := vm.internString("return")
	if err != nil {
		return value.Undefined(), err
	}
	retMethod, err := vm.getPropertyAtom(iter, retAtom)
	if err != nil {
		return value.Undefined(), err
	}
	if !retMethod.IsUndefined() && !retMethod.IsNull() {
		if !vm.isCallable(retMethod) {
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator .return is not a function")
		}
		retVal, err := vm.callValue(retMethod, iter, nil)
		if err != nil {
			return value.Undefined(), err
		}
		retPID, _, err := vm.promiseResolveValue(retVal)
		if err != nil {
			return value.Undefined(), err
		}
		vm.attachReaction(retPID, promiseReaction{
			kind:         reactAsyncGenThrowClose,
			asyncFrameID: sf.ID,
		})
		return value.Undefined(), errAsyncDelegatePendingClose
	}
	return value.Undefined(), vm.throwNewError("TypeError", "The iterator does not provide a 'throw' method")
}

func (vm *VM) isAsyncFromSyncIter(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagIter) == 0 {
		return false
	}
	kv, ok := vm.objectGetName(off, slotIterKind)
	return ok && kv.IsInt32() && kv.AsInt32() == iterKindAsyncFromSync
}

func (vm *VM) isAsyncDelegateRecord(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagIter) == 0 {
		return false
	}
	kv, ok := vm.objectGetName(off, slotIterKind)
	return ok && kv.IsInt32() && kv.AsInt32() == iterKindAsyncDelegate
}

// finishAsyncGenDelegate continues yield* delegation once the awaited inner step settles.
func (vm *VM) finishAsyncGenDelegate(sfID int32, state promiseState, val value.Value) error {
	if int(sfID) < 0 || int(sfID) >= len(vm.suspended) || vm.suspended[sfID] == nil {
		return nil
	}
	sf := vm.suspended[sfID]
	if sf.Kind != SuspendAsyncGenerator || sf.State != SuspendSuspended {
		return nil
	}
	uVal := vm.pinVal(&val)
	defer uVal()

	if state == promiseRejected {
		return vm.throwIntoAsyncGen(sf, val)
	}
	if !val.IsObject() {
		errVal, err := vm.newErrorObject("TypeError", "Iterator result is not an object")
		if err != nil {
			return err
		}
		return vm.throwIntoAsyncGen(sf, errVal)
	}
	doneVal, err := vm.getProp(val, "done")
	if err != nil {
		return vm.rethrowIntoAsyncGen(sf, err)
	}
	isDone := vm.isTruthy(doneVal)
	resVal, err := vm.getProp(val, "value")
	if err != nil {
		return vm.rethrowIntoAsyncGen(sf, err)
	}
	if isDone {
		mode := genResumeNext
		if sf.DelegateReqMode == genResumeReturn {
			mode = genResumeReturn
		}
		sf.DelegatedAsyncIter = value.Undefined()
		sf.DelegateReqMode = genResumeNext
		return vm.resumeAsyncGenFrame(sf, mode, resVal)
	}
	// Hand the inner value directly to the consumer without extra Await unwrapping;
	// the next request resumes delegation.
	resObj, err := vm.makeIterResult(resVal, false)
	if err != nil {
		return err
	}
	reqPID := sf.PromiseID
	if reqPID >= 0 {
		vm.fulfillPromise(reqPID, resObj)
	}
	sf.PromiseID = -1
	return vm.drainAsyncGenQueueObj(sf.DelegatedIter, sf)
}

// throwIntoAsyncGen ends yield* delegation and throws val inside the suspended frame.
func (vm *VM) throwIntoAsyncGen(sf *SuspendedFrame, val value.Value) error {
	sf.DelegatedAsyncIter = value.Undefined()
	sf.DelegateReqMode = genResumeNext
	return vm.resumeAsyncGenFrame(sf, genResumeThrow, val)
}

// rethrowIntoAsyncGen routes an error raised while reading the inner iterator
// result into the suspended frame, preserving fatal VM errors.
func (vm *VM) rethrowIntoAsyncGen(sf *SuspendedFrame, err error) error {
	if err == nil {
		return nil
	}
	if isFatalVMError(err) {
		return err
	}
	var sig jsThrowSignal
	if errors.As(err, &sig) {
		return vm.throwIntoAsyncGen(sf, sig.val)
	}
	return err
}

func (vm *VM) initAsyncGeneratorStdlib() error {
	proto := vm.getWellKnown(wkAsyncGeneratorProto)
	uProto := vm.pinOff(&proto)
	defer uProto()

	rejectBadReceiver := func(vm *VM, method string) (value.Value, error) {
		pid, pVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		uP := vm.pinVal(&pVal)
		errObj, err := vm.newErrorObject("TypeError", "AsyncGenerator.prototype."+method+" called on incompatible receiver")
		uP()
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(pid, errObj)
		return pVal, nil
	}

	if err := vm.setMethodLen(proto, "next", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getAsyncGeneratorID(thisVal)
		if !ok {
			return rejectBadReceiver(vm, "next")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		return vm.enqueueOrRunAsyncGen(thisVal, gid, genResumeNext, arg)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(proto, "return", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getAsyncGeneratorID(thisVal)
		if !ok {
			return rejectBadReceiver(vm, "return")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		return vm.enqueueOrRunAsyncGen(thisVal, gid, genResumeReturn, arg)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(proto, "throw", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getAsyncGeneratorID(thisVal)
		if !ok {
			return rejectBadReceiver(vm, "throw")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		return vm.enqueueOrRunAsyncGen(thisVal, gid, genResumeThrow, arg)
	}); err != nil {
		return err
	}

	asyncIterSym := vm.getWellKnown(wkSymAsyncIterator)
	if asyncIterSym != arena.NullOffset {
		fnOff, err := vm.registerNative("[Symbol.asyncIterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return thisVal, nil
		})
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(proto, asyncIterSym, value.ObjectRef(fnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("AsyncGenerator")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(proto, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	return nil
}

// ---- for await..of Helpers ----

func (vm *VM) createAsyncIterator(iterable value.Value) (value.Value, error) {
	uIt := vm.pinVal(&iterable)
	defer uIt()

	if iterable.IsNull() || iterable.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", "Value is not async iterable")
	}

	// 1. Check [Symbol.asyncIterator] first.
	asyncIterSym := vm.getWellKnown(wkSymAsyncIterator)
	if asyncIterSym != arena.NullOffset {
		method, err := vm.getPropertyAtom(iterable, asyncIterSym)
		if err != nil {
			return value.Undefined(), err
		}
		if !method.IsUndefined() && !method.IsNull() {
			if !vm.isCallable(method) {
				return value.Undefined(), vm.throwNewError("TypeError", "Symbol.asyncIterator is not a function")
			}
			res, err := vm.callValue(method, iterable, nil)
			if err != nil {
				return value.Undefined(), err
			}
			if !res.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Async iterator must be an object")
			}
			return res, nil
		}
	}

	// 2. Fallback to sync [Symbol.iterator] wrapped as iterKindAsyncFromSync.
	syncIter, err := vm.createIterator(iterable)
	if err != nil {
		return value.Undefined(), err
	}
	var nextMethod value.Value
	hasCachedNext := false
	if syncIter.IsObject() && vm.arena.CellKindOf(syncIter.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(syncIter.RefOffset())&objFlagIter) != 0 {
		if kv, ok := vm.objectGetName(syncIter.RefOffset(), slotIterKind); ok && kv.AsInt32() == iterKindCustom {
			if cn, ok := vm.objectGetName(syncIter.RefOffset(), slotIterExtra); ok {
				nextMethod = cn
				hasCachedNext = true
			}
			syncIter, _ = vm.objectGetName(syncIter.RefOffset(), slotIterTarget)
		}
	}
	if !hasCachedNext {
		uSync := vm.pinVal(&syncIter)
		var gErr error
		nextMethod, gErr = vm.getProp(syncIter, "next")
		uSync()
		if gErr != nil {
			return value.Undefined(), gErr
		}
	}
	return vm.newIteratorObject(iterKindAsyncFromSync, syncIter, 0, nextMethod)
}

const iterKindAsyncFromSyncReturn int32 = 99

func (vm *VM) promiseResolveBuiltin(val value.Value) (int32, value.Value, error) {
	if pid, _, ok := vm.getPristinePromiseID(val); ok {
		return pid, val, nil
	}
	if !val.IsObject() {
		return vm.newFulfilledPromise(val)
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, val, value.Undefined())
	defer vm.popPinVals(pv)

	if pid, ok := vm.getPromiseID(val); ok {
		ctor, err := vm.getPropertyAtom(val, vm.atoms.constructor)
		val = vm.pinVals[pv]
		if err != nil {
			return -1, value.Undefined(), err
		}
		if ctorOff := vm.getWellKnown(wkPromiseCtor); ctorOff != arena.NullOffset && ctor == value.ObjectRef(ctorOff) {
			return pid, val, nil
		}
	}
	pid, pVal, err := vm.newPromise()
	val = vm.pinVals[pv]
	if err != nil {
		return -1, value.Undefined(), err
	}
	vm.pinVals[pv+1] = pVal
	if err := vm.resolvePromise(pid, val); err != nil {
		return -1, value.Undefined(), err
	}
	return pid, vm.pinVals[pv+1], nil
}

func (vm *VM) asyncFromSyncStep(syncIter value.Value, methodName string, cachedNext value.Value, arg value.Value, hasArg bool) (value.Value, error) {
	uSync := vm.pinVal(&syncIter)
	defer uSync()
	uArg := vm.pinVal(&arg)
	defer uArg()
	uNext := vm.pinVal(&cachedNext)
	defer uNext()

	outPID, outPVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uOut := vm.pinVal(&outPVal)
	defer uOut()

	rejectOut := func(err error) (value.Value, error) {
		if isFatalVMError(err) {
			return value.Undefined(), err
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			vm.rejectPromise(outPID, sig.val)
			return outPVal, nil
		}
		return value.Undefined(), err
	}

	var method value.Value
	if methodName == "next" && !cachedNext.IsUndefined() {
		method = cachedNext
	} else {
		atom, err := vm.internString(methodName)
		if err != nil {
			return value.Undefined(), err
		}
		method, err = vm.getPropertyAtom(syncIter, atom)
		if err != nil {
			return rejectOut(err)
		}
	}
	if methodName != "next" && (method.IsUndefined() || method.IsNull()) {
		if methodName == "return" {
			resObj, err := vm.makeIterResult(arg, true)
			if err != nil {
				return rejectOut(err)
			}
			if err := vm.resolvePromise(outPID, resObj); err != nil {
				return rejectOut(err)
			}
			return outPVal, nil
		}
		if err := vm.iterClose(syncIter, false); err != nil {
			return rejectOut(err)
		}
		errObj, err := vm.newErrorObject("TypeError", "The iterator does not provide a 'throw' method")
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(outPID, errObj)
		return outPVal, nil
	}
	if !vm.isCallable(method) {
		errObj, err := vm.newErrorObject("TypeError", "Iterator method is not a function")
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(outPID, errObj)
		return outPVal, nil
	}
	var callArgs []value.Value
	if hasArg {
		callArgs = []value.Value{arg}
	}
	resObj, err := vm.callValue(method, syncIter, callArgs)
	if err != nil {
		return rejectOut(err)
	}
	if !resObj.IsObject() {
		errObj, err := vm.newErrorObject("TypeError", "Iterator result is not an object")
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(outPID, errObj)
		return outPVal, nil
	}
	uRes := vm.pinVal(&resObj)
	defer uRes()
	doneVal, err := vm.getProp(resObj, "done")
	if err != nil {
		return rejectOut(err)
	}
	done := vm.isTruthy(doneVal)
	v, err := vm.getProp(resObj, "value")
	if err != nil {
		return rejectOut(err)
	}
	uV := vm.pinVal(&v)
	valPID, _, err := vm.promiseResolveBuiltin(v)
	uV()
	if err != nil {
		if !done && !isFatalVMError(err) && methodName != "return" {
			_ = vm.iterClose(syncIter, true)
		}
		return rejectOut(err)
	}
	onFul := syncIter
	if methodName == "return" {
		onFul = value.Undefined()
	}
	vm.attachReaction(valPID, promiseReaction{
		kind:        reactAsyncFromSync,
		childPID:    outPID,
		onFulfilled: onFul,
		onRejected:  value.Bool(done),
	})
	return outPVal, nil
}

func (vm *VM) asyncIterNext(itVal value.Value) (value.Value, error) {
	uIt := vm.pinVal(&itVal)
	defer uIt()

	if !itVal.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "Async iterator is not an object")
	}
	off := itVal.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		if kv, ok := vm.objectGetName(off, slotIterKind); ok {
			switch kv.AsInt32() {
			case iterKindAsyncFromSync:
				syncIter, _ := vm.objectGetName(off, slotIterTarget)
				cachedNext, _ := vm.objectGetName(off, slotIterExtra)
				return vm.asyncFromSyncStep(syncIter, "next", cachedNext, value.Undefined(), false)
			case iterKindAsyncFromSyncReturn:
				syncIter, _ := vm.objectGetName(off, slotIterTarget)
				cachedNext, _ := vm.objectGetName(off, slotIterExtra)
				return vm.asyncFromSyncStep(syncIter, "return", cachedNext, value.Undefined(), false)
			}
		}
	}

	// Native async generator or custom async iterator: call itVal.next().
	nextAtom, err := vm.internString("next")
	if err != nil {
		return value.Undefined(), err
	}
	nextFn, err := vm.getPropertyAtom(itVal, nextAtom)
	if err != nil {
		return value.Undefined(), err
	}
	if !vm.isCallable(nextFn) {
		return value.Undefined(), vm.throwNewError("TypeError", "Async iterator .next is not a function")
	}
	return vm.callValue(nextFn, itVal, nil)
}

func (vm *VM) unpackIterResult(resObj value.Value) (value.Value, bool, error) {
	uRes := vm.pinVal(&resObj)
	defer uRes()
	if !resObj.IsObject() {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	doneAtom, err := vm.internString("done")
	if err != nil {
		return value.Undefined(), true, err
	}
	doneVal, err := vm.getPropertyAtom(resObj, doneAtom)
	if err != nil {
		return value.Undefined(), true, err
	}
	if vm.isTruthy(doneVal) {
		return value.Undefined(), true, nil
	}
	valAtom, err := vm.internString("value")
	if err != nil {
		return value.Undefined(), true, err
	}
	val, err := vm.getPropertyAtom(resObj, valAtom)
	if err != nil {
		return value.Undefined(), true, err
	}
	return val, false, nil
}
