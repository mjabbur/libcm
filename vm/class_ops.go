package vm

import (
	"fmt"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) execDefineProp(obj, key, val value.Value, flBits uint16) error {
	if !obj.IsObject() {
		return nil
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uVal := vm.pinVal(&val)
	defer uVal()
	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return err
	}
	uKey := vm.pinOff(&keyAtom)
	defer uKey()
	if curVal, curFl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom); found {
		_ = curVal
		if (curFl & arena.PropFlagConfigurable) == 0 {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot redefine property: %s", vm.keyAtomLabel(keyAtom)))
		}
	} else {
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return err
		}
		if !ext {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
		}
	}
	flags := arena.PropFlagLive
	if flBits&1 != 0 {
		flags |= arena.PropFlagEnumerable
	}
	if flBits&2 != 0 {
		flags |= arena.PropFlagWritable
	}
	if flBits&4 != 0 {
		flags |= arena.PropFlagConfigurable
	}
	return vm.objectDefineProp(obj.RefOffset(), keyAtom, val, flags)
}

func (vm *VM) execDefineAccessor(obj, key, fnVal value.Value, flBits uint16) error {
	if !obj.IsObject() || !fnVal.IsObject() {
		return nil
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uFn := vm.pinVal(&fnVal)
	defer uFn()
	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return err
	}
	uKey := vm.pinOff(&keyAtom)
	defer uKey()

	isSetter := (flBits & 1) != 0
	isEnum := (flBits & 2) != 0
	isPrivate := vm.arena.CellKindOf(keyAtom) == arena.KindSymbol && (vm.arena.CellFlagsOf(keyAtom)&arena.SymFlagPrivate) != 0
	flags := arena.PropFlagLive | arena.PropFlagAccessor
	if !isPrivate {
		flags |= arena.PropFlagConfigurable
	}
	if isEnum {
		flags |= arena.PropFlagEnumerable
	}

	// Merge with an existing accessor on the same key if present.
	var gOff, sOff uint32
	if curVal, curFl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom); found {
		if !isPrivate && (curFl&arena.PropFlagConfigurable) == 0 {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot redefine property: %s", vm.keyAtomLabel(keyAtom)))
		}
		if (curFl&arena.PropFlagAccessor) != 0 && curVal.IsInternal() {
			gOff, sOff = vm.arena.AccessorHandles(curVal.RefOffset())
			if isPrivate && ((isSetter && sOff != arena.NullOffset) || (!isSetter && gOff != arena.NullOffset)) {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot initialize private accessor %s twice on the same object", vm.keyAtomLabel(keyAtom)))
			}
		} else if isPrivate {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot initialize private accessor %s twice on the same object", vm.keyAtomLabel(keyAtom)))
		}
	} else {
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return err
		}
		if !ext {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
		}
	}
	if isSetter {
		sOff = fnVal.RefOffset()
	} else {
		gOff = fnVal.RefOffset()
	}
	accOff, err := vm.allocAccessor(gOff, sOff)
	if err != nil {
		return err
	}
	if vm.arena.CellKindOf(fnVal.RefOffset()) == arena.KindClosure && vm.closureOwnNameAtom(fnVal.RefOffset()) == vm.atoms.empty {
		prefix := "get "
		if isSetter {
			prefix = "set "
		}
		keyStr := ""
		switch vm.arena.CellKindOf(keyAtom) {
		case arena.KindString:
			keyStr = vm.arena.ReadString(keyAtom)
		case arena.KindSymbol:
			if desc, ok := vm.symbolDescriptionString(keyAtom); ok {
				keyStr = "[" + desc + "]"
			}
		}
		if err := vm.setAnonymousFuncName(fnVal, prefix+keyStr); err != nil {
			return err
		}
	}
	return vm.objectDefineProp(obj.RefOffset(), keyAtom, value.InternalRef(accOff), flags)
}

func (vm *VM) execSetupClass(ctorVal, superVal value.Value, hasSuper bool) (value.Value, value.Value, error) {
	uCtor := vm.pinVal(&ctorVal)
	defer uCtor()
	uSuper := vm.pinVal(&superVal)
	defer uSuper()

	parentProto := vm.arena.GetRoot(arena.RootObjectProto)
	if hasSuper {
		if superVal.IsNull() {
			parentProto = arena.NullOffset
		} else {
			if !vm.isConstructor(superVal) {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Class extends value is not a constructor or null")
			}
			pv, err := vm.getPropertyAtom(superVal, vm.atoms.prototype)
			if err != nil {
				return value.Undefined(), value.Undefined(), err
			}
			if pv.IsNull() {
				parentProto = arena.NullOffset
			} else if pv.IsObject() {
				parentProto = pv.RefOffset()
			} else {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Class extends value does not have valid prototype property")
			}
		}
	}

	protoOff, err := vm.allocObject(parentProto)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uProto := vm.pinOff(&protoOff)
	defer uProto()

	// protoObj.constructor = ctor (writable, configurable, non-enumerable)
	if err := vm.objectDefineProp(protoOff, vm.atoms.constructor, ctorVal, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	// ctor.prototype = protoObj (non-writable, non-enumerable, non-configurable)
	if err := vm.objectDefineProp(ctorVal.RefOffset(), vm.atoms.prototype, value.ObjectRef(protoOff), arena.PropFlagLive); err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	// If extends non-null super, set ctor's [[Prototype]] to super so static methods inherit!
	if hasSuper && superVal.IsObject() {
		vm.arena.SetClosureProto(ctorVal.RefOffset(), superVal.RefOffset())
	}

	return ctorVal, value.ObjectRef(protoOff), nil
}

func (vm *VM) execSuperCall(frameIdx int, args []value.Value) (value.Value, error) {
	f := &vm.frames[frameIdx]
	superOff := vm.protoOf(f.closureOff)
	if superOff == arena.NullOffset {
		return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
	}
	superVal := value.ObjectRef(superOff)
	if !vm.isCallable(superVal) {
		return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
	}
	newTarget := f.newTarget
	if newTarget.IsUndefined() {
		newTarget = value.ObjectRef(f.closureOff)
	}

	res, err := vm.constructValue(superVal, newTarget, args)
	if err != nil {
		return value.Undefined(), err
	}
	// Refresh frame pointer after potential GC / stack reallocation.
	if !vm.frames[frameIdx].thisVal.IsTDZ() {
		return value.Undefined(), vm.throwNewError("ReferenceError", "Super constructor may only be called once")
	}
	vm.frames[frameIdx].thisVal = res
	vm.frames[frameIdx].newObj = res
	return res, nil
}

func (vm *VM) constructValue(callee, newTarget value.Value, args []value.Value) (value.Value, error) {
	savedVals := len(vm.pinnedVals)
	vm.pinnedVals = append(vm.pinnedVals, &callee, &newTarget)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()

	off := callee.RefOffset()
	kind := vm.arena.CellKindOf(off)

	if kind == arena.KindProxy {
		return vm.proxyConstruct(off, args, newTarget)
	}

	if kind == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
		// Unwrap bound function wrapper before constructing.
		if target, hasBound := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget); hasBound {
			if !vm.isConstructor(target) {
				return value.Undefined(), vm.throwNewError("TypeError", "function is not a constructor")
			}
			bArgsVal, _ := vm.arena.ObjectGet(off, vm.atoms.slotBoundArgs)
			var combined []value.Value
			if bArgsVal.IsObject() && vm.arena.CellKindOf(bArgsVal.RefOffset()) == arena.KindArray {
				bn := vm.arena.ArrayLen(bArgsVal.RefOffset())
				combined = make([]value.Value, 0, int(bn)+len(args))
				for i := uint32(0); i < bn; i++ {
					combined = append(combined, vm.arena.ArrayGet(bArgsVal.RefOffset(), i))
				}
			}
			combined = append(combined, args...)
			if newTarget == callee {
				newTarget = target
			}
			return vm.constructValue(target, newTarget, combined)
		}
		// Native super constructor (e.g. `class MyError extends Error` or `class MyArray extends Array`).
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return value.Undefined(), vm.throwNewError("TypeError", "invalid native constructor")
		}
		nid := int(nidVal.AsInt32())
		if nid < 0 || nid >= len(vm.natives) {
			return value.Undefined(), vm.throwNewError("TypeError", "unknown native constructor")
		}
		if !vm.natives[nid].isCtor {
			return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a constructor", vm.natives[nid].name))
		}
		callThis := value.Undefined()
		if newTarget.IsObject() {
			callThis = newTarget
		}
		res, err := vm.natives[nid].fn(vm, callThis, args, true)
		if err != nil {
			return value.Undefined(), err
		}
		// Set prototype of newly constructed object to newTarget.prototype if available.
		if !vm.natives[nid].handlesNewTarget && res.IsObject() && newTarget.IsObject() {
			uRes := vm.pinVal(&res)
			pv, err := vm.getPropertyAtom(newTarget, vm.atoms.prototype)
			uRes()
			if err != nil {
				return value.Undefined(), err
			}
			if pv.IsObject() {
				switch vm.arena.CellKindOf(res.RefOffset()) {
				case arena.KindObject:
					vm.arena.SetObjectProto(res.RefOffset(), pv.RefOffset())
				case arena.KindArray:
					vm.arena.SetArrayProto(res.RefOffset(), pv.RefOffset())
				}
			}
		}
		return res, nil
	}

	if kind == arena.KindClosure {
		stopDepth := len(vm.frames)
		if err := vm.invokeCallableWithNewTarget(callee, value.Undefined(), newTarget, args, true); err != nil {
			return value.Undefined(), err
		}
		return vm.runLoop(stopDepth)
	}

	return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
}

func (vm *VM) execSuperGet(home, recv value.Value, keyAtom uint32) (value.Value, error) {
	if !home.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read properties of null (super)")
	}
	superProto := vm.protoOf(home.RefOffset())
	if superProto == arena.NullOffset {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read properties of null (super)")
	}
	return vm.lookupProtoChainWithReceiver(superProto, keyAtom, recv)
}

func (vm *VM) execSuperSet(home, recv value.Value, keyAtom uint32, val value.Value) error {
	if !home.IsObject() {
		return vm.throwNewError("TypeError", "Cannot set properties of null (super)")
	}
	uRecv := vm.pinVal(&recv)
	defer uRecv()
	uVal := vm.pinVal(&val)
	defer uVal()
	uKey := vm.pinOff(&keyAtom)
	defer uKey()

	superProto := vm.protoOf(home.RefOffset())
	if superProto == arena.NullOffset {
		return vm.throwNewError("TypeError", "Cannot set properties of null (super)")
	}
	if pVal, pFl, found := vm.lookupProtoChainEntry(superProto, keyAtom); found {
			if (pFl & arena.PropFlagAccessor) != 0 {
				var setter uint32
				if pVal.IsInternal() {
					_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
				}
				if setter == arena.NullOffset {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
				}
				_, err := vm.callValue(value.ObjectRef(setter), recv, []value.Value{val})
				return err
			}
			if (pFl & arena.PropFlagWritable) == 0 {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
			}
	}
	return vm.setPropertyAtom(recv, keyAtom, val)
}

func (vm *VM) execDefinePrivateField(obj, privSym, val value.Value, flBits uint16) error {
	if !obj.IsObject() || !privSym.IsSymbol() {
		return vm.throwNewError("TypeError", "Cannot define private field on non-object")
	}
	if vm.arena.ObjectHas(obj.RefOffset(), privSym.RefOffset()) {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot initialize private field %s twice on the same object", vm.symbolToString(privSym.RefOffset())))
	}
	uObj := vm.pinVal(&obj)
	uSym := vm.pinVal(&privSym)
	uVal := vm.pinVal(&val)
	ext, err := vm.isExtensibleVal(obj)
	uVal()
	uSym()
	uObj()
	if err != nil {
		return err
	}
	if !ext {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define private field %s on non-extensible object", vm.symbolToString(privSym.RefOffset())))
	}
	flags := arena.PropFlagLive
	if flBits&1 != 0 {
		flags |= arena.PropFlagWritable
	}
	return vm.objectDefineProp(obj.RefOffset(), privSym.RefOffset(), val, flags)
}

func (vm *VM) execGetPrivate(obj, privSym value.Value) (value.Value, error) {
	if !obj.IsObject() || !privSym.IsSymbol() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from non-object")
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck != arena.KindObject && ck != arena.KindClosure {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from an object whose class did not declare it")
	}
	val, fl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), privSym.RefOffset())
	if !found {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from an object whose class did not declare it")
	}
	if (fl & arena.PropFlagAccessor) != 0 {
		if !val.IsInternal() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private getter-less accessor")
		}
		getter, _ := vm.arena.AccessorHandles(val.RefOffset())
		if getter == arena.NullOffset {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private getter-less accessor")
		}
		return vm.callValue(value.ObjectRef(getter), obj, nil)
	}
	return val, nil
}

func (vm *VM) execSetPrivate(obj, privSym, val value.Value) error {
	if !obj.IsObject() || !privSym.IsSymbol() {
		return vm.throwNewError("TypeError", "Cannot write private member to non-object")
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck != arena.KindObject && ck != arena.KindClosure {
		return vm.throwNewError("TypeError", "Cannot write private member to an object whose class did not declare it")
	}
	curVal, curFl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), privSym.RefOffset())
	if !found {
		return vm.throwNewError("TypeError", "Cannot write private member to an object whose class did not declare it")
	}
	if (curFl & arena.PropFlagAccessor) != 0 {
		var setter uint32
		if curVal.IsInternal() {
			_, setter = vm.arena.AccessorHandles(curVal.RefOffset())
		}
		if setter == arena.NullOffset {
			return vm.throwNewError("TypeError", "Private accessor has only a getter")
		}
		_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
		return err
	}
	if (curFl & arena.PropFlagWritable) == 0 {
		return vm.throwNewError("TypeError", "Cannot assign to read only private method")
	}
	return vm.objectSet(obj.RefOffset(), privSym.RefOffset(), val)
}
