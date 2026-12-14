package vm

import (
	"errors"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

type promiseState uint8

const (
	promisePending promiseState = iota
	promiseFulfilled
	promiseRejected
)

type reactionKind uint8

const (
	reactThen reactionKind = iota
	reactAsyncResume
	reactAdopt
	reactFinally
	reactAll
	reactAllSettled
	reactRace
	reactAny
	reactAsyncFromSync
	reactAsyncGenYield
	reactAsyncGenDelegate
	reactAsyncGenThrowClose
	reactFromAsync
	reactModuleEval
	reactImportDynamic
)

type promiseCombinator struct {
	targetPID     int32
	resultsArrOff uint32 // KindArray in arena
	remaining     int
	settled       bool
}

type promiseReaction struct {
	kind          reactionKind
	childPID      int32
	asyncFrameID  int32
	onFulfilled   value.Value
	onRejected    value.Value
	onFinally     value.Value
	combinator    *promiseCombinator
	combinatorIdx uint32
	moduleRef     *moduleRecord
}

type promiseRecord struct {
	id        int32
	objOff    uint32 // KindObject in arena (rooted while pending)
	state     promiseState
	result    value.Value
	reactions []promiseReaction
	handled   bool
	reported  bool // true once reported at a microtask checkpoint (preserved across snapshots)
}

type microtaskKind uint8

const (
	mtReaction microtaskKind = iota
	mtThenable
	mtImportDynamic
)

type microtask struct {
	kind      microtaskKind
	reaction  promiseReaction
	state     promiseState
	val       value.Value
	thenable  value.Value
	thenFn    value.Value
	promiseID int32
	specStr   string
	referrer  string
}

// newPromise allocates a new pending JS Promise object and its backing promiseRecord.
func (vm *VM) newPromise() (int32, value.Value, error) {
	proto := vm.getWellKnown(wkPromiseProto)
	objOff, err := vm.allocObject(proto)
	if err != nil {
		return -1, value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagPromise)
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff)

	pid := int32(len(vm.promises))
	err = vm.objectSet(objOff, vm.atoms.slotPromiseID, value.Int32(pid))
	objOff = vm.pinOffs[po]
	vm.pinOffs = vm.pinOffs[:po]
	if err != nil {
		return -1, value.Undefined(), err
	}
	pr := &promiseRecord{
		id:     pid,
		objOff: objOff,
		state:  promisePending,
		result: value.Undefined(),
	}
	vm.promises = append(vm.promises, pr)
	return pid, value.ObjectRef(objOff), nil
}

func (vm *VM) getPromiseID(v value.Value) (int32, bool) {
	if !v.IsObject() {
		return -1, false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagPromise) == 0 {
		return -1, false
	}
	pidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotPromiseID)
	if !ok || !pidVal.IsInt32() {
		return -1, false
	}
	pid := pidVal.AsInt32()
	if int(pid) < 0 || int(pid) >= len(vm.promises) || vm.promises[pid] == nil {
		return -1, false
	}
	return pid, true
}

// IsPromise reports whether v is a Promise object.
func (vm *VM) IsPromise(v value.Value) bool {
	_, ok := vm.getPromiseID(v)
	return ok
}

// PromiseState returns ("pending"|"fulfilled"|"rejected", result, true) if v is a Promise.
func (vm *VM) PromiseState(v value.Value) (string, value.Value, bool) {
	pid, ok := vm.getPromiseID(v)
	if !ok {
		return "", value.Undefined(), false
	}
	pr := vm.promises[pid]
	switch pr.state {
	case promiseFulfilled:
		return "fulfilled", pr.result, true
	case promiseRejected:
		return "rejected", pr.result, true
	default:
		return "pending", value.Undefined(), true
	}
}

func (vm *VM) makeResolvingFunctions(pid int32) (value.Value, value.Value, error) {
	// Per ECMAScript §27.2.1.3, each resolving-function pair shares its own
	// mutable [[AlreadyResolved]] record stored as a GC-traced arena KindBoxCell.
	gateOff, err := vm.allocBoxCell(value.Bool(false))
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uGate := vm.pinOff(&gateOff)
	defer uGate()

	resolveOff, err := vm.newNativeObject("resolve", vm.resolveNativeID)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uRes := vm.pinOff(&resolveOff)
	defer uRes()
	if err := vm.objectSetName(resolveOff, slotPromiseID, value.Int32(pid)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if err := vm.objectSetName(resolveOff, slotAlreadyResolved, value.InternalRef(gateOff)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}

	rejectOff, err := vm.newNativeObject("reject", vm.rejectNativeID)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uRej := vm.pinOff(&rejectOff)
	defer uRej()
	if err := vm.objectSetName(rejectOff, slotPromiseID, value.Int32(pid)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if err := vm.objectSetName(rejectOff, slotAlreadyResolved, value.InternalRef(gateOff)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return value.ObjectRef(resolveOff), value.ObjectRef(rejectOff), nil
}

// invokeResolvingFunc enforces the per-pair [[AlreadyResolved]] gate before
// forwarding to resolvePromise (isResolve=true) or rejectPromise (isResolve=false).
func (vm *VM) invokeResolvingFunc(calleeOff uint32, isResolve bool, val value.Value) error {
	pidVal, ok := vm.arena.ObjectGet(calleeOff, vm.atoms.slotPromiseID)
	if !ok || !pidVal.IsInt32() {
		return nil
	}
	pid := pidVal.AsInt32()
	if int(pid) < 0 || int(pid) >= len(vm.promises) || vm.promises[pid] == nil {
		return nil
	}
	gateVal, ok := vm.arena.ObjectGet(calleeOff, vm.atoms.slotAlreadyResolved)
	if !ok || !gateVal.IsInternal() || vm.arena.CellKindOf(gateVal.RefOffset()) != arena.KindBoxCell {
		return nil
	}
	gateOff := gateVal.RefOffset()
	if vm.arena.BoxGet(gateOff).AsBool() {
		return nil
	}
	vm.arena.BoxSet(gateOff, value.Bool(true))
	if isResolve {
		return vm.resolvePromise(pid, val)
	}
	vm.rejectPromise(pid, val)
	return nil
}

// invokePromiseInternalNative handles fixed-ID promise helper functions whose state
// lives in the arena/promise table rather than Go closures, ensuring snapshot portability.
func (vm *VM) invokePromiseInternalNative(nid int32, calleeOff uint32, args []value.Value) (value.Value, bool, error) {
	switch nid {
	case vm.resolveNativeID:
		val := value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		return value.Undefined(), true, vm.invokeResolvingFunc(calleeOff, true, val)
	case vm.rejectNativeID:
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		return value.Undefined(), true, vm.invokeResolvingFunc(calleeOff, false, reason)
	case vm.finallyPassNativeID:
		pidVal, ok := vm.arena.ObjectGet(calleeOff, vm.atoms.slotPromiseID)
		if !ok || !pidVal.IsInt32() {
			return value.Undefined(), true, nil
		}
		boxPID := pidVal.AsInt32()
		if int(boxPID) < 0 || int(boxPID) >= len(vm.promises) || vm.promises[boxPID] == nil {
			return value.Undefined(), true, nil
		}
		bp := vm.promises[boxPID]
		if bp.state == promiseFulfilled {
			return bp.result, true, nil
		}
		return value.Undefined(), true, jsThrowSignal{val: bp.result}
	case vm.revokeProxyNativeID:
		uCallee := vm.pinOff(&calleeOff)
		defer uCallee()
		slotAtom, err := vm.internString(slotRevokeProxy)
		if err != nil {
			return value.Undefined(), true, err
		}
		if pv, ok := vm.arena.ObjectGet(calleeOff, slotAtom); ok && pv.IsObject() && vm.arena.CellKindOf(pv.RefOffset()) == arena.KindProxy {
			vm.arena.RevokeProxy(pv.RefOffset())
			vm.arena.ObjectDelete(calleeOff, slotAtom)
		}
		return value.Undefined(), true, nil
	case vm.capExecNativeID:
		uCallee := vm.pinOff(&calleeOff)
		defer uCallee()
		stateVal, ok := vm.objectGetName(calleeOff, "\x00cs")
		if !ok || !stateVal.IsObject() || vm.arena.CellKindOf(stateVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
		uS := vm.pinVal(&stateVal)
		defer uS()
		stateOff := stateVal.RefOffset()
		if !vm.arena.ArrayGet(stateOff, 0).IsUndefined() || !vm.arena.ArrayGet(stateOff, 1).IsUndefined() {
			return value.Undefined(), true, vm.throwNewError("TypeError", "Promise resolve or reject function already set")
		}
		var r, j value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			r = args[0]
		}
		if len(args) > 1 {
			j = args[1]
		}
		uR := vm.pinVal(&r)
		defer uR()
		uJ := vm.pinVal(&j)
		defer uJ()
		if err := vm.arraySet(stateVal.RefOffset(), 0, r); err != nil {
			return value.Undefined(), true, err
		}
		if err := vm.arraySet(stateVal.RefOffset(), 1, j); err != nil {
			return value.Undefined(), true, err
		}
		return value.Undefined(), true, nil
	case vm.combElemNativeID:
		uCallee := vm.pinOff(&calleeOff)
		defer uCallee()
		gateVal, ok := vm.objectGetName(calleeOff, "\x00cd")
		if ok && gateVal.IsInternal() {
			if cur := vm.arena.BoxGet(gateVal.RefOffset()); cur.IsBool() && cur.AsBool() {
				return value.Undefined(), true, nil
			}
			vm.arena.BoxSet(gateVal.RefOffset(), value.Bool(true))
		}
		stateVal, ok := vm.objectGetName(calleeOff, "\x00cs")
		if !ok || !stateVal.IsObject() || vm.arena.CellKindOf(stateVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
		uS := vm.pinVal(&stateVal)
		defer uS()
		idxVal, _ := vm.objectGetName(calleeOff, "\x00ci")
		modeVal, _ := vm.objectGetName(calleeOff, "\x00ck")
		idx := uint32(idxVal.AsInt32())
		mode := modeVal.AsInt32()
		arg0 := value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		uArg := vm.pinVal(&arg0)
		defer uArg()

		resArrVal := vm.arena.ArrayGet(stateVal.RefOffset(), 0)
		uRes := vm.pinVal(&resArrVal)
		defer uRes()
		if mode == 1 || mode == 2 || mode == 5 || mode == 6 {
			objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), true, err
			}
			uO := vm.pinOff(&objOff)
			if mode == 1 || mode == 5 {
				sOff, err := vm.internString("fulfilled")
				if err != nil {
					uO()
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(objOff, "status", value.StringRef(sOff)); err != nil {
					uO()
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(objOff, "value", arg0); err != nil {
					uO()
					return value.Undefined(), true, err
				}
			} else {
				sOff, err := vm.internString("rejected")
				if err != nil {
					uO()
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(objOff, "status", value.StringRef(sOff)); err != nil {
					uO()
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(objOff, "reason", arg0); err != nil {
					uO()
					return value.Undefined(), true, err
				}
			}
			err = vm.arraySet(resArrVal.RefOffset(), idx, value.ObjectRef(objOff))
			uO()
			if err != nil {
				return value.Undefined(), true, err
			}
		} else {
			if err := vm.arraySet(resArrVal.RefOffset(), idx, arg0); err != nil {
				return value.Undefined(), true, err
			}
		}

		rem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32() - 1
		if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(rem)); err != nil {
			return value.Undefined(), true, err
		}
		if rem == 0 {
			if mode == 3 {
				aggErr, err := vm.newAggregateErrorObject(resArrVal.RefOffset(), "All promises were rejected")
				if err != nil {
					return value.Undefined(), true, err
				}
				capRej := vm.arena.ArrayGet(stateVal.RefOffset(), 2)
				_, err = vm.callValue(capRej, value.Undefined(), []value.Value{aggErr})
				return value.Undefined(), true, err
			}
			if mode == 4 || mode == 5 || mode == 6 {
				keysArrVal := vm.arena.ArrayGet(stateVal.RefOffset(), 4)
				resObj, err := vm.createKeyedPromiseCombinatorResultObject(keysArrVal, resArrVal)
				if err != nil {
					return value.Undefined(), true, err
				}
				uRO := vm.pinVal(&resObj)
				defer uRO()
				capRes := vm.arena.ArrayGet(stateVal.RefOffset(), 1)
				_, err = vm.callValue(capRes, value.Undefined(), []value.Value{resObj})
				return value.Undefined(), true, err
			}
			capRes := vm.arena.ArrayGet(stateVal.RefOffset(), 1)
			_, err := vm.callValue(capRes, value.Undefined(), []value.Value{resArrVal})
			return value.Undefined(), true, err
		}
		return value.Undefined(), true, nil
	default:
		return value.Undefined(), false, nil
	}
}

// resolvePromise implements Promise Resolve Functions (ES §27.2.1.3.2).
func (vm *VM) resolvePromise(pid int32, val value.Value) error {
	if int(pid) < 0 || int(pid) >= len(vm.promises) {
		return nil
	}
	pr := vm.promises[pid]
	if pr == nil || pr.state != promisePending {
		return nil
	}

	uVal := vm.pinVal(&val)
	defer uVal()

	// Check for Promise adoption or self-resolution cycle.
	if otherPID, ok := vm.getPromiseID(val); ok {
		if otherPID == pid {
			errObj, err := vm.newErrorObject("TypeError", "Chaining cycle detected for promise")
			if err != nil {
				return err
			}
			vm.rejectPromise(pid, errObj)
			return nil
		}
		vm.attachReaction(otherPID, promiseReaction{
			kind:     reactAdopt,
			childPID: pid,
		})
		return nil
	}

	// Check for non-Promise thenable object (including Array, Function, Proxy) with callable .then.
	if val.IsObject() {
		thenVal, err := vm.getProp(val, "then")
		if err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				vm.rejectPromise(pid, sig.val)
				return nil
			}
			return err
		}
		if vm.isCallable(thenVal) {
			vm.microtasks = append(vm.microtasks, microtask{
				kind:      mtThenable,
				thenable:  val,
				thenFn:    thenVal,
				promiseID: pid,
			})
			return nil
		}
	}

	vm.fulfillPromise(pid, val)
	return nil
}

func (vm *VM) fulfillPromise(pid int32, val value.Value) {
	if int(pid) < 0 || int(pid) >= len(vm.promises) {
		return
	}
	pr := vm.promises[pid]
	if pr == nil || pr.state != promisePending {
		return
	}
	pr.state = promiseFulfilled
	pr.result = val
	reactions := pr.reactions
	pr.reactions = nil
	for _, r := range reactions {
		vm.microtasks = append(vm.microtasks, microtask{
			kind:     mtReaction,
			reaction: r,
			state:    promiseFulfilled,
			val:      val,
		})
	}
}

func (vm *VM) rejectPromise(pid int32, reason value.Value) {
	if int(pid) < 0 || int(pid) >= len(vm.promises) {
		return
	}
	pr := vm.promises[pid]
	if pr == nil || pr.state != promisePending {
		return
	}
	pr.state = promiseRejected
	pr.result = reason
	if !pr.handled && pr.objOff != arena.NullOffset {
		vm.pendingRejectCheck = append(vm.pendingRejectCheck, pid)
	}
	reactions := pr.reactions
	pr.reactions = nil
	for _, r := range reactions {
		vm.microtasks = append(vm.microtasks, microtask{
			kind:     mtReaction,
			reaction: r,
			state:    promiseRejected,
			val:      reason,
		})
	}
}

func (vm *VM) attachReaction(pid int32, r promiseReaction) {
	if int(pid) < 0 || int(pid) >= len(vm.promises) {
		return
	}
	pr := vm.promises[pid]
	if pr == nil {
		return
	}
	pr.handled = true
	if pr.state == promisePending {
		pr.reactions = append(pr.reactions, r)
		return
	}
	vm.microtasks = append(vm.microtasks, microtask{
		kind:     mtReaction,
		reaction: r,
		state:    pr.state,
		val:      pr.result,
	})
}

func (vm *VM) promiseResolveValue(val value.Value) (int32, value.Value, error) {
	if pid, ok := vm.getPromiseID(val); ok {
		return pid, val, nil
	}
	uVal := vm.pinVal(&val)
	defer uVal()
	pid, pVal, err := vm.newPromise()
	if err != nil {
		return -1, value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()
	if err := vm.resolvePromise(pid, val); err != nil {
		return -1, value.Undefined(), err
	}
	return pid, pVal, nil
}

func (vm *VM) isCallable(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	k := vm.arena.CellKindOf(off)
	return k == arena.KindClosure ||
		(k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) ||
		(k == arena.KindProxy && (vm.arena.CellFlagsOf(off)&proxyFlagCallable) != 0)
}

// DrainFinalizers runs any pending FinalizationRegistry cleanup callbacks and
// any microtasks they enqueue.
func (vm *VM) DrainFinalizers() error {
	return vm.drainMicrotasks()
}

// drainMicrotasks executes queued microtasks and pending FinalizationRegistry
// callbacks in FIFO order until both queues are empty or a fatal error occurs.
func (vm *VM) drainMicrotasks() error {
	for len(vm.microtasks) > 0 || len(vm.pendingFinalizers) > 0 {
		if len(vm.microtasks) > 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
			mt := vm.microtasks[0]
			copy(vm.microtasks, vm.microtasks[1:])
			vm.microtasks[len(vm.microtasks)-1] = microtask{}
			vm.microtasks = vm.microtasks[:len(vm.microtasks)-1]

			if err := vm.executeMicrotask(mt); err != nil {
				return err
			}
			continue
		}
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		fe := vm.pendingFinalizers[0]
		copy(vm.pendingFinalizers, vm.pendingFinalizers[1:])
		vm.pendingFinalizers[len(vm.pendingFinalizers)-1] = arena.FinalizerEntry{}
		vm.pendingFinalizers = vm.pendingFinalizers[:len(vm.pendingFinalizers)-1]

		uCb := vm.pinVal(&fe.Callback)
		uHv := vm.pinVal(&fe.HeldValue)
		_, err := vm.callValue(fe.Callback, value.Undefined(), []value.Value{fe.HeldValue})
		uHv()
		uCb()
		if err != nil {
			var es exitSignal
			if errors.As(err, &es) || errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) {
				return err
			}
			var sig jsThrowSignal
			if !errors.As(err, &sig) {
				return err
			}
		}
	}
	vm.checkUnhandledRejections()
	return nil
}

// checkUnhandledRejections runs at the end of a microtask checkpoint and marks
// any rejected Promises without attached handlers as reported (at most once each).
func (vm *VM) checkUnhandledRejections() {
	if len(vm.pendingRejectCheck) == 0 {
		return
	}
	pending := vm.pendingRejectCheck
	vm.pendingRejectCheck = vm.pendingRejectCheck[:0]
	for _, pid := range pending {
		if int(pid) < 0 || int(pid) >= len(vm.promises) {
			continue
		}
		if pid == vm.topPromiseID {
			continue
		}
		pr := vm.promises[pid]
		if pr == nil || pr.state != promiseRejected || pr.handled || pr.reported || pr.objOff == arena.NullOffset {
			continue
		}
		pr.reported = true
		if vm.onUnhandledRejection != nil {
			vm.onUnhandledRejection(vm, pr.result)
		}
	}
}

// UnhandledRejections returns the rejection reasons of all rejected Promises
// that were reported as unhandled at a microtask checkpoint and still have no
// handler attached (excluding the top-level async function Promise, which is
// returned directly as an error from Step()).
func (vm *VM) UnhandledRejections() []value.Value {
	var out []value.Value
	for _, pr := range vm.promises {
		if pr == nil || pr.id == vm.topPromiseID || pr.objOff == arena.NullOffset {
			continue
		}
		if pr.state == promiseRejected && pr.reported && !pr.handled {
			out = append(out, pr.result)
		}
	}
	return out
}

func (vm *VM) executeMicrotask(mt microtask) error {
	switch mt.kind {
	case mtThenable:
		uT := vm.pinVal(&mt.thenable)
		defer uT()
		uF := vm.pinVal(&mt.thenFn)
		defer uF()
		resFn, rejFn, err := vm.makeResolvingFunctions(mt.promiseID)
		if err != nil {
			return err
		}
		uRes := vm.pinVal(&resFn)
		defer uRes()
		uRej := vm.pinVal(&rejFn)
		defer uRej()
		_, err = vm.callValue(mt.thenFn, mt.thenable, []value.Value{resFn, rejFn})
		if err != nil {
			if isFatalVMError(err) {
				return err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				// Per ECMAScript §27.2.2.2, route abrupt then() completion through
				// the same resolving-function pair so throws after resolve/reject are ignored.
				_ = vm.invokeResolvingFunc(rejFn.RefOffset(), false, sig.val)
				return nil
			}
			return err
		}
		return nil

	case mtReaction:
		return vm.executeReaction(mt.reaction, mt.state, mt.val)

	case mtImportDynamic:
		return vm.finishImportDynamic(mt.promiseID, mt.specStr, mt.referrer)
	}
	return nil
}

func (vm *VM) executeReaction(r promiseReaction, state promiseState, val value.Value) error {
	uVal := vm.pinVal(&val)
	defer uVal()

	switch r.kind {
	case reactAdopt:
		if state == promiseFulfilled {
			return vm.resolvePromise(r.childPID, val)
		}
		vm.rejectPromise(r.childPID, val)
		return nil

	case reactAsyncResume:
		return vm.resumeAsyncFrame(r.asyncFrameID, state, val)

	case reactThen:
		var handler value.Value
		if state == promiseFulfilled {
			handler = r.onFulfilled
		} else {
			handler = r.onRejected
		}
		capPair := r.onFinally
		uCP := vm.pinVal(&capPair)
		defer uCP()
		settleCap := func(isFul bool, v value.Value) error {
			if capPair.IsObject() && vm.arena.CellKindOf(capPair.RefOffset()) == arena.KindArray {
				idx := uint32(1)
				if isFul {
					idx = 0
				}
				fn := vm.arena.ArrayGet(capPair.RefOffset(), idx)
				if vm.isCallable(fn) {
					_, callErr := vm.callValue(fn, value.Undefined(), []value.Value{v})
					return callErr
				}
				return nil
			}
			if isFul {
				return vm.resolvePromise(r.childPID, v)
			}
			vm.rejectPromise(r.childPID, v)
			return nil
		}
		if !vm.isCallable(handler) {
			return settleCap(state == promiseFulfilled, val)
		}
		uH := vm.pinVal(&handler)
		defer uH()
		res, err := vm.callValue(handler, value.Undefined(), []value.Value{val})
		if err != nil {
			if isFatalVMError(err) {
				return err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return settleCap(false, sig.val)
			}
			return err
		}
		return settleCap(true, res)

	case reactFinally:
		if !vm.isCallable(r.onFinally) {
			if state == promiseFulfilled {
				return vm.resolvePromise(r.childPID, val)
			}
			vm.rejectPromise(r.childPID, val)
			return nil
		}
		uF := vm.pinVal(&r.onFinally)
		defer uF()
		finRes, err := vm.callValue(r.onFinally, value.Undefined(), nil)
		if err != nil {
			if isFatalVMError(err) {
				return err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				vm.rejectPromise(r.childPID, sig.val)
				return nil
			}
			return err
		}
		uFin := vm.pinVal(&finRes)
		defer uFin()
		finPID, _, err := vm.promiseResolveValue(finRes)
		if err != nil {
			return err
		}
		// After finPID settles: if finPID rejects, reject child with that reason;
		// if finPID fulfills, propagate original state and val.
		return vm.attachFinallyContinuation(finPID, r.childPID, state, val)

	case reactAll:
		c := r.combinator
		if c.settled {
			return nil
		}
		if state == promiseRejected {
			c.settled = true
			vm.rejectPromise(c.targetPID, val)
			return nil
		}
		arrOff := c.resultsArrOff
		uRes := vm.pinOff(&arrOff)
		defer uRes()
		if err := vm.arraySet(arrOff, r.combinatorIdx, val); err != nil {
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		if c.remaining == 0 {
			c.settled = true
			vm.fulfillPromise(c.targetPID, value.ObjectRef(arrOff))
		}
		return nil

	case reactAllSettled:
		c := r.combinator
		if c.settled {
			return nil
		}
		arrOff := c.resultsArrOff
		uRes := vm.pinOff(&arrOff)
		defer uRes()
		objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return err
		}
		uO := vm.pinOff(&objOff)
		defer uO()
		if state == promiseFulfilled {
			sOff, err := vm.internString("fulfilled")
			if err != nil {
				return err
			}
			if err := vm.objectSetName(objOff, "status", value.StringRef(sOff)); err != nil {
				return err
			}
			if err := vm.objectSetName(objOff, "value", val); err != nil {
				return err
			}
		} else {
			sOff, err := vm.internString("rejected")
			if err != nil {
				return err
			}
			if err := vm.objectSetName(objOff, "status", value.StringRef(sOff)); err != nil {
				return err
			}
			if err := vm.objectSetName(objOff, "reason", val); err != nil {
				return err
			}
		}
		if err := vm.arraySet(arrOff, r.combinatorIdx, value.ObjectRef(objOff)); err != nil {
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		if c.remaining == 0 {
			c.settled = true
			vm.fulfillPromise(c.targetPID, value.ObjectRef(arrOff))
		}
		return nil

	case reactRace:
		c := r.combinator
		if c.settled {
			return nil
		}
		c.settled = true
		if state == promiseFulfilled {
			return vm.resolvePromise(c.targetPID, val)
		}
		vm.rejectPromise(c.targetPID, val)
		return nil

	case reactAny:
		c := r.combinator
		if c.settled {
			return nil
		}
		if state == promiseFulfilled {
			c.settled = true
			return vm.resolvePromise(c.targetPID, val)
		}
		arrOff := c.resultsArrOff
		uArr := vm.pinOff(&arrOff)
		err := vm.arraySet(arrOff, r.combinatorIdx, val)
		uArr()
		if err != nil {
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		if c.remaining == 0 {
			c.settled = true
			aggErr, err := vm.newAggregateErrorObject(arrOff, "All promises were rejected")
			if err != nil {
				return err
			}
			vm.rejectPromise(c.targetPID, aggErr)
		}
		return nil

	case reactAsyncFromSync:
		done := r.onRejected.AsBool()
		if state == promiseRejected {
			if !done && r.onFulfilled.IsObject() {
				vm.closeSyncIterBestEffort(r.onFulfilled)
			}
			vm.rejectPromise(r.childPID, val)
			return nil
		}
		resObj, err := vm.makeIterResult(val, done)
		if err != nil {
			return err
		}
		vm.fulfillPromise(r.childPID, resObj)
		return nil

	case reactAsyncGenYield:
		return vm.finishAsyncGenYield(r.asyncFrameID, r.childPID, state, val)

	case reactAsyncGenDelegate:
		return vm.finishAsyncGenDelegate(r.asyncFrameID, state, val)

	case reactAsyncGenThrowClose:
		return vm.finishAsyncGenThrowClose(r.asyncFrameID, state, val)

	case reactFromAsync:
		return vm.handleFromAsyncReaction(r.childPID, r.onFulfilled, r.combinatorIdx, state, val)

	case reactModuleEval:
		return vm.handleModuleEvalReaction(r.moduleRef, state, val)

	case reactImportDynamic:
		if state == promiseRejected {
			vm.rejectPromise(r.childPID, val)
			return nil
		}
		if r.moduleRef == nil || r.moduleRef.nsObjOff == arena.NullOffset {
			vm.fulfillPromise(r.childPID, value.Undefined())
			return nil
		}
		vm.fulfillPromise(r.childPID, value.ObjectRef(r.moduleRef.nsObjOff))
		return nil
	}
	return nil
}

const (
	fromAsyncStepIter uint32 = 0
	fromAsyncStepMap  uint32 = 1
	fromAsyncStepElem uint32 = 2
)

func (vm *VM) arrayFromAsync(thisVal value.Value, args []value.Value) (value.Value, error) {
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	outPID, outPVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uOut := vm.pinVal(&outPVal)
	defer uOut()

	rejectErr := func(err error) (value.Value, error) {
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

	var mapFn, thisArg value.Value = value.Undefined(), value.Undefined()
	hasMap := len(args) > 1 && !args[1].IsUndefined()
	if hasMap {
		if !vm.isCallable(args[1]) {
			errObj, err := vm.newErrorObject("TypeError", "Array.fromAsync mapFn is not a function")
			if err != nil {
				return value.Undefined(), err
			}
			vm.rejectPromise(outPID, errObj)
			return outPVal, nil
		}
		mapFn = args[1]
	}
	if len(args) > 2 {
		thisArg = args[2]
	}
	uMap := vm.pinVal(&mapFn)
	defer uMap()
	uArg := vm.pinVal(&thisArg)
	defer uArg()

	if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
		errObj, err := vm.newErrorObject("TypeError", "Cannot convert undefined or null to object")
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(outPID, errObj)
		return outPVal, nil
	}
	src := args[0]
	uSrc := vm.pinVal(&src)
	defer uSrc()

	var iterOrSrc value.Value = src
	isArrayLike := false
	var arrayLikeLen int32

	// 1. Check [Symbol.asyncIterator]
	var usingMethod value.Value = value.Undefined()
	if asyncSym := vm.getWellKnown(wkSymAsyncIterator); asyncSym != arena.NullOffset {
		m, err := vm.getPropertyAtom(src, asyncSym)
		if err != nil {
			return rejectErr(err)
		}
		if !m.IsUndefined() && !m.IsNull() {
			if !vm.isCallable(m) {
				errObj, err := vm.newErrorObject("TypeError", "Symbol.asyncIterator is not a function")
				if err != nil {
					return value.Undefined(), err
				}
				vm.rejectPromise(outPID, errObj)
				return outPVal, nil
			}
			usingMethod = m
		}
	}
	// 2. Fallback to [Symbol.iterator]
	if usingMethod.IsUndefined() {
		if syncSym := vm.getWellKnown(wkSymIterator); syncSym != arena.NullOffset {
			m, err := vm.getPropertyAtom(src, syncSym)
			if err != nil {
				return rejectErr(err)
			}
			if !m.IsUndefined() && !m.IsNull() {
				if !vm.isCallable(m) {
					errObj, err := vm.newErrorObject("TypeError", "Symbol.iterator is not a function")
					if err != nil {
						return value.Undefined(), err
					}
					vm.rejectPromise(outPID, errObj)
					return outPVal, nil
				}
				usingMethod = m
			}
		}
	}

	if !usingMethod.IsUndefined() {
		it, err := vm.createAsyncIterator(src)
		if err != nil {
			return rejectErr(err)
		}
		iterOrSrc = it
	} else {
		// 3. Array-like fallback
		isArrayLike = true
		lenVal, err := vm.getPropertyAtom(src, vm.atoms.length)
		if err != nil {
			return rejectErr(err)
		}
		lf, err := vm.toNumberVal(lenVal)
		if err != nil {
			return rejectErr(err)
		}
		if !(lf <= 0) && lf == lf {
			if lf > 1e7 {
				errObj, err := vm.newErrorObject("RangeError", "Invalid array length")
				if err != nil {
					return value.Undefined(), err
				}
				vm.rejectPromise(outPID, errObj)
				return outPVal, nil
			}
			arrayLikeLen = int32(lf)
		}
	}
	uIOS := vm.pinVal(&iterOrSrc)
	defer uIOS()

	var resVal value.Value
	isPlainArr := true
	if vm.isConstructor(thisVal) && (!thisVal.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkArrayCtor)) {
		var ctorArgs []value.Value
		if isArrayLike {
			ctorArgs = []value.Value{value.Int32(arrayLikeLen)}
		}
		v, err := vm.constructValue(thisVal, thisVal, ctorArgs)
		if err != nil {
			if !isArrayLike && !isFatalVMError(err) {
				vm.closeIterObjBestEffort(iterOrSrc)
			}
			return rejectErr(err)
		}
		resVal = v
		isPlainArr = false
	} else {
		resArrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		resVal = value.ObjectRef(resArrOff)
	}
	uRes := vm.pinVal(&resVal)
	defer uRes()

	stateOff, err := vm.allocArray(8)
	if err != nil {
		return value.Undefined(), err
	}
	uState := vm.pinOff(&stateOff)
	defer uState()
	_ = vm.arraySet(stateOff, 0, resVal)
	_ = vm.arraySet(stateOff, 1, iterOrSrc)
	_ = vm.arraySet(stateOff, 2, mapFn)
	_ = vm.arraySet(stateOff, 3, thisArg)
	_ = vm.arraySet(stateOff, 4, value.Bool(isArrayLike))
	_ = vm.arraySet(stateOff, 5, value.Int32(0))
	_ = vm.arraySet(stateOff, 6, value.Int32(arrayLikeLen))
	_ = vm.arraySet(stateOff, 7, value.Bool(isPlainArr))

	if err := vm.fromAsyncAdvance(outPID, stateOff); err != nil {
		return rejectErr(err)
	}
	return outPVal, nil
}

func (vm *VM) fromAsyncAdvance(outPID int32, stateOff uint32) error {
	uState := vm.pinOff(&stateOff)
	defer uState()

	rejectErr := func(err error) error {
		if isFatalVMError(err) {
			return err
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			vm.rejectPromise(outPID, sig.val)
			return nil
		}
		return err
	}

	isArrayLike := vm.arena.ArrayGet(stateOff, 4).AsBool()
	if isArrayLike {
		idx := vm.arena.ArrayGet(stateOff, 5).AsInt32()
		arrLen := vm.arena.ArrayGet(stateOff, 6).AsInt32()
		if idx >= arrLen {
			resVal := vm.arena.ArrayGet(stateOff, 0)
			isPlainArr := vm.arena.ArrayGet(stateOff, 7).AsBool()
			if !isPlainArr {
				uR := vm.pinVal(&resVal)
				err := vm.setPropertyAtom(resVal, vm.atoms.length, value.Int32(idx))
				uR()
				if err != nil {
					return rejectErr(err)
				}
			}
			vm.fulfillPromise(outPID, resVal)
			return nil
		}
		src := vm.arena.ArrayGet(stateOff, 1)
		el, err := vm.getElem(src, value.Int32(idx))
		if err != nil {
			return rejectErr(err)
		}
		uEl := vm.pinVal(&el)
		elPID, _, err := vm.promiseResolveValue(el)
		uEl()
		if err != nil {
			return rejectErr(err)
		}
		vm.attachReaction(elPID, promiseReaction{
			kind:          reactFromAsync,
			childPID:      outPID,
			onFulfilled:   value.ObjectRef(stateOff),
			combinatorIdx: fromAsyncStepElem,
		})
		return nil
	}

	iterObj := vm.arena.ArrayGet(stateOff, 1)
	stepVal, err := vm.asyncIterNext(iterObj)
	if err != nil {
		return rejectErr(err)
	}
	uStep := vm.pinVal(&stepVal)
	stepPID, _, err := vm.promiseResolveValue(stepVal)
	uStep()
	if err != nil {
		return rejectErr(err)
	}
	vm.attachReaction(stepPID, promiseReaction{
		kind:          reactFromAsync,
		childPID:      outPID,
		onFulfilled:   value.ObjectRef(stateOff),
		combinatorIdx: fromAsyncStepIter,
	})
	return nil
}

func (vm *VM) closeSyncIterBestEffort(syncIter value.Value) {
	if !syncIter.IsObject() {
		return
	}
	uIt := vm.pinVal(&syncIter)
	defer uIt()
	retFn, err := vm.getProp(syncIter, "return")
	if err == nil && vm.isCallable(retFn) {
		_, _ = vm.callValue(retFn, syncIter, nil)
	}
}

func (vm *VM) closeIterObjBestEffort(iterObj value.Value) {
	if !iterObj.IsObject() {
		return
	}
	uIt := vm.pinVal(&iterObj)
	defer uIt()
	if vm.isAsyncFromSyncIter(iterObj) {
		syncIter, _ := vm.objectGetName(iterObj.RefOffset(), slotIterTarget)
		vm.closeSyncIterBestEffort(syncIter)
		return
	}
	retFn, err := vm.getProp(iterObj, "return")
	if err == nil && vm.isCallable(retFn) {
		_, _ = vm.callValue(retFn, iterObj, nil)
	}
}

func (vm *VM) fromAsyncCloseIterBestEffort(stateOff uint32) {
	if vm.arena.ArrayGet(stateOff, 4).AsBool() {
		return
	}
	vm.closeIterObjBestEffort(vm.arena.ArrayGet(stateOff, 1))
}

func (vm *VM) handleFromAsyncReaction(outPID int32, stateVal value.Value, step uint32, state promiseState, val value.Value) error {
	if !stateVal.IsObject() {
		return nil
	}
	stateOff := stateVal.RefOffset()
	uState := vm.pinOff(&stateOff)
	defer uState()
	uVal := vm.pinVal(&val)
	defer uVal()

	rejectErr := func(err error, closeIter bool) error {
		if isFatalVMError(err) {
			return err
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			if closeIter {
				vm.fromAsyncCloseIterBestEffort(stateOff)
			}
			vm.rejectPromise(outPID, sig.val)
			return nil
		}
		return err
	}

	if state == promiseRejected {
		if step == fromAsyncStepMap {
			vm.fromAsyncCloseIterBestEffort(stateOff)
		}
		vm.rejectPromise(outPID, val)
		return nil
	}

	pushAndContinue := func(item value.Value) error {
		uItem := vm.pinVal(&item)
		defer uItem()
		resVal := vm.arena.ArrayGet(stateOff, 0)
		isPlainArr := vm.arena.ArrayGet(stateOff, 7).AsBool()
		idx := vm.arena.ArrayGet(stateOff, 5).AsInt32()
		uR := vm.pinVal(&resVal)
		err := vm.createDataPropOrThrow(resVal, isPlainArr, int64(idx), item)
		uR()
		if err != nil {
			return rejectErr(err, true)
		}
		if err := vm.arraySet(stateOff, 5, value.Int32(idx+1)); err != nil {
			return err
		}
		return vm.fromAsyncAdvance(outPID, stateOff)
	}

	if step == fromAsyncStepMap {
		return pushAndContinue(val)
	}

	var itemVal value.Value
	if step == fromAsyncStepIter {
		if !val.IsObject() {
			errObj, err := vm.newErrorObject("TypeError", "Iterator result is not an object")
			if err != nil {
				return err
			}
			vm.rejectPromise(outPID, errObj)
			return nil
		}
		doneVal, err := vm.getProp(val, "done")
		if err != nil {
			return rejectErr(err, false)
		}
		if vm.isTruthy(doneVal) {
			resVal := vm.arena.ArrayGet(stateOff, 0)
			isPlainArr := vm.arena.ArrayGet(stateOff, 7).AsBool()
			idx := vm.arena.ArrayGet(stateOff, 5).AsInt32()
			if !isPlainArr {
				uR := vm.pinVal(&resVal)
				err := vm.setPropertyAtom(resVal, vm.atoms.length, value.Int32(idx))
				uR()
				if err != nil {
					return rejectErr(err, false)
				}
			}
			vm.fulfillPromise(outPID, resVal)
			return nil
		}
		itemVal, err = vm.getProp(val, "value")
		if err != nil {
			return rejectErr(err, false)
		}
	} else {
		// fromAsyncStepElem
		itemVal = val
	}

	mapFn := vm.arena.ArrayGet(stateOff, 2)
	if !mapFn.IsUndefined() {
		uItem := vm.pinVal(&itemVal)
		thisArg := vm.arena.ArrayGet(stateOff, 3)
		idx := vm.arena.ArrayGet(stateOff, 5)
		mapped, err := vm.callValue(mapFn, thisArg, []value.Value{itemVal, idx})
		uItem()
		if err != nil {
			return rejectErr(err, true)
		}
		uMap := vm.pinVal(&mapped)
		mapPID, _, err := vm.promiseResolveValue(mapped)
		uMap()
		if err != nil {
			return rejectErr(err, true)
		}
		vm.attachReaction(mapPID, promiseReaction{
			kind:          reactFromAsync,
			childPID:      outPID,
			onFulfilled:   value.ObjectRef(stateOff),
			combinatorIdx: fromAsyncStepMap,
		})
		return nil
	}

	return pushAndContinue(itemVal)
}

// attachFinallyContinuation awaits finPID; if finPID fulfills, settles childPID with
// (origState, origVal); if finPID rejects, rejects childPID with finPID's reason.
// origVal is stored inside a GC-rooted reaction field (onFinally) so it is always
// traced and remapped across GC compaction.
func (vm *VM) attachFinallyContinuation(finPID, childPID int32, origState promiseState, origVal value.Value) error {
	uOrig := vm.pinVal(&origVal)
	defer uOrig()
	// Create a tiny internal box promise that holds (origState, origVal) cleanly in vm.promises.
	boxPID := int32(len(vm.promises))
	vm.promises = append(vm.promises, &promiseRecord{
		id:     boxPID,
		objOff: arena.NullOffset,
		state:  origState,
		result: origVal,
		handled: true,
	})
	fnOff, err := vm.newNativeObject("finallyPass", vm.finallyPassNativeID)
	if err != nil {
		return err
	}
	uFn := vm.pinOff(&fnOff)
	defer uFn()
	if err := vm.objectSetName(fnOff, slotPromiseID, value.Int32(boxPID)); err != nil {
		return err
	}
	vm.attachReaction(finPID, promiseReaction{
		kind:        reactThen,
		childPID:    childPID,
		onFulfilled: value.ObjectRef(fnOff),
		onRejected:  value.Undefined(),
	})
	return nil
}

func isFatalVMError(err error) bool {
	if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrUnsupportedSyntax) {
		return true
	}
	var es exitSignal
	return errors.As(err, &es)
}

// initPromiseStdlib installs Promise constructor, static combinators, and Promise.prototype methods.
func (vm *VM) initPromiseStdlib() error {
	proto := vm.getWellKnown(wkPromiseProto)
	uProto := vm.pinOff(&proto)
	defer uProto()

	// Promise.prototype.then(onFulfilled, onRejected)
	if err := vm.setMethodLen(proto, "then", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		pid, ok := vm.getPromiseID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.then called on non-Promise")
		}
		onFul := value.Undefined()
		onRej := value.Undefined()
		if len(args) > 0 {
			onFul = args[0]
		}
		if len(args) > 1 {
			onRej = args[1]
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		uF := vm.pinVal(&onFul)
		defer uF()
		uR := vm.pinVal(&onRej)
		defer uR()

		if vm.isPromisePristine(thisVal) {
			childPID, childVal, err := vm.newPromise()
			if err != nil {
				return value.Undefined(), err
			}
			vm.attachReaction(pid, promiseReaction{
				kind:        reactThen,
				childPID:    childPID,
				onFulfilled: onFul,
				onRejected:  onRej,
			})
			return childVal, nil
		}

		speciesCtor, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkPromiseCtor)))
		if err != nil {
			return value.Undefined(), err
		}
		uSC := vm.pinVal(&speciesCtor)
		defer uSC()
		childVal, capRes, capRej, childPID, err := vm.newPromiseCapability(speciesCtor)
		if err != nil {
			return value.Undefined(), err
		}
		if childPID >= 0 {
			vm.attachReaction(pid, promiseReaction{
				kind:        reactThen,
				childPID:    childPID,
				onFulfilled: onFul,
				onRejected:  onRej,
			})
			return childVal, nil
		}
		uCV := vm.pinVal(&childVal)
		defer uCV()
		uCR := vm.pinVal(&capRes)
		defer uCR()
		uCJ := vm.pinVal(&capRej)
		defer uCJ()
		capArrOff, err := vm.allocArray(2)
		if err != nil {
			return value.Undefined(), err
		}
		uCA := vm.pinOff(&capArrOff)
		defer uCA()
		if _, err := vm.arrayPush(capArrOff, capRes); err != nil {
			return value.Undefined(), err
		}
		if _, err := vm.arrayPush(capArrOff, capRej); err != nil {
			return value.Undefined(), err
		}
		vm.attachReaction(pid, promiseReaction{
			kind:        reactThen,
			childPID:    pid,
			onFulfilled: onFul,
			onRejected:  onRej,
			onFinally:   value.ObjectRef(capArrOff),
		})
		return childVal, nil
	}); err != nil {
		return err
	}
	vm.promiseThenNativeID = int32(len(vm.natives) - 1)

	// Promise.prototype.catch(onRejected)
	if err := vm.setMethodLen(proto, "catch", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		pid, ok := vm.getPromiseID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.catch called on non-Promise")
		}
		onRej := value.Undefined()
		if len(args) > 0 {
			onRej = args[0]
		}
		uR := vm.pinVal(&onRej)
		defer uR()

		childPID, childVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		vm.attachReaction(pid, promiseReaction{
			kind:        reactThen,
			childPID:    childPID,
			onFulfilled: value.Undefined(),
			onRejected:  onRej,
		})
		return childVal, nil
	}); err != nil {
		return err
	}

	// Promise.prototype.finally(onFinally)
	if err := vm.setMethodLen(proto, "finally", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		pid, ok := vm.getPromiseID(thisVal)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.finally called on non-Promise")
		}
		onFin := value.Undefined()
		if len(args) > 0 {
			onFin = args[0]
		}
		uF := vm.pinVal(&onFin)
		defer uF()

		childPID, childVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		vm.attachReaction(pid, promiseReaction{
			kind:      reactFinally,
			childPID:  childPID,
			onFinally: onFin,
		})
		return childVal, nil
	}); err != nil {
		return err
	}

	// Promise constructor: new Promise(executor)
	ctorOff, err := vm.registerNativeCtor("Promise", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Promise requires 'new'")
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise resolver is not a function")
		}
		executor := args[0]
		uExec := vm.pinVal(&executor)
		defer uExec()

		pid, pVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		uP := vm.pinVal(&pVal)
		defer uP()

		resFn, rejFn, err := vm.makeResolvingFunctions(pid)
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resFn)
		defer uRes()
		uRej := vm.pinVal(&rejFn)
		defer uRej()

		_, err = vm.callValue(executor, value.Undefined(), []value.Value{resFn, rejFn})
		if err != nil {
			if isFatalVMError(err) {
				return value.Undefined(), err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				// Per ECMAScript §27.2.3.1, route executor exceptions through the
				// same resolving-function pair so throws after resolve(pending) are ignored.
				_ = vm.invokeResolvingFunc(rejFn.RefOffset(), false, sig.val)
				return pVal, nil
			}
			return value.Undefined(), err
		}
		return pVal, nil
	})
	if err != nil {
		return err
	}
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkPromiseProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkPromiseProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Promise")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(vm.getWellKnown(wkPromiseProto), tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if vm.getWellKnown(wkSymSpecies) != arena.NullOffset {
		vm.promiseSpeciesNativeID = int32(len(vm.natives) - 1)
	}

	// Promise.resolve(value)
	if err := vm.setMethodLen(ctorOff, "resolve", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.resolve called on non-object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		val := value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		uVal := vm.pinVal(&val)
		defer uVal()
		if _, ok := vm.getPromiseID(val); ok {
			ctor, err := vm.getPropertyAtom(val, vm.atoms.constructor)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.sameValue(ctor, thisVal) {
				return val, nil
			}
		}
		pVal, capResolve, _, pid, err := vm.newPromiseCapability(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		if pid >= 0 {
			uP := vm.pinVal(&pVal)
			err := vm.resolvePromise(pid, val)
			uP()
			if err != nil {
				return value.Undefined(), err
			}
			return pVal, nil
		}
		uP := vm.pinVal(&pVal)
		defer uP()
		if _, err := vm.callValue(capResolve, value.Undefined(), []value.Value{val}); err != nil {
			return value.Undefined(), err
		}
		return pVal, nil
	}); err != nil {
		return err
	}
	vm.promiseResolveNativeID = int32(len(vm.natives) - 1)

	// Promise.reject(reason)
	if err := vm.setMethodLen(ctorOff, "reject", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.reject called on non-object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		uR := vm.pinVal(&reason)
		defer uR()
		pVal, _, capReject, pid, err := vm.newPromiseCapability(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		if pid >= 0 {
			vm.rejectPromise(pid, reason)
			return pVal, nil
		}
		uP := vm.pinVal(&pVal)
		defer uP()
		if _, err := vm.callValue(capReject, value.Undefined(), []value.Value{reason}); err != nil {
			return value.Undefined(), err
		}
		return pVal, nil
	}); err != nil {
		return err
	}

	// Promise.try(callbackfn, ...args)
	if err := vm.setMethodLen(ctorOff, "try", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isConstructor(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.try called on non-constructor")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		cb := value.Undefined()
		var rest []value.Value
		if len(args) > 0 {
			cb = args[0]
			rest = args[1:]
		}
		res, callErr := vm.callValue(cb, value.Undefined(), rest)
		if callErr != nil {
			if isFatalVMError(callErr) {
				return value.Undefined(), callErr
			}
			var sig jsThrowSignal
			if !errors.As(callErr, &sig) {
				return value.Undefined(), callErr
			}
			uErr := vm.pinVal(&sig.val)
			defer uErr()
			pVal, _, capReject, pid, capErr := vm.newPromiseCapability(thisVal)
			if capErr != nil {
				return value.Undefined(), capErr
			}
			if pid >= 0 {
				vm.rejectPromise(pid, sig.val)
				return pVal, nil
			}
			uP := vm.pinVal(&pVal)
			defer uP()
			if _, rejErr := vm.callValue(capReject, value.Undefined(), []value.Value{sig.val}); rejErr != nil {
				return value.Undefined(), rejErr
			}
			return pVal, nil
		}
		uRes := vm.pinVal(&res)
		defer uRes()
		if _, ok := vm.getPromiseID(res); ok {
			resCtor, ctorErr := vm.getPropertyAtom(res, vm.atoms.constructor)
			if ctorErr == nil && vm.sameValue(resCtor, thisVal) {
				return res, nil
			}
		}
		pVal, capResolve, _, pid, capErr := vm.newPromiseCapability(thisVal)
		if capErr != nil {
			return value.Undefined(), capErr
		}
		if pid >= 0 {
			uP := vm.pinVal(&pVal)
			err := vm.resolvePromise(pid, res)
			uP()
			if err != nil {
				return value.Undefined(), err
			}
			return pVal, nil
		}
		uP := vm.pinVal(&pVal)
		defer uP()
		if _, resErr := vm.callValue(capResolve, value.Undefined(), []value.Value{res}); resErr != nil {
			return value.Undefined(), resErr
		}
		return pVal, nil
	}); err != nil {
		return err
	}

	// Promise.withResolvers()
	if err := vm.setMethodLen(ctorOff, "withResolvers", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.withResolvers called on non-object")
		}
		pid, pVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		uP := vm.pinVal(&pVal)
		defer uP()
		resFn, rejFn, err := vm.makeResolvingFunctions(pid)
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resFn)
		defer uRes()
		uRej := vm.pinVal(&rejFn)
		defer uRej()
		objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		if err := vm.objectSetName(objOff, "promise", pVal); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(objOff, "resolve", resFn); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(objOff, "reject", rejFn); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	}); err != nil {
		return err
	}

	// Promise.all(iterable)
	if err := vm.setMethodLen(ctorOff, "all", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(thisVal, args, reactAll)
	}); err != nil {
		return err
	}

	// Promise.allSettled(iterable)
	if err := vm.setMethodLen(ctorOff, "allSettled", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(thisVal, args, reactAllSettled)
	}); err != nil {
		return err
	}

	// Promise.race(iterable)
	if err := vm.setMethodLen(ctorOff, "race", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(thisVal, args, reactRace)
	}); err != nil {
		return err
	}

	// Promise.any(iterable)
	if err := vm.setMethodLen(ctorOff, "any", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(thisVal, args, reactAny)
	}); err != nil {
		return err
	}

	// Promise.allKeyed(promises)
	if err := vm.setMethodLen(ctorOff, "allKeyed", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseKeyedCombinatorCall(thisVal, args, false)
	}); err != nil {
		return err
	}

	// Promise.allSettledKeyed(promises)
	if err := vm.setMethodLen(ctorOff, "allSettledKeyed", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseKeyedCombinatorCall(thisVal, args, true)
	}); err != nil {
		return err
	}

	vm.setWellKnown(wkPromiseCtor, ctorOff)
	return vm.defineGlobal("Promise", value.ObjectRef(ctorOff))
}

func (vm *VM) isBuiltinPromiseThen(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	nidVal, ok := vm.arena.ObjectGet(v.RefOffset(), vm.atoms.slotNativeID)
	return ok && nidVal.IsInt32() && nidVal.AsInt32() == vm.promiseThenNativeID
}

func (vm *VM) isBuiltinPromiseResolve(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	nidVal, ok := vm.arena.ObjectGet(v.RefOffset(), vm.atoms.slotNativeID)
	return ok && nidVal.IsInt32() && nidVal.AsInt32() == vm.promiseResolveNativeID
}

// isPromisePristine reports whether v is a built-in Promise whose constructor
// and Symbol.species lookup would resolve to the intrinsic Promise with zero
// observable side effects (never invoking user getters or Proxy traps).
func (vm *VM) isPromisePristine(v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagPromise) == 0 {
		return false
	}
	if vm.arena.ObjectHas(off, vm.atoms.constructor) {
		return false
	}
	promiseProto := vm.getWellKnown(wkPromiseProto)
	if promiseProto == arena.NullOffset || vm.arena.ObjectProto(off) != promiseProto {
		return false
	}
	promiseCtor := vm.getWellKnown(wkPromiseCtor)
	if promiseCtor == arena.NullOffset {
		return false
	}
	ctorVal, ctorFlags, ok := vm.arena.ObjectGetEntry(promiseProto, vm.atoms.constructor)
	if !ok || (ctorFlags&arena.PropFlagAccessor) != 0 {
		return false
	}
	if !ctorVal.IsObject() || ctorVal.RefOffset() != promiseCtor {
		return false
	}
	symSpecies := vm.getWellKnown(wkSymSpecies)
	if symSpecies == arena.NullOffset || vm.promiseSpeciesNativeID < 0 {
		return false
	}
	spVal, spFlags, ok := vm.arena.ObjectGetEntry(promiseCtor, symSpecies)
	if !ok || (spFlags&arena.PropFlagAccessor) == 0 || !spVal.IsInternal() {
		return false
	}
	if vm.arena.CellKindOf(spVal.RefOffset()) != arena.KindAccessor {
		return false
	}
	getterOff, _ := vm.arena.AccessorHandles(spVal.RefOffset())
	if getterOff == arena.NullOffset {
		return false
	}
	nidVal, ok := vm.arena.ObjectGet(getterOff, vm.atoms.slotNativeID)
	return ok && nidVal.IsInt32() && nidVal.AsInt32() == vm.promiseSpeciesNativeID
}

// newPromiseCapability implements ES262 NewPromiseCapability(C).
func (vm *VM) newPromiseCapability(ctor value.Value) (pVal, capResolve, capReject value.Value, pid int32, err error) {
	if !vm.isConstructor(ctor) {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, vm.throwNewError("TypeError", "Promise constructor is not a constructor")
	}
	if ctor.IsObject() && ctor.RefOffset() == vm.getWellKnown(wkPromiseCtor) {
		id, pv, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
		}
		uP := vm.pinVal(&pv)
		resFn, rejFn, err := vm.makeResolvingFunctions(id)
		uP()
		if err != nil {
			return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
		}
		return pv, resFn, rejFn, id, nil
	}
	uC := vm.pinVal(&ctor)
	defer uC()
	stateOff, err := vm.allocArray(2)
	if err != nil {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	uS := vm.pinOff(&stateOff)
	defer uS()
	if _, err := vm.arrayPush(stateOff, value.Undefined()); err != nil {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	if _, err := vm.arrayPush(stateOff, value.Undefined()); err != nil {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	execOff, err := vm.newNativeObjectLen("", vm.capExecNativeID, 2)
	if err != nil {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	uEx := vm.pinOff(&execOff)
	if err := vm.objectSetName(execOff, "\x00cs", value.ObjectRef(stateOff)); err != nil {
		uEx()
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	execVal := value.ObjectRef(execOff)
	uEx()
	uExV := vm.pinVal(&execVal)
	defer uExV()

	pv, err := vm.constructValue(ctor, ctor, []value.Value{execVal})
	if err != nil {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, err
	}
	resFn := vm.arena.ArrayGet(stateOff, 0)
	rejFn := vm.arena.ArrayGet(stateOff, 1)
	if !vm.isCallable(resFn) || !vm.isCallable(rejFn) {
		return value.Undefined(), value.Undefined(), value.Undefined(), -1, vm.throwNewError("TypeError", "Promise resolve or reject function is not callable")
	}
	return pv, resFn, rejFn, -1, nil
}

func (vm *VM) makeCombElemFunc(stateVal value.Value, idx uint32, mode int32, gateOff uint32) (value.Value, error) {
	uS := vm.pinVal(&stateVal)
	defer uS()
	uG := vm.pinOff(&gateOff)
	defer uG()
	fnOff, err := vm.newNativeObjectLen("", vm.combElemNativeID, 1)
	if err != nil {
		return value.Undefined(), err
	}
	uF := vm.pinOff(&fnOff)
	defer uF()
	if err := vm.objectSetName(fnOff, "\x00cs", stateVal); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, "\x00ci", value.Int32(int32(idx))); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, "\x00ck", value.Int32(mode)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, "\x00cd", value.InternalRef(gateOff)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(fnOff), nil
}

func (vm *VM) promiseCombinatorCall(thisVal value.Value, args []value.Value, kind reactionKind) (value.Value, error) {
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	var iterable value.Value = value.Undefined()
	if len(args) > 0 {
		iterable = args[0]
	}
	uIterArg := vm.pinVal(&iterable)
	defer uIterArg()

	// Step 1-2: Let promiseCapability be ? NewPromiseCapability(C).
	pVal, capResolve, capReject, pid, err := vm.newPromiseCapability(thisVal)
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()
	uRes := vm.pinVal(&capResolve)
	defer uRes()
	uRej := vm.pinVal(&capReject)
	defer uRej()

	ifAbruptReject := func(e error) (value.Value, error) {
		if isFatalVMError(e) {
			return value.Undefined(), e
		}
		var sig jsThrowSignal
		if errors.As(e, &sig) {
			if pid >= 0 {
				vm.rejectPromise(pid, sig.val)
				return pVal, nil
			}
			if _, rejErr := vm.callValue(capReject, value.Undefined(), []value.Value{sig.val}); rejErr != nil {
				return value.Undefined(), rejErr
			}
			return pVal, nil
		}
		return value.Undefined(), e
	}

	// Step 3-4: Let promiseResolve be Completion(GetPromiseResolve(C)); IfAbruptRejectPromise.
	promiseResolve, err := vm.getProp(thisVal, "resolve")
	if err != nil {
		return ifAbruptReject(err)
	}
	if !vm.isCallable(promiseResolve) {
		return ifAbruptReject(vm.throwNewError("TypeError", "Promise resolve is not a function"))
	}
	uPR := vm.pinVal(&promiseResolve)
	defer uPR()

	// Step 5-6: Let iteratorRecord be Completion(GetIterator(iterable, sync)); IfAbruptRejectPromise.
	it, err := vm.createIterator(iterable)
	if err != nil {
		return ifAbruptReject(err)
	}
	uIt := vm.pinVal(&it)
	defer uIt()
	nextFn, err := vm.getIteratorDirect(it)
	if err != nil {
		return ifAbruptReject(err)
	}
	uNext := vm.pinVal(&nextFn)
	defer uNext()

	closeAndReject := func(e error) (value.Value, error) {
		if isFatalVMError(e) {
			return value.Undefined(), e
		}
		var sig jsThrowSignal
		if errors.As(e, &sig) {
			uErrVal := vm.pinVal(&sig.val)
			vm.iterCloseBestEffort(it)
			uErrVal()
			return ifAbruptReject(sig)
		}
		vm.iterCloseBestEffort(it)
		return ifAbruptReject(e)
	}

	// Determine if we can use the fast snapshot-safe promiseCombinator reaction path:
	// built-in Promise ctor, built-in Promise.resolve, and unmodified Promise.prototype.then.
	fastMode := false
	if pid >= 0 && vm.isBuiltinPromiseResolve(promiseResolve) {
		if protoThen, ok := vm.objectGetName(vm.getWellKnown(wkPromiseProto), "then"); ok && vm.isBuiltinPromiseThen(protoThen) {
			fastMode = true
		}
	}

	// Shared state for element callbacks (all, allSettled, any).
	var resultsArrVal value.Value = value.Undefined()
	var stateVal value.Value = value.Undefined()
	var fastComb *promiseCombinator
	if kind != reactRace {
		resOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		resultsArrVal = value.ObjectRef(resOff)
		uRA := vm.pinVal(&resultsArrVal)
		defer uRA()

		if fastMode {
			fastComb = &promiseCombinator{
				targetPID:     pid,
				resultsArrOff: resultsArrVal.RefOffset(),
				remaining:     1,
			}
		} else {
			stateOff, err := vm.allocArray(4)
			if err != nil {
				return value.Undefined(), err
			}
			uSO := vm.pinOff(&stateOff)
			if _, err := vm.arrayPush(stateOff, resultsArrVal); err != nil {
				uSO()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(stateOff, capResolve); err != nil {
				uSO()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(stateOff, capReject); err != nil {
				uSO()
				return value.Undefined(), err
			}
			// remainingElementsCount starts at 1 per ES262.
			if _, err := vm.arrayPush(stateOff, value.Int32(1)); err != nil {
				uSO()
				return value.Undefined(), err
			}
			stateVal = value.ObjectRef(stateOff)
			uSO()
			uSV := vm.pinVal(&stateVal)
			defer uSV()
		}
	} else if fastMode {
		fastComb = &promiseCombinator{
			targetPID:     pid,
			resultsArrOff: arena.NullOffset,
			remaining:     1,
		}
	}

	var idx uint32
	for {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		nextValue, done, err := vm.iterStepWithNext(it, nextFn)
		if err != nil {
			// Per ES262: if IteratorStepValue throws, iteratorRecord.[[Done]] = true;
			// do NOT call IteratorClose.
			return ifAbruptReject(err)
		}
		if done {
			break
		}
		uNV := vm.pinVal(&nextValue)
		if kind != reactRace {
			if _, err := vm.arrayPush(resultsArrVal.RefOffset(), value.Undefined()); err != nil {
				uNV()
				return value.Undefined(), err
			}
			if fastComb != nil {
				fastComb.resultsArrOff = resultsArrVal.RefOffset()
			}
		}
		nextPromise, err := vm.callValue(promiseResolve, thisVal, []value.Value{nextValue})
		uNV()
		if err != nil {
			return closeAndReject(err)
		}
		uNP := vm.pinVal(&nextPromise)

		if fastMode {
			if fastComb != nil && kind != reactRace {
				fastComb.resultsArrOff = resultsArrVal.RefOffset()
			}
			thenFn, err := vm.getProp(nextPromise, "then")
			if err != nil {
				uNP()
				return closeAndReject(err)
			}
			if itemPID, ok := vm.getPromiseID(nextPromise); ok && vm.isBuiltinPromiseThen(thenFn) && vm.isPromisePristine(nextPromise) {
				if kind != reactRace {
					fastComb.remaining++
					fastComb.resultsArrOff = resultsArrVal.RefOffset()
				}
				vm.attachReaction(itemPID, promiseReaction{
					kind:          kind,
					childPID:      pid,
					combinator:    fastComb,
					combinatorIdx: idx,
				})
				uNP()
				idx++
				continue
			}
			// Instance overrode own .then: bridge through a native Promise.
			if !vm.isCallable(thenFn) {
				uNP()
				vm.iterCloseBestEffort(it)
				return ifAbruptReject(vm.throwNewError("TypeError", "then is not a function"))
			}
			uTF := vm.pinVal(&thenFn)
			bridgePID, bridgeVal, err := vm.newPromise()
			if err != nil {
				uTF()
				uNP()
				return value.Undefined(), err
			}
			uBV := vm.pinVal(&bridgeVal)
			bRes, bRej, err := vm.makeResolvingFunctions(bridgePID)
			if err != nil {
				uBV()
				uTF()
				uNP()
				return value.Undefined(), err
			}
			if kind != reactRace {
				fastComb.remaining++
				fastComb.resultsArrOff = resultsArrVal.RefOffset()
			}
			vm.attachReaction(bridgePID, promiseReaction{
				kind:          kind,
				childPID:      pid,
				combinator:    fastComb,
				combinatorIdx: idx,
			})
			_, err = vm.callValue(thenFn, nextPromise, []value.Value{bRes, bRej})
			uBV()
			uTF()
			uNP()
			if err != nil {
				return closeAndReject(err)
			}
			idx++
			continue
		}

		if kind != reactRace {
			curRem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32()
			if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(curRem+1)); err != nil {
				uNP()
				return value.Undefined(), err
			}
		}

		var onFul, onRej value.Value
		switch kind {
		case reactRace:
			onFul = capResolve
			onRej = capReject
		case reactAll:
			gateOff, err := vm.allocBoxCell(value.Bool(false))
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			onFul, err = vm.makeCombElemFunc(stateVal, idx, 0, gateOff)
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			onRej = capReject
		case reactAllSettled:
			gateOff, err := vm.allocBoxCell(value.Bool(false))
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			uG := vm.pinOff(&gateOff)
			onFul, err = vm.makeCombElemFunc(stateVal, idx, 1, gateOff)
			if err != nil {
				uG()
				uNP()
				return value.Undefined(), err
			}
			uOF := vm.pinVal(&onFul)
			onRej, err = vm.makeCombElemFunc(stateVal, idx, 2, gateOff)
			uOF()
			uG()
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
		case reactAny:
			gateOff, err := vm.allocBoxCell(value.Bool(false))
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			onRej, err = vm.makeCombElemFunc(stateVal, idx, 3, gateOff)
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			onFul = capResolve
		}
		uOF := vm.pinVal(&onFul)
		uOR := vm.pinVal(&onRej)

		thenFn, err := vm.getProp(nextPromise, "then")
		if err != nil {
			uOR()
			uOF()
			uNP()
			return closeAndReject(err)
		}
		if !vm.isCallable(thenFn) {
			uOR()
			uOF()
			uNP()
			vm.iterCloseBestEffort(it)
			return ifAbruptReject(vm.throwNewError("TypeError", "then is not a function"))
		}
		_, err = vm.callValue(thenFn, nextPromise, []value.Value{onFul, onRej})
		uOR()
		uOF()
		uNP()
		if err != nil {
			return closeAndReject(err)
		}
		idx++
	}

	// Loop finished (iterator exhausted): decrement remainingElementsCount.
	if kind != reactRace {
		if fastMode {
			fastComb.resultsArrOff = resultsArrVal.RefOffset()
			fastComb.remaining--
			if fastComb.remaining == 0 && !fastComb.settled {
				fastComb.settled = true
				if kind == reactAny {
					aggErr, err := vm.newAggregateErrorObject(resultsArrVal.RefOffset(), "All promises were rejected")
					if err != nil {
						return value.Undefined(), err
					}
					vm.rejectPromise(pid, aggErr)
				} else {
					if err := vm.resolvePromise(pid, resultsArrVal); err != nil {
						return value.Undefined(), err
					}
				}
			}
		} else {
			rem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32() - 1
			if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(rem)); err != nil {
				return value.Undefined(), err
			}
			if rem == 0 {
				if kind == reactAny {
					aggErr, err := vm.newAggregateErrorObject(resultsArrVal.RefOffset(), "All promises were rejected")
					if err != nil {
						return value.Undefined(), err
					}
					if pid >= 0 {
						vm.rejectPromise(pid, aggErr)
					} else if _, err := vm.callValue(capReject, value.Undefined(), []value.Value{aggErr}); err != nil {
						return ifAbruptReject(err)
					}
				} else {
					if pid >= 0 {
						if err := vm.resolvePromise(pid, resultsArrVal); err != nil {
							return value.Undefined(), err
						}
					} else if _, err := vm.callValue(capResolve, value.Undefined(), []value.Value{resultsArrVal}); err != nil {
						return ifAbruptReject(err)
					}
				}
			}
		}
	}
	return pVal, nil
}

// createKeyedPromiseCombinatorResultObject implements CreateKeyedPromiseCombinatorResultObject(entries):
// returns a null-prototype object populated with writable/enumerable/configurable data properties
// in the exact key order recorded during PerformPromiseAllKeyed.
func (vm *VM) createKeyedPromiseCombinatorResultObject(keysArrVal, valuesArrVal value.Value) (value.Value, error) {
	uK := vm.pinVal(&keysArrVal)
	defer uK()
	uV := vm.pinVal(&valuesArrVal)
	defer uV()

	objOff, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return value.Undefined(), err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()

	n := vm.arena.ArrayLen(keysArrVal.RefOffset())
	for i := uint32(0); i < n; i++ {
		key := vm.arena.ArrayGet(keysArrVal.RefOffset(), i)
		val := vm.arena.ArrayGet(valuesArrVal.RefOffset(), i)
		uKey := vm.pinVal(&key)
		uVal := vm.pinVal(&val)
		keyAtom, err := vm.propKeyAtom(key)
		if err != nil {
			uVal()
			uKey()
			return value.Undefined(), err
		}
		err = vm.objectDefineProp(objOff, keyAtom, val, arena.PropFlagLive|arena.PropFlagWritable|arena.PropFlagEnumerable|arena.PropFlagConfigurable)
		uVal()
		uKey()
		if err != nil {
			return value.Undefined(), err
		}
	}
	return value.ObjectRef(objOff), nil
}

// promiseKeyedCombinatorCall implements Promise.allKeyed (settled == false) and
// Promise.allSettledKeyed (settled == true) per TC39 await-dictionary.
func (vm *VM) promiseKeyedCombinatorCall(thisVal value.Value, args []value.Value, settled bool) (value.Value, error) {
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	var promises value.Value = value.Undefined()
	if len(args) > 0 {
		promises = args[0]
	}
	uPromises := vm.pinVal(&promises)
	defer uPromises()

	// Step 1-2: Let promiseCapability be ? NewPromiseCapability(C).
	pVal, capResolve, capReject, pid, err := vm.newPromiseCapability(thisVal)
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()
	uRes := vm.pinVal(&capResolve)
	defer uRes()
	uRej := vm.pinVal(&capReject)
	defer uRej()

	ifAbruptReject := func(e error) (value.Value, error) {
		if isFatalVMError(e) {
			return value.Undefined(), e
		}
		var sig jsThrowSignal
		if errors.As(e, &sig) {
			if pid >= 0 {
				vm.rejectPromise(pid, sig.val)
				return pVal, nil
			}
			if _, rejErr := vm.callValue(capReject, value.Undefined(), []value.Value{sig.val}); rejErr != nil {
				return value.Undefined(), rejErr
			}
			return pVal, nil
		}
		return value.Undefined(), e
	}

	// Step 3-4: Let promiseResolve be Completion(GetPromiseResolve(C)); IfAbruptRejectPromise.
	promiseResolve, err := vm.getProp(thisVal, "resolve")
	if err != nil {
		return ifAbruptReject(err)
	}
	if !vm.isCallable(promiseResolve) {
		return ifAbruptReject(vm.throwNewError("TypeError", "Promise resolve is not a function"))
	}
	uPR := vm.pinVal(&promiseResolve)
	defer uPR()

	// Step 5: If promises is not an Object, reject capability with TypeError.
	if !promises.IsObject() {
		return ifAbruptReject(vm.throwNewError("TypeError", "Promise keyed combinator argument must be an object"))
	}

	// PerformPromiseAllKeyed:
	// Step 1: Let allKeys be ? promises.[[OwnPropertyKeys]]().
	allKeysOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	allKeysVal := value.ObjectRef(allKeysOff)
	uAK := vm.pinVal(&allKeysVal)
	defer uAK()

	rawKeys, err := vm.ownKeysList(promises)
	if err != nil {
		return ifAbruptReject(err)
	}
	savedPins := len(vm.pinnedVals)
	for i := range rawKeys {
		vm.pinnedVals = append(vm.pinnedVals, &rawKeys[i])
	}
	for i := range rawKeys {
		if _, err := vm.arrayPush(allKeysVal.RefOffset(), rawKeys[i]); err != nil {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			return value.Undefined(), err
		}
	}
	vm.pinnedVals = vm.pinnedVals[:savedPins]

	// Step 2-4: keys, values, remainingElementsCount = 1.
	keysOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	keysArrVal := value.ObjectRef(keysOff)
	uKA := vm.pinVal(&keysArrVal)
	defer uKA()

	valuesOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	valuesArrVal := value.ObjectRef(valuesOff)
	uVA := vm.pinVal(&valuesArrVal)
	defer uVA()

	stateOff, err := vm.allocArray(5)
	if err != nil {
		return value.Undefined(), err
	}
	uSO := vm.pinOff(&stateOff)
	if _, err := vm.arrayPush(stateOff, valuesArrVal); err != nil {
		uSO()
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateOff, capResolve); err != nil {
		uSO()
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateOff, capReject); err != nil {
		uSO()
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateOff, value.Int32(1)); err != nil {
		uSO()
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateOff, keysArrVal); err != nil {
		uSO()
		return value.Undefined(), err
	}
	stateVal := value.ObjectRef(stateOff)
	uSO()
	uSV := vm.pinVal(&stateVal)
	defer uSV()

	var idx uint32
	totalKeys := vm.arena.ArrayLen(allKeysVal.RefOffset())
	for k := uint32(0); k < totalKeys; k++ {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		key := vm.arena.ArrayGet(allKeysVal.RefOffset(), k)
		uKey := vm.pinVal(&key)

		// Step 6a: Let desc be ? promises.[[GetOwnProperty]](key).
		desc, err := vm.getOwnPropertyDescriptorObj(promises, key)
		if err != nil {
			uKey()
			return ifAbruptReject(err)
		}
		if !desc.IsObject() {
			uKey()
			continue
		}
		enumVal, ok := vm.objectGetName(desc.RefOffset(), "enumerable")
		if !ok || !vm.isTruthy(enumVal) {
			uKey()
			continue
		}

		// Step 6b.i: Let value be ? Get(promises, key).
		val, err := vm.getPropertyWithReceiver(promises, key, promises)
		if err != nil {
			uKey()
			return ifAbruptReject(err)
		}
		uVal := vm.pinVal(&val)

		// Step 6b.ii-iii: Append key to keys; append undefined to values.
		if _, err := vm.arrayPush(keysArrVal.RefOffset(), key); err != nil {
			uVal()
			uKey()
			return value.Undefined(), err
		}
		if _, err := vm.arrayPush(valuesArrVal.RefOffset(), value.Undefined()); err != nil {
			uVal()
			uKey()
			return value.Undefined(), err
		}
		uKey()

		// Step 6b.iv: Let nextPromise be ? Call(promiseResolve, constructor, « value »).
		nextPromise, err := vm.callValue(promiseResolve, thisVal, []value.Value{val})
		uVal()
		if err != nil {
			return ifAbruptReject(err)
		}
		uNP := vm.pinVal(&nextPromise)

		// Step 6b.v-viii: Create element callbacks and increment remainingElementsCount.
		gateOff, err := vm.allocBoxCell(value.Bool(false))
		if err != nil {
			uNP()
			return value.Undefined(), err
		}
		uG := vm.pinOff(&gateOff)
		var onFul, onRej value.Value
		if settled {
			onFul, err = vm.makeCombElemFunc(stateVal, idx, 5, gateOff)
			if err != nil {
				uG()
				uNP()
				return value.Undefined(), err
			}
			uOF := vm.pinVal(&onFul)
			onRej, err = vm.makeCombElemFunc(stateVal, idx, 6, gateOff)
			uOF()
			uG()
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
		} else {
			onFul, err = vm.makeCombElemFunc(stateVal, idx, 4, gateOff)
			uG()
			if err != nil {
				uNP()
				return value.Undefined(), err
			}
			onRej = capReject
		}
		uOF := vm.pinVal(&onFul)
		uOR := vm.pinVal(&onRej)

		curRem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32()
		if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(curRem+1)); err != nil {
			uOR()
			uOF()
			uNP()
			return value.Undefined(), err
		}

		// Step 6b.ix: Perform ? Invoke(nextPromise, "then", « onFulfilled, onRejected »).
		thenFn, err := vm.getProp(nextPromise, "then")
		if err != nil {
			uOR()
			uOF()
			uNP()
			return ifAbruptReject(err)
		}
		if !vm.isCallable(thenFn) {
			uOR()
			uOF()
			uNP()
			return ifAbruptReject(vm.throwNewError("TypeError", "then is not a function"))
		}
		_, err = vm.callValue(thenFn, nextPromise, []value.Value{onFul, onRej})
		uOR()
		uOF()
		uNP()
		if err != nil {
			return ifAbruptReject(err)
		}
		idx++
	}

	// Step 7-8: Decrement remainingElementsCount; if 0, build result object and resolve.
	rem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32() - 1
	if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(rem)); err != nil {
		return value.Undefined(), err
	}
	if rem == 0 {
		resObj, err := vm.createKeyedPromiseCombinatorResultObject(keysArrVal, valuesArrVal)
		if err != nil {
			return value.Undefined(), err
		}
		uRO := vm.pinVal(&resObj)
		defer uRO()
		if pid >= 0 {
			if err := vm.resolvePromise(pid, resObj); err != nil {
				return value.Undefined(), err
			}
		} else if _, err := vm.callValue(capResolve, value.Undefined(), []value.Value{resObj}); err != nil {
			return ifAbruptReject(err)
		}
	}
	return pVal, nil
}
