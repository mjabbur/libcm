package vm

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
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
	reactDisposeResources
)

type promiseCombinator struct {
	nextFree      *promiseCombinator // non-nil only on VM-local free list
	gcRemapEpoch  uint64
	targetPID     int32
	resultsArrOff uint32 // KindArray in arena
	remaining     int
	refs          int
	settled       bool
	pooled        bool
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
	nextFree         *promiseRecord // non-nil only on the VM-local free list
	id               int32
	objOff           uint32 // KindObject in arena (rooted while pending)
	state            promiseState
	handled          bool
	reported         bool // true once reported at a microtask checkpoint (preserved across snapshots)
	hasFirstReaction bool
	gcPinned         bool // transient mark during collectGC sweep
	result           value.Value
	firstReaction    promiseReaction
	reactions        []promiseReaction
}

type microtaskKind uint8

const (
	mtReaction microtaskKind = iota
	mtThenable
	mtImportDynamic
)

type microtask struct {
	kind        microtaskKind
	reaction    promiseReaction
	state       promiseState
	val         value.Value
	thenable    value.Value
	thenFn      value.Value
	promiseID   int32
	specStr     string
	referrer    string
	importPhase compiler.ImportPhase
	importAttrs []compiler.ImportAttribute
}

// Record the hard resource failure without panicking from settlement (which
// also runs across host and async boundaries). Execution checkpoints propagate
// it as ErrOOM, never as a guest rejection.
func (vm *VM) failPromiseBudget() {
	vm.promiseOOM = true
	vm.clearUnitCache()
}

func (vm *VM) promiseBudgetError() error {
	if vm.promiseOOM {
		return libcm.ErrOutOfMemory
	}
	return nil
}

func (vm *VM) enqueueReactionMicrotask(r promiseReaction, state promiseState, val value.Value) {
	if vm.promiseOOM {
		return
	}
	limit := int(uint64(vm.memoryBudget()) / (2 * uint64(unsafe.Sizeof(microtask{}))))
	if len(vm.microtasks) >= limit {
		if vm.microtaskHead > 0 {
			n := copy(vm.microtasks, vm.microtasks[vm.microtaskHead:])
			clear(vm.microtasks[n:])
			vm.microtasks = vm.microtasks[:n]
			vm.microtaskHead = 0
		}
		if len(vm.microtasks) >= limit {
			vm.failPromiseBudget()
			return
		}
	}
	n := len(vm.microtasks)
	if n == cap(vm.microtasks) {
		grown := make([]microtask, n, min(limit, max(8, 2*cap(vm.microtasks))))
		copy(grown, vm.microtasks)
		vm.microtasks = grown
	}
	vm.microtasks = vm.microtasks[:n+1]
	dst := &vm.microtasks[n]
	dst.kind = mtReaction
	dst.reaction = r
	dst.state = state
	dst.val = val
}

func (vm *VM) enqueueMicrotask(mt microtask) {
	if vm.promiseOOM {
		return
	}
	limit := int(uint64(vm.memoryBudget()) / (2 * uint64(unsafe.Sizeof(mt))))
	if len(vm.microtasks) >= limit {
		if vm.microtaskHead > 0 {
			n := copy(vm.microtasks, vm.microtasks[vm.microtaskHead:])
			clear(vm.microtasks[n:])
			vm.microtasks = vm.microtasks[:n]
			vm.microtaskHead = 0
		}
		if len(vm.microtasks) >= limit {
			vm.failPromiseBudget()
			return
		}
	}
	if len(vm.microtasks) == cap(vm.microtasks) {
		grown := make([]microtask, len(vm.microtasks), min(limit, max(8, 2*cap(vm.microtasks))))
		copy(grown, vm.microtasks)
		vm.microtasks = grown
	}
	vm.microtasks = append(vm.microtasks, mt)
}

func (vm *VM) hasPendingMicrotasks() bool {
	return vm.microtaskHead < len(vm.microtasks)
}

func (vm *VM) resetMicrotasks() {
	if vm.microtaskHead < len(vm.microtasks) {
		clear(vm.microtasks[vm.microtaskHead:])
	}
	vm.microtasks = vm.microtasks[:0]
	vm.microtaskHead = 0
}

// Promise records, not IDs, are recyclable. Chunk growth keeps record pointers
// stable while reactions and GC may still be using them.
func (vm *VM) allocPromiseRecord() *promiseRecord {
	if vm.freePromiseRecords == nil {
		chunk := new([32]promiseRecord)
		for i := range chunk {
			vm.recyclePromiseRecord(&chunk[i])
		}
	}
	pr := vm.freePromiseRecords
	vm.freePromiseRecords = pr.nextFree
	vm.freePromiseRecordCount--
	pr.nextFree = nil
	return pr
}

const retainedPromiseRecords = 512
const retainedCombinators = 64

func (vm *VM) allocPromiseCombinator(targetPID int32, resultsArrOff uint32, remaining int) *promiseCombinator {
	if vm.freeCombinators == nil {
		chunk := new([16]promiseCombinator)
		for i := range chunk {
			c := &chunk[i]
			c.nextFree = vm.freeCombinators
			vm.freeCombinators = c
			vm.freeCombinatorCount++
		}
	}
	c := vm.freeCombinators
	vm.freeCombinators = c.nextFree
	vm.freeCombinatorCount--
	*c = promiseCombinator{
		targetPID:     targetPID,
		resultsArrOff: resultsArrOff,
		remaining:     remaining,
		refs:          1,
		pooled:        true,
	}
	return c
}

func (vm *VM) retainCombinator(c *promiseCombinator) {
	if c != nil && c.pooled {
		c.refs++
	}
}

func (vm *VM) releaseCombinator(c *promiseCombinator) {
	if c == nil || !c.pooled {
		return
	}
	c.refs--
	if c.refs != 0 {
		return
	}
	if vm.freeCombinatorCount >= retainedCombinators {
		*c = promiseCombinator{}
		return
	}
	vm.freeCombinatorCount++
	*c = promiseCombinator{nextFree: vm.freeCombinators}
	vm.freeCombinators = c
}

// Within a running VM, retain as many records as the live-record budget
// allows so the pool can cover the interval between arena collections. A
// base reset drops the pool if it outgrew the small warm-reset allowance.
func (vm *VM) recyclePromiseRecord(pr *promiseRecord) {
	vm.releaseReactions(pr)
	if vm.freePromiseRecordCount >= vm.maxLivePromises() {
		*pr = promiseRecord{}
		return
	}
	vm.freePromiseRecordCount++
	*pr = promiseRecord{nextFree: vm.freePromiseRecords}
	vm.freePromiseRecords = pr
}

// Drop whole generations at reset/restore: a free-list pointer into a
// restored record slice would keep its entire backing array alive.
func (vm *VM) discardPromiseRecords() {
	vm.promises = nil
	vm.freePromiseRecords = nil
	vm.freePromiseRecordCount = 0
	vm.freeCombinators = nil
	vm.freeCombinatorCount = 0
	vm.reactionSlots = 0
}

func (vm *VM) resetPromiseRecords() {
	// A record from snapshot restore can point into a single large generation.
	// Avoid retaining any part of such a generation through the freelist.
	if vm.restoredFromSnapshot || vm.freePromiseRecordCount > retainedPromiseRecords {
		vm.freePromiseRecords = nil
		vm.freePromiseRecordCount = 0
	} else if len(vm.promises) <= retainedPromiseRecords {
		for _, pr := range vm.promises {
			if vm.freePromiseRecordCount >= retainedPromiseRecords {
				break
			}
			vm.recyclePromiseRecord(pr)
		}
	}
	if vm.restoredFromSnapshot || vm.freeCombinatorCount > retainedCombinators {
		vm.freeCombinators = nil
		vm.freeCombinatorCount = 0
	}
	vm.promises = resetBuffer(vm.promises, retainedPromiseRecords)
	vm.reactionSlots = 0
}

func (vm *VM) clearPromiseRecords() {
	for _, pr := range vm.promises {
		vm.recyclePromiseRecord(pr)
	}
	clear(vm.promises)
	vm.promises = vm.promises[:0]
}

func (vm *VM) addPromiseRecord(pr *promiseRecord) {
	vm.promises = append(vm.promises, pr)
	vm.nextPromiseID++
}

// promiseAt uses the dense suffix of recently allocated records in O(1).
// After GC leaves a gap, older IDs can still be found in the ordered live
// table without retaining any entries proportional to the PID high-water mark.
func (vm *VM) promiseAt(pid int32) *promiseRecord {
	ps := vm.promises
	if pid >= 0 && len(ps) != 0 {
		idx := len(ps) - 1 - int(ps[len(ps)-1].id-pid)
		if uint(idx) < uint(len(ps)) && ps[idx].id == pid {
			return ps[idx]
		}
		return searchPromiseRecord(ps, pid)
	}
	return nil
}

//go:noinline
func searchPromiseRecord(ps []*promiseRecord, pid int32) *promiseRecord {
	lo, hi := 0, len(ps)
	for lo < hi {
		mid := lo + (hi-lo)/2
		pr := ps[mid]
		if pr.id == pid {
			return pr
		}
		if pr.id < pid {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return nil
}

func (vm *VM) maxLivePromises() int {
	return livePromiseLimit(vm.memoryBudget())
}

func livePromiseLimit(memoryBudget uint32) int {
	return max(64, int(memoryBudget/256))
}

func (vm *VM) isPromiseReclaimable(pr *promiseRecord) bool {
	return pr.objOff == arena.NullOffset &&
		pr.state != promisePending &&
		pr.id != vm.topPromiseID &&
		!pr.hasFirstReaction &&
		len(pr.reactions) == 0 &&
		!(pr.state == promiseRejected && !pr.handled && !pr.reported)
}

// newPromise allocates a new pending JS Promise object and its backing promiseRecord.
func (vm *VM) newPromise() (int32, value.Value, error) {
	return vm.newPromiseWithState(promisePending, value.Undefined())
}

// newFulfilledPromise allocates an already-fulfilled JS Promise object and record in one pass.
func (vm *VM) newFulfilledPromise(val value.Value) (int32, value.Value, error) {
	if !val.IsRef() {
		return vm.newPromiseWithState(promiseFulfilled, val)
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, val)
	pid, pVal, err := vm.newPromiseWithState(promiseFulfilled, val)
	if err == nil {
		if pr := vm.promiseAt(pid); pr != nil {
			pr.result = vm.pinVals[pv]
		}
	}
	vm.pinVals = vm.pinVals[:pv]
	return pid, pVal, err
}

func (vm *VM) cachedPromiseCtor() uint32 {
	if vm.hot != nil && (vm.hot.methodProtoGC == vm.gcEpoch || vm.ensureMethodProtosWatched(vm.gcEpoch)) {
		return vm.hot.methodProtos[9]
	}
	return vm.getWellKnown(wkPromiseCtor)
}

func (vm *VM) cachedPromiseProto() uint32 {
	if vm.hot != nil && (vm.hot.methodProtoGC == vm.gcEpoch || vm.ensureMethodProtosWatched(vm.gcEpoch)) {
		return vm.hot.methodProtos[8]
	}
	return vm.getWellKnown(wkPromiseProto)
}

func (vm *VM) newPromiseWithState(state promiseState, result value.Value) (int32, value.Value, error) {
	maxPromises := vm.maxLivePromises()
	if len(vm.promises) >= maxPromises {
		if err := vm.collectGC(); err != nil {
			return -1, value.Undefined(), err
		}
		if len(vm.promises) >= maxPromises {
			return -1, value.Undefined(), libcm.ErrOutOfMemory
		}
	}
	if vm.nextPromiseID == math.MaxInt32 {
		return -1, value.Undefined(), libcm.ErrOutOfMemory
	}
	pid := vm.nextPromiseID
	proto := vm.cachedPromiseProto()
	objOff, err := vm.allocObjectWithSinglePropFlags(proto, 2, vm.atoms.slotPromiseID, value.Int32(pid), arena.PropFlagDefault, objFlagPromise)
	if err != nil {
		return -1, value.Undefined(), err
	}
	if err := vm.chargeFuel(1); err != nil {
		return -1, value.Undefined(), err
	}
	pr := vm.allocPromiseRecord()
	*pr = promiseRecord{
		id:     pid,
		objOff: objOff,
		state:  state,
		result: result,
	}
	vm.addPromiseRecord(pr)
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
	pidVal, ok := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotPromiseID)
	if !ok || !pidVal.IsInt32() {
		pidVal, ok = vm.arena.ObjectGet(off, vm.atoms.slotPromiseID)
		if !ok || !pidVal.IsInt32() {
			return -1, false
		}
	}
	pid := pidVal.AsInt32()
	if pr := vm.promiseAt(pid); pr == nil || pr.objOff != off {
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
	pr := vm.promiseAt(pid)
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

	resolveOff, err := vm.newNativeObjectLen("", vm.resolveNativeID, 1)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uRes := vm.pinOff(&resolveOff)
	defer uRes()
	if err := vm.objectSetName(resolveOff, slotPromiseID, value.Int32(pid)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if pr := vm.promiseAt(pid); pr != nil && pr.objOff != arena.NullOffset {
		if err := vm.objectSetName(resolveOff, slotPromiseObj, value.ObjectRef(pr.objOff)); err != nil {
			return value.Undefined(), value.Undefined(), err
		}
	}
	if err := vm.objectSetName(resolveOff, slotAlreadyResolved, value.InternalRef(gateOff)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}

	rejectOff, err := vm.newNativeObjectLen("", vm.rejectNativeID, 1)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uRej := vm.pinOff(&rejectOff)
	defer uRej()
	if err := vm.objectSetName(rejectOff, slotPromiseID, value.Int32(pid)); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if pr := vm.promiseAt(pid); pr != nil && pr.objOff != arena.NullOffset {
		if err := vm.objectSetName(rejectOff, slotPromiseObj, value.ObjectRef(pr.objOff)); err != nil {
			return value.Undefined(), value.Undefined(), err
		}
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
	pr := vm.promiseAt(pid)
	if pr == nil {
		return nil
	}
	if pObj, ok := vm.objectGetName(calleeOff, slotPromiseObj); ok && pObj.IsObject() {
		if pr.objOff != pObj.RefOffset() {
			return nil
		}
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
	return vm.promiseBudgetError()
}

// invokePromiseInternalNative handles fixed-ID promise helper functions whose state
// lives in the arena/promise table rather than Go closures, ensuring snapshot portability.
const (
	combElemGateSlot    = "\x00cd"
	slotFinallyMode     = "\x00fm"
	slotFinallyCtor     = "\x00fc"
	slotFinallyHandler  = "\x00ff"
	slotFinallyValue    = "\x00fv"
	slotCapabilityState = "\x00cs"
	slotCombinatorIndex = "\x00ci"
	slotCombinatorMode  = "\x00ck"
)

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
		if modeVal, ok := vm.objectGetName(calleeOff, slotFinallyMode); ok && modeVal.IsInt32() {
			switch modeVal.AsInt32() {
			case 1, 2:
				isCatch := modeVal.AsInt32() == 2
				arg0 := value.Undefined()
				if len(args) > 0 {
					arg0 = args[0]
				}
				cVal, _ := vm.objectGetName(calleeOff, slotFinallyCtor)
				onFin, _ := vm.objectGetName(calleeOff, slotFinallyHandler)
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, arg0, cVal, onFin)
				defer vm.popPinVals(pv)
				res, err := vm.callValue(onFin, value.Undefined(), nil)
				if err != nil {
					return value.Undefined(), true, err
				}
				cVal = vm.pinVals[pv+1]
				vm.pinVals = append(vm.pinVals, res)
				pVal, err := vm.promiseResolveSlow(cVal, res)
				if err != nil {
					return value.Undefined(), true, err
				}
				vm.pinVals = append(vm.pinVals, pVal)
				thunkMode := int32(3)
				if isCatch {
					thunkMode = 4
				}
				thunkOff, err := vm.newNativeObjectLen("", vm.finallyPassNativeID, 0)
				if err != nil {
					return value.Undefined(), true, err
				}
				po := len(vm.pinOffs)
				vm.pinOffs = append(vm.pinOffs, thunkOff)
				if err := vm.objectSetName(vm.pinOffs[po], slotFinallyMode, value.Int32(thunkMode)); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(vm.pinOffs[po], slotFinallyValue, vm.pinVals[pv]); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				thunkVal := value.ObjectRef(vm.pinOffs[po])
				vm.pinOffs = vm.pinOffs[:po]
				vm.pinVals = append(vm.pinVals, thunkVal)
				thenAtom, err := vm.internString("then")
				if err != nil {
					return value.Undefined(), true, err
				}
				pVal = vm.pinVals[pv+4]
				thunkVal = vm.pinVals[pv+5]
				thenFn, err := vm.getPropertyAtom(pVal, thenAtom)
				if err != nil {
					return value.Undefined(), true, err
				}
				if !vm.isCallable(thenFn) {
					return value.Undefined(), true, vm.throwNewError("TypeError", "Promise.prototype.finally: then is not a function")
				}
				pVal = vm.pinVals[pv+4]
				thunkVal = vm.pinVals[pv+5]
				out, err := vm.callValue(thenFn, pVal, []value.Value{thunkVal})
				return out, true, err
			case 3:
				fv, _ := vm.objectGetName(calleeOff, slotFinallyValue)
				return fv, true, nil
			case 4:
				fv, _ := vm.objectGetName(calleeOff, slotFinallyValue)
				return value.Undefined(), true, jsThrowSignal{val: fv}
			}
		}
		pidVal, ok := vm.arena.ObjectGet(calleeOff, vm.atoms.slotPromiseID)
		if !ok || !pidVal.IsInt32() {
			return value.Undefined(), true, nil
		}
		boxPID := pidVal.AsInt32()
		bp := vm.promiseAt(boxPID)
		if bp == nil {
			return value.Undefined(), true, nil
		}
		if bp.state == promiseFulfilled {
			return bp.result, true, nil
		}
		return value.Undefined(), true, jsThrowSignal{val: bp.result}
	case vm.revokeProxyNativeID:
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, calleeOff)
		slotAtom, err := vm.internString(slotRevokeProxy)
		calleeOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return value.Undefined(), true, err
		}
		if pv, ok := vm.arena.ObjectGet(calleeOff, slotAtom); ok && pv.IsObject() && vm.arena.CellKindOf(pv.RefOffset()) == arena.KindProxy {
			vm.arena.RevokeProxy(pv.RefOffset())
			vm.arena.ObjectDelete(calleeOff, slotAtom)
		}
		return value.Undefined(), true, nil
	case vm.capExecNativeID:
		stateVal, ok := vm.objectGetName(calleeOff, slotCapabilityState)
		if !ok || !stateVal.IsObject() || vm.arena.CellKindOf(stateVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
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
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, stateVal, r, j)
		defer vm.popPinVals(pv)
		if err := vm.arraySet(vm.pinVals[pv].RefOffset(), 0, vm.pinVals[pv+1]); err != nil {
			return value.Undefined(), true, err
		}
		if err := vm.arraySet(vm.pinVals[pv].RefOffset(), 1, vm.pinVals[pv+2]); err != nil {
			return value.Undefined(), true, err
		}
		return value.Undefined(), true, nil
	case vm.combElemNativeID:
		gateVal, ok := vm.objectGetName(calleeOff, combElemGateSlot)
		if !ok || !gateVal.IsInternal() || !vm.arena.IsBoxCell(gateVal.RefOffset()) {
			return value.Undefined(), true, vm.throwNewError("TypeError", "invalid promise combinator gate")
		}
		if cur := vm.arena.BoxGet(gateVal.RefOffset()); cur.IsBool() && cur.AsBool() {
			return value.Undefined(), true, nil
		}
		vm.arena.BoxSet(gateVal.RefOffset(), value.Bool(true))
		stateVal, ok := vm.objectGetName(calleeOff, slotCapabilityState)
		if !ok || !stateVal.IsObject() || vm.arena.CellKindOf(stateVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, fmt.Errorf("%w: invalid promise combinator state", libcm.ErrSnapshotCorrupt)
		}
		idxVal, ok := vm.objectGetName(calleeOff, slotCombinatorIndex)
		if !ok || !idxVal.IsInt32() || idxVal.AsInt32() < 0 {
			return value.Undefined(), true, fmt.Errorf("%w: invalid promise combinator index", libcm.ErrSnapshotCorrupt)
		}
		modeVal, ok := vm.objectGetName(calleeOff, slotCombinatorMode)
		if !ok || !modeVal.IsInt32() || modeVal.AsInt32() < 0 || modeVal.AsInt32() > 6 {
			return value.Undefined(), true, fmt.Errorf("%w: invalid promise combinator mode", libcm.ErrSnapshotCorrupt)
		}
		idx := uint32(idxVal.AsInt32())
		mode := modeVal.AsInt32()
		minStateLen := uint32(4)
		if mode == 4 || mode == 5 || mode == 6 {
			minStateLen = 5
		}
		if vm.arena.ArrayLen(stateVal.RefOffset()) < minStateLen {
			return value.Undefined(), true, fmt.Errorf("%w: truncated promise combinator state", libcm.ErrSnapshotCorrupt)
		}
		arg0 := value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		resArrVal := vm.arena.ArrayGet(stateVal.RefOffset(), 0)
		if !resArrVal.IsObject() || vm.arena.CellKindOf(resArrVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, fmt.Errorf("%w: invalid promise combinator results array", libcm.ErrSnapshotCorrupt)
		}
		if remVal := vm.arena.ArrayGet(stateVal.RefOffset(), 3); !remVal.IsInt32() || remVal.AsInt32() <= 0 {
			return value.Undefined(), true, fmt.Errorf("%w: invalid promise combinator remaining count", libcm.ErrSnapshotCorrupt)
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, stateVal, arg0, resArrVal)
		defer vm.popPinVals(pv)
		if mode == 1 || mode == 2 || mode == 5 || mode == 6 {
			objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), true, err
			}
			po := len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, objOff)
			if mode == 1 || mode == 5 {
				sOff, err := vm.internString("fulfilled")
				if err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(vm.pinOffs[po], "status", value.StringRef(sOff)); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(vm.pinOffs[po], "value", vm.pinVals[pv+1]); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
			} else {
				sOff, err := vm.internString("rejected")
				if err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(vm.pinOffs[po], "status", value.StringRef(sOff)); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
				if err := vm.objectSetName(vm.pinOffs[po], "reason", vm.pinVals[pv+1]); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), true, err
				}
			}
			err = vm.arraySet(vm.pinVals[pv+2].RefOffset(), idx, value.ObjectRef(vm.pinOffs[po]))
			vm.pinOffs = vm.pinOffs[:po]
			if err != nil {
				return value.Undefined(), true, err
			}
		} else {
			if err := vm.arraySet(vm.pinVals[pv+2].RefOffset(), idx, vm.pinVals[pv+1]); err != nil {
				return value.Undefined(), true, err
			}
		}

		stateVal = vm.pinVals[pv]
		resArrVal = vm.pinVals[pv+2]
		rem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32() - 1
		if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(rem)); err != nil {
			return value.Undefined(), true, err
		}
		stateVal = vm.pinVals[pv]
		resArrVal = vm.pinVals[pv+2]
		if rem == 0 {
			if mode == 3 {
				aggErr, err := vm.newAggregateErrorObject(resArrVal.RefOffset(), "All promises were rejected")
				if err != nil {
					return value.Undefined(), true, err
				}
				stateVal = vm.pinVals[pv]
				capRej := vm.arena.ArrayGet(stateVal.RefOffset(), 2)
				_, err = vm.callValue1(capRej, value.Undefined(), aggErr)
				return value.Undefined(), true, err
			}
			if mode == 4 || mode == 5 || mode == 6 {
				keysArrVal := vm.arena.ArrayGet(stateVal.RefOffset(), 4)
				resObj, err := vm.createKeyedPromiseCombinatorResultObject(keysArrVal, resArrVal)
				if err != nil {
					return value.Undefined(), true, err
				}
				vm.pinVals = append(vm.pinVals, resObj)
				stateVal = vm.pinVals[pv]
				capRes := vm.arena.ArrayGet(stateVal.RefOffset(), 1)
				_, err = vm.callValue1(capRes, value.Undefined(), vm.pinVals[pv+3])
				return value.Undefined(), true, err
			}
			capRes := vm.arena.ArrayGet(stateVal.RefOffset(), 1)
			_, err := vm.callValue1(capRes, value.Undefined(), resArrVal)
			return value.Undefined(), true, err
		}
		return value.Undefined(), true, nil
	default:
		return value.Undefined(), false, nil
	}
}

// resolvePromise implements Promise Resolve Functions (ES §27.2.1.3.2).
func (vm *VM) resolvePromise(pid int32, val value.Value) error {
	pr := vm.promiseAt(pid)
	if pr == nil || pr.state != promisePending {
		return vm.promiseBudgetError()
	}
	if !val.IsObject() {
		vm.fulfillPromise(pid, val)
		return vm.promiseBudgetError()
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, val)

	// Check for self-resolution cycle before inspecting .then.
	otherPID, isProm := vm.getPromiseID(val)
	if isProm && otherPID == pid {
		errObj, err := vm.newErrorObject("TypeError", "Chaining cycle detected for promise")
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return err
		}
		vm.rejectPromise(pid, errObj)
		return vm.promiseBudgetError()
	}

	// ES §27.2.1.3.2 step 8: always read Get(resolution, "then") even for Promise instances.
	thenVal, err := vm.getProp(val, "then")
	val = vm.pinVals[pv]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		var sig jsThrowSignal
		if errors.As(err, &sig) {
			vm.rejectPromise(pid, sig.val)
			return vm.promiseBudgetError()
		}
		return err
	}
	if isProm && vm.isPromisePristine(val) {
		if otherPID2, ok := vm.getPromiseID(val); ok && vm.isBuiltinPromiseThen(thenVal) {
			vm.attachReaction(otherPID2, promiseReaction{
				kind:     reactAdopt,
				childPID: pid,
			})
			return vm.promiseBudgetError()
		}
	}
	if vm.isCallable(thenVal) {
		vm.enqueueMicrotask(microtask{
			kind:      mtThenable,
			thenable:  val,
			thenFn:    thenVal,
			promiseID: pid,
		})
		return vm.promiseBudgetError()
	}

	vm.fulfillPromise(pid, val)
	return vm.promiseBudgetError()
}

func (vm *VM) fulfillPromise(pid int32, val value.Value) {
	pr := vm.promiseAt(pid)
	if pr == nil || pr.state != promisePending {
		return
	}
	vm.releaseReactions(pr)
	pr.state = promiseFulfilled
	pr.result = val
	if pr.hasFirstReaction {
		r := pr.firstReaction
		pr.firstReaction = promiseReaction{}
		pr.hasFirstReaction = false
		vm.enqueueReactionMicrotask(r, promiseFulfilled, val)
	}
	reactions := pr.reactions
	pr.reactions = nil
	for i := range reactions {
		vm.enqueueReactionMicrotask(reactions[i], promiseFulfilled, val)
	}
}

func (vm *VM) rejectPromise(pid int32, reason value.Value) {
	pr := vm.promiseAt(pid)
	if pr == nil || pr.state != promisePending {
		return
	}
	vm.releaseReactions(pr)
	pr.state = promiseRejected
	pr.result = reason
	if !pr.handled && pr.objOff != arena.NullOffset {
		vm.pendingRejectCheck = append(vm.pendingRejectCheck, pid)
	}
	if pr.hasFirstReaction {
		r := pr.firstReaction
		pr.firstReaction = promiseReaction{}
		pr.hasFirstReaction = false
		vm.enqueueReactionMicrotask(r, promiseRejected, reason)
	}
	reactions := pr.reactions
	pr.reactions = nil
	for i := range reactions {
		vm.enqueueReactionMicrotask(reactions[i], promiseRejected, reason)
	}
}

func reactionLimit(memoryBudget uint32) int {
	return int(uint64(memoryBudget) / (2 * uint64(unsafe.Sizeof(promiseReaction{}))))
}

func (vm *VM) releaseReactions(pr *promiseRecord) {
	vm.reactionSlots -= cap(pr.reactions)
	if pr.hasFirstReaction {
		vm.reactionSlots--
	}
}

// An intrinsic race with an already settled target still observes resolve,
// iterator steps, and custom then methods. For intrinsic .then only, a reaction
// whose sole effect is a no-op can be elided, but mark the input handled.
func (vm *VM) raceTargetSettled(pid int32) bool {
	pr := vm.promiseAt(pid)
	return pr != nil && pr.state != promisePending
}

func (vm *VM) attachCombinatorReaction(pid int32, r promiseReaction) {
	if r.kind == reactRace {
		if vm.raceTargetSettled(r.childPID) {
			if in := vm.promiseAt(pid); in != nil {
				in.handled = true
			}
			return
		}
	}
	vm.attachReaction(pid, r)
}

func (vm *VM) attachReaction(pid int32, r promiseReaction) {
	if vm.promiseOOM {
		return
	}
	pr := vm.promiseAt(pid)
	if pr == nil {
		return
	}
	pr.handled = true
	if pr.state == promisePending {
		limit := reactionLimit(vm.memoryBudget())
		if !pr.hasFirstReaction {
			if vm.reactionSlots >= limit {
				vm.failPromiseBudget()
				return
			}
			vm.reactionSlots++
			pr.firstReaction = r
			pr.hasFirstReaction = true
		} else {
			if len(pr.reactions) == cap(pr.reactions) {
				oldCap := cap(pr.reactions)
				available := limit - vm.reactionSlots
				if available <= 0 {
					vm.failPromiseBudget()
					return
				}
				newCap := oldCap + min(available, max(1, oldCap))
				grown := make([]promiseReaction, len(pr.reactions), newCap)
				copy(grown, pr.reactions)
				pr.reactions = grown
				vm.reactionSlots += newCap - oldCap
			}
			pr.reactions = append(pr.reactions, r)
		}
		vm.retainCombinator(r.combinator)
		return
	}
	vm.retainCombinator(r.combinator)
	vm.enqueueReactionMicrotask(r, pr.state, pr.result)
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
	return isCallableInArena(vm.arena, v)
}

// The caller must have validated the reference when inspecting restored values.
func isCallableInArena(a *arena.Arena, v value.Value) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	k := a.CellKindOf(off)
	return k == arena.KindClosure ||
		(k == arena.KindObject && (a.CellFlagsOf(off)&objFlagNativeFn) != 0) ||
		(k == arena.KindProxy && (a.CellFlagsOf(off)&proxyFlagCallable) != 0)
}

// DrainFinalizers runs any pending FinalizationRegistry cleanup callbacks and
// any microtasks they enqueue.
func (vm *VM) DrainFinalizers() error {
	return vm.drainMicrotasks()
}

// drainMicrotasks executes queued microtasks and pending FinalizationRegistry
// callbacks in FIFO order until both queues are empty or a fatal error occurs.
func (vm *VM) drainMicrotasks() error {
	if err := vm.promiseBudgetError(); err != nil {
		return err
	}
	for vm.microtaskHead < len(vm.microtasks) || vm.arena.HasFinalizers() {
		if vm.interrupted.Load() {
			return vm.interruptErr()
		}
		if vm.microtaskHead < len(vm.microtasks) {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
			mt := vm.microtasks[vm.microtaskHead]
			vm.microtasks[vm.microtaskHead] = microtask{}
			vm.microtaskHead++
			if vm.microtaskHead == len(vm.microtasks) {
				vm.microtasks = vm.microtasks[:0]
				vm.microtaskHead = 0
			} else if vm.microtaskHead >= 256 && vm.microtaskHead*2 >= len(vm.microtasks) {
				n := copy(vm.microtasks, vm.microtasks[vm.microtaskHead:])
				clear(vm.microtasks[n:])
				vm.microtasks = vm.microtasks[:n]
				vm.microtaskHead = 0
			}

			if err := vm.executeMicrotask(&mt); err != nil {
				return err
			}
			continue
		}
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		fe := vm.arena.PopFinalizer()

		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, fe.Callback, fe.HeldValue)
		_, err := vm.callValue1(fe.Callback, value.Undefined(), fe.HeldValue)
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			var es exitSignal
			if errors.As(err, &es) || errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrInterrupted) {
				return err
			}
			var sig jsThrowSignal
			if !errors.As(err, &sig) {
				return err
			}
		}
	}
	vm.checkUnhandledRejections()
	return vm.promiseBudgetError()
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
		if pid == vm.topPromiseID {
			continue
		}
		pr := vm.promiseAt(pid)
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

func (vm *VM) executeMicrotask(mt *microtask) error {
	if mt.kind == mtReaction {
		return vm.executeReaction(&mt.reaction, mt.state, mt.val)
	}
	switch mt.kind {
	case mtThenable:
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, mt.thenable, mt.thenFn, value.Undefined(), value.Undefined())
		defer vm.popPinVals(pv)
		resFn, rejFn, err := vm.makeResolvingFunctions(mt.promiseID)
		if err != nil {
			return err
		}
		vm.pinVals[pv+2] = resFn
		vm.pinVals[pv+3] = rejFn
		thenable := vm.pinVals[pv]
		thenFn := vm.pinVals[pv+1]
		var callArgs [2]value.Value
		callArgs[0] = resFn
		callArgs[1] = rejFn
		_, err = vm.callValue(thenFn, thenable, callArgs[:])
		if err != nil {
			if isFatalVMError(err) {
				return err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				// Per ECMAScript §27.2.2.2, route abrupt then() completion through
				// the same resolving-function pair so throws after resolve/reject are ignored.
				_ = vm.invokeResolvingFunc(vm.pinVals[pv+3].RefOffset(), false, sig.val)
				return nil
			}
			return err
		}
		return nil

	case mtImportDynamic:
		switch mt.importPhase {
		case compiler.ImportPhaseDefer:
			return vm.finishImportDefer(mt.promiseID, mt.specStr, mt.referrer, mt.importAttrs)
		case compiler.ImportPhaseSource:
			return vm.finishImportSource(mt.promiseID, mt.specStr, mt.referrer, mt.importAttrs)
		default:
			return vm.finishImportDynamic(mt.promiseID, mt.specStr, mt.referrer, mt.importAttrs)
		}
	}
	return nil
}

func (vm *VM) settleThenReaction(childPID int32, capPair value.Value, isFul bool, v value.Value) error {
	if capPair.IsObject() && vm.arena.CellKindOf(capPair.RefOffset()) == arena.KindArray {
		idx := uint32(1)
		if isFul {
			idx = 0
		}
		fn := vm.arena.ArrayGet(capPair.RefOffset(), idx)
		if vm.isCallable(fn) {
			_, callErr := vm.callValue1(fn, value.Undefined(), v)
			return callErr
		}
		return nil
	}
	if isFul {
		return vm.resolvePromise(childPID, v)
	}
	vm.rejectPromise(childPID, v)
	return nil
}

func (vm *VM) executeReaction(r *promiseReaction, state promiseState, val value.Value) error {
	switch r.kind {
	case reactDisposeResources:
		return vm.continueDisposeResources(*r, state, val)

	case reactAdopt:
		if state == promiseFulfilled {
			return vm.resolvePromise(r.childPID, val)
		}
		vm.rejectPromise(r.childPID, val)
		return nil

	case reactAsyncResume:
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err := vm.resumeAsyncFrame(r.asyncFrameID, state, val)
			vm.pinVals = vm.pinVals[:pv]
			return err
		}
		return vm.resumeAsyncFrame(r.asyncFrameID, state, val)

	case reactThen:
		var handler value.Value
		if state == promiseFulfilled {
			handler = r.onFulfilled
		} else {
			handler = r.onRejected
		}
		capPair := r.onFinally
		if !vm.isCallable(handler) {
			return vm.settleThenReaction(r.childPID, capPair, state == promiseFulfilled, val)
		}
		var pv int
		hasCap := capPair.IsRef()
		if hasCap {
			pv = len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, capPair)
		}
		res, err := vm.callValue1(handler, value.Undefined(), val)
		if hasCap {
			capPair = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
		}
		if err != nil {
			if isFatalVMError(err) {
				return err
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return vm.settleThenReaction(r.childPID, capPair, false, sig.val)
			}
			return err
		}
		return vm.settleThenReaction(r.childPID, capPair, true, res)

	case reactFinally:
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		if !vm.isCallable(r.onFinally) {
			vm.pinVals = vm.pinVals[:pv]
			if state == promiseFulfilled {
				return vm.resolvePromise(r.childPID, val)
			}
			vm.rejectPromise(r.childPID, val)
			return nil
		}
		finRes, err := vm.callValue(r.onFinally, value.Undefined(), nil)
		val = vm.pinVals[pv]
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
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
		vm.pinVals = append(vm.pinVals, finRes)
		finPID, _, err := vm.promiseResolveValue(finRes)
		val = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return err
		}
		// After finPID settles: if finPID rejects, reject child with that reason;
		// if finPID fulfills, propagate original state and val.
		return vm.attachFinallyContinuation(finPID, r.childPID, state, val)

	case reactAll:
		c := r.combinator
		if c.settled {
			vm.releaseCombinator(c)
			return nil
		}
		if state == promiseRejected {
			c.settled = true
			targetPID := c.targetPID
			vm.releaseCombinator(c)
			vm.rejectPromise(targetPID, val)
			return nil
		}
		arrOff := c.resultsArrOff
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		err := vm.arraySet(arrOff, r.combinatorIdx, val)
		arrOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			vm.releaseCombinator(c)
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		done := c.remaining == 0
		targetPID := c.targetPID
		if done {
			c.settled = true
		}
		vm.releaseCombinator(c)
		if done {
			if vm.arrayHasNoThen(arrOff) {
				vm.fulfillPromise(targetPID, value.ObjectRef(arrOff))
				return vm.promiseBudgetError()
			}
			return vm.resolvePromise(targetPID, value.ObjectRef(arrOff))
		}
		return nil

	case reactAllSettled:
		c := r.combinator
		if c.settled {
			vm.releaseCombinator(c)
			return nil
		}
		arrOff := c.resultsArrOff
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		vm.pinVals = append(vm.pinVals, val)
		objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			vm.pinOffs = vm.pinOffs[:po]
			vm.releaseCombinator(c)
			return err
		}
		vm.pinOffs = append(vm.pinOffs, objOff)
		if state == promiseFulfilled {
			sOff, err := vm.internString("fulfilled")
			if err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
			if err := vm.objectSetName(vm.pinOffs[po+1], "status", value.StringRef(sOff)); err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
			if err := vm.objectSetName(vm.pinOffs[po+1], "value", vm.pinVals[pv]); err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
		} else {
			sOff, err := vm.internString("rejected")
			if err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
			if err := vm.objectSetName(vm.pinOffs[po+1], "status", value.StringRef(sOff)); err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
			if err := vm.objectSetName(vm.pinOffs[po+1], "reason", vm.pinVals[pv]); err != nil {
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.releaseCombinator(c)
				return err
			}
		}
		err = vm.arraySet(vm.pinOffs[po], r.combinatorIdx, value.ObjectRef(vm.pinOffs[po+1]))
		arrOff = vm.pinOffs[po]
		vm.pinVals = vm.pinVals[:pv]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			vm.releaseCombinator(c)
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		done := c.remaining == 0
		targetPID := c.targetPID
		if done {
			c.settled = true
		}
		vm.releaseCombinator(c)
		if done {
			if vm.arrayHasNoThen(arrOff) {
				vm.fulfillPromise(targetPID, value.ObjectRef(arrOff))
				return vm.promiseBudgetError()
			}
			return vm.resolvePromise(targetPID, value.ObjectRef(arrOff))
		}
		return nil

	case reactRace:
		c := r.combinator
		if c.settled {
			vm.releaseCombinator(c)
			return nil
		}
		c.settled = true
		targetPID := c.targetPID
		vm.releaseCombinator(c)
		if state == promiseFulfilled {
			return vm.resolvePromise(targetPID, val)
		}
		vm.rejectPromise(targetPID, val)
		return nil

	case reactAny:
		c := r.combinator
		if c.settled {
			vm.releaseCombinator(c)
			return nil
		}
		if state == promiseFulfilled {
			c.settled = true
			targetPID := c.targetPID
			vm.releaseCombinator(c)
			return vm.resolvePromise(targetPID, val)
		}
		arrOff := c.resultsArrOff
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, arrOff)
		err := vm.arraySet(arrOff, r.combinatorIdx, val)
		arrOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			vm.releaseCombinator(c)
			return err
		}
		c.resultsArrOff = arrOff
		c.remaining--
		done := c.remaining == 0
		targetPID := c.targetPID
		if done {
			c.settled = true
		}
		vm.releaseCombinator(c)
		if done {
			aggErr, err := vm.newAggregateErrorObject(arrOff, "All promises were rejected")
			if err != nil {
				return err
			}
			vm.rejectPromise(targetPID, aggErr)
		}
		return nil

	case reactAsyncFromSync:
		done := r.onRejected.AsBool()
		if state == promiseRejected {
			if !done && r.onFulfilled.IsObject() {
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, val)
				vm.closeSyncIterBestEffort(r.onFulfilled)
				val = vm.pinVals[pv]
				vm.pinVals = vm.pinVals[:pv]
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
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err := vm.finishAsyncGenYield(r.asyncFrameID, r.childPID, state, val)
			vm.pinVals = vm.pinVals[:pv]
			return err
		}
		return vm.finishAsyncGenYield(r.asyncFrameID, r.childPID, state, val)

	case reactAsyncGenDelegate:
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err := vm.finishAsyncGenDelegate(r.asyncFrameID, state, val)
			vm.pinVals = vm.pinVals[:pv]
			return err
		}
		return vm.finishAsyncGenDelegate(r.asyncFrameID, state, val)

	case reactAsyncGenThrowClose:
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err := vm.finishAsyncGenThrowClose(r.asyncFrameID, state, val)
			vm.pinVals = vm.pinVals[:pv]
			return err
		}
		return vm.finishAsyncGenThrowClose(r.asyncFrameID, state, val)

	case reactFromAsync:
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		err := vm.handleFromAsyncReaction(r.childPID, r.onFulfilled, r.combinatorIdx, state, val)
		vm.pinVals = vm.pinVals[:pv]
		return err

	case reactModuleEval:
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		err := vm.handleModuleEvalReaction(r.moduleRef, state, val)
		vm.pinVals = vm.pinVals[:pv]
		return err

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
	usingAsync := false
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
			usingAsync = true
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
		uUM := vm.pinVal(&usingMethod)
		it, err := vm.callValue(usingMethod, src, nil)
		uUM()
		if err != nil {
			return rejectErr(err)
		}
		if !it.IsObject() {
			errObj, err := vm.newErrorObject("TypeError", "Iterator must be an object")
			if err != nil {
				return value.Undefined(), err
			}
			vm.rejectPromise(outPID, errObj)
			return outPVal, nil
		}
		if !usingAsync {
			uSync := vm.pinVal(&it)
			nextMethod, nErr := vm.getProp(it, "next")
			if nErr != nil {
				uSync()
				return rejectErr(nErr)
			}
			uNext := vm.pinVal(&nextMethod)
			wrapped, wErr := vm.newIteratorObject(iterKindAsyncFromSync, it, 0, nextMethod)
			uNext()
			uSync()
			if wErr != nil {
				return value.Undefined(), wErr
			}
			it = wrapped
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
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					uSig := vm.pinVal(&sig.val)
					vm.closeIterObjBestEffort(iterOrSrc)
					uSig()
					err = sig
				} else {
					vm.closeIterObjBestEffort(iterOrSrc)
				}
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
	if !stateVal.IsObject() || step > fromAsyncStepElem {
		return fmt.Errorf("%w: invalid Array.fromAsync reaction", libcm.ErrSnapshotCorrupt)
	}
	stateOff := stateVal.RefOffset()
	if vm.arena.CellKindOf(stateOff) != arena.KindArray || vm.arena.ArrayLen(stateOff) < 8 {
		return fmt.Errorf("%w: invalid Array.fromAsync state", libcm.ErrSnapshotCorrupt)
	}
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
				uSig := vm.pinVal(&sig.val)
				vm.fromAsyncCloseIterBestEffort(stateOff)
				uSig()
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
	var finObjOff uint32
	if pr := vm.promiseAt(finPID); pr != nil {
		finObjOff = pr.objOff
	}
	if finObjOff != arena.NullOffset {
		uFin := vm.pinOff(&finObjOff)
		defer uFin()
	}
	maxPromises := vm.maxLivePromises()
	if len(vm.promises) >= maxPromises {
		if err := vm.collectGC(); err != nil {
			return err
		}
		if len(vm.promises) >= maxPromises {
			return libcm.ErrOutOfMemory
		}
	}
	fnOff, err := vm.newNativeObject("finallyPass", vm.finallyPassNativeID)
	if err != nil {
		return err
	}
	uFn := vm.pinOff(&fnOff)
	defer uFn()
	// Create a tiny internal box promise that holds (origState, origVal) cleanly in vm.promises.
	// Bind objOff to fnOff so GC keeps this box alive while fnOff is reachable and reclaims it once dead.
	if vm.nextPromiseID == math.MaxInt32 {
		return libcm.ErrOutOfMemory
	}
	boxPID := vm.nextPromiseID
	if err := vm.objectSetName(fnOff, slotPromiseID, value.Int32(boxPID)); err != nil {
		return err
	}
	bpr := vm.allocPromiseRecord()
	*bpr = promiseRecord{
		id:      boxPID,
		objOff:  fnOff,
		state:   origState,
		result:  origVal,
		handled: true,
	}
	vm.addPromiseRecord(bpr)
	vm.attachReaction(finPID, promiseReaction{
		kind:        reactThen,
		childPID:    childPID,
		onFulfilled: value.ObjectRef(fnOff),
		onRejected:  value.Undefined(),
	})
	return nil
}

func isFatalVMError(err error) bool {
	if errors.Is(err, libcm.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrInterrupted) || errors.Is(err, libcm.ErrUnsupportedSyntax) || errors.Is(err, libcm.ErrSnapshotCorrupt) || errors.Is(err, ErrUnboundHostSlot) {
		return true
	}
	var es exitSignal
	return errors.As(err, &es)
}

func (vm *VM) promiseThenSlow(pid int32, thisVal, onFul, onRej value.Value) (value.Value, error) {
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	uF := vm.pinVal(&onFul)
	defer uF()
	uR := vm.pinVal(&onRej)
	defer uR()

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
}

func (vm *VM) promiseResolveSlow(thisVal, val value.Value) (value.Value, error) {
	uThis := vm.pinVal(&thisVal)
	defer uThis()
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

		if vm.isPromisePristine(thisVal) {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, thisVal, onFul, onRej)
			childPID, childVal, err := vm.newPromise()
			onFul = vm.pinVals[pv+1]
			onRej = vm.pinVals[pv+2]
			vm.pinVals = vm.pinVals[:pv]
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
		return vm.promiseThenSlow(pid, thisVal, onFul, onRej)
	}); err != nil {
		return err
	}
	vm.promiseThenNativeID = int32(vm.nativeCount() - 1)

	// Promise.prototype.catch(onRejected)
	if err := vm.setMethodLen(proto, "catch", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		onRej := value.Undefined()
		if len(args) > 0 {
			onRej = args[0]
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		uR := vm.pinVal(&onRej)
		defer uR()

		thenAtom, err := vm.internString("then")
		if err != nil {
			return value.Undefined(), err
		}
		thenFn, err := vm.getPropertyAtom(thisVal, thenAtom)
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(thenFn) {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.catch: then is not a function")
		}
		return vm.callValue(thenFn, thisVal, []value.Value{value.Undefined(), onRej})
	}); err != nil {
		return err
	}

	// Promise.prototype.finally(onFinally)
	if err := vm.setMethodLen(proto, "finally", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.finally called on non-object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		onFin := value.Undefined()
		if len(args) > 0 {
			onFin = args[0]
		}
		uF := vm.pinVal(&onFin)
		defer uF()

		cVal, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkPromiseCtor)))
		if err != nil {
			return value.Undefined(), err
		}
		uC := vm.pinVal(&cVal)
		defer uC()

		var thenFinally, catchFinally value.Value
		if !vm.isCallable(onFin) {
			thenFinally = onFin
			catchFinally = onFin
		} else {
			makeFinWrap := func(isCatch bool) (value.Value, error) {
				fnOff, err := vm.newNativeObjectLen("", vm.finallyPassNativeID, 1)
				if err != nil {
					return value.Undefined(), err
				}
				uFn := vm.pinOff(&fnOff)
				defer uFn()
				mode := int32(1)
				if isCatch {
					mode = 2
				}
				if err := vm.objectSetName(fnOff, slotFinallyMode, value.Int32(mode)); err != nil {
					return value.Undefined(), err
				}
				if err := vm.objectSetName(fnOff, slotFinallyCtor, cVal); err != nil {
					return value.Undefined(), err
				}
				if err := vm.objectSetName(fnOff, slotFinallyHandler, onFin); err != nil {
					return value.Undefined(), err
				}
				return value.ObjectRef(fnOff), nil
			}
			thenFinally, err = makeFinWrap(false)
			if err != nil {
				return value.Undefined(), err
			}
			uTF := vm.pinVal(&thenFinally)
			defer uTF()
			catchFinally, err = makeFinWrap(true)
			if err != nil {
				return value.Undefined(), err
			}
		}
		uTF2 := vm.pinVal(&thenFinally)
		defer uTF2()
		uCF2 := vm.pinVal(&catchFinally)
		defer uCF2()

		thenAtom, err := vm.internString("then")
		if err != nil {
			return value.Undefined(), err
		}
		thenFn, err := vm.getPropertyAtom(thisVal, thenAtom)
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(thenFn) {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.prototype.finally: then is not a function")
		}
		return vm.callValue(thenFn, thisVal, []value.Value{thenFinally, catchFinally})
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
		vm.promiseSpeciesNativeID = int32(vm.nativeCount() - 1)
	}

	// Promise.resolve(value)
	if err := vm.setMethodLen(ctorOff, "resolve", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Promise.resolve called on non-object")
		}
		val := value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		if thisVal.RefOffset() == vm.cachedPromiseCtor() {
			if !val.IsObject() {
				_, pVal, err := vm.newFulfilledPromise(val)
				if err != nil {
					return value.Undefined(), err
				}
				return pVal, nil
			}
			if _, ok := vm.getPromiseID(val); ok {
				if vm.isPromiseConstructorSelf(val, thisVal.RefOffset()) {
					return val, nil
				}
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, thisVal, val)
				ctor, err := vm.getPropertyAtom(val, vm.atoms.constructor)
				thisVal = vm.pinVals[pv]
				val = vm.pinVals[pv+1]
				if err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return value.Undefined(), err
				}
				if vm.sameValue(ctor, thisVal) {
					vm.pinVals = vm.pinVals[:pv]
					return val, nil
				}
				pid, pVal, err := vm.newPromise()
				val = vm.pinVals[pv+1]
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					return value.Undefined(), err
				}
				pv2 := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, pVal)
				err = vm.resolvePromise(pid, val)
				pVal = vm.pinVals[pv2]
				vm.pinVals = vm.pinVals[:pv2]
				if err != nil {
					return value.Undefined(), err
				}
				return pVal, nil
			}
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			pid, pVal, err := vm.newPromise()
			val = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return value.Undefined(), err
			}
			pv2 := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, pVal)
			err = vm.resolvePromise(pid, val)
			pVal = vm.pinVals[pv2]
			vm.pinVals = vm.pinVals[:pv2]
			if err != nil {
				return value.Undefined(), err
			}
			return pVal, nil
		}

		return vm.promiseResolveSlow(thisVal, val)
	}); err != nil {
		return err
	}
	vm.promiseResolveNativeID = int32(vm.nativeCount() - 1)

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
		pVal, resFn, rejFn, _, err := vm.newPromiseCapability(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uP := vm.pinVal(&pVal)
		defer uP()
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

// ensurePromiseProtoPristine checks and caches (per gcEpoch + prototypeEpoch)
// whether Promise.prototype.constructor === Promise, Promise[Symbol.species] is the
// unmodified built-in getter, and whether Promise.prototype.then is unmodified.
func (vm *VM) ensurePromiseProtoPristine() (promiseProto, promiseCtor uint32, protoPristine, thenPristine bool) {
	hot := vm.hot
	if hot == nil {
		return arena.NullOffset, arena.NullOffset, false, false
	}
	gcEpoch := vm.gcEpoch
	protoEpoch := vm.arena.PrototypeEpoch()
	if hot.promisePristineGC == gcEpoch && hot.promisePristineEpoch == protoEpoch && hot.methodProtoGC == gcEpoch {
		return hot.methodProtos[8], hot.methodProtos[9], hot.promiseProtoPristine, hot.promiseThenPristine
	}
	return vm.fillPromiseProtoPristine(gcEpoch)
}

//go:noinline
func (vm *VM) fillPromiseProtoPristine(gcEpoch uint32) (uint32, uint32, bool, bool) {
	hot := vm.hot
	if !vm.ensureMethodProtosWatched(gcEpoch) {
		return arena.NullOffset, arena.NullOffset, false, false
	}
	promiseProto := hot.methodProtos[8]
	promiseCtor := hot.methodProtos[9]
	pristine := false
	thenOK := false
	if promiseProto != arena.NullOffset && promiseCtor != arena.NullOffset {
		ctorVal, ctorFlags, ok := vm.arena.ObjectGetEntry(promiseProto, vm.atoms.constructor)
		if ok && (ctorFlags&arena.PropFlagAccessor) == 0 && ctorVal.IsObject() && ctorVal.RefOffset() == promiseCtor {
			symSpecies := vm.getWellKnown(wkSymSpecies)
			if symSpecies != arena.NullOffset && vm.promiseSpeciesNativeID >= 0 {
				spVal, spFlags, ok := vm.arena.ObjectGetEntry(promiseCtor, symSpecies)
				if ok && (spFlags&arena.PropFlagAccessor) != 0 && spVal.IsInternal() && vm.arena.CellKindOf(spVal.RefOffset()) == arena.KindAccessor {
					if getterOff, _ := vm.arena.AccessorHandles(spVal.RefOffset()); getterOff != arena.NullOffset {
						if nidVal, ok := vm.arena.ObjectGet(getterOff, vm.atoms.slotNativeID); ok && nidVal.IsInt32() && nidVal.AsInt32() == vm.promiseSpeciesNativeID {
							pristine = true
						}
					}
				}
			}
		}
		if pristine {
			thenAtom, hasThen := vm.findHotAtom(&hot.thenAtom, &hot.thenEpoch, "then")
			if hasThen {
				if ptVal, ptFlags, ptOk := vm.arena.ObjectGetEntry(promiseProto, thenAtom); ptOk && (ptFlags&arena.PropFlagAccessor) == 0 && vm.isBuiltinPromiseThen(ptVal) {
					thenOK = true
				}
			}
		}
	}
	hot.promiseProtoPristine = pristine
	hot.promiseThenPristine = thenOK
	hot.promisePristineGC = gcEpoch
	hot.promisePristineEpoch = vm.arena.PrototypeEpoch()
	return promiseProto, promiseCtor, pristine, thenOK
}

// getPristinePromiseID returns (pid, onlySlot, true) if v is a built-in Promise
// whose constructor and Symbol.species resolve to intrinsic Promise with zero
// observable side effects. When onlySlot is true, v also has no own properties
// besides slotPromiseID (so own .then is guaranteed absent).
func (vm *VM) getPristinePromiseID(v value.Value) (int32, bool, bool) {
	if !v.IsObject() {
		return -1, false, false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagPromise) == 0 {
		return -1, false, false
	}
	promiseProto, _, protoPristine, _ := vm.ensurePromiseProtoPristine()
	if !protoPristine || vm.arena.ObjectProto(off) != promiseProto {
		return -1, false, false
	}
	if pidVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotPromiseID); onlySlot && pidVal.IsInt32() {
		pid := pidVal.AsInt32()
		if pr := vm.promiseAt(pid); pr != nil && pr.objOff == off {
			return pid, true, true
		}
		return -1, false, false
	}
	if vm.arena.ObjectHas(off, vm.atoms.constructor) {
		return -1, false, false
	}
	pidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotPromiseID)
	if !ok || !pidVal.IsInt32() {
		return -1, false, false
	}
	pid := pidVal.AsInt32()
	if pr := vm.promiseAt(pid); pr == nil || pr.objOff != off {
		return -1, false, false
	}
	return pid, false, true
}

// isPromiseConstructorSelf reports whether a built-in Promise's .constructor
// property resolves directly to ctorOff via unmodified Promise.prototype.constructor.
func (vm *VM) isPromiseConstructorSelf(v value.Value, ctorOff uint32) bool {
	off := v.RefOffset()
	promiseProto, promiseCtor, protoPristine, _ := vm.ensurePromiseProtoPristine()
	if protoPristine && promiseCtor == ctorOff && vm.arena.ObjectProto(off) == promiseProto {
		if pidVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotPromiseID); onlySlot && pidVal.IsInt32() {
			return true
		}
		return !vm.arena.ObjectHas(off, vm.atoms.constructor)
	}
	if vm.arena.ObjectHas(off, vm.atoms.constructor) {
		return false
	}
	if promiseProto == arena.NullOffset {
		promiseProto = vm.getWellKnown(wkPromiseProto)
	}
	if promiseProto == arena.NullOffset || vm.arena.ObjectProto(off) != promiseProto {
		return false
	}
	ctorVal, ctorFlags, ok := vm.arena.ObjectGetEntry(promiseProto, vm.atoms.constructor)
	return ok && (ctorFlags&arena.PropFlagAccessor) == 0 && ctorVal.IsObject() && ctorVal.RefOffset() == ctorOff
}

// isPromisePristine reports whether v is a built-in Promise whose constructor
// and Symbol.species lookup would resolve to the intrinsic Promise with zero
// observable side effects (never invoking user getters or Proxy traps).
func (vm *VM) isPromisePristine(v value.Value) bool {
	_, _, ok := vm.getPristinePromiseID(v)
	return ok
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
	if err := vm.objectSetName(execOff, slotCapabilityState, value.ObjectRef(stateOff)); err != nil {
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
	if err := vm.objectSetName(fnOff, slotCapabilityState, stateVal); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, slotCombinatorIndex, value.Int32(int32(idx))); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, slotCombinatorMode, value.Int32(mode)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(fnOff, combElemGateSlot, value.InternalRef(gateOff)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(fnOff), nil
}

func (vm *VM) arrayHasNoThen(arrOff uint32) bool {
	if vm.arena.ArrayPropTable(arrOff) != arena.NullOffset {
		return false
	}
	hot := vm.hot
	if hot == nil || !vm.ensureMethodProtosWatched(vm.gcEpoch) {
		return false
	}
	pe := vm.arena.PrototypeEpoch()
	if hot.arrProtoNoThenGC != vm.gcEpoch || hot.arrProtoNoThenEpoch != pe {
		objProto := hot.methodProtos[0]
		arrProto := hot.methodProtos[1]
		ok := false
		if vm.arena.ArrayProto(arrProto) == objProto && vm.arena.ObjectProto(objProto) == arena.NullOffset {
			var thenAtom uint32
			if hot.thenEpoch == vm.gcEpoch && hot.thenAtom != arena.NullOffset {
				thenAtom = hot.thenAtom
			} else {
				thenAtom, _ = vm.arena.FindInternedString("then")
			}
			if thenAtom == arena.NullOffset || (!vm.arena.ObjectHas(arrProto, thenAtom) && !vm.arena.ObjectHas(objProto, thenAtom)) {
				ok = true
			}
		}
		hot.arrProtoNoThen = ok
		hot.arrProtoNoThenGC = vm.gcEpoch
		hot.arrProtoNoThenEpoch = pe
	}
	return hot.arrProtoNoThen && vm.arena.ArrayProto(arrOff) == hot.methodProtos[1]
}

func (vm *VM) combinatorAbruptReject(pid int32, pVal, capReject value.Value, e error) (value.Value, error) {
	if isFatalVMError(e) {
		return value.Undefined(), e
	}
	var sig jsThrowSignal
	if errors.As(e, &sig) {
		if pid >= 0 && !capReject.IsObject() {
			vm.rejectPromise(pid, sig.val)
			return pVal, nil
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, pVal)
		_, rejErr := vm.callValue1(capReject, value.Undefined(), sig.val)
		pVal = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if rejErr != nil {
			return value.Undefined(), rejErr
		}
		return pVal, nil
	}
	return value.Undefined(), e
}

func (vm *VM) arrayIterProtoHasReturnOrCustomChain(retAtom uint32, hasRetAtom bool) bool {
	arrIterProto := vm.getWellKnown(wkArrayIteratorProto)
	iterProto := vm.getWellKnown(wkIteratorProto)
	objProto := vm.arena.GetRoot(arena.RootObjectProto)
	if arrIterProto == arena.NullOffset || iterProto == arena.NullOffset || objProto == arena.NullOffset {
		return true
	}
	if vm.arena.ObjectProto(arrIterProto) != iterProto || vm.arena.ObjectProto(iterProto) != objProto {
		return true
	}
	if hasRetAtom {
		if vm.arena.ObjectHas(arrIterProto, retAtom) || vm.arena.ObjectHas(iterProto, retAtom) || vm.arena.ObjectHas(objProto, retAtom) {
			return true
		}
	}
	return false
}

func (vm *VM) arrayIterMayHaveReturn() bool {
	retAtom, hasRetAtom := vm.arena.FindInternedString("return")
	return vm.arrayIterProtoHasReturnOrCustomChain(retAtom, hasRetAtom)
}

func (vm *VM) combinatorCloseAndReject(pv int, fastArrIter bool, nextIdx uint32, it value.Value, pid int32, pVal, capReject value.Value, e error) (value.Value, error) {
	if isFatalVMError(e) {
		return value.Undefined(), e
	}
	if fastArrIter && it.IsUndefined() && !vm.arrayIterMayHaveReturn() {
		return vm.combinatorAbruptReject(pid, pVal, capReject, e)
	}
	pvClose := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, pVal, capReject)
	var sig jsThrowSignal
	hasSig := errors.As(e, &sig)
	if hasSig {
		vm.pinVals = append(vm.pinVals, sig.val)
	}
	if fastArrIter && it.IsUndefined() {
		var err error
		it, err = vm.newIteratorObject(iterKindArray, vm.pinVals[pv+1], int32(nextIdx), value.Undefined())
		if err != nil {
			vm.pinVals = vm.pinVals[:pvClose]
			return value.Undefined(), err
		}
	}
	if !it.IsUndefined() {
		vm.iterCloseBestEffort(it)
	}
	if hasSig {
		sig.val = vm.pinVals[pvClose+2]
		e = sig
	}
	pVal = vm.pinVals[pvClose]
	capReject = vm.pinVals[pvClose+1]
	vm.pinVals = vm.pinVals[:pvClose]
	return vm.combinatorAbruptReject(pid, pVal, capReject, e)
}

func (vm *VM) syncFastArrayIter(pv int, nextIdx uint32, fastArrIter *bool, it, nextFn *value.Value, fastComb *promiseCombinator, kind reactionKind) error {
	nextAtom, hasNextAtom := vm.arena.FindInternedString("next")
	retAtom, hasRetAtom := vm.arena.FindInternedString("return")
	if hasNextAtom && vm.isFastArrayIter(vm.pinVals[pv+1], nextAtom, retAtom, hasRetAtom) {
		return nil
	}
	newIt, err := vm.newIteratorObject(iterKindArray, vm.pinVals[pv+1], int32(nextIdx), value.Undefined())
	if err != nil {
		return err
	}
	// Preserve the intrinsic ArrayIteratorPrototype.next captured when iteration began
	// (ES262 GetIterator captures [[NextMethod]] once at iteration start).
	newNextFn := value.ObjectRef(vm.getWellKnown(wkArrayIterNextFn))
	vm.pinVals[pv+6] = newIt
	vm.pinVals[pv+7] = newNextFn
	*it = newIt
	*nextFn = newNextFn
	*fastArrIter = false
	if fastComb != nil && kind != reactRace {
		fastComb.resultsArrOff = vm.pinVals[pv+8].RefOffset()
	}
	return nil
}

func (vm *VM) makeCombinatorHandlers(pv int, kind reactionKind, idx uint32) (onFul, onRej value.Value, err error) {
	switch kind {
	case reactRace:
		return vm.pinVals[pv+3], vm.pinVals[pv+4], nil
	case reactAll:
		gateOff, err := vm.allocBoxCell(value.Bool(false))
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		onFul, err = vm.makeCombElemFunc(vm.pinVals[pv+9], idx, 0, gateOff)
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		return onFul, vm.pinVals[pv+4], nil
	case reactAllSettled:
		gateOff, err := vm.allocBoxCell(value.Bool(false))
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, gateOff)
		onFul, err = vm.makeCombElemFunc(vm.pinVals[pv+9], idx, 1, vm.pinOffs[po])
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			return value.Undefined(), value.Undefined(), err
		}
		vm.pinVals = append(vm.pinVals, onFul)
		onRej, err = vm.makeCombElemFunc(vm.pinVals[pv+9], idx, 2, vm.pinOffs[po])
		onFul = vm.pinVals[len(vm.pinVals)-1]
		vm.pinVals = vm.pinVals[:len(vm.pinVals)-1]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		return onFul, onRej, nil
	case reactAny:
		gateOff, err := vm.allocBoxCell(value.Bool(false))
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		onRej, err = vm.makeCombElemFunc(vm.pinVals[pv+9], idx, 3, gateOff)
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		return vm.pinVals[pv+3], onRej, nil
	default:
		return value.Undefined(), value.Undefined(), nil
	}
}

// deoptFastCombinator converts a fastMode promiseCombinator into standard
// arena-backed resolving functions and element callbacks (rewriting any
// already-attached promise/microtask reactions referencing fastComb to
// snapshot-safe reactThen records) before invoking a user-defined .then method.
func (vm *VM) deoptFastCombinator(pv int, pid int32, fastComb *promiseCombinator, kind reactionKind) error {
	if !vm.pinVals[pv+3].IsObject() {
		capResolve, capReject, err := vm.makeResolvingFunctions(pid)
		if err != nil {
			return err
		}
		vm.pinVals[pv+3] = capResolve
		vm.pinVals[pv+4] = capReject
	}
	if kind != reactRace && !vm.pinVals[pv+9].IsObject() {
		stateOff, err := vm.allocArray(4)
		if err != nil {
			return err
		}
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, stateOff)
		for _, slot := range [3]int{pv + 8, pv + 3, pv + 4} {
			if _, err := vm.arrayPush(vm.pinOffs[po], vm.pinVals[slot]); err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return err
			}
		}
		rem := int32(1)
		if fastComb != nil {
			rem = int32(fastComb.remaining)
		}
		if _, err := vm.arrayPush(vm.pinOffs[po], value.Int32(rem)); err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			return err
		}
		vm.pinVals[pv+9] = value.ObjectRef(vm.pinOffs[po])
		vm.pinOffs = vm.pinOffs[:po]
	}

	if fastComb != nil && fastComb.refs > 1 {
		convertReaction := func(elemIdx uint32) (promiseReaction, error) {
			onFul, onRej, err := vm.makeCombinatorHandlers(pv, kind, elemIdx)
			if err != nil {
				return promiseReaction{}, err
			}
			pvTmp := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, onFul, onRej)
			dummyPID, _, err := vm.newPromise()
			onFul = vm.pinVals[pvTmp]
			onRej = vm.pinVals[pvTmp+1]
			vm.pinVals = vm.pinVals[:pvTmp]
			if err != nil {
				return promiseReaction{}, err
			}
			if dpr := vm.promiseAt(dummyPID); dpr != nil {
				dpr.handled = true
			}
			return promiseReaction{
				kind:        reactThen,
				childPID:    dummyPID,
				onFulfilled: onFul,
				onRejected:  onRej,
			}, nil
		}

		// Snapshot matching promise IDs before calling convertReaction, which
		// allocates handlers and dummy promises and may trigger a moving GC
		// that compacts vm.promises and shifts slice indices.
		var stackIDs [8]int32
		targetIDs := stackIDs[:0]
		for _, pr := range vm.promises {
			if pr == nil {
				continue
			}
			matched := pr.hasFirstReaction && pr.firstReaction.combinator == fastComb
			if !matched {
				for j := range pr.reactions {
					if pr.reactions[j].combinator == fastComb {
						matched = true
						break
					}
				}
			}
			if matched {
				targetIDs = append(targetIDs, pr.id)
			}
		}
		for _, targetPID := range targetIDs {
			pr := vm.promiseAt(targetPID)
			if pr == nil {
				continue
			}
			if pr.hasFirstReaction && pr.firstReaction.combinator == fastComb {
				rx, err := convertReaction(pr.firstReaction.combinatorIdx)
				if err != nil {
					return err
				}
				if pr = vm.promiseAt(targetPID); pr != nil && pr.hasFirstReaction && pr.firstReaction.combinator == fastComb {
					pr.firstReaction = rx
					vm.releaseCombinator(fastComb)
				}
			}
			for j := 0; ; j++ {
				pr = vm.promiseAt(targetPID)
				if pr == nil || j >= len(pr.reactions) {
					break
				}
				if pr.reactions[j].combinator == fastComb {
					rx, err := convertReaction(pr.reactions[j].combinatorIdx)
					if err != nil {
						return err
					}
					if pr = vm.promiseAt(targetPID); pr != nil && j < len(pr.reactions) && pr.reactions[j].combinator == fastComb {
						pr.reactions[j] = rx
						vm.releaseCombinator(fastComb)
					}
				}
			}
		}
		for i := vm.microtaskHead; i < len(vm.microtasks); i++ {
			if vm.microtasks[i].kind == mtReaction && vm.microtasks[i].reaction.combinator == fastComb {
				rx, err := convertReaction(vm.microtasks[i].reaction.combinatorIdx)
				if err != nil {
					return err
				}
				vm.microtasks[i].reaction = rx
				vm.releaseCombinator(fastComb)
			}
		}
	}

	if fastComb != nil {
		vm.releaseCombinator(fastComb)
	}
	return nil
}

func (vm *VM) isFastArrayIter(iterable value.Value, nextAtom, retAtom uint32, hasRetAtom bool) bool {
	if !iterable.IsObject() || vm.arena.CellKindOf(iterable.RefOffset()) != arena.KindArray {
		return false
	}
	arrOff := iterable.RefOffset()
	arrProto := vm.arena.GetRoot(arena.RootArrayProto)
	if vm.arena.ArrayProto(arrOff) != arrProto {
		return false
	}
	symIter := vm.getWellKnown(wkSymIterator)
	if symIter == arena.NullOffset || vm.arena.ObjectHas(arrOff, symIter) {
		return false
	}
	iterFn, imFlags, imOk := vm.arena.ObjectGetEntry(arrProto, symIter)
	valsOff := vm.getWellKnown(wkArrayValuesFn)
	if !imOk || (imFlags&arena.PropFlagAccessor) != 0 || !iterFn.IsObject() || valsOff == arena.NullOffset || iterFn.RefOffset() != valsOff {
		return false
	}
	arrIterProto := vm.getWellKnown(wkArrayIteratorProto)
	arrIterNext := vm.getWellKnown(wkArrayIterNextFn)
	if arrIterProto == arena.NullOffset || arrIterNext == arena.NullOffset {
		return false
	}
	nextFn, nFlags, nOk := vm.arena.ObjectGetEntry(arrIterProto, nextAtom)
	if !nOk || (nFlags&arena.PropFlagAccessor) != 0 || !nextFn.IsObject() || nextFn.RefOffset() != arrIterNext {
		return false
	}
	return !vm.arrayIterProtoHasReturnOrCustomChain(retAtom, hasRetAtom)
}

func (vm *VM) promiseCombinatorCall(thisVal value.Value, args []value.Value, kind reactionKind) (value.Value, error) {
	var iterable value.Value = value.Undefined()
	if len(args) > 0 {
		iterable = args[0]
	}

	// Pin slots in vm.pinVals: [0]=thisVal, [1]=iterable, [2]=pVal, [3]=capResolve,
	// [4]=capReject, [5]=promiseResolve, [6]=it, [7]=nextFn, [8]=resultsArrVal, [9]=stateVal.
	pv := len(vm.pinVals)
	if cap(vm.pinVals) < pv+16 {
		grown := make([]value.Value, pv, pv+16)
		copy(grown, vm.pinVals)
		vm.pinVals = grown
	}
	vm.pinVals = append(vm.pinVals,
		thisVal, iterable,
		value.Undefined(), value.Undefined(), value.Undefined(),
		value.Undefined(), value.Undefined(), value.Undefined(),
		value.Undefined(), value.Undefined(),
	)
	defer vm.popPinVals(pv)

	// Step 1-2: Let promiseCapability be ? NewPromiseCapability(C).
	var pVal value.Value
	capResolve, capReject := value.Undefined(), value.Undefined()
	var pid int32
	var err error
	isBuiltinCtor := thisVal.IsObject() && thisVal.RefOffset() == vm.getWellKnown(wkPromiseCtor)
	if isBuiltinCtor {
		pid, pVal, err = vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
	} else {
		pVal, capResolve, capReject, pid, err = vm.newPromiseCapability(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
	}
	vm.pinVals[pv+2] = pVal
	vm.pinVals[pv+3] = capResolve
	vm.pinVals[pv+4] = capReject
	thisVal = vm.pinVals[pv]
	iterable = vm.pinVals[pv+1]

	// Step 3-4: Let promiseResolve be Completion(GetPromiseResolve(C)); IfAbruptRejectPromise.
	var resolveAtom uint32
	if vm.hot != nil && vm.hot.resolveEpoch == vm.gcEpoch && vm.hot.resolveAtom != arena.NullOffset {
		resolveAtom = vm.hot.resolveAtom
	} else {
		var ok bool
		resolveAtom, ok = vm.arena.FindInternedString("resolve")
		if !ok {
			resolveAtom, err = vm.internString("resolve")
			if err != nil {
				return value.Undefined(), err
			}
			thisVal = vm.pinVals[pv]
			iterable = vm.pinVals[pv+1]
			pVal = vm.pinVals[pv+2]
			capReject = vm.pinVals[pv+4]
		}
		if vm.hot != nil {
			vm.hot.resolveAtom = resolveAtom
			vm.hot.resolveEpoch = vm.gcEpoch
		}
	}
	promiseResolve, err := vm.getPropertyAtom(thisVal, resolveAtom)
	thisVal = vm.pinVals[pv]
	iterable = vm.pinVals[pv+1]
	pVal = vm.pinVals[pv+2]
	capResolve = vm.pinVals[pv+3]
	capReject = vm.pinVals[pv+4]
	if err != nil {
		return vm.combinatorAbruptReject(pid, pVal, capReject, err)
	}
	if !vm.isCallable(promiseResolve) {
		return vm.combinatorAbruptReject(pid, pVal, capReject, vm.throwNewError("TypeError", "Promise resolve is not a function"))
	}
	vm.pinVals[pv+5] = promiseResolve

	// Step 5-6: Let iteratorRecord be Completion(GetIterator(iterable, sync)); IfAbruptRejectPromise.
	var nextAtom uint32
	var hasNextAtom bool
	if vm.hot != nil && vm.hot.nextEpoch == vm.gcEpoch && vm.hot.nextAtom != arena.NullOffset {
		nextAtom = vm.hot.nextAtom
		hasNextAtom = true
	} else {
		nextAtom, hasNextAtom = vm.arena.FindInternedString("next")
		if hasNextAtom && vm.hot != nil {
			vm.hot.nextAtom = nextAtom
			vm.hot.nextEpoch = vm.gcEpoch
		}
	}
	var retAtom uint32
	var hasRetAtom bool
	if vm.hot != nil && vm.hot.returnEpoch == vm.gcEpoch && (vm.hot.returnAtom != arena.NullOffset || vm.hot.returnAtomCount == vm.arena.AtomCount()) {
		retAtom = vm.hot.returnAtom
		hasRetAtom = retAtom != arena.NullOffset
	} else {
		retAtom, hasRetAtom = vm.arena.FindInternedString("return")
		if vm.hot != nil {
			vm.hot.returnAtom = retAtom
			vm.hot.returnEpoch = vm.gcEpoch
			vm.hot.returnAtomCount = vm.arena.AtomCount()
		}
	}
	fastArrIter := hasNextAtom && vm.isFastArrayIter(iterable, nextAtom, retAtom, hasRetAtom)
	var it, nextFn value.Value
	if !fastArrIter {
		it, err = vm.createIterator(iterable)
		thisVal = vm.pinVals[pv]
		iterable = vm.pinVals[pv+1]
		pVal = vm.pinVals[pv+2]
		capResolve = vm.pinVals[pv+3]
		capReject = vm.pinVals[pv+4]
		promiseResolve = vm.pinVals[pv+5]
		if err != nil {
			return vm.combinatorAbruptReject(pid, pVal, capReject, err)
		}
		vm.pinVals[pv+6] = it
		nextFn, err = vm.getIteratorDirect(it)
		thisVal = vm.pinVals[pv]
		iterable = vm.pinVals[pv+1]
		pVal = vm.pinVals[pv+2]
		capResolve = vm.pinVals[pv+3]
		capReject = vm.pinVals[pv+4]
		promiseResolve = vm.pinVals[pv+5]
		it = vm.pinVals[pv+6]
		if err != nil {
			return vm.combinatorAbruptReject(pid, pVal, capReject, err)
		}
		vm.pinVals[pv+7] = nextFn
	}

	var thenAtom uint32
	if vm.hot != nil && vm.hot.thenEpoch == vm.gcEpoch && vm.hot.thenAtom != arena.NullOffset {
		thenAtom = vm.hot.thenAtom
	} else {
		var hasThenAtom bool
		thenAtom, hasThenAtom = vm.arena.FindInternedString("then")
		if !hasThenAtom {
			thenAtom, err = vm.internString("then")
			if err != nil {
				return value.Undefined(), err
			}
			thisVal = vm.pinVals[pv]
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			promiseResolve = vm.pinVals[pv+5]
			it = vm.pinVals[pv+6]
			nextFn = vm.pinVals[pv+7]
		}
		if vm.hot != nil {
			vm.hot.thenAtom = thenAtom
			vm.hot.thenEpoch = vm.gcEpoch
		}
	}
	poThen := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, thenAtom)
	defer vm.popPinOffs(poThen)

	// Determine if we can use the fast snapshot-safe promiseCombinator reaction path:
	// built-in Promise ctor, built-in Promise.resolve, and unmodified Promise.prototype.then.
	fastMode := false
	if pid >= 0 && vm.isBuiltinPromiseResolve(promiseResolve) {
		if _, _, protoPristine, thenPristine := vm.ensurePromiseProtoPristine(); protoPristine && thenPristine {
			fastMode = true
		} else if protoThen, ptFlags, ptOk := vm.arena.ObjectGetEntry(vm.getWellKnown(wkPromiseProto), thenAtom); ptOk && (ptFlags&arena.PropFlagAccessor) == 0 && vm.isBuiltinPromiseThen(protoThen) {
			fastMode = true
		}
	}
	if !fastMode && isBuiltinCtor {
		capResolve, capReject, err = vm.makeResolvingFunctions(pid)
		if err != nil {
			return value.Undefined(), err
		}
		vm.pinVals[pv+3] = capResolve
		vm.pinVals[pv+4] = capReject
		thisVal = vm.pinVals[pv]
		pVal = vm.pinVals[pv+2]
		promiseResolve = vm.pinVals[pv+5]
		it = vm.pinVals[pv+6]
		nextFn = vm.pinVals[pv+7]
	}

	// Shared state for element callbacks (all, allSettled, any).
	var resultsArrVal value.Value = value.Undefined()
	var stateVal value.Value = value.Undefined()
	var fastComb *promiseCombinator
	defer func() {
		if fastComb != nil {
			vm.releaseCombinator(fastComb)
		}
	}()
	if kind != reactRace {
		initCap := uint32(4)
		if fastArrIter {
			if n := vm.arena.ArrayLen(vm.pinVals[pv+1].RefOffset()); n > initCap {
				initCap = min(n, 64)
			}
		}
		resOff, err := vm.allocArrayWithCapHint(4, initCap)
		if err != nil {
			return value.Undefined(), err
		}
		resultsArrVal = value.ObjectRef(resOff)
		vm.pinVals[pv+8] = resultsArrVal
		thisVal = vm.pinVals[pv]
		pVal = vm.pinVals[pv+2]
		capResolve = vm.pinVals[pv+3]
		capReject = vm.pinVals[pv+4]
		promiseResolve = vm.pinVals[pv+5]
		it = vm.pinVals[pv+6]
		nextFn = vm.pinVals[pv+7]

		if fastMode {
			fastComb = vm.allocPromiseCombinator(pid, resultsArrVal.RefOffset(), 1)
		} else {
			stateOff, err := vm.allocArray(4)
			if err != nil {
				return value.Undefined(), err
			}
			po := len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, stateOff)
			for _, slot := range [3]int{pv + 8, pv + 3, pv + 4} {
				if _, err := vm.arrayPush(vm.pinOffs[po], vm.pinVals[slot]); err != nil {
					vm.pinOffs = vm.pinOffs[:po]
					return value.Undefined(), err
				}
			}
			if _, err := vm.arrayPush(vm.pinOffs[po], value.Int32(1)); err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return value.Undefined(), err
			}
			stateVal = value.ObjectRef(vm.pinOffs[po])
			vm.pinOffs = vm.pinOffs[:po]
			vm.pinVals[pv+9] = stateVal
			thisVal = vm.pinVals[pv]
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			promiseResolve = vm.pinVals[pv+5]
			it = vm.pinVals[pv+6]
			nextFn = vm.pinVals[pv+7]
			resultsArrVal = vm.pinVals[pv+8]
		}
	} else if fastMode {
		fastComb = vm.allocPromiseCombinator(pid, arena.NullOffset, 1)
	}

	var idx uint32
	for {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		var nextValue value.Value
		var done bool
		stepRanUserJS := false
		if fastArrIter {
			arrVal := vm.pinVals[pv+1]
			arrOff := arrVal.RefOffset()
			if idx >= vm.arena.ArrayLen(arrOff) {
				done = true
			} else if vm.arena.ArrayPropTable(arrOff) != arena.NullOffset {
				nextValue, err = vm.getElem(arrVal, value.Int32(int32(idx)))
				stepRanUserJS = true
			} else {
				var hasDense bool
				nextValue, hasDense = vm.arena.ArrayHasDenseElem(arrOff, idx)
				if !hasDense {
					nextValue, err = vm.getElem(arrVal, value.Int32(int32(idx)))
					stepRanUserJS = true
				}
			}
		} else {
			nextValue, done, err = vm.iterStepWithNext(vm.pinVals[pv+6], vm.pinVals[pv+7])
		}
		thisVal = vm.pinVals[pv]
		pVal = vm.pinVals[pv+2]
		capResolve = vm.pinVals[pv+3]
		capReject = vm.pinVals[pv+4]
		promiseResolve = vm.pinVals[pv+5]
		it = vm.pinVals[pv+6]
		nextFn = vm.pinVals[pv+7]
		resultsArrVal = vm.pinVals[pv+8]
		stateVal = vm.pinVals[pv+9]
		if err != nil {
			// Per ES262: if IteratorStepValue throws, iteratorRecord.[[Done]] = true;
			// do NOT call IteratorClose.
			return vm.combinatorAbruptReject(pid, pVal, capReject, err)
		}
		if done {
			break
		}
		pvStep := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, nextValue, value.Undefined())
		if kind != reactRace {
			if _, err := vm.arrayPush(resultsArrVal.RefOffset(), value.Undefined()); err != nil {
				return value.Undefined(), err
			}
			thisVal = vm.pinVals[pv]
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			promiseResolve = vm.pinVals[pv+5]
			it = vm.pinVals[pv+6]
			nextFn = vm.pinVals[pv+7]
			resultsArrVal = vm.pinVals[pv+8]
			stateVal = vm.pinVals[pv+9]
			nextValue = vm.pinVals[pvStep]
			if fastComb != nil {
				fastComb.resultsArrOff = resultsArrVal.RefOffset()
			}
		}

		var nextPromise value.Value
		haveNextPromise := false
		if fastMode {
			_, promiseCtor, protoPristine, thenPristine := vm.ensurePromiseProtoPristine()
			if protoPristine && thisVal.RefOffset() == promiseCtor {
				if itemPID, onlySlot, pristine := vm.getPristinePromiseID(nextValue); pristine {
					if thenPristine && (onlySlot || !vm.arena.ObjectHas(nextValue.RefOffset(), vm.pinOffs[poThen])) {
						if kind != reactRace {
							fastComb.remaining++
							fastComb.resultsArrOff = resultsArrVal.RefOffset()
						}
						vm.attachCombinatorReaction(itemPID, promiseReaction{
							kind:          kind,
							childPID:      pid,
							combinator:    fastComb,
							combinatorIdx: idx,
						})
						vm.pinVals = vm.pinVals[:pvStep]
						if fastArrIter && stepRanUserJS {
							if err := vm.syncFastArrayIter(pv, idx+1, &fastArrIter, &it, &nextFn, fastComb, kind); err != nil {
								pVal = vm.pinVals[pv+2]
								capReject = vm.pinVals[pv+4]
								return vm.combinatorAbruptReject(pid, pVal, capReject, err)
							}
							thisVal = vm.pinVals[pv]
							pVal = vm.pinVals[pv+2]
							capResolve = vm.pinVals[pv+3]
							capReject = vm.pinVals[pv+4]
							promiseResolve = vm.pinVals[pv+5]
							resultsArrVal = vm.pinVals[pv+8]
							stateVal = vm.pinVals[pv+9]
						}
						idx++
						continue
					}
					nextPromise = nextValue
					haveNextPromise = true
				}
			}
		}
		if !haveNextPromise {
			if !fastMode || nextValue.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkPromiseCtor) {
				stepRanUserJS = true
			}
			nextPromise, err = vm.callValue1(promiseResolve, thisVal, nextValue)
			thisVal = vm.pinVals[pv]
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			promiseResolve = vm.pinVals[pv+5]
			it = vm.pinVals[pv+6]
			nextFn = vm.pinVals[pv+7]
			resultsArrVal = vm.pinVals[pv+8]
			stateVal = vm.pinVals[pv+9]
			if err != nil {
				vm.pinVals = vm.pinVals[:pvStep]
				return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, err)
			}
		}
		vm.pinVals[pvStep+1] = nextPromise

		if fastMode {
			if fastComb != nil && kind != reactRace {
				fastComb.resultsArrOff = resultsArrVal.RefOffset()
			}
			fastHandled := false
			if itemPID, ok := vm.getPromiseID(nextPromise); ok && vm.isPromisePristine(nextPromise) && !vm.arena.ObjectHas(nextPromise.RefOffset(), vm.pinOffs[poThen]) {
				if protoThen, ptFlags, ptOk := vm.arena.ObjectGetEntry(vm.getWellKnown(wkPromiseProto), vm.pinOffs[poThen]); ptOk && (ptFlags&arena.PropFlagAccessor) == 0 && vm.isBuiltinPromiseThen(protoThen) {
					if kind != reactRace {
						fastComb.remaining++
						fastComb.resultsArrOff = resultsArrVal.RefOffset()
					}
					vm.attachCombinatorReaction(itemPID, promiseReaction{
						kind:          kind,
						childPID:      pid,
						combinator:    fastComb,
						combinatorIdx: idx,
					})
					vm.pinVals = vm.pinVals[:pvStep]
					fastHandled = true
				}
			}
			if !fastHandled {
				stepRanUserJS = true
				thenFn, err := vm.getPropertyAtom(nextPromise, vm.pinOffs[poThen])
				pVal = vm.pinVals[pv+2]
				capReject = vm.pinVals[pv+4]
				it = vm.pinVals[pv+6]
				resultsArrVal = vm.pinVals[pv+8]
				nextPromise = vm.pinVals[pvStep+1]
				if err != nil {
					vm.pinVals = vm.pinVals[:pvStep]
					return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, err)
				}
				if itemPID, ok := vm.getPromiseID(nextPromise); ok && vm.isBuiltinPromiseThen(thenFn) && vm.isPromisePristine(nextPromise) {
					if kind != reactRace {
						fastComb.remaining++
						fastComb.resultsArrOff = resultsArrVal.RefOffset()
					}
					vm.attachCombinatorReaction(itemPID, promiseReaction{
						kind:          kind,
						childPID:      pid,
						combinator:    fastComb,
						combinatorIdx: idx,
					})
					vm.pinVals = vm.pinVals[:pvStep]
				} else {
					// Non-pristine .then: deoptimize to real capability/element callbacks so
					// custom .then settlement order and shared alreadyResolved gating match ES262.
					if !vm.isCallable(thenFn) {
						vm.pinVals = vm.pinVals[:pvStep]
						typeErr := vm.throwNewError("TypeError", "then is not a function")
						pVal = vm.pinVals[pv+2]
						capReject = vm.pinVals[pv+4]
						it = vm.pinVals[pv+6]
						return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, typeErr)
					}
					vm.pinVals = append(vm.pinVals, thenFn) // pvStep+2
					if err := vm.deoptFastCombinator(pv, pid, fastComb, kind); err != nil {
						vm.pinVals = vm.pinVals[:pvStep]
						return value.Undefined(), err
					}
					fastComb = nil
					fastMode = false
					if kind != reactRace {
						stateOff := vm.pinVals[pv+9].RefOffset()
						curRem := vm.arena.ArrayGet(stateOff, 3).AsInt32()
						if err := vm.arraySet(stateOff, 3, value.Int32(curRem+1)); err != nil {
							vm.pinVals = vm.pinVals[:pvStep]
							return value.Undefined(), err
						}
					}
					onFul, onRej, err := vm.makeCombinatorHandlers(pv, kind, idx)
					if err != nil {
						vm.pinVals = vm.pinVals[:pvStep]
						return value.Undefined(), err
					}
					vm.pinVals = append(vm.pinVals, onFul, onRej) // pvStep+3, pvStep+4
					var callArgs [2]value.Value
					callArgs[0] = vm.pinVals[pvStep+3]
					callArgs[1] = vm.pinVals[pvStep+4]
					_, err = vm.callValue(vm.pinVals[pvStep+2], vm.pinVals[pvStep+1], callArgs[:])
					vm.pinVals = vm.pinVals[:pvStep]
					if err != nil {
						pVal = vm.pinVals[pv+2]
						capReject = vm.pinVals[pv+4]
						it = vm.pinVals[pv+6]
						return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, err)
					}
				}
			}
		} else {
			stepRanUserJS = true
			if kind != reactRace {
				curRem := vm.arena.ArrayGet(stateVal.RefOffset(), 3).AsInt32()
				if err := vm.arraySet(stateVal.RefOffset(), 3, value.Int32(curRem+1)); err != nil {
					return value.Undefined(), err
				}
				stateVal = vm.pinVals[pv+9]
				capResolve = vm.pinVals[pv+3]
				capReject = vm.pinVals[pv+4]
				nextPromise = vm.pinVals[pvStep+1]
			}

			onFul, onRej, err := vm.makeCombinatorHandlers(pv, kind, idx)
			if err != nil {
				return value.Undefined(), err
			}
			vm.pinVals = append(vm.pinVals, onFul, onRej)
			nextPromise = vm.pinVals[pvStep+1]

			thenFn, err := vm.getPropertyAtom(nextPromise, vm.pinOffs[poThen])
			pVal = vm.pinVals[pv+2]
			capReject = vm.pinVals[pv+4]
			it = vm.pinVals[pv+6]
			nextPromise = vm.pinVals[pvStep+1]
			onFul = vm.pinVals[pvStep+2]
			onRej = vm.pinVals[pvStep+3]
			if err != nil {
				vm.pinVals = vm.pinVals[:pvStep]
				return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, err)
			}
			if !vm.isCallable(thenFn) {
				vm.pinVals = vm.pinVals[:pvStep]
				typeErr := vm.throwNewError("TypeError", "then is not a function")
				pVal = vm.pinVals[pv+2]
				capReject = vm.pinVals[pv+4]
				it = vm.pinVals[pv+6]
				return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, typeErr)
			}
			_, err = vm.callValue(thenFn, nextPromise, []value.Value{onFul, onRej})
			vm.pinVals = vm.pinVals[:pvStep]
			if err != nil {
				pVal = vm.pinVals[pv+2]
				capReject = vm.pinVals[pv+4]
				it = vm.pinVals[pv+6]
				return vm.combinatorCloseAndReject(pv, fastArrIter, idx+1, it, pid, pVal, capReject, err)
			}
		}

		if fastArrIter && stepRanUserJS {
			if err := vm.syncFastArrayIter(pv, idx+1, &fastArrIter, &it, &nextFn, fastComb, kind); err != nil {
				pVal = vm.pinVals[pv+2]
				capReject = vm.pinVals[pv+4]
				return vm.combinatorAbruptReject(pid, pVal, capReject, err)
			}
			thisVal = vm.pinVals[pv]
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			promiseResolve = vm.pinVals[pv+5]
			resultsArrVal = vm.pinVals[pv+8]
			stateVal = vm.pinVals[pv+9]
		}
		idx++
	}

	// Loop finished (iterator exhausted): decrement remainingElementsCount.
	pVal = vm.pinVals[pv+2]
	capResolve = vm.pinVals[pv+3]
	capReject = vm.pinVals[pv+4]
	resultsArrVal = vm.pinVals[pv+8]
	stateVal = vm.pinVals[pv+9]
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
			pVal = vm.pinVals[pv+2]
			capResolve = vm.pinVals[pv+3]
			capReject = vm.pinVals[pv+4]
			resultsArrVal = vm.pinVals[pv+8]
			if rem == 0 {
				if kind == reactAny {
					aggErr, err := vm.newAggregateErrorObject(resultsArrVal.RefOffset(), "All promises were rejected")
					if err != nil {
						return value.Undefined(), err
					}
					pVal = vm.pinVals[pv+2]
					capReject = vm.pinVals[pv+4]
					if _, err := vm.callValue1(capReject, value.Undefined(), aggErr); err != nil {
						pVal = vm.pinVals[pv+2]
						capReject = vm.pinVals[pv+4]
						return vm.combinatorAbruptReject(pid, pVal, capReject, err)
					}
				} else {
					if _, err := vm.callValue1(capResolve, value.Undefined(), resultsArrVal); err != nil {
						pVal = vm.pinVals[pv+2]
						capReject = vm.pinVals[pv+4]
						return vm.combinatorAbruptReject(pid, pVal, capReject, err)
					}
				}
			}
		}
	}
	return vm.pinVals[pv+2], nil
}

// createKeyedPromiseCombinatorResultObject implements CreateKeyedPromiseCombinatorResultObject(entries):
// returns a null-prototype object populated with writable/enumerable/configurable data properties
// in the exact key order recorded during PerformPromiseAllKeyed.
func (vm *VM) createKeyedPromiseCombinatorResultObject(keysArrVal, valuesArrVal value.Value) (value.Value, error) {
	if !keysArrVal.IsObject() || vm.arena.CellKindOf(keysArrVal.RefOffset()) != arena.KindArray ||
		!valuesArrVal.IsObject() || vm.arena.CellKindOf(valuesArrVal.RefOffset()) != arena.KindArray ||
		vm.arena.ArrayLen(keysArrVal.RefOffset()) != vm.arena.ArrayLen(valuesArrVal.RefOffset()) {
		return value.Undefined(), fmt.Errorf("%w: invalid keyed promise combinator arrays", libcm.ErrSnapshotCorrupt)
	}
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
	pVal, capResolve, capReject, _, err := vm.newPromiseCapability(thisVal)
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
			if _, rejErr := vm.callValue1(capReject, value.Undefined(), sig.val); rejErr != nil {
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
		if _, err := vm.callValue1(capResolve, value.Undefined(), resObj); err != nil {
			return ifAbruptReject(err)
		}
	}
	return pVal, nil
}
