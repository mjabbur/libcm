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
	pv := len(vm.pinVals)
	po := len(vm.pinOffs)
	vm.pinVals = append(vm.pinVals, obj, val)
	defer vm.popPins(pv, po)

	keyAtom, err := vm.propKeyAtom(key)
	obj = vm.pinVals[pv]
	val = vm.pinVals[pv+1]
	if err != nil {
		return err
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return nil
	}
	vm.pinOffs = append(vm.pinOffs, keyAtom)

	if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy {
		descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		obj = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		keyAtom = vm.pinOffs[po]
		if err != nil {
			return err
		}
		vm.pinOffs = append(vm.pinOffs, descOff)
		if err := vm.objectSetName(descOff, "value", val); err != nil {
			return err
		}
		descOff = vm.pinOffs[po+1]
		if err := vm.objectSetName(descOff, "enumerable", value.Bool((flBits&1) != 0)); err != nil {
			return err
		}
		descOff = vm.pinOffs[po+1]
		if err := vm.objectSetName(descOff, "writable", value.Bool((flBits&2) != 0)); err != nil {
			return err
		}
		descOff = vm.pinOffs[po+1]
		if err := vm.objectSetName(descOff, "configurable", value.Bool((flBits&4) != 0)); err != nil {
			return err
		}
		obj = vm.pinVals[pv]
		keyAtom = vm.pinOffs[po]
		descOff = vm.pinOffs[po+1]
		ok, err := vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), value.ObjectRef(descOff))
		keyAtom = vm.pinOffs[po]
		if err != nil {
			return err
		}
		if !ok {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s on proxy", vm.keyAtomLabel(keyAtom)))
		}
		return nil
	}
	if len(vm.modList) > 0 && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
		if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
			ok, err := vm.moduleNsDefineOwnProperty(
				mod, isDeferred, keyAtom,
				false, false, true, true, true, true,
				val, (flBits&2) != 0, (flBits&1) != 0, (flBits&4) != 0,
			)
			keyAtom = vm.pinOffs[po]
			if err != nil {
				return err
			}
			if !ok {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s on module namespace object", vm.keyAtomLabel(keyAtom)))
			}
			return nil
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
	ext, err := vm.isExtensibleVal(obj)
	obj = vm.pinVals[pv]
	val = vm.pinVals[pv+1]
	keyAtom = vm.pinOffs[po]
	if err != nil {
		return err
	}
	if ext {
		defined, err := vm.objectDefinePropIfConfigurable(obj.RefOffset(), keyAtom, val, flags)
		keyAtom = vm.pinOffs[po]
		if err != nil {
			return err
		}
		if !defined {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot redefine property: %s", vm.keyAtomLabel(keyAtom)))
		}
		return nil
	}
	if _, curFl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom); found {
		if (curFl & arena.PropFlagConfigurable) == 0 {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot redefine property: %s", vm.keyAtomLabel(keyAtom)))
		}
		return vm.objectDefineProp(obj.RefOffset(), keyAtom, val, flags)
	}
	return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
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
	if !isPrivate && vm.isInternalKeyAtom(keyAtom) {
		return nil
	}
	isProxy := vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy
	if !isPrivate && isProxy {
		descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return err
		}
		uDesc := vm.pinOff(&descOff)
		defer uDesc()
		accProp := "get"
		if isSetter {
			accProp = "set"
		}
		if err := vm.objectSetName(descOff, accProp, fnVal); err != nil {
			return err
		}
		if err := vm.objectSetName(descOff, "enumerable", value.Bool(isEnum)); err != nil {
			return err
		}
		if err := vm.objectSetName(descOff, "configurable", value.Bool(true)); err != nil {
			return err
		}
		ok, err := vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), value.ObjectRef(descOff))
		if err != nil {
			return err
		}
		if !ok {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s on proxy", vm.keyAtomLabel(keyAtom)))
		}
		return nil
	}
	targetOff := obj.RefOffset()
	if isPrivate && isProxy {
		var err error
		targetOff, err = vm.getOrCreateProxyPrivBag(targetOff)
		if err != nil {
			return err
		}
	}
	uTarget := vm.pinOff(&targetOff)
	defer uTarget()

	flags := arena.PropFlagLive | arena.PropFlagAccessor
	if !isPrivate {
		flags |= arena.PropFlagConfigurable
	}
	if isEnum {
		flags |= arena.PropFlagEnumerable
	}

	// Merge with an existing accessor on the same key if present.
	var gOff, sOff uint32
	if curVal, curFl, found := vm.arena.ObjectGetEntry(targetOff, keyAtom); found {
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
	} else if !isProxy {
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return err
		}
		if !ext {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
		}
		targetOff = obj.RefOffset()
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
	if flBits&4 == 0 && vm.arena.CellKindOf(fnVal.RefOffset()) == arena.KindClosure && vm.closureOwnNameAtom(fnVal.RefOffset()) == vm.atoms.empty {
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
		uAcc := vm.pinOff(&accOff)
		err := vm.setAnonymousFuncName(fnVal, prefix+keyStr)
		uAcc()
		if err != nil {
			return err
		}
	}
	return vm.objectDefineProp(targetOff, keyAtom, value.InternalRef(accOff), flags)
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

	// Materialize length and name on named class ctors before defining prototype so own key order is [length, name, prototype, ...].
	// Anonymous class expressions leave meta uninitialized here so SetFunctionName inference can still populate .name.
	if vm.closureOwnNameAtom(ctorVal.RefOffset()) != vm.atoms.empty {
		if _, err := vm.ensureClosureMeta(ctorVal.RefOffset()); err != nil {
			return value.Undefined(), value.Undefined(), err
		}
	}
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
	closureOff := f.closureOff
	if f.proto.IsArrow {
		if closureOff == arena.NullOffset {
			return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
		}
		_, uvOff, _ := vm.arena.ClosureHandles(closureOff)
		uvBase := uint32(len(f.proto.Upvalues))
		if uvOff == arena.NullOffset || vm.arena.ValueArrayLen(uvOff) < uvBase+3 {
			return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
		}
		superClVal := vm.arena.ValueArrayGet(uvOff, uvBase+2)
		if !superClVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
		}
		closureOff = superClVal.RefOffset()
	}
	superOff := vm.protoOf(closureOff)
	if superOff == arena.NullOffset {
		return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
	}
	superVal := value.ObjectRef(superOff)
	if !vm.isCallable(superVal) {
		return value.Undefined(), vm.throwNewError("TypeError", "Super constructor is not a constructor")
	}
	newTarget := f.newTarget
	if newTarget.IsUndefined() {
		newTarget = value.ObjectRef(closureOff)
	}

	res, err := vm.constructValue(superVal, newTarget, args)
	if err != nil {
		return value.Undefined(), err
	}
	// Refresh frame pointer after potential GC / stack reallocation.
	f = &vm.frames[frameIdx]
	if f.newObj.IsInternal() {
		boxOff := f.newObj.RefOffset()
		if !vm.arena.BoxGet(boxOff).IsTDZ() {
			return value.Undefined(), vm.throwNewError("ReferenceError", "Super constructor may only be called once")
		}
		vm.arena.BoxSet(boxOff, res)
		f.thisVal = res
		return res, nil
	}
	if !f.thisVal.IsTDZ() {
		return value.Undefined(), vm.throwNewError("ReferenceError", "Super constructor may only be called once")
	}
	f.thisVal = res
	f.newObj = res
	return res, nil
}

func (vm *VM) constructValue(callee, newTarget value.Value, args []value.Value) (value.Value, error) {
	if !callee.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a constructor", vm.toStringNoAlloc(callee)))
	}
	var err error
	callee, _, newTarget, args, _, err = vm.unwrapBoundFunc(callee, value.Undefined(), newTarget, args, true)
	if err != nil {
		return value.Undefined(), err
	}
	if !callee.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a constructor", vm.toStringNoAlloc(callee)))
	}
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
		// Native super constructor (e.g. `class MyError extends Error` or `class MyArray extends Array`).
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return value.Undefined(), vm.throwNewError("TypeError", "invalid native constructor")
		}
		nid := int(nidVal.AsInt32())
		entry, ok := vm.nativeAt(nid)
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "unknown native constructor")
		}
		if !entry.isCtor {
			return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a constructor", entry.name))
		}
		callThis := value.Undefined()
		if newTarget.IsObject() {
			callThis = newTarget
		}
		res, err := vm.invokeHostEntry(entry, callThis, args, true)
		if err != nil {
			return value.Undefined(), err
		}
		// Set prototype of newly constructed object to newTarget.prototype if available.
		if !entry.handlesNewTarget && res.IsObject() && newTarget.IsObject() {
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
			} else if err := vm.checkFunctionRealm(newTarget); err != nil {
				return value.Undefined(), err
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

// checkFunctionRealm implements the revoked-proxy check of ES2023 GetFunctionRealm(obj).
func (vm *VM) checkFunctionRealm(fn value.Value) error {
	for step := 0; step < 64 && fn.IsObject(); step++ {
		off := fn.RefOffset()
		kind := vm.arena.CellKindOf(off)
		if kind == arena.KindProxy {
			targetOff, handlerOff := vm.arena.ProxyHandles(off)
			if targetOff == arena.NullOffset || handlerOff == arena.NullOffset {
				return vm.throwNewError("TypeError", "Cannot perform 'GetFunctionRealm' on a proxy that has been revoked")
			}
			fn = value.ObjectRef(targetOff)
			continue
		}
		if kind == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			if target, ok := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget); ok {
				fn = target
				continue
			}
		}
		return nil
	}
	return nil
}

func (vm *VM) execSuperGet(home, recv value.Value, keyAtom uint32) (value.Value, error) {
	if !home.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read properties of null (super)")
	}
	superProto := vm.protoOf(home.RefOffset())
	if superProto == arena.NullOffset {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read properties of null (super)")
	}
	return vm.execSuperGetFromProto(superProto, recv, keyAtom)
}

func (vm *VM) execSuperGetFromProto(superProto uint32, recv value.Value, keyAtom uint32) (value.Value, error) {
	if superProto == arena.NullOffset {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read properties of null (super)")
	}
	return vm.lookupProtoChainWithReceiver(superProto, keyAtom, recv)
}

func (vm *VM) execSuperSet(home, recv value.Value, keyAtom uint32, val value.Value) error {
	if !home.IsObject() {
		return vm.throwNewError("TypeError", "Cannot set properties of null (super)")
	}
	superProto := vm.protoOf(home.RefOffset())
	if superProto == arena.NullOffset {
		return vm.throwNewError("TypeError", "Cannot set properties of null (super)")
	}
	return vm.execSuperSetFromProto(superProto, recv, keyAtom, val)
}

func (vm *VM) execSuperSetFromProto(superProto uint32, recv value.Value, keyAtom uint32, val value.Value) error {
	if superProto == arena.NullOffset {
		return vm.throwNewError("TypeError", "Cannot set properties of null (super)")
	}
	uRecv := vm.pinVal(&recv)
	defer uRecv()
	uVal := vm.pinVal(&val)
	defer uVal()
	uKey := vm.pinOff(&keyAtom)
	defer uKey()
	uProto := vm.pinOff(&superProto)
	defer uProto()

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
	if recv.IsObject() {
		if mod, isDeferred := vm.findModuleNamespaceEx(recv.RefOffset()); mod != nil {
			desc, err := vm.moduleNsGetOwnPropertyDescriptor(mod, isDeferred, keyAtom)
			if err != nil {
				return err
			}
			_ = desc
			ok, err := vm.moduleNsDefineOwnProperty(mod, isDeferred, keyAtom, false, false, true, false, false, false, val, false, false, false)
			if err != nil {
				return err
			}
			if !ok {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s' of module namespace", vm.keyAtomLabel(keyAtom)))
			}
			return nil
		}
	}
	return vm.setPropertyAtom(recv, keyAtom, val)
}

func (vm *VM) getProxyPrivBag(proxyOff uint32) uint32 {
	wmOff := vm.getWellKnown(wkProxyPrivs)
	if wmOff == arena.NullOffset {
		return arena.NullOffset
	}
	v, ok := vm.arena.WeakMapGet(wmOff, value.ObjectRef(proxyOff))
	if !ok || !v.IsObject() {
		return arena.NullOffset
	}
	return v.RefOffset()
}

func (vm *VM) getOrCreateProxyPrivBag(proxyOff uint32) (uint32, error) {
	uP := vm.pinOff(&proxyOff)
	defer uP()
	wmOff := vm.getWellKnown(wkProxyPrivs)
	if wmOff == arena.NullOffset {
		var err error
		wmOff, err = vm.allocWeakMapCell(4)
		if err != nil {
			return arena.NullOffset, err
		}
		vm.setWellKnownVal(wkProxyPrivs, value.InternalRef(wmOff))
	}
	if v, ok := vm.arena.WeakMapGet(wmOff, value.ObjectRef(proxyOff)); ok && v.IsObject() {
		return v.RefOffset(), nil
	}
	uWM := vm.pinOff(&wmOff)
	defer uWM()
	bagOff, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return arena.NullOffset, err
	}
	uBag := vm.pinOff(&bagOff)
	defer uBag()
	if !vm.arena.WeakMapSet(wmOff, value.ObjectRef(proxyOff), value.ObjectRef(bagOff)) {
		newWM, err := vm.weakMapGrow(wmOff)
		if err != nil {
			return arena.NullOffset, err
		}
		wmOff = newWM
		vm.setWellKnownVal(wkProxyPrivs, value.InternalRef(wmOff))
		vm.arena.WeakMapSet(wmOff, value.ObjectRef(proxyOff), value.ObjectRef(bagOff))
	}
	return bagOff, nil
}

func (vm *VM) execDefinePrivateField(obj, privSym, val value.Value, flBits uint16) error {
	if !obj.IsObject() || !privSym.IsSymbol() {
		return vm.throwNewError("TypeError", "Cannot define private field on non-object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uSym := vm.pinVal(&privSym)
	defer uSym()
	uVal := vm.pinVal(&val)
	defer uVal()

	targetOff := obj.RefOffset()
	isProxy := vm.arena.CellKindOf(targetOff) == arena.KindProxy
	if isProxy {
		var err error
		targetOff, err = vm.getOrCreateProxyPrivBag(targetOff)
		if err != nil {
			return err
		}
	}
	if vm.arena.ObjectHas(targetOff, privSym.RefOffset()) {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot initialize private field %s twice on the same object", vm.symbolToString(privSym.RefOffset())))
	}
	if !isProxy {
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return err
		}
		if !ext {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot define private field %s on non-extensible object", vm.symbolToString(privSym.RefOffset())))
		}
		targetOff = obj.RefOffset()
	}
	flags := arena.PropFlagLive
	if flBits&1 != 0 {
		flags |= arena.PropFlagWritable
	}
	return vm.objectDefineProp(targetOff, privSym.RefOffset(), val, flags)
}

func (vm *VM) execGetPrivate(obj, privSym value.Value) (value.Value, error) {
	if !obj.IsObject() || !privSym.IsSymbol() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from non-object")
	}
	targetOff := obj.RefOffset()
	ck := vm.arena.CellKindOf(targetOff)
	if ck == arena.KindProxy {
		targetOff = vm.getProxyPrivBag(targetOff)
		if targetOff == arena.NullOffset {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from an object whose class did not declare it")
		}
	} else if ck != arena.KindObject && ck != arena.KindClosure && ck != arena.KindArray {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot read private member from an object whose class did not declare it")
	}
	val, fl, found := vm.arena.ObjectGetEntry(targetOff, privSym.RefOffset())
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
	targetOff := obj.RefOffset()
	ck := vm.arena.CellKindOf(targetOff)
	if ck == arena.KindProxy {
		targetOff = vm.getProxyPrivBag(targetOff)
		if targetOff == arena.NullOffset {
			return vm.throwNewError("TypeError", "Cannot write private member to an object whose class did not declare it")
		}
	} else if ck != arena.KindObject && ck != arena.KindClosure && ck != arena.KindArray {
		return vm.throwNewError("TypeError", "Cannot write private member to an object whose class did not declare it")
	}
	curVal, curFl, found := vm.arena.ObjectGetEntry(targetOff, privSym.RefOffset())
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
	return vm.objectSet(targetOff, privSym.RefOffset(), val)
}
