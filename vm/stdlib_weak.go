package vm

import (
	"errors"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

// isValidWeakKey reports whether v can be held weakly (ECMAScript CanBeHeldWeakly):
// non-null objects/functions/proxies, or non-registered Symbols.
func (vm *VM) isValidWeakKey(v value.Value) bool {
	if v.IsObject() {
		return true
	}
	if v.IsSymbol() {
		return (vm.arena.CellFlagsOf(v.RefOffset()) & arena.SymFlagRegistered) == 0
	}
	return false
}

func (vm *VM) allocWeakMapCell(capacity uint32) (uint32, error) {
	if err := vm.chargeFuel(2 + uint64(capacity)/4); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocWeakMap(capacity)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocWeakMap(capacity)
	}
	return off, err
}

func (vm *VM) weakMapGrow(oldOff uint32) (uint32, error) {
	if err := vm.chargeFuel(4); err != nil {
		return arena.NullOffset, err
	}
	u := vm.pinOff(&oldOff)
	defer u()
	off, err := vm.arena.WeakMapGrow(oldOff)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.WeakMapGrow(oldOff)
	}
	return off, err
}

func (vm *VM) allocWeakSetCell(capacity uint32) (uint32, error) {
	if err := vm.chargeFuel(2 + uint64(capacity)/4); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocWeakSet(capacity)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocWeakSet(capacity)
	}
	return off, err
}

func (vm *VM) weakSetGrow(oldOff uint32) (uint32, error) {
	if err := vm.chargeFuel(4); err != nil {
		return arena.NullOffset, err
	}
	u := vm.pinOff(&oldOff)
	defer u()
	off, err := vm.arena.WeakSetGrow(oldOff)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.WeakSetGrow(oldOff)
	}
	return off, err
}

func (vm *VM) allocWeakRefCell(target value.Value) (uint32, error) {
	if err := vm.chargeFuel(2); err != nil {
		return arena.NullOffset, err
	}
	u := vm.pinVal(&target)
	defer u()
	off, err := vm.arena.AllocWeakRef(target)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocWeakRef(target)
	}
	return off, err
}

func (vm *VM) allocFinRegCell(callback value.Value, capacity uint32) (uint32, error) {
	if err := vm.chargeFuel(2 + uint64(capacity)/4); err != nil {
		return arena.NullOffset, err
	}
	u := vm.pinVal(&callback)
	defer u()
	off, err := vm.arena.AllocFinalizationRegistry(callback, capacity)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocFinalizationRegistry(callback, capacity)
	}
	return off, err
}

func (vm *VM) finRegGrow(oldOff uint32) (uint32, error) {
	if err := vm.chargeFuel(4); err != nil {
		return arena.NullOffset, err
	}
	u := vm.pinOff(&oldOff)
	defer u()
	off, err := vm.arena.FinRegGrow(oldOff)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.FinRegGrow(oldOff)
	}
	return off, err
}

func (vm *VM) getWeakCell(thisVal value.Value, wantKind arena.CellKind, typeName string) (uint32, error) {
	if !thisVal.IsObject() || vm.arena.CellKindOf(thisVal.RefOffset()) != arena.KindObject {
		return arena.NullOffset, vm.throwNewError("TypeError", "Method "+typeName+" called on incompatible receiver")
	}
	// Brand checks do not allocate; the receiver and arguments may still be
	// needed by the caller after this lookup.
	v, ok := vm.objectGetName(thisVal.RefOffset(), slotWeakData)
	if !ok || !v.IsInternal() || vm.arena.CellKindOf(v.RefOffset()) != wantKind {
		return arena.NullOffset, vm.throwNewError("TypeError", "Method "+typeName+" called on incompatible receiver")
	}
	return v.RefOffset(), nil
}

func (vm *VM) weakMapSetEntry(objOff uint32, key, val value.Value) error {
	uObj := vm.pinOff(&objOff)
	defer uObj()
	uK := vm.pinVal(&key)
	defer uK()
	uV := vm.pinVal(&val)
	defer uV()

	cellOff, err := vm.getWeakCell(value.ObjectRef(objOff), arena.KindWeakMap, "WeakMap.prototype.set")
	if err != nil {
		return err
	}
	if vm.arena.WeakMapSet(cellOff, key, val) {
		return nil
	}
	newCell, err := vm.weakMapGrow(cellOff)
	if err != nil {
		return err
	}
	uNew := vm.pinOff(&newCell)
	defer uNew()
	if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(newCell)); err != nil {
		return err
	}
	vm.arena.WeakMapSet(newCell, key, val)
	return nil
}

func (vm *VM) weakSetAddEntry(objOff uint32, key value.Value) error {
	uObj := vm.pinOff(&objOff)
	defer uObj()
	uK := vm.pinVal(&key)
	defer uK()

	cellOff, err := vm.getWeakCell(value.ObjectRef(objOff), arena.KindWeakSet, "WeakSet.prototype.add")
	if err != nil {
		return err
	}
	if vm.arena.WeakSetAdd(cellOff, key) {
		return nil
	}
	newCell, err := vm.weakSetGrow(cellOff)
	if err != nil {
		return err
	}
	uNew := vm.pinOff(&newCell)
	defer uNew()
	if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(newCell)); err != nil {
		return err
	}
	vm.arena.WeakSetAdd(newCell, key)
	return nil
}

func (vm *VM) initWeakStdlib() error {
	symTag := vm.getWellKnown(wkSymToStringTag)
	uSymTag := vm.pinOff(&symTag)
	defer uSymTag()
	setToStringTag := func(protoOff uint32, tag string) error {
		if symTag == arena.NullOffset {
			return nil
		}
		uP := vm.pinOff(&protoOff)
		defer uP()
		tagOff, err := vm.allocString(tag)
		if err != nil {
			return err
		}
		return vm.objectDefineProp(protoOff, symTag, value.StringRef(tagOff), arena.PropFlagConfigurable)
	}

	// ---- WeakMap ----
	wmProto := vm.getWellKnown(wkWeakMapProto)
	uWMProto := vm.pinOff(&wmProto)
	defer uWMProto()
	if err := setToStringTag(wmProto, "WeakMap"); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "get", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.get")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Undefined(), nil
		}
		v, ok := vm.arena.WeakMapGet(cellOff, args[0])
		if !ok {
			return value.Undefined(), nil
		}
		return v, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "set", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if _, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.set"); err != nil {
			return value.Undefined(), err
		}
		var k, v value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			k = args[0]
		}
		if len(args) > 1 {
			v = args[1]
		}
		if !vm.isValidWeakKey(k) {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid value used as weak map key")
		}
		if err := vm.weakMapSetEntry(thisVal.RefOffset(), k, v); err != nil {
			return value.Undefined(), err
		}
		return thisVal, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.has")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Bool(false), nil
		}
		_, ok := vm.arena.WeakMapGet(cellOff, args[0])
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.delete")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Bool(false), nil
		}
		return value.Bool(vm.arena.WeakMapDelete(cellOff, args[0])), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "getOrInsert", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.getOrInsert")
		if err != nil {
			return value.Undefined(), err
		}
		var k, v value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			k = args[0]
		}
		if len(args) > 1 {
			v = args[1]
		}
		if !vm.isValidWeakKey(k) {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid value used as weak map key")
		}
		if existing, ok := vm.arena.WeakMapGet(cellOff, k); ok {
			return existing, nil
		}
		uK := vm.pinVal(&k)
		defer uK()
		uV := vm.pinVal(&v)
		defer uV()
		if err := vm.weakMapSetEntry(thisVal.RefOffset(), k, v); err != nil {
			return value.Undefined(), err
		}
		return v, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wmProto, "getOrInsertComputed", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakMap, "WeakMap.prototype.getOrInsertComputed")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "WeakMap.prototype.getOrInsertComputed requires a callable callbackfn")
		}
		k := args[0]
		if !vm.isValidWeakKey(k) {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid value used as weak map key")
		}
		if existing, ok := vm.arena.WeakMapGet(cellOff, k); ok {
			return existing, nil
		}
		cb := args[1]
		uK := vm.pinVal(&k)
		defer uK()
		uCb := vm.pinVal(&cb)
		defer uCb()
		v, err := vm.callValue(cb, value.Undefined(), []value.Value{k})
		if err != nil {
			return value.Undefined(), err
		}
		uV := vm.pinVal(&v)
		defer uV()
		if err := vm.weakMapSetEntry(thisVal.RefOffset(), k, v); err != nil {
			return value.Undefined(), err
		}
		return v, nil
	}); err != nil {
		return err
	}

	wmCtor, err := vm.registerNativeCtorWithNewTarget("WeakMap", 0, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor WeakMap requires 'new'")
		}
		protoOff, err := vm.getPrototypeFromNewTarget(newTarget, wkWeakMapProto)
		if err != nil {
			return value.Undefined(), err
		}
		objOff, err := vm.allocObject(protoOff)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		cellOff, err := vm.allocWeakMapCell(4)
		if err != nil {
			return value.Undefined(), err
		}
		uCell := vm.pinOff(&cellOff)
		defer uCell()
		if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(cellOff)); err != nil {
			return value.Undefined(), err
		}
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			mapVal := value.ObjectRef(objOff)
			uM := vm.pinVal(&mapVal)
			defer uM()
			adder, err := vm.getProp(mapVal, "set")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "WeakMap.prototype.set is not a function")
			}
			uAdder := vm.pinVal(&adder)
			defer uAdder()
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			closeOnErr := func(origErr error) (value.Value, error) {
				if isFatalVMError(origErr) {
					return value.Undefined(), origErr
				}
				var sig jsThrowSignal
				if errors.As(origErr, &sig) {
					v := sig.val
					uSig := vm.pinVal(&v)
					vm.iterCloseBestEffort(it)
					uSig()
					return value.Undefined(), jsThrowSignal{val: v}
				}
				vm.iterCloseBestEffort(it)
				return value.Undefined(), origErr
			}
			for {
				entry, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if !entry.IsObject() {
					return closeOnErr(vm.throwNewError("TypeError", "Iterator value is not an entry object"))
				}
				uE := vm.pinVal(&entry)
				k, err := vm.getElem(entry, value.Int32(0))
				if err != nil {
					uE()
					return closeOnErr(err)
				}
				uK := vm.pinVal(&k)
				v, err := vm.getElem(entry, value.Int32(1))
				if err != nil {
					uK()
					uE()
					return closeOnErr(err)
				}
				uV := vm.pinVal(&v)
				_, err = vm.callValue(adder, mapVal, []value.Value{k, v})
				uV()
				uK()
				uE()
				if err != nil {
					return closeOnErr(err)
				}
			}
			return mapVal, nil
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkWeakMapCtor, wmCtor)
	uWMCtor := vm.pinOff(&wmCtor)
	defer uWMCtor()
	if err := vm.objectDefineProp(wmCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkWeakMapProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkWeakMapProto), vm.atoms.constructor, value.ObjectRef(wmCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineGlobal("WeakMap", value.ObjectRef(wmCtor)); err != nil {
		return err
	}

	// ---- WeakSet ----
	wsProto := vm.getWellKnown(wkWeakSetProto)
	uWSProto := vm.pinOff(&wsProto)
	defer uWSProto()
	if err := setToStringTag(wsProto, "WeakSet"); err != nil {
		return err
	}
	if err := vm.setMethodLen(wsProto, "add", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if _, err := vm.getWeakCell(thisVal, arena.KindWeakSet, "WeakSet.prototype.add"); err != nil {
			return value.Undefined(), err
		}
		var k value.Value = value.Undefined()
		if len(args) > 0 {
			k = args[0]
		}
		if !vm.isValidWeakKey(k) {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid value used in weak set")
		}
		if err := vm.weakSetAddEntry(thisVal.RefOffset(), k); err != nil {
			return value.Undefined(), err
		}
		return thisVal, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wsProto, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakSet, "WeakSet.prototype.has")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Bool(false), nil
		}
		return value.Bool(vm.arena.WeakSetHas(cellOff, args[0])), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(wsProto, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakSet, "WeakSet.prototype.delete")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Bool(false), nil
		}
		return value.Bool(vm.arena.WeakSetDelete(cellOff, args[0])), nil
	}); err != nil {
		return err
	}

	wsCtor, err := vm.registerNativeCtorWithNewTarget("WeakSet", 0, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor WeakSet requires 'new'")
		}
		protoOff, err := vm.getPrototypeFromNewTarget(newTarget, wkWeakSetProto)
		if err != nil {
			return value.Undefined(), err
		}
		objOff, err := vm.allocObject(protoOff)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		cellOff, err := vm.allocWeakSetCell(4)
		if err != nil {
			return value.Undefined(), err
		}
		uCell := vm.pinOff(&cellOff)
		defer uCell()
		if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(cellOff)); err != nil {
			return value.Undefined(), err
		}
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			setVal := value.ObjectRef(objOff)
			uS := vm.pinVal(&setVal)
			defer uS()
			adder, err := vm.getProp(setVal, "add")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "WeakSet.prototype.add is not a function")
			}
			uAdder := vm.pinVal(&adder)
			defer uAdder()
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			for {
				item, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				uItem := vm.pinVal(&item)
				_, err = vm.callValue(adder, setVal, []value.Value{item})
				uItem()
				if err != nil {
					if isFatalVMError(err) {
						return value.Undefined(), err
					}
					var sig jsThrowSignal
					if errors.As(err, &sig) {
						v := sig.val
						uSig := vm.pinVal(&v)
						vm.iterCloseBestEffort(it)
						uSig()
						return value.Undefined(), jsThrowSignal{val: v}
					}
					vm.iterCloseBestEffort(it)
					return value.Undefined(), err
				}
			}
			return setVal, nil
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkWeakSetCtor, wsCtor)
	uWSCtor := vm.pinOff(&wsCtor)
	defer uWSCtor()
	if err := vm.objectDefineProp(wsCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkWeakSetProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkWeakSetProto), vm.atoms.constructor, value.ObjectRef(wsCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineGlobal("WeakSet", value.ObjectRef(wsCtor)); err != nil {
		return err
	}

	// ---- WeakRef ----
	wrProto := vm.getWellKnown(wkWeakRefProto)
	uWRProto := vm.pinOff(&wrProto)
	defer uWRProto()
	if err := setToStringTag(wrProto, "WeakRef"); err != nil {
		return err
	}
	if err := vm.setMethod(wrProto, "deref", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindWeakRef, "WeakRef.prototype.deref")
		if err != nil {
			return value.Undefined(), err
		}
		return vm.arena.WeakRefTarget(cellOff), nil
	}); err != nil {
		return err
	}

	wrCtor, err := vm.registerNativeCtor("WeakRef", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor WeakRef requires 'new'")
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "WeakRef: target must be an object or non-registered symbol")
		}
		target := args[0]
		uT := vm.pinVal(&target)
		defer uT()
		objOff, err := vm.allocObject(vm.getWellKnown(wkWeakRefProto))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		cellOff, err := vm.allocWeakRefCell(target)
		if err != nil {
			return value.Undefined(), err
		}
		uCell := vm.pinOff(&cellOff)
		defer uCell()
		if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(cellOff)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkWeakRefCtor, wrCtor)
	uWRCtor := vm.pinOff(&wrCtor)
	defer uWRCtor()
	if err := vm.objectDefineProp(wrCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkWeakRefProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkWeakRefProto), vm.atoms.constructor, value.ObjectRef(wrCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineGlobal("WeakRef", value.ObjectRef(wrCtor)); err != nil {
		return err
	}

	// ---- FinalizationRegistry ----
	frProto := vm.getWellKnown(wkFinalizationRegistryProto)
	uFRProto := vm.pinOff(&frProto)
	defer uFRProto()
	if err := setToStringTag(frProto, "FinalizationRegistry"); err != nil {
		return err
	}
	if err := vm.setMethodLen(frProto, "register", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cellOff, err := vm.getWeakCell(thisVal, arena.KindFinalizationRegistry, "FinalizationRegistry.prototype.register")
		if err != nil {
			return value.Undefined(), err
		}
		var target, heldVal, token value.Value = value.Undefined(), value.Undefined(), value.Undefined()
		if len(args) > 0 {
			target = args[0]
		}
		if len(args) > 1 {
			heldVal = args[1]
		}
		if len(args) > 2 {
			token = args[2]
		}
		if !vm.isValidWeakKey(target) {
			return value.Undefined(), vm.throwNewError("TypeError", "FinalizationRegistry.prototype.register: target must be an object or non-registered symbol")
		}
		if vm.sameValue(target, heldVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "FinalizationRegistry.prototype.register: target and holdings must not be same")
		}
		if !token.IsUndefined() && !vm.isValidWeakKey(token) {
			return value.Undefined(), vm.throwNewError("TypeError", "FinalizationRegistry.prototype.register: unregisterToken must be an object or non-registered symbol")
		}
		uT := vm.pinVal(&target)
		defer uT()
		uH := vm.pinVal(&heldVal)
		defer uH()
		uTok := vm.pinVal(&token)
		defer uTok()

		if vm.arena.FinRegRegister(cellOff, target, heldVal, token) {
			return value.Undefined(), nil
		}
		// Growing can compact the arena and remove dead registrations. Keep
		// the receiver and the new registration rooted and re-read the old
		// slot before publishing the replacement.
		newCell, err := vm.finRegGrow(cellOff)
		if err != nil {
			return value.Undefined(), err
		}
		slotAtom, _ := vm.findKeyAtom(slotWeakData)
		objOff := thisVal.RefOffset()
		oldCell, _ := vm.arena.ObjectGet(objOff, slotAtom)
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		// Updating an existing arena slot does not allocate. In particular,
		// GC must not see both copies of the registrations as live.
		if err := vm.arena.ObjectSet(objOff, slotAtom, value.InternalRef(newCell)); err != nil {
			return value.Undefined(), err
		}
		vm.arena.FinRegMoveFinalizers(oldCell.RefOffset(), newCell)
		vm.arena.FinRegRegister(newCell, target, heldVal, token)
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(frProto, "unregister", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		cellOff, err := vm.getWeakCell(thisVal, arena.KindFinalizationRegistry, "FinalizationRegistry.prototype.unregister")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isValidWeakKey(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "FinalizationRegistry.prototype.unregister: unregisterToken must be an object or non-registered symbol")
		}
		// Charge before scanning or modifying either collection. An exhausted
		// call must not perform an unmetered scan or cancel a registration.
		if err := vm.chargeFuel(vm.arena.FinRegUnregisterScanLen(cellOff)); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(vm.arena.FinRegUnregister(cellOff, args[0])), nil
	}); err != nil {
		return err
	}

	frCtor, err := vm.registerNativeCtorWithNewTarget("FinalizationRegistry", 1, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor FinalizationRegistry requires 'new'")
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "FinalizationRegistry: cleanupCallback must be a function")
		}
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		protoOff, err := vm.getPrototypeFromNewTarget(newTarget, wkFinalizationRegistryProto)
		if err != nil {
			return value.Undefined(), err
		}
		objOff, err := vm.allocObject(protoOff)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinOff(&objOff)
		defer uObj()
		cellOff, err := vm.allocFinRegCell(cb, 4)
		if err != nil {
			return value.Undefined(), err
		}
		uCell := vm.pinOff(&cellOff)
		defer uCell()
		if err := vm.objectSetName(objOff, slotWeakData, value.InternalRef(cellOff)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkFinalizationRegistryCtor, frCtor)
	uFRCtor := vm.pinOff(&frCtor)
	defer uFRCtor()
	if err := vm.objectDefineProp(frCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkFinalizationRegistryProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkFinalizationRegistryProto), vm.atoms.constructor, value.ObjectRef(frCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineGlobal("FinalizationRegistry", value.ObjectRef(frCtor)); err != nil {
		return err
	}
	return nil
}
