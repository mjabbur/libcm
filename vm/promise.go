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
)

type microtask struct {
	kind      microtaskKind
	reaction  promiseReaction
	state     promiseState
	val       value.Value
	thenable  value.Value
	thenFn    value.Value
	promiseID int32
}

// newPromise allocates a new pending JS Promise object and its backing promiseRecord.
func (vm *VM) newPromise() (int32, value.Value, error) {
	proto := vm.getWellKnown(wkPromiseProto)
	objOff, err := vm.allocObject(proto)
	if err != nil {
		return -1, value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagPromise)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	pid := int32(len(vm.promises))
	if err := vm.objectSetName(objOff, slotPromiseID, value.Int32(pid)); err != nil {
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

	// Check for non-Promise thenable object with callable .then.
	if val.IsObject() && vm.arena.CellKindOf(val.RefOffset()) == arena.KindObject {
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
		if !vm.isCallable(handler) {
			if state == promiseFulfilled {
				return vm.resolvePromise(r.childPID, val)
			}
			vm.rejectPromise(r.childPID, val)
			return nil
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
				vm.rejectPromise(r.childPID, sig.val)
				return nil
			}
			return err
		}
		return vm.resolvePromise(r.childPID, res)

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
		if state == promiseRejected {
			vm.rejectPromise(r.childPID, val)
			return nil
		}
		resObj, err := vm.makeIterResult(val, false)
		if err != nil {
			return err
		}
		vm.fulfillPromise(r.childPID, resObj)
		return nil

	case reactAsyncGenYield:
		return vm.finishAsyncGenYield(r.asyncFrameID, r.childPID, state, val)

	case reactAsyncGenDelegate:
		return vm.finishAsyncGenDelegate(r.asyncFrameID, state, val)
	}
	return nil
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
	if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) {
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
	if err := vm.setMethod(proto, "then", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
		uF := vm.pinVal(&onFul)
		defer uF()
		uR := vm.pinVal(&onRej)
		defer uR()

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
	}); err != nil {
		return err
	}

	// Promise.prototype.catch(onRejected)
	if err := vm.setMethod(proto, "catch", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(proto, "finally", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	ctorOff, err := vm.registerNative("Promise", func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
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

	if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkPromiseProto))); err != nil {
		return err
	}
	if err := vm.objectSetName(vm.getWellKnown(wkPromiseProto), "constructor", value.ObjectRef(ctorOff)); err != nil {
		return err
	}

	// Promise.resolve(value)
	if err := vm.setMethod(ctorOff, "resolve", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		val := value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		_, pVal, err := vm.promiseResolveValue(val)
		return pVal, err
	}); err != nil {
		return err
	}

	// Promise.reject(reason)
	if err := vm.setMethod(ctorOff, "reject", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		reason := value.Undefined()
		if len(args) > 0 {
			reason = args[0]
		}
		uR := vm.pinVal(&reason)
		defer uR()
		pid, pVal, err := vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(pid, reason)
		return pVal, nil
	}); err != nil {
		return err
	}

	// Promise.all(iterable)
	if err := vm.setMethod(ctorOff, "all", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(args, reactAll)
	}); err != nil {
		return err
	}

	// Promise.allSettled(iterable)
	if err := vm.setMethod(ctorOff, "allSettled", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(args, reactAllSettled)
	}); err != nil {
		return err
	}

	// Promise.race(iterable)
	if err := vm.setMethod(ctorOff, "race", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(args, reactRace)
	}); err != nil {
		return err
	}

	// Promise.any(iterable)
	if err := vm.setMethod(ctorOff, "any", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.promiseCombinatorCall(args, reactAny)
	}); err != nil {
		return err
	}

	vm.setWellKnown(wkPromiseCtor, ctorOff)
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "Promise", value.ObjectRef(ctorOff))
}

func (vm *VM) promiseCombinatorCall(args []value.Value, kind reactionKind) (value.Value, error) {
	pid, pVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	uP := vm.pinVal(&pVal)
	defer uP()

	if len(args) == 0 {
		errObj, err := vm.newErrorObject("TypeError", "undefined is not iterable")
		if err != nil {
			return value.Undefined(), err
		}
		vm.rejectPromise(pid, errObj)
		return pVal, nil
	}

	it, err := vm.createIterator(args[0])
	if err != nil {
		if isFatalVMError(err) {
			return value.Undefined(), err
		}
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			vm.rejectPromise(pid, sig.val)
			return pVal, nil
		}
		return value.Undefined(), err
	}
	uIt := vm.pinVal(&it)
	defer uIt()

	// Collect iterable items into a temporary arena array so all items stay GC-rooted.
	itemsOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uItems := vm.pinOff(&itemsOff)
	defer uItems()

	for {
		item, done, err := vm.iterNext(it)
		if err != nil {
			if isFatalVMError(err) {
				return value.Undefined(), err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				vm.rejectPromise(pid, sig.val)
				return pVal, nil
			}
			return value.Undefined(), err
		}
		if done {
			break
		}
		if _, err := vm.arrayPush(itemsOff, item); err != nil {
			return value.Undefined(), err
		}
	}

	n := vm.arena.ArrayLen(itemsOff)
	if n == 0 {
		if kind == reactRace {
			// Promise.race([]) stays pending forever.
			return pVal, nil
		}
		emptyOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		if kind == reactAny {
			aggErr, err := vm.newAggregateErrorObject(emptyOff, "All promises were rejected")
			if err != nil {
				return value.Undefined(), err
			}
			vm.rejectPromise(pid, aggErr)
			return pVal, nil
		}
		vm.fulfillPromise(pid, value.ObjectRef(emptyOff))
		return pVal, nil
	}

	resultsArrOff := arena.NullOffset
	var uRes func()
	if kind != reactRace {
		resultsArrOff, err = vm.allocArray(n)
		if err != nil {
			return value.Undefined(), err
		}
		uRes = vm.pinOff(&resultsArrOff)
		for i := uint32(0); i < n; i++ {
			if _, err := vm.arrayPush(resultsArrOff, value.Undefined()); err != nil {
				uRes()
				return value.Undefined(), err
			}
		}
	}

	var comb *promiseCombinator
	for i := uint32(0); i < n; i++ {
		item := vm.arena.ArrayGet(itemsOff, i)
		itemPID, _, err := vm.promiseResolveValue(item)
		if err != nil {
			if uRes != nil {
				uRes()
			}
			return value.Undefined(), err
		}
		if comb == nil {
			comb = &promiseCombinator{
				targetPID:     pid,
				resultsArrOff: resultsArrOff,
				remaining:     int(n),
			}
		}
		vm.attachReaction(itemPID, promiseReaction{
			kind:          kind,
			childPID:      pid,
			combinator:    comb,
			combinatorIdx: i,
		})
		if uRes != nil {
			uRes()
			uRes = nil
		}
	}
	return pVal, nil
}
