package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

//go:noinline
func (vm *VM) learnLiteralTemplate(t *literalTemplate, e *openLitState, keys *[8]uint32) {
	capVal := arena.PropTableCapForCount(uint32(e.want))
	var used uint32 // eight properties need at most sixteen slots
	var slots [8]uint8
	var costs [8]uint16
	for i, key := range keys[:e.want] {
		if vm.arena.CellFlagsOf(key)&arena.StrFlagInterned == 0 {
			return
		}
		if b, ok := vm.arena.StringFirstByte(key); ok && b == 0 {
			return
		}
		for _, prev := range keys[:i] {
			if key == prev {
				return
			}
		}
		cost := 2 + vm.arena.StringLen(key)/32
		if cost > 0xFFFF {
			return
		}
		slot := vm.arena.StringHash(key) & (capVal - 1)
		for used&(1<<slot) != 0 {
			slot = (slot + 1) & (capVal - 1)
		}
		used |= 1 << slot
		slots[i] = uint8(slot)
		costs[i] = uint16(cost)
	}
	vm.hot.litTplSeq++
	if vm.hot.litTplSeq == 0 {
		vm.hot.litTplSeq = 1
	}
	*t = literalTemplate{seq: vm.hot.litTplSeq, epoch: vm.gcEpoch, protoKey: e.protoKey, pc: e.pc, capVal: capVal, costs: costs, count: e.want, keys: *keys, slots: slots}
}

func (vm *VM) tryLiteralSlot(off, key uint32, val value.Value, flags uint16, fuel uint64) (uint64, bool) {
	hot := vm.hot
	epoch := vm.gcEpoch
	for i := int(hot.openLitTop) - 1; i >= 0; i-- {
		e := &hot.openLit[i]
		if e.objOff != off || e.epoch != epoch {
			continue
		}
		if !e.matched {
			return 0, false
		}
		t := &hot.litTemplates[e.tplIdx]
		step := e.count
		// Require the template generation and the object's current property
		// table to match the open state: a reentrant literal can replace
		// hot.litTemplates[e.tplIdx] or grow the table while this state is open,
		// and the main dispatch path checks both (ops.go OpDefineProp).
		if flags == 7 && step < e.want && t.count == e.want && t.epoch == epoch && t.seq == e.tplSeq &&
			t.protoKey == e.protoKey && t.pc == e.pc &&
			t.keys[step] == key && fuel >= uint64(t.costs[step]) &&
			vm.arena.PropTableOffOf(off, arena.KindObject) == e.ptOff &&
			vm.arena.TryInsertLiteralSlotChecked(off, key, uint32(t.slots[step]), uint32(step), t.capVal, objFlagFrozen, val) {
			e.count = step + 1
			if e.count == e.want {
				hot.openLitTop = uint8(i)
			} else {
				hot.openLitTop = uint8(i + 1)
			}
			return uint64(t.costs[step]), true
		}
		// Nothing was pre-populated. The entries already written are exactly
		// the prefix the generic linear probe would have inserted.
		e.matched, e.want = false, 0
		return 0, false
	}
	return 0, false
}

//go:noinline
func (vm *VM) tryDefineLiteralProp(obj, key, val value.Value, flags uint16, fuel uint64) (uint64, bool) {
	if !obj.IsObject() || !key.IsString() || len(vm.modList) != 0 || vm.hasNonExtensible {
		return 0, false
	}
	off, keyOff := obj.RefOffset(), key.RefOffset()
	if cost, ok := vm.tryLiteralSlot(off, keyOff, val, flags, fuel); ok {
		return cost, true
	}
	if vm.arena.CellKindOf(off) != arena.KindObject || vm.arena.CellFlagsOf(off)&objFlagFrozen != 0 {
		return 0, false
	}
	cost := 2 + uint64(vm.arena.StringLen(keyOff))/32
	if fuel < cost {
		return 0, false
	}
	if b, ok := vm.arena.StringFirstByte(keyOff); ok && b == 0 {
		return 0, false
	}
	objProto, arrProto := vm.cachedRootProtos()
	if flags == 7 && vm.arena.CellFlagsOf(keyOff)&arena.StrFlagInterned != 0 && off != objProto && off != arrProto &&
		vm.arena.TryDefineLiteralData(off, keyOff, val) {
		vm.noteOpenLitProp(off, keyOff)
		return cost, true
	}
	return cost, vm.tryDefinePropSlow(off, keyOff, val, flags, objProto, arrProto)
}
