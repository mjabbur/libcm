package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

type arrayBatchKind uint8

const (
	batchMap arrayBatchKind = iota + 1
	batchFilter
	batchReduce
	batchForEach
)

// One batch per VM. Reentrant array calls use the normal loop; a deeper
// runLoop can never advance this batch. JS values live in the normal pin slots
// or on a VM frame, not in this state.
type arrayCallbackBatch struct {
	kind               arrayBatchKind
	finished, replaced bool
	pv, depth          int
	i, end, out        int64
	epoch, sourceProto uint32
	protoEpoch         uint64
	params, locals     int
	initial            [8]value.Value
}

// execSimpleCallbackBatch consumes a dense prefix, returning the first index
// not visited. The original loops handle sparse access, species and mutations.
//
//go:noinline
func (vm *VM) execSimpleCallbackBatch(plan *simpleCallback, kind arrayBatchKind, pv int, start, end int64) (next, out int64, err error) {
	if !plan.valid || vm.arrayBatch.kind != 0 || vm.abortedArrayBatch.kind != 0 || vm.restoredFromSnapshot || (vm.prof != nil && vm.prof.mode != ProfileOff) ||
		start >= end || end > sparseDenseIndexLimit {
		return start, 0, nil
	}
	src := vm.pinVals[pv]
	off := src.RefOffset() // callers checked KindArray
	if vm.arena.ArrayPropTable(off) != arena.NullOffset || int64(vm.arena.ArrayLen(off)) < end {
		return start, 0, nil
	}
	el, ok := vm.arena.ArrayHasDenseElem(off, uint32(start))
	if !ok {
		return start, 0, nil
	}
	if err := vm.chargeFuel(1); err != nil {
		return start, 0, err
	}
	b := &vm.arrayBatch
	*b = arrayCallbackBatch{
		kind: kind, pv: pv, depth: len(vm.frames), i: start, end: end,
		epoch: vm.gcEpoch, sourceProto: vm.arena.ArrayProto(off), protoEpoch: vm.arena.PrototypeEpoch(),
		params: plan.paramCount, locals: plan.localCount, initial: plan.initial,
	}
	defer vm.clearArrayBatch()
	var result value.Value
	idx := value.Int32(int32(start))
	if kind == batchReduce {
		result, err = vm.callSimple4(plan, pv+1, vm.pinVals[pv+2], el, idx, src)
	} else {
		if kind == batchFilter {
			vm.pinVals[pv+4] = el
		}
		result, err = vm.callSimple3(plan, pv+1, pv+2, el, idx, src)
	}
	if err != nil {
		return b.i, b.out, err
	}
	if b.kind == 0 && vm.abortedArrayBatch.kind != 0 {
		b = &vm.abortedArrayBatch
	}
	if !b.finished {
		// A return that needed the slow unwinder (e.g. finally) has already
		// popped the frame. Commit that result, but don't reuse the frame.
		err = vm.finishArrayBatchResult(b, result)
		b.i++
	}
	return b.i, b.out, err
}

func (vm *VM) arrayBatchOutput(b *arrayCallbackBatch, result value.Value) (idx uint32, val value.Value, write bool) {
	switch b.kind {
	case batchMap:
		return uint32(b.i), result, true
	case batchFilter:
		if vm.isTruthy(result) {
			return uint32(b.out), vm.pinVals[b.pv+4], true
		}
	case batchReduce:
		vm.pinVals[b.pv+2] = result
	}
	return 0, value.Undefined(), false
}

func (vm *VM) finishArrayBatchResult(b *arrayCallbackBatch, result value.Value) error {
	idx, val, write := vm.arrayBatchOutput(b, result)
	if write {
		if err := vm.arraySet(vm.pinVals[b.pv+3].RefOffset(), idx, val); err != nil {
			return err
		}
		b.out++
	}
	if b.kind == batchFilter {
		vm.pinVals[b.pv+4] = value.Undefined()
	}
	return nil
}

// advanceArrayBatch runs at the callback's return boundary, after the normal
// frame/operand/locals pop. The reusable frame slot retains its immutable
// metadata; the next callback resets locals and pc before making it live.
//
//go:noinline
func (vm *VM) advanceArrayBatch(result value.Value, fuelLimit, fuelRem, stepCount uint64) (uint64, bool, error) {
	b := &vm.arrayBatch
	idx, val, write := vm.arrayBatchOutput(b, result)
	if write {
		resOff := vm.pinVals[b.pv+3].RefOffset()
		if fuelRem != 0 && !vm.interrupted.Load() && vm.arena.TryAppendDense(resOff, idx, val) {
			fuelRem--
		} else {
			vm.fuelUsed, vm.stepCount = fuelLimit-fuelRem, stepCount
			if err := vm.arraySet(resOff, idx, val); err != nil {
				return 0, false, err
			}
			fuelRem = fuelLimit - vm.fuelUsed
		}
		b.out++
	}
	if b.kind == batchFilter {
		vm.pinVals[b.pv+4] = value.Undefined()
	}
	b.i++
	if !b.replaced && b.i < b.end && vm.gcEpoch == b.epoch && vm.arena.PrototypeEpoch() == b.protoEpoch && fuelRem >= 2 && !vm.interrupted.Load() {
		src := vm.pinVals[b.pv]
		off := src.RefOffset()
		if vm.arena.ArrayPropTable(off) == arena.NullOffset && vm.arena.ArrayProto(off) == b.sourceProto && int64(vm.arena.ArrayLen(off)) >= b.end {
			if el, ok := vm.arena.ArrayHasDenseElem(off, uint32(b.i)); ok {
				vm.reuseArrayCallbackFrame(el, src)
				return fuelRem - 2, true, nil // per-index and locals initialization
			}
		}
	}
	vm.fuelUsed, vm.stepCount = fuelLimit-fuelRem, stepCount
	b.finished = true
	return fuelRem, false, nil
}

func (vm *VM) reuseArrayCallbackFrame(el, src value.Value) {
	b := &vm.arrayBatch
	vm.frames = vm.frames[:b.depth+1]
	f := &vm.frames[b.depth]
	f.pc = 0
	vm.localsBuf = vm.localsBuf[:f.baseLP+b.locals]
	f.locals = vm.localsBuf[f.baseLP:]
	args := [4]value.Value{el, value.Int32(int32(b.i)), src}
	argc := 3
	if b.kind == batchReduce {
		args = [4]value.Value{vm.pinVals[b.pv+2], el, args[1], src}
		argc = 4
	} else if b.kind == batchFilter {
		vm.pinVals[b.pv+4] = el
	}
	n := min(argc, b.params)
	copy(f.locals[:n], args[:n])
	copy(f.locals[n:], b.initial[n:b.locals])
}

func (vm *VM) abandonArrayBatch(stopDepth int) {
	if b := &vm.arrayBatch; b.kind != 0 && stopDepth <= b.depth {
		vm.arrayBatch = arrayCallbackBatch{}
	}
}

func (vm *VM) clearArrayBatch() {
	vm.arrayBatch = arrayCallbackBatch{}
	vm.abortedArrayBatch = arrayCallbackBatch{}
}
