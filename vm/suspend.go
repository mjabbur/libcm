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
)

// SuspendState tracks the lifecycle of a SuspendedFrame.
type SuspendState uint8

const (
	SuspendStart     SuspendState = iota // generator created, before first .next()
	SuspendSuspended                     // suspended at OpAwait / OpYield / OpYieldStar
	SuspendRunning                       // currently active on vm.frames
	SuspendCompleted                     // returned or threw uncaught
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
}

// clearState releases slice references once a SuspendedFrame reaches SuspendCompleted.
func (sf *SuspendedFrame) clearState() {
	sf.State = SuspendCompleted
	sf.Locals = nil
	sf.OperandStack = nil
	sf.TryStack = nil
	sf.Pending = nil
	sf.DelegatedIter = value.Undefined()
}

// genYieldSignal is an internal sentinel returned by runLoop when OpYield or OpYieldStar suspends.
type genYieldSignal struct {
	val         value.Value
	isYieldStar bool
}

func (s genYieldSignal) Error() string { return "generator yield" }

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
func (vm *VM) captureFrame(frameIdx int, sf *SuspendedFrame) {
	f := &vm.frames[frameIdx]
	sf.PC = f.pc
	sf.ClosureOff = f.closureOff
	sf.ConstsOff = f.constsOff
	sf.ThisVal = f.thisVal
	sf.Locals = f.locals

	// Copy frame-local operand stack slice.
	stackLen := len(vm.stack) - f.baseSP
	if stackLen > 0 {
		sf.OperandStack = make([]value.Value, stackLen)
		copy(sf.OperandStack, vm.stack[f.baseSP:])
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
}

// restoreFrame pushes sf back onto vm.frames and restores its operand stack,
// tryStack, and pending completions. Returns the new frameIdx.
func (vm *VM) restoreFrame(sf *SuspendedFrame) int {
	baseSP := len(vm.stack)
	frameIdx := len(vm.frames)
	proto := vm.protos[sf.ProtoID]
	constsOff := sf.ConstsOff
	if constsOff == arena.NullOffset {
		tmplOff := vm.getTemplateOff(sf.ProtoID)
		if tmplOff != arena.NullOffset {
			_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
		}
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       proto,
		protoBaseID: sf.ProtoBaseID,
		closureOff:  sf.ClosureOff,
		constsOff:   constsOff,
		pc:          sf.PC,
		baseSP:      baseSP,
		thisVal:     sf.ThisVal,
		locals:      sf.Locals,
		suspendID:   sf.ID,
	})
	if len(sf.OperandStack) > 0 {
		vm.stack = append(vm.stack, sf.OperandStack...)
		sf.OperandStack = nil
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

	pid, _, err := vm.newPromise()
	if err != nil {
		return -1, err
	}

	frame, err := vm.initFrame(proto, protoBaseID, closureOff, constsOff, thisVal, args, false, value.Undefined())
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

	sfID := int32(len(vm.suspended))
	sf := &SuspendedFrame{
		ID:            sfID,
		Kind:          SuspendAsync,
		State:         SuspendRunning,
		ProtoID:       protoID,
		ProtoBaseID:   protoBaseID,
		ClosureOff:    closureOff,
		ConstsOff:     constsOff,
		ThisVal:       frame.thisVal,
		PC:            0,
		Locals:        frame.locals,
		PromiseID:     pid,
		InitialCall:   true,
		DelegatedIter: value.Undefined(),
	}
	vm.suspended = append(vm.suspended, sf)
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
	if sf.Kind != SuspendAsync {
		return false, value.Undefined(), vm.throwNewError("SyntaxError", "await is only valid in async functions")
	}

	uA := vm.pinVal(&awaitedVal)
	defer uA()

	awaitedPID, _, err := vm.promiseResolveValue(awaitedVal)
	if err != nil {
		return false, value.Undefined(), err
	}

	// Re-fetch frameIdx (unchanged) and capture frame state.
	vm.captureFrame(frameIdx, sf)

	vm.attachReaction(awaitedPID, promiseReaction{
		kind:         reactAsyncResume,
		asyncFrameID: sf.ID,
	})

	if sf.InitialCall {
		sf.InitialCall = false
		pVal := value.ObjectRef(vm.promises[sf.PromiseID].objOff)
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
	if sf == nil || sf.State != SuspendSuspended || sf.Kind != SuspendAsync {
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
		if isFatalVMError(err) {
			return err
		}
		var settled asyncSettledSignal
		if errors.As(err, &settled) {
			return nil
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			sf.clearState()
			vm.rejectPromise(sf.PromiseID, sig.val)
			return nil
		}
		return err
	}
	return nil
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

	sfID := int32(len(vm.suspended))
	sf := &SuspendedFrame{
		ID:            sfID,
		Kind:          SuspendGenerator,
		State:         SuspendStart,
		ProtoID:       protoID,
		ProtoBaseID:   protoBaseID,
		ClosureOff:    closureOff,
		ConstsOff:     constsOff,
		ThisVal:       frame.thisVal,
		PC:            0,
		Locals:        frame.locals,
		PromiseID:     -1,
		DelegatedIter: value.Undefined(),
	}
	vm.suspended = append(vm.suspended, sf)

	genProto := vm.getWellKnown(wkGeneratorProto)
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
	if sf.Kind != SuspendGenerator {
		return vm.throwNewError("SyntaxError", "yield is only valid in generator functions")
	}
	vm.captureFrame(frameIdx, sf)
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
	if sf.Kind != SuspendGenerator {
		return vm.throwNewError("SyntaxError", "yield* is only valid in generator functions")
	}

	it, err := vm.createIterator(iterable)
	if err != nil {
		return err
	}
	sf.DelegatedIter = it
	vm.captureFrame(frameIdx, sf)
	return genYieldSignal{isYieldStar: true}
}

// resumeGeneratorStep executes one step of a generator and returns (val, done, err).
func (vm *VM) resumeGeneratorStep(sfID int32, mode genResumeMode, arg value.Value) (value.Value, bool, error) {
	sf := vm.suspended[sfID]
	uArg := vm.pinVal(&arg)
	defer uArg()

	if sf.State == SuspendRunning {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Generator is already running")
	}
	if sf.State == SuspendCompleted {
		switch mode {
		case genResumeThrow:
			return value.Undefined(), true, jsThrowSignal{val: arg}
		case genResumeReturn:
			return arg, true, nil
		default:
			return value.Undefined(), true, nil
		}
	}
	if sf.State == SuspendStart {
		switch mode {
		case genResumeReturn:
			sf.clearState()
			return arg, true, nil
		case genResumeThrow:
			sf.clearState()
			return value.Undefined(), true, jsThrowSignal{val: arg}
		case genResumeNext:
			// First .next(v) ignores v and starts from PC=0.
			arg = value.Undefined()
		}
	}

	// Loop handles immediate completion of yield* delegation without recursion.
	for {
		if sf.State == SuspendSuspended && !sf.DelegatedIter.IsUndefined() {
			delVal, delDone, finishedDelegation, nextMode, nextArg, err := vm.stepDelegatedIter(sf, mode, arg)
			if err != nil {
				if isFatalVMError(err) {
					return value.Undefined(), true, err
				}
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					// Exception thrown by delegated iterator: throw into outer generator!
					sf.DelegatedIter = value.Undefined()
					mode = genResumeThrow
					arg = sig.val
					goto resumeOuter
				}
				return value.Undefined(), true, err
			}
			if !finishedDelegation {
				return delVal, delDone, nil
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
					sf.clearState()
					return value.Undefined(), true, jsThrowSignal{val: arg}
				}
			case genResumeReturn:
				done, retVal, err := vm.handleReturn(stopDepth, arg)
				if err != nil {
					return value.Undefined(), true, err
				}
				if done {
					sf.clearState()
					return retVal, true, nil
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
				return ys.val, false, nil
			}
			if isFatalVMError(err) {
				return value.Undefined(), true, err
			}
			sf.clearState()
			return value.Undefined(), true, err
		}

		// Generator returned normally.
		sf.clearState()
		return res, true, nil
	}
}

// stepDelegatedIter forwards next/return/throw to sf.DelegatedIter during yield*.
// If finishedDelegation is false, (val, done) is returned directly to the outer caller.
// If finishedDelegation is true, the outer generator should resume with (nextMode, nextArg).
func (vm *VM) stepDelegatedIter(
	sf *SuspendedFrame,
	mode genResumeMode,
	arg value.Value,
) (val value.Value, done bool, finishedDelegation bool, nextMode genResumeMode, nextArg value.Value, err error) {
	iter := sf.DelegatedIter
	uIt := vm.pinVal(&iter)
	defer uIt()
	uArg := vm.pinVal(&arg)
	defer uArg()

	// Case 1: Delegated iterator is itself a Generator.
	if innerID, ok := vm.getGeneratorID(iter); ok {
		v, d, err := vm.resumeGeneratorStep(innerID, mode, arg)
		if err != nil {
			return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		if !d {
			return v, false, false, genResumeNext, value.Undefined(), nil
		}
		if mode == genResumeReturn {
			return value.Undefined(), true, true, genResumeReturn, v, nil
		}
		return value.Undefined(), true, true, genResumeNext, v, nil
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
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				var callArgs []value.Value
				if !arg.IsUndefined() {
					callArgs = []value.Value{arg}
				}
				resObj, err := vm.callValue(nextFn, target, callArgs)
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				uR := vm.pinVal(&resObj)
				defer uR()
				dVal, err := vm.getProp(resObj, "done")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				vVal, err := vm.getProp(resObj, "value")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if !vm.isTruthy(dVal) {
					return vVal, false, false, genResumeNext, value.Undefined(), nil
				}
				return value.Undefined(), true, true, genResumeNext, vVal, nil

			case genResumeReturn:
				retFn, err := vm.getProp(target, "return")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if retFn.IsUndefined() || retFn.IsNull() {
					return value.Undefined(), true, true, genResumeReturn, arg, nil
				}
				resObj, err := vm.callValue(retFn, target, []value.Value{arg})
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				uR := vm.pinVal(&resObj)
				defer uR()
				dVal, err := vm.getProp(resObj, "done")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				vVal, err := vm.getProp(resObj, "value")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if !vm.isTruthy(dVal) {
					return vVal, false, false, genResumeNext, value.Undefined(), nil
				}
				return value.Undefined(), true, true, genResumeReturn, vVal, nil

			case genResumeThrow:
				thrFn, err := vm.getProp(target, "throw")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if thrFn.IsUndefined() || thrFn.IsNull() {
					// If inner has no .throw(), call inner.return() if present, then throw TypeError.
					retFn, rErr := vm.getProp(target, "return")
					if rErr != nil {
						if isFatalVMError(rErr) {
							return value.Undefined(), true, false, genResumeNext, value.Undefined(), rErr
						}
					} else if vm.isCallable(retFn) {
						if _, cErr := vm.callValue(retFn, target, nil); cErr != nil && isFatalVMError(cErr) {
							return value.Undefined(), true, false, genResumeNext, value.Undefined(), cErr
						}
					}
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), vm.throwNewError("TypeError", "The iterator does not provide a 'throw' method")
				}
				resObj, err := vm.callValue(thrFn, target, []value.Value{arg})
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				uR := vm.pinVal(&resObj)
				defer uR()
				dVal, err := vm.getProp(resObj, "done")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				vVal, err := vm.getProp(resObj, "value")
				if err != nil {
					return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
				}
				if !vm.isTruthy(dVal) {
					return vVal, false, false, genResumeNext, value.Undefined(), nil
				}
				return value.Undefined(), true, true, genResumeNext, vVal, nil
			}
		}
	}

	// Case 3: Built-in iterator (array, string, Map, Set).
	switch mode {
	case genResumeNext:
		v, d, err := vm.iterNext(iter)
		if err != nil {
			return value.Undefined(), true, false, genResumeNext, value.Undefined(), err
		}
		if !d {
			return v, false, false, genResumeNext, value.Undefined(), nil
		}
		return value.Undefined(), true, true, genResumeNext, value.Undefined(), nil
	case genResumeReturn:
		return value.Undefined(), true, true, genResumeReturn, arg, nil
	case genResumeThrow:
		return value.Undefined(), true, true, genResumeThrow, arg, nil
	}
	return value.Undefined(), true, true, genResumeNext, value.Undefined(), nil
}

// initGeneratorStdlib installs Generator.prototype.{next, return, throw}.
func (vm *VM) initGeneratorStdlib() error {
	proto := vm.getWellKnown(wkGeneratorProto)
	uProto := vm.pinOff(&proto)
	defer uProto()

	if err := vm.setMethod(proto, "next", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getGeneratorID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Generator.prototype.next called on incompatible receiver")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		v, done, err := vm.resumeGeneratorStep(gid, genResumeNext, arg)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.makeIterResult(v, done)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(proto, "return", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getGeneratorID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Generator.prototype.return called on incompatible receiver")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		v, done, err := vm.resumeGeneratorStep(gid, genResumeReturn, arg)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.makeIterResult(v, done)
	}); err != nil {
		return err
	}

	if err := vm.setMethod(proto, "throw", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		gid, ok := vm.getGeneratorID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Generator.prototype.throw called on incompatible receiver")
		}
		arg := value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		v, done, err := vm.resumeGeneratorStep(gid, genResumeThrow, arg)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.makeIterResult(v, done)
	}); err != nil {
		return err
	}

	return nil
}
