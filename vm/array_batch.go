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
		var truthy bool
		if result.IsBool() {
			truthy = result.AsBool()
		} else {
			truthy = vm.isTruthy(result)
		}
		if truthy {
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

// advanceArrayBatch runs at the callback's return boundary with the operand
// stack reset to f.baseSP. On the fast path (mode == 2), vm.frames and
// vm.localsBuf remain untouched and locals are reset in place so runLoopImpl
// can jump directly to pc = 0 without reloading frame state. When slow growth
// runs (mode == 1), the frame is popped prior to vm.arraySet and re-opened so
// runLoopImpl reloads via continue frames. On completion/error (mode == 0),
// the callback frame and its locals are popped.
//
//go:noinline
func (vm *VM) advanceArrayBatch(f *callFrame, locals []value.Value, result value.Value, fuelLimit, fuelRem, stepCount uint64) (uint64, uint8, error) {
	b := &vm.arrayBatch
	var idx uint32
	var val value.Value
	var write bool
	switch b.kind {
	case batchMap:
		idx, val, write = uint32(b.i), result, true
	case batchFilter:
		var truthy bool
		if result.IsBool() {
			truthy = result.AsBool()
		} else {
			truthy = vm.isTruthy(result)
		}
		if truthy {
			idx, val, write = uint32(b.out), vm.pinVals[b.pv+4], true
		}
	case batchReduce:
		vm.pinVals[b.pv+2] = result
	}

	interrupted := vm.interrupted.Load()
	buf := vm.arena.Bytes()
	popped := false
	if write {
		resOff := uint32(vm.pinVals[b.pv+3])
		appended := false
		baseEnd := vm.arena.BaseEnd()
		if fuelRem != 0 && !interrupted && resOff > vm.arena.MaxWatchedPrototype() && resOff >= baseEnd &&
			arena.LEU32(buf[resOff+arena.ArrPropTableOff:]) == arena.NullOffset {
			elems := arena.LEU32(buf[resOff+arena.ArrElemsOff:])
			if elems >= baseEnd && elems != arena.NullOffset {
				lc := arena.LEU64(buf[elems+arena.VaLenOff:])
				vaLen, vaCap := uint32(lc), uint32(lc>>32)
				if idx == vaLen && idx < vaCap {
					arena.LEPutU64(buf[elems+arena.VaDataOff+idx*8:], uint64(val))
					arena.LEPutU32(buf[elems+arena.VaLenOff:], idx+1)
					if idx >= arena.LEU32(buf[resOff+arena.ArrLenOff:]) {
						arena.LEPutU32(buf[resOff+arena.ArrLenOff:], idx+1)
					}
					fuelRem--
					appended = true
				}
			}
		}
		if !appended {
			if f.baseLP >= 0 {
				vm.localsBuf = vm.localsBuf[:f.baseLP]
			}
			vm.frames = vm.frames[:b.depth]
			popped = true
			vm.fuelUsed, vm.stepCount = fuelLimit-fuelRem, stepCount
			if err := vm.arraySet(resOff, idx, val); err != nil {
				if b.kind == batchFilter {
					vm.pinVals[b.pv+4] = value.Undefined()
				}
				return 0, 0, err
			}
			fuelRem = fuelLimit - vm.fuelUsed
			buf = vm.arena.Bytes()
		}
		b.out++
	}
	b.i++
	if !b.replaced && b.i < b.end && vm.gcEpoch == b.epoch && vm.arena.PrototypeEpoch() == b.protoEpoch && fuelRem >= 2 && !interrupted {
		src := vm.pinVals[b.pv]
		off := uint32(src)
		if arena.LEU32(buf[off+arena.ArrPropTableOff:]) == arena.NullOffset &&
			arena.LEU32(buf[off+arena.ArrProtoOff:]) == b.sourceProto {
			el64 := arena.LEU64(buf[off+arena.ArrElemsOff:])
			elems, arrLen := uint32(el64), uint32(el64>>32)
			nextIdx := uint32(b.i)
			if int64(arrLen) >= b.end && elems != arena.NullOffset && nextIdx < arena.LEU32(buf[elems+arena.VaLenOff:]) {
				el := value.Value(arena.LEU64(buf[elems+arena.VaDataOff+nextIdx*8:]))
				if el != value.Hole() {
					if popped {
						vm.reuseArrayCallbackFrame(el, src)
						return fuelRem - 2, 1, nil
					}
					if b.kind != batchReduce {
						if b.kind == batchFilter {
							vm.pinVals[b.pv+4] = el
						}
						if b.locals == 1 && b.params >= 1 {
							locals[0] = el
							return fuelRem - 2, 2, nil
						}
					} else if b.locals == 2 && b.params >= 2 {
						locals[0] = vm.pinVals[b.pv+2]
						locals[1] = el
						return fuelRem - 2, 2, nil
					}
					vm.resetArrayCallbackLocals(b, locals, el, src)
					return fuelRem - 2, 2, nil
				}
			}
		}
	}
	if b.kind == batchFilter {
		vm.pinVals[b.pv+4] = value.Undefined()
	}
	if !popped {
		if f.baseLP >= 0 {
			vm.localsBuf = vm.localsBuf[:f.baseLP]
		}
		vm.frames = vm.frames[:b.depth]
	}
	vm.fuelUsed, vm.stepCount = fuelLimit-fuelRem, stepCount
	b.finished = true
	return fuelRem, 0, nil
}

func (vm *VM) resetArrayCallbackLocals(b *arrayCallbackBatch, locals []value.Value, el, src value.Value) {
	if b.kind == batchFilter {
		vm.pinVals[b.pv+4] = el
	}
	if b.kind != batchReduce {
		switch b.params {
		case 0:
		case 1:
			locals[0] = el
		case 2:
			locals[0] = el
			locals[1] = value.Int32(int32(b.i))
		default:
			locals[0] = el
			locals[1] = value.Int32(int32(b.i))
			locals[2] = src
		}
		if n := min(3, b.params); b.locals > n {
			copy(locals[n:], b.initial[n:b.locals])
		}
		return
	}
	acc := vm.pinVals[b.pv+2]
	switch b.params {
	case 0:
	case 1:
		locals[0] = acc
	case 2:
		locals[0] = acc
		locals[1] = el
	case 3:
		locals[0] = acc
		locals[1] = el
		locals[2] = value.Int32(int32(b.i))
	default:
		locals[0] = acc
		locals[1] = el
		locals[2] = value.Int32(int32(b.i))
		locals[3] = src
	}
	if n := min(4, b.params); b.locals > n {
		copy(locals[n:], b.initial[n:b.locals])
	}
}

func (vm *VM) reuseArrayCallbackFrame(el, src value.Value) {
	b := &vm.arrayBatch
	vm.frames = vm.frames[:b.depth+1]
	f := &vm.frames[b.depth]
	f.pc = 0
	vm.localsBuf = vm.localsBuf[:f.baseLP+b.locals]
	locals := vm.localsBuf[f.baseLP:]
	f.locals = locals
	vm.resetArrayCallbackLocals(b, locals, el, src)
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
