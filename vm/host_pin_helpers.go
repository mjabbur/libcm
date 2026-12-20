package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

// PushPinOff pins an arena cell offset on the VM's internal pinOffs stack without heap allocation.
func (vm *VM) PushPinOff(off uint32) int {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, off)
	return po
}

// GetPinOff reads the potentially GC-updated arena cell offset at pin stack index idx.
func (vm *VM) GetPinOff(idx int) uint32 {
	return vm.pinOffs[idx]
}

// PopPinOff pops the pinOffs stack back to idx and returns the latest pinned offset.
func (vm *VM) PopPinOff(idx int) uint32 {
	off := vm.pinOffs[idx]
	vm.pinOffs = vm.pinOffs[:idx]
	return off
}

// NewObjectWithCap allocates a plain JS object with pre-sized property table capacity for propCount entries.
func (vm *VM) NewObjectWithCap(propCount uint32) (value.Value, error) {
	proto := vm.arena.GetRoot(arena.RootObjectProto)
	propCap := arena.PropTableCapForCount(propCount)
	var (
		off uint32
		err error
	)
	if propCap > 0 {
		off, err = vm.allocObjectWithPropCap(proto, propCap)
	} else {
		off, err = vm.allocObject(proto)
	}
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

// ObjectSetPinned sets property key on the pinned object at pinOffs[objPinIdx].
func (vm *VM) ObjectSetPinned(objPinIdx int, key string, val value.Value) error {
	return vm.objectSetName(vm.pinOffs[objPinIdx], key, val)
}

// ObjectSetPinnedAtom sets property key on the pinned object and returns its interned keyAtom.
func (vm *VM) ObjectSetPinnedAtom(objPinIdx int, key string, val value.Value) (uint32, error) {
	return vm.objectSetPinnedAtom(objPinIdx, key, val, false)
}

// ObjectSetPinnedFreshAtom interns key and inserts into an unpublished object.
func (vm *VM) ObjectSetPinnedFreshAtom(objPinIdx int, key string, val value.Value) (uint32, error) {
	return vm.objectSetPinnedAtom(objPinIdx, key, val, true)
}

func (vm *VM) objectSetPinnedAtom(objPinIdx int, key string, val value.Value, fresh bool) (uint32, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, val)
	keyAtom, err := vm.internString(key)
	objOff := vm.pinOffs[objPinIdx]
	val = vm.pinVals[pv]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return arena.NullOffset, err
	}
	epoch := vm.gcEpoch
	if fresh {
		if err := vm.chargeFuel(1); err != nil {
			return arena.NullOffset, err
		}
		if vm.arena.TryInsertFreshProp(objOff, keyAtom, val) {
			return keyAtom, nil
		}
		err = vm.objectSetNoFuel(objOff, keyAtom, val)
	} else {
		err = vm.objectSet(objOff, keyAtom, val)
	}
	if err != nil {
		return arena.NullOffset, err
	}
	if vm.gcEpoch != epoch {
		// A slow insertion can compact after interning. The table now
		// contains the reloaded key; don't return the pre-GC atom.
		keyAtom, _ = vm.arena.FindInternedString(key)
	}
	return keyAtom, nil
}

// ObjectSetPinnedFreshWithAtom inserts into an unpublished, pre-sized object.
// keyAtom and val must be current (the object is rooted by objPinIdx).
func (vm *VM) ObjectSetPinnedFreshWithAtom(objPinIdx int, keyAtom uint32, keyLen int, val value.Value) error {
	if err := vm.chargeFuel(2 + uint64(keyLen)/32); err != nil {
		return err
	}
	objOff := vm.pinOffs[objPinIdx]
	if vm.arena.TryInsertFreshProp(objOff, keyAtom, val) {
		return nil
	}
	return vm.objectSetNoFuel(objOff, keyAtom, val)
}

// ObjectSetPinnedWithAtom sets property keyAtom on the pinned object, charging the same interning fuel.
func (vm *VM) ObjectSetPinnedWithAtom(objPinIdx int, keyAtom uint32, keyLen int, val value.Value) error {
	if err := vm.chargeFuel(2 + uint64(keyLen)/32); err != nil {
		return err
	}
	objOff := vm.pinOffs[objPinIdx]
	err := vm.arena.ObjectSet(objOff, keyAtom, val)
	if err == nil {
		return nil
	}
	return vm.objectSetSlow(objOff, keyAtom, val, err)
}

func (vm *VM) objectSetSlow(objOff, keyAtom uint32, val value.Value, err error) error {
	if err == libcm.ErrOutOfMemory || errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, objOff, keyAtom)
		vm.pinVals = append(vm.pinVals, val)
		vm.collectGC()
		objOff = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		err = vm.arena.ObjectSet(objOff, keyAtom, val)
	}
	return err
}

// ArrayPushPinned appends val to the pinned array at pinOffs[arrPinIdx].
func (vm *VM) ArrayPushPinned(arrPinIdx int, val value.Value) error {
	_, err := vm.arrayPush(vm.pinOffs[arrPinIdx], val)
	return err
}

// AllocStringBytes allocates a KindString cell from raw UTF-8 bytes without an extra Go string copy.
func (vm *VM) AllocStringBytes(b []byte) (uint32, error) {
	if len(b) == 0 {
		return vm.allocString("")
	}
	s := unsafe.String(unsafe.SliceData(b), len(b))
	return vm.allocString(s)
}

// SetHostMethod creates a native HostFunc object without pinOff defer closures and
// sets it as property name on the pinned object at pinOffs[objPinIdx].
func (vm *VM) SetHostMethod(objPinIdx int, name string, fn HostFunc) error {
	if fn == nil {
		return fmt.Errorf("libcm: nil host function %q", name)
	}
	id := vm.appendNative(nativeEntry{
		name: name,
		kind: NativeHostSync,
		fn: func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			return fn(vm, args)
		},
	})
	fnProto := vm.arena.GetRoot(arena.RootFunctionProto)
	off, err := vm.arena.AllocObjectWithPropCap(fnProto, 2)
	if err == libcm.ErrOutOfMemory {
		vm.collectGC()
		fnProto = vm.arena.GetRoot(arena.RootFunctionProto)
		off, err = vm.arena.AllocObjectWithPropCap(fnProto, 2)
	}
	if err != nil {
		return err
	}
	vm.arena.SetCellFlags(off, objFlagNativeFn)
	poFn := vm.PushPinOff(off)
	err = vm.objectDefineProp(off, vm.atoms.slotNativeID, value.Int32(id), arena.PropFlagDefault)
	fnOff := vm.PopPinOff(poFn)
	if err != nil {
		return err
	}
	return vm.objectSetName(vm.pinOffs[objPinIdx], name, value.ObjectRef(fnOff))
}

// ObjectSetPinnedKeyOff sets property keyOff (an existing KindString cell in the arena)
// on the pinned object at pinOffs[objPinIdx] without re-interning a Go string.
func (vm *VM) ObjectSetPinnedKeyOff(objPinIdx int, keyOff uint32, val value.Value) error {
	keyLen := int(vm.arena.StringLen(keyOff))
	if err := vm.chargeFuel(2 + uint64(keyLen)/32); err != nil {
		return err
	}
	objOff := vm.pinOffs[objPinIdx]
	err := vm.arena.ObjectSet(objOff, keyOff, val)
	if err == nil {
		return nil
	}
	return vm.objectSetSlow(objOff, keyOff, val, err)
}
