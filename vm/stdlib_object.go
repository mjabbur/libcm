package vm

import (
	"math"
	"sort"
	"strconv"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initObjectStdlib() error {
	op := vm.arena.GetRoot(arena.RootObjectProto)
	uOP := vm.pinOff(&op)
	defer uOP()
	if err := vm.setMethodLen(op, "hasOwnProperty", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		uThis := vm.pinVal(&thisVal)
		keyAtom, err := vm.propKeyAtom(key)
		uThis()
		if err != nil {
			return value.Undefined(), err
		}
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectHasOwn(thisVal, vm.keyAtomToValue(keyAtom))
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(op, "isPrototypeOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		if !thisVal.IsObject() {
			return value.Bool(false), nil
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		cur := args[0]
		uC := vm.pinVal(&cur)
		defer uC()
		for steps := 0; steps < 64; steps++ {
			p, err := vm.getPrototypeOfVal(cur)
			if err != nil {
				return value.Undefined(), err
			}
			if !p.IsObject() {
				return value.Bool(false), nil
			}
			if p.RefOffset() == thisVal.RefOffset() {
				return value.Bool(true), nil
			}
			cur = p
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(op, "propertyIsEnumerable", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		uThis := vm.pinVal(&thisVal)
		keyAtom, err := vm.propKeyAtom(key)
		uThis()
		if err != nil {
			return value.Undefined(), err
		}
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		desc, err := vm.getOwnPropertyDescriptorObj(thisVal, vm.keyAtomToValue(keyAtom))
		if err != nil {
			return value.Undefined(), err
		}
		if desc.IsUndefined() {
			return value.Bool(false), nil
		}
		uD := vm.pinVal(&desc)
		defer uD()
		ev, err := vm.getProp(desc, "enumerable")
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(vm.isTruthy(ev)), nil
	}); err != nil {
		return err
	}
	if toStrOff, err := vm.registerNativeLen("toString", 0, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if thisVal.IsUndefined() {
			sOff, err := vm.allocString("[object Undefined]")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		}
		if thisVal.IsNull() {
			sOff, err := vm.allocString("[object Null]")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		tag := "Object"
		if thisVal.IsBool() {
			tag = "Boolean"
		} else if thisVal.IsNumber() {
			tag = "Number"
		} else if thisVal.IsString() {
			tag = "String"
		} else if thisVal.IsObject() {
			switch vm.arena.CellKindOf(thisVal.RefOffset()) {
			case arena.KindArray:
				tag = "Array"
			case arena.KindClosure:
				tag = "Function"
			case arena.KindProxy:
				isArr, err := vm.isArrayValue(thisVal)
				if err != nil {
					return value.Undefined(), err
				}
				if isArr {
					tag = "Array"
				} else if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & proxyFlagCallable) != 0 {
					tag = "Function"
				}
			case arena.KindObject:
				fl := vm.arena.CellFlagsOf(thisVal.RefOffset())
				switch {
				case fl&objFlagNativeFn != 0:
					tag = "Function"
				case fl&objFlagRegExp != 0:
					tag = "RegExp"
				case fl&objFlagDate != 0:
					tag = "Date"
				case fl&objFlagError != 0:
					tag = "Error"
				default:
					if prim, ok := vm.unboxPrimitive(thisVal); ok {
						switch {
						case prim.IsNumber():
							tag = "Number"
						case prim.IsBool():
							tag = "Boolean"
						case prim.IsString():
							tag = "String"
						}
					} else if _, isArgs := vm.objectGetName(thisVal.RefOffset(), slotArguments); isArgs {
						tag = "Arguments"
					}
				}
			}
		}
		// Check [Symbol.toStringTag] override.
		symTag := vm.getWellKnown(wkSymToStringTag)
		if symTag != arena.NullOffset {
			tagVal, err := vm.getPropertyAtom(thisVal, symTag)
			if err != nil {
				return value.Undefined(), err
			}
			if tagVal.IsString() {
				tag = vm.arena.ReadString(tagVal.RefOffset())
			}
		}
		sOff, err := vm.allocString("[object " + tag + "]")
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	} else {
		vm.setWellKnown(wkObjToStringFn, toStrOff)
		uToStr := vm.pinOff(&toStrOff)
		toStrAtom, err := vm.internString("toString")
		if err != nil {
			uToStr()
			return err
		}
		err = vm.objectDefineProp(op, toStrAtom, value.ObjectRef(toStrOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
		uToStr()
		if err != nil {
			return err
		}
	}
	if err := vm.setMethod(op, "valueOf", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		return vm.toObject(thisVal)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(op, "toLocaleString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		toStrFn, err := vm.getProp(thisVal, "toString")
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(toStrFn) {
			return value.Undefined(), vm.throwNewError("TypeError", "toString is not a function")
		}
		return vm.callValue(toStrFn, thisVal, nil)
	}); err != nil {
		return err
	}
	for _, isSetter := range []bool{false, true} {
		isSet := isSetter
		lookupName := "__lookupGetter__"
		defName := "__defineGetter__"
		if isSet {
			lookupName = "__lookupSetter__"
			defName = "__defineSetter__"
		}
		if err := vm.setMethodLen(op, lookupName, 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			obj, err := vm.toObject(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			var key value.Value = value.Undefined()
			if len(args) > 0 {
				key = args[0]
			}
			uObj := vm.pinVal(&obj)
			ka, err := vm.propKeyAtom(key)
			uObj()
			if err != nil {
				return value.Undefined(), err
			}
			uKa := vm.pinOff(&ka)
			defer uKa()
			curVal := obj
			uCur := vm.pinVal(&curVal)
			defer uCur()
			for steps := 0; curVal.IsObject() && steps < 128; steps++ {
				if vm.arena.CellKindOf(curVal.RefOffset()) == arena.KindProxy {
					desc, err := vm.proxyGetOwnPropertyDescriptor(curVal.RefOffset(), vm.keyAtomToValue(ka))
					if err != nil {
						return value.Undefined(), err
					}
					if desc.IsObject() {
						uD := vm.pinVal(&desc)
						getV, err := vm.getProp(desc, "get")
						if err != nil {
							uD()
							return value.Undefined(), err
						}
						uG := vm.pinVal(&getV)
						setV, err := vm.getProp(desc, "set")
						uG()
						if err != nil {
							uD()
							return value.Undefined(), err
						}
						uD()
						if !getV.IsUndefined() || !setV.IsUndefined() {
							if isSet {
								return setV, nil
							}
							return getV, nil
						}
						return value.Undefined(), nil
					}
				} else if v, fl, ok := vm.arena.ObjectGetEntry(curVal.RefOffset(), ka); ok {
					if (fl&arena.PropFlagAccessor) != 0 && v.IsInternal() {
						gOff, sOff := vm.arena.AccessorHandles(v.RefOffset())
						fnOff := gOff
						if isSet {
							fnOff = sOff
						}
						if fnOff != arena.NullOffset {
							return value.ObjectRef(fnOff), nil
						}
					}
					return value.Undefined(), nil
				}
				nextProto, err := vm.getPrototypeOfVal(curVal)
				if err != nil {
					return value.Undefined(), err
				}
				curVal = nextProto
			}
			return value.Undefined(), nil
		}); err != nil {
			return err
		}
		if err := vm.setMethodLen(op, defName, 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			obj, err := vm.toObject(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			var key, fnVal value.Value = value.Undefined(), value.Undefined()
			if len(args) > 0 {
				key = args[0]
			}
			if len(args) > 1 {
				fnVal = args[1]
			}
			if !vm.isCallable(fnVal) {
				return value.Undefined(), vm.throwNewError("TypeError", "Expecting a function")
			}
			var fl uint16 = 2
			if isSet {
				fl |= 1
			}
			if err := vm.execDefineAccessor(obj, key, fnVal, fl); err != nil {
				return value.Undefined(), err
			}
			return value.Undefined(), nil
		}); err != nil {
			return err
		}
	}

	// Object.prototype.__proto__ accessor (ES262 Annex B / B.2.2.1)
	if err := vm.setGetterSetter(op, "__proto__",
		func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			obj, err := vm.toObject(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			return vm.getPrototypeOfVal(obj)
		},
		func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if thisVal.IsNull() || thisVal.IsUndefined() {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
			}
			proto := value.Undefined()
			if len(args) > 0 {
				proto = args[0]
			}
			if !proto.IsObject() && !proto.IsNull() {
				return value.Undefined(), nil
			}
			if !thisVal.IsObject() {
				return value.Undefined(), nil
			}
			ok, err := vm.setPrototypeOfBool(thisVal, proto)
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot set prototype of object")
			}
			return value.Undefined(), nil
		},
	); err != nil {
		return err
	}

	ctorOff, err := vm.registerNativeCtorWithNewTarget("Object", 1, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if isNew && newTarget.IsObject() && newTarget.RefOffset() != vm.getWellKnown(wkObjectCtor) {
			uNT := vm.pinVal(&newTarget)
			defer uNT()
			protoOff := vm.arena.GetRoot(arena.RootObjectProto)
			if pv, err := vm.getPropertyAtom(newTarget, vm.atoms.prototype); err != nil {
				return value.Undefined(), err
			} else if pv.IsObject() {
				protoOff = pv.RefOffset()
			}
			off, err := vm.allocObject(protoOff)
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(off), nil
		}
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			off, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(off), nil
		}
		return vm.toObject(args[0])
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkObjectCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.arena.GetRoot(arena.RootObjectProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootObjectProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	if err := vm.setMethodLen(ctorOff, "keys", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnKeysArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "values", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnValuesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "entries", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnEntriesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "fromEntries", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.fromEntries requires an iterable")
		}
		it, err := vm.createIterator(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&it)
		defer uIt()
		resOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()
		for {
			entry, done, err := vm.iterNext(it)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if !entry.IsObject() {
				vm.iterCloseBestEffort(it)
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator value is not an entry object")
			}
			uE := vm.pinVal(&entry)
			k, err := vm.getElem(entry, value.Int32(0))
			if err != nil {
				uE()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(it)
				}
				return value.Undefined(), err
			}
			uK := vm.pinVal(&k)
			v, err := vm.getElem(entry, value.Int32(1))
			if err != nil {
				uK()
				uE()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(it)
				}
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			keyAtom, err := vm.propKeyAtom(k)
			if err != nil {
				uV()
				uK()
				uE()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(it)
				}
				return value.Undefined(), err
			}
			uKA := vm.pinOff(&keyAtom)
			if !vm.isInternalKeyAtom(keyAtom) {
				err = vm.objectDefineProp(resOff, keyAtom, v, arena.PropFlagDefault)
			}
			uKA()
			uV()
			uK()
			uE()
			if err != nil {
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(it)
				}
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "assign", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		target, err := vm.toObject(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&target)
		defer uT()
		for i := 1; i < len(args); i++ {
			src := args[i]
			if src.IsNull() || src.IsUndefined() {
				continue
			}
			if src.IsString() {
				s := vm.arena.ReadString(src.RefOffset())
				n := utf16Len(s)
				uS := vm.pinVal(&src)
				for idx := 0; idx < n; idx++ {
					ch, ok := utf16CharAt(s, idx)
					if !ok {
						continue
					}
					chOff, err := vm.allocString(ch)
					if err != nil {
						uS()
						return value.Undefined(), err
					}
					if err := vm.setElem(target, value.Int32(int32(idx)), value.StringRef(chOff)); err != nil {
						uS()
						return value.Undefined(), err
					}
				}
				uS()
				continue
			}
			if !src.IsObject() {
				continue
			}
			uS := vm.pinVal(&src)
			ck := vm.arena.CellKindOf(src.RefOffset())
			if ck == arena.KindProxy {
				keys, err := vm.proxyOwnKeys(src.RefOffset())
				if err != nil {
					uS()
					return value.Undefined(), err
				}
				savedPins := len(vm.pinnedVals)
				for j := range keys {
					vm.pinnedVals = append(vm.pinnedVals, &keys[j])
				}
				for j := range keys {
					desc, err := vm.proxyGetOwnPropertyDescriptor(src.RefOffset(), keys[j])
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
					if desc.IsUndefined() {
						continue
					}
					uDesc := vm.pinVal(&desc)
					enumVal, err := vm.getProp(desc, "enumerable")
					uDesc()
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
					if !vm.isTruthy(enumVal) {
						continue
					}
					v, err := vm.getElem(src, keys[j])
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
					if err := vm.setElem(target, keys[j], v); err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
				}
				vm.pinnedVals = vm.pinnedVals[:savedPins]
			} else if ck == arena.KindArray {
				if err := vm.assignArrayProperties(&target, &src); err != nil {
					uS()
					return value.Undefined(), err
				}
			} else if ck == arena.KindObject || ck == arena.KindClosure {
				if prim, ok := vm.unboxPrimitive(src); ok && prim.IsString() {
					s := vm.arena.ReadString(prim.RefOffset())
					n := utf16Len(s)
					for idx := 0; idx < n; idx++ {
						ch, ok := utf16CharAt(s, idx)
						if !ok {
							continue
						}
						chOff, err := vm.allocString(ch)
						if err != nil {
							uS()
							return value.Undefined(), err
						}
						if err := vm.setElem(target, value.Int32(int32(idx)), value.StringRef(chOff)); err != nil {
							uS()
							return value.Undefined(), err
						}
					}
				}
				names := vm.objectEnumStringKeys(src.RefOffset())
				for _, ks := range names {
					ka, err := vm.internString(ks)
					if err != nil {
						uS()
						return value.Undefined(), err
					}
					if _, fl, ok := vm.arena.ObjectGetEntry(src.RefOffset(), ka); !ok || (fl&arena.PropFlagEnumerable) == 0 {
						continue
					}
					uKa := vm.pinOff(&ka)
					v, err := vm.getPropertyAtom(src, ka)
					if err != nil {
						uKa()
						uS()
						return value.Undefined(), err
					}
					err = vm.setPropertyAtom(target, ka, v)
					uKa()
					if err != nil {
						uS()
						return value.Undefined(), err
					}
				}
				symKeys := vm.arena.ObjectSymbolKeysEnumerable(src.RefOffset())
				symVals := make([]value.Value, len(symKeys))
				for j, sk := range symKeys {
					symVals[j] = value.SymbolRef(sk)
				}
				savedPins := len(vm.pinnedVals)
				for j := range symVals {
					vm.pinnedVals = append(vm.pinnedVals, &symVals[j])
				}
				for j := range symVals {
					if _, fl, ok := vm.arena.ObjectGetEntry(src.RefOffset(), symVals[j].RefOffset()); !ok || (fl&arena.PropFlagEnumerable) == 0 {
						continue
					}
					v, err := vm.getPropertyAtom(src, symVals[j].RefOffset())
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
					if err := vm.setPropertyAtom(target, symVals[j].RefOffset(), v); err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						uS()
						return value.Undefined(), err
					}
				}
				vm.pinnedVals = vm.pinnedVals[:savedPins]
			}
			uS()
		}
		return target, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "hasOwn", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		obj := args[0]
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		uO := vm.pinVal(&obj)
		uK := vm.pinVal(&key)
		objVal, err := vm.toObject(obj)
		if err != nil {
			uK()
			uO()
			return value.Undefined(), err
		}
		obj = objVal
		ka, err := vm.propKeyAtom(key)
		uK()
		uO()
		if err != nil {
			return value.Undefined(), err
		}
		return vm.objectHasOwn(obj, vm.keyAtomToValue(ka))
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "freeze", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		if args[0].IsObject() {
			if err := vm.setIntegrityLevel(args[0], true); err != nil {
				return value.Undefined(), err
			}
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isFrozen", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(true), nil
		}
		res, err := vm.testIntegrityLevel(args[0], true)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(res), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "seal", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		if !args[0].IsObject() {
			return args[0], nil
		}
		if err := vm.setIntegrityLevel(args[0], false); err != nil {
			return value.Undefined(), err
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isSealed", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(true), nil
		}
		res, err := vm.testIntegrityLevel(args[0], false)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(res), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getOwnPropertyDescriptors", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		obj, err := vm.toObject(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&obj)
		defer uObj()
		resOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()

		rawKeys, err := vm.ownKeysList(obj)
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range rawKeys {
			vm.pinnedVals = append(vm.pinnedVals, &rawKeys[i])
		}
		keysArr, err := vm.allocArray(uint32(len(rawKeys)))
		if err != nil {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			return value.Undefined(), err
		}
		uKA := vm.pinOff(&keysArr)
		defer uKA()
		for i := range rawKeys {
			if _, err := vm.arrayPush(keysArr, rawKeys[i]); err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]

		n := vm.arena.ArrayLen(keysArr)
		for i := uint32(0); i < n; i++ {
			k := vm.arena.ArrayGet(keysArr, i)
			uK := vm.pinVal(&k)
			desc, err := vm.getOwnPropertyDescriptorObj(obj, k)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			if !desc.IsUndefined() {
				uD := vm.pinVal(&desc)
				ka, err := vm.propKeyAtom(k)
				if err != nil {
					uD()
					uK()
					return value.Undefined(), err
				}
				if !vm.isInternalKeyAtom(ka) {
					err = vm.objectDefineProp(resOff, ka, desc, arena.PropFlagLive|arena.PropFlagWritable|arena.PropFlagEnumerable|arena.PropFlagConfigurable)
				}
				uD()
				if err != nil {
					uK()
					return value.Undefined(), err
				}
			}
			uK()
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "groupBy", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.groupBy called on null or undefined")
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.groupBy requires a callback function")
		}
		cb := args[1]
		uCb := vm.pinVal(&cb)
		defer uCb()
		it, err := vm.createIterator(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&it)
		defer uIt()
		resOff, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()
		var idx int32
		for {
			item, done, err := vm.iterNext(it)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			uItem := vm.pinVal(&item)
			key, err := vm.callValue(cb, value.Undefined(), []value.Value{item, value.Int32(idx)})
			if err != nil {
				uItem()
				return value.Undefined(), err
			}
			uKey := vm.pinVal(&key)
			ka, err := vm.propKeyAtom(key)
			uKey()
			if err != nil {
				uItem()
				return value.Undefined(), err
			}
			if vm.isInternalKeyAtom(ka) {
				uItem()
				idx++
				continue
			}
			uKa := vm.pinOff(&ka)
			existing, ok := vm.arena.ObjectGet(resOff, ka)
			var groupArr uint32
			if ok && existing.IsObject() {
				groupArr = existing.RefOffset()
			} else {
				groupArr, err = vm.allocArray(4)
				if err != nil {
					uKa()
					uItem()
					return value.Undefined(), err
				}
				uGA := vm.pinOff(&groupArr)
				if err := vm.objectDefineProp(resOff, ka, value.ObjectRef(groupArr), arena.PropFlagLive|arena.PropFlagWritable|arena.PropFlagEnumerable|arena.PropFlagConfigurable); err != nil {
					uGA()
					uKa()
					uItem()
					return value.Undefined(), err
				}
				uGA()
			}
			_, err = vm.arrayPush(groupArr, item)
			uKa()
			uItem()
			if err != nil {
				return value.Undefined(), err
			}
			idx++
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isExtensible", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		ok, err := vm.isExtensibleVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "preventExtensions", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			if len(args) == 0 {
				return value.Undefined(), nil
			}
			return args[0], nil
		}
		obj := args[0]
		uObj := vm.pinVal(&obj)
		defer uObj()
		ok, err := vm.preventExtensionsVal(obj)
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot prevent extensions")
		}
		return obj, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "defineProperty", 3, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 1 || !args[0].IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.defineProperty called on non-object")
		}
		var keyVal, descVal value.Value = value.Undefined(), value.Undefined()
		if len(args) > 1 {
			keyVal = args[1]
		}
		if len(args) > 2 {
			descVal = args[2]
		}
		if err := vm.definePropertyFromDesc(args[0], keyVal, descVal); err != nil {
			return value.Undefined(), err
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "defineProperties", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 1 || !args[0].IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.defineProperties called on non-object")
		}
		if len(args) < 2 || args[1].IsNull() || args[1].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		if err := vm.definePropertiesObject(args[0], args[1]); err != nil {
			return value.Undefined(), err
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getOwnPropertyDescriptor", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		return vm.getOwnPropertyDescriptorObj(args[0], key)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getOwnPropertyNames", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnPropNamesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getOwnPropertySymbols", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnPropSymbolsArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getPrototypeOf", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.getPrototypeOfVal(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "setPrototypeOf", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Object.setPrototypeOf called on null or undefined")
		}
		if len(args) < 2 || (!args[1].IsNull() && !args[1].IsObject()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Object prototype may only be an Object or null")
		}
		obj := args[0]
		if !obj.IsObject() {
			return obj, nil
		}
		uObj := vm.pinVal(&obj)
		defer uObj()
		ok, err := vm.setPrototypeOfBool(obj, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot set prototype of object")
		}
		return obj, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "create", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || (!args[0].IsNull() && !args[0].IsObject()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Object prototype may only be an Object or null")
		}
		var proto uint32 = arena.NullOffset
		if args[0].IsObject() {
			proto = args[0].RefOffset()
		}
		var propsArg value.Value = value.Undefined()
		if len(args) > 1 {
			propsArg = args[1]
		}
		uProps := vm.pinVal(&propsArg)
		defer uProps()
		off, err := vm.allocObject(proto)
		if err != nil {
			return value.Undefined(), err
		}
		objVal := value.ObjectRef(off)
		if !propsArg.IsUndefined() {
			if propsArg.IsNull() {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
			}
			uObj := vm.pinVal(&objVal)
			err := vm.definePropertiesObject(objVal, propsArg)
			uObj()
			if err != nil {
				return value.Undefined(), err
			}
		}
		return objVal, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "is", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var a, b value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			a = args[0]
		}
		if len(args) > 1 {
			b = args[1]
		}
		return value.Bool(vm.sameValue(a, b)), nil
	}); err != nil {
		return err
	}

	return vm.defineGlobal("Object", value.ObjectRef(ctorOff))
}

func (vm *VM) objectHasOwn(obj, key value.Value) (value.Value, error) {
	if obj.IsObject() && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindProxy {
		uO := vm.pinVal(&obj)
		defer uO()
		uK := vm.pinVal(&key)
		defer uK()
		ka, err := vm.propKeyAtom(key)
		if err != nil {
			return value.Bool(false), err
		}
		desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), vm.keyAtomToValue(ka))
		if err != nil {
			return value.Bool(false), err
		}
		return value.Bool(!desc.IsUndefined()), nil
	}
	if len(vm.modList) > 0 && obj.IsObject() && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
		if mod, _ := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
			uO := vm.pinVal(&obj)
			defer uO()
			uK := vm.pinVal(&key)
			defer uK()
			desc, err := vm.getOwnPropertyDescriptorObj(obj, key)
			if err != nil {
				return value.Bool(false), err
			}
			return value.Bool(!desc.IsUndefined()), nil
		}
	}
	if key.IsSymbol() {
		if !obj.IsObject() {
			return value.Bool(false), nil
		}
		if (vm.arena.CellFlagsOf(key.RefOffset()) & arena.SymFlagPrivate) != 0 {
			return value.Bool(false), nil
		}
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindObject || ck == arena.KindClosure || (ck == arena.KindArray && vm.arena.ArrayPropTable(obj.RefOffset()) != arena.NullOffset) {
			return value.Bool(vm.arena.ObjectHas(obj.RefOffset(), key.RefOffset())), nil
		}
		return value.Bool(false), nil
	}
	keyStr := vm.toStringNoAlloc(key)
	if isInternalKey(keyStr) {
		return value.Bool(false), nil
	}
	if obj.IsString() {
		if keyStr == "length" {
			return value.Bool(true), nil
		}
		if idx, ok := parseArrayIndex(keyStr); ok && int(idx) < utf16Len(vm.arena.ReadString(obj.RefOffset())) {
			return value.Bool(true), nil
		}
		return value.Bool(false), nil
	}
	if !obj.IsObject() {
		return value.Bool(false), nil
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	off := obj.RefOffset()
	switch vm.arena.CellKindOf(off) {
	case arena.KindArray:
		if keyStr == "length" {
			return value.Bool(true), nil
		}
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			ka, err := vm.internString(keyStr)
			if err != nil {
				return value.Bool(false), err
			}
			if vm.arena.ObjectHas(obj.RefOffset(), ka) {
				return value.Bool(true), nil
			}
			off = obj.RefOffset()
		}
		if idx, ok := parseArrayIndex(keyStr); ok {
			_, has := vm.arena.ArrayHasDenseElem(off, idx)
			return value.Bool(has), nil
		}
		return value.Bool(false), nil
	case arena.KindObject, arena.KindClosure:
		if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 {
			if idx, isUint32, isCanon := canonicalNumericIndexString(keyStr); isCanon {
				if !isUint32 {
					return value.Bool(false), nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
				return value.Bool(!oob && idx < elemLen), nil
			}
		}
		if keyStr == "prototype" && vm.arena.CellKindOf(off) == arena.KindClosure {
			uObj2 := vm.pinVal(&obj)
			err := vm.ensureClosurePrototype(off)
			uObj2()
			if err != nil {
				return value.Bool(false), err
			}
			off = obj.RefOffset()
		}
		if keyStr == "length" || keyStr == "name" {
			if vm.arena.CellKindOf(off) == arena.KindClosure && (vm.arena.CellFlagsOf(off)&closureFlagMetaInit) == 0 {
				return value.Bool(true), nil
			}
			if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
				if _, hasMeta := vm.objectGetName(off, slotFuncName); !hasMeta {
					return value.Bool(true), nil
				}
			}
		}
		ka, err := vm.internString(keyStr)
		if err != nil {
			return value.Bool(false), err
		}
		return value.Bool(vm.arena.ObjectHas(obj.RefOffset(), ka)), nil
	}
	return value.Bool(false), nil
}

func (vm *VM) objectOwnKeysArray(obj value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	if obj.IsString() {
		n := utf16Len(vm.arena.ReadString(obj.RefOffset()))
		for i := 0; i < n; i++ {
			sOff, err := vm.internString(strconv.Itoa(i))
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	}
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			k := keys[i]
			if !k.IsString() {
				continue
			}
			desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), k)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !desc.IsObject() {
				continue
			}
			uD := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uD()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if vm.isTruthy(enumVal) {
				if _, err := vm.arrayPush(arrOff, keys[i]); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		names, scratch, err := vm.arrayOwnStringKeys(obj.RefOffset(), true, false)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.releaseHeapScratch(scratch)
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
				names, err := vm.moduleNsOwnStringKeysChecked(mod, isDeferred)
				if err != nil {
					return value.Undefined(), err
				}
				for _, ks := range names {
					sOff, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
				return value.ObjectRef(arrOff), nil
			}
		}
		if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagTypedArray) != 0 {
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(obj.RefOffset())
			if !oob {
				for i := uint32(0); i < elemLen; i++ {
					sOff, err := vm.internString(strconv.FormatUint(uint64(i), 10))
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		names := vm.objectEnumStringKeys(obj.RefOffset())
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) objectOwnValuesArray(obj value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	if obj.IsString() {
		s := vm.arena.ReadString(obj.RefOffset())
		n := utf16Len(s)
		for i := 0; i < n; i++ {
			ch, ok := utf16CharAt(s, i)
			if !ok {
				continue
			}
			sOff, err := vm.allocString(ch)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	}
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			k := keys[i]
			if !k.IsString() {
				continue
			}
			desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), k)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !desc.IsObject() {
				continue
			}
			uD := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uD()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !vm.isTruthy(enumVal) {
				continue
			}
			v, err := vm.getElem(obj, k)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		names, scratch, err := vm.arrayOwnStringKeys(obj.RefOffset(), false, false)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.releaseHeapScratch(scratch)
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			off := obj.RefOffset()
			if idx, ok := parseArrayIndex(ks); ok {
				if _, has := vm.arena.ArrayHasDenseElem(off, idx); !has {
					if vm.arena.ArrayPropTable(off) == arena.NullOffset {
						continue
					}
					if _, fl, ok := vm.arena.ObjectGetEntry(off, ka); !ok || (fl&arena.PropFlagEnumerable) == 0 {
						continue
					}
				}
			} else {
				if vm.arena.ArrayPropTable(off) == arena.NullOffset {
					continue
				}
				if _, fl, ok := vm.arena.ObjectGetEntry(off, ka); !ok || (fl&arena.PropFlagEnumerable) == 0 {
					continue
				}
			}
			v, err := vm.getPropertyAtom(obj, ka)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
				names, err := vm.moduleNsOwnStringKeysChecked(mod, isDeferred)
				if err != nil {
					return value.Undefined(), err
				}
				for _, ks := range names {
					ka, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					v, err := vm.moduleNsGet(mod, isDeferred, ka, obj)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, v); err != nil {
						return value.Undefined(), err
					}
				}
				return value.ObjectRef(arrOff), nil
			}
		}
		if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagTypedArray) != 0 {
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(obj.RefOffset())
			if !oob {
				for i := uint32(0); i < elemLen; i++ {
					v, err := vm.typedArrayGetElem(obj.RefOffset(), i)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, v); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		if prim, ok := vm.unboxPrimitive(obj); ok && prim.IsString() {
			s := vm.arena.ReadString(prim.RefOffset())
			n := utf16Len(s)
			for i := 0; i < n; i++ {
				ch, ok := utf16CharAt(s, i)
				if !ok {
					continue
				}
				sOff, err := vm.allocString(ch)
				if err != nil {
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
					return value.Undefined(), err
				}
			}
		}
		names := vm.objectStringKeys(obj.RefOffset(), false)
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, fl, ok := vm.arena.ObjectGetEntry(obj.RefOffset(), ka); !ok || (fl&arena.PropFlagEnumerable) == 0 {
				continue
			}
			v, err := vm.getPropertyAtom(obj, ka)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) objectOwnEntriesArray(obj value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	if obj.IsString() {
		s := vm.arena.ReadString(obj.RefOffset())
		n := utf16Len(s)
		for i := 0; i < n; i++ {
			ch, ok := utf16CharAt(s, i)
			if !ok {
				continue
			}
			kOff, err := vm.internString(strconv.Itoa(i))
			if err != nil {
				return value.Undefined(), err
			}
			uK := vm.pinOff(&kOff)
			vOff, err := vm.allocString(ch)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			uV := vm.pinOff(&vOff)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uV()
				uK()
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, value.StringRef(kOff))
			_ = vm.arraySet(pairOff, 1, value.StringRef(vOff))
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uV()
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	}
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			k := keys[i]
			if !k.IsString() {
				continue
			}
			desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), k)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !desc.IsObject() {
				continue
			}
			uD := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uD()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !vm.isTruthy(enumVal) {
				continue
			}
			v, err := vm.getElem(obj, k)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uV()
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, k)
			_ = vm.arraySet(pairOff, 1, v)
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uV()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		names, scratch, err := vm.arrayOwnStringKeys(obj.RefOffset(), false, false)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.releaseHeapScratch(scratch)
		for _, ks := range names {
			kOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			off := obj.RefOffset()
			if idx, ok := parseArrayIndex(ks); ok {
				if _, has := vm.arena.ArrayHasDenseElem(off, idx); !has {
					if vm.arena.ArrayPropTable(off) == arena.NullOffset {
						continue
					}
					if _, fl, ok := vm.arena.ObjectGetEntry(off, kOff); !ok || (fl&arena.PropFlagEnumerable) == 0 {
						continue
					}
				}
			} else {
				if vm.arena.ArrayPropTable(off) == arena.NullOffset {
					continue
				}
				if _, fl, ok := vm.arena.ObjectGetEntry(off, kOff); !ok || (fl&arena.PropFlagEnumerable) == 0 {
					continue
				}
			}
			uK := vm.pinOff(&kOff)
			v, err := vm.getPropertyAtom(obj, kOff)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uV()
				uK()
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, value.StringRef(kOff))
			_ = vm.arraySet(pairOff, 1, v)
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uV()
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
				names, err := vm.moduleNsOwnStringKeysChecked(mod, isDeferred)
				if err != nil {
					return value.Undefined(), err
				}
				for _, ks := range names {
					ka, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					uK := vm.pinOff(&ka)
					v, err := vm.moduleNsGet(mod, isDeferred, ka, obj)
					if err != nil {
						uK()
						return value.Undefined(), err
					}
					uV := vm.pinVal(&v)
					pairOff, err := vm.allocArray(2)
					if err != nil {
						uV()
						uK()
						return value.Undefined(), err
					}
					uP := vm.pinOff(&pairOff)
					_ = vm.arraySet(pairOff, 0, value.StringRef(ka))
					_ = vm.arraySet(pairOff, 1, v)
					_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
					uP()
					uV()
					uK()
					if err != nil {
						return value.Undefined(), err
					}
				}
				return value.ObjectRef(arrOff), nil
			}
		}
		if vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagTypedArray) != 0 {
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(obj.RefOffset())
			if !oob {
				for i := uint32(0); i < elemLen; i++ {
					v, err := vm.typedArrayGetElem(obj.RefOffset(), i)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, v); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		if prim, ok := vm.unboxPrimitive(obj); ok && prim.IsString() {
			s := vm.arena.ReadString(prim.RefOffset())
			n := utf16Len(s)
			for i := 0; i < n; i++ {
				ch, ok := utf16CharAt(s, i)
				if !ok {
					continue
				}
				kOff, err := vm.internString(strconv.Itoa(i))
				if err != nil {
					return value.Undefined(), err
				}
				uK := vm.pinOff(&kOff)
				vOff, err := vm.allocString(ch)
				if err != nil {
					uK()
					return value.Undefined(), err
				}
				uV := vm.pinOff(&vOff)
				pairOff, err := vm.allocArray(2)
				if err != nil {
					uV()
					uK()
					return value.Undefined(), err
				}
				uP := vm.pinOff(&pairOff)
				_ = vm.arraySet(pairOff, 0, value.StringRef(kOff))
				_ = vm.arraySet(pairOff, 1, value.StringRef(vOff))
				_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
				uP()
				uV()
				uK()
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
		names := vm.objectStringKeys(obj.RefOffset(), false)
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, fl, ok := vm.arena.ObjectGetEntry(obj.RefOffset(), ka); !ok || (fl&arena.PropFlagEnumerable) == 0 {
				continue
			}
			uK := vm.pinOff(&ka)
			v, err := vm.getPropertyAtom(obj, ka)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uV()
				uK()
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, value.StringRef(ka))
			_ = vm.arraySet(pairOff, 1, v)
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uV()
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) objectOwnPropNamesArray(obj value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	if obj.IsString() {
		n := utf16Len(vm.arena.ReadString(obj.RefOffset()))
		for i := 0; i < n; i++ {
			sOff, err := vm.internString(strconv.Itoa(i))
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
		if _, err := vm.arrayPush(arrOff, value.StringRef(vm.atoms.length)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(arrOff), nil
	}
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			if keys[i].IsString() {
				if _, err := vm.arrayPush(arrOff, keys[i]); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		names, scratch, err := vm.arrayOwnStringKeys(obj.RefOffset(), false, true)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.releaseHeapScratch(scratch)
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		off := obj.RefOffset()
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				names, err := vm.moduleNsOwnPropNames(mod, isDeferred)
				if err != nil {
					return value.Undefined(), err
				}
				for _, ks := range names {
					sOff, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
				return value.ObjectRef(arrOff), nil
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 {
			_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
			if !oob {
				for i := uint32(0); i < elemLen; i++ {
					sOff, err := vm.internString(strconv.FormatUint(uint64(i), 10))
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
			}
			off = obj.RefOffset()
		}
		if vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			var err error
			off, err = vm.ensureClosureMeta(off)
			if err != nil {
				return value.Undefined(), err
			}
		}
		names := vm.objectStringKeys(off, false)
		for _, ks := range names {
			sOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) objectOwnPropSymbolsArray(obj value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck == arena.KindProxy {
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			if keys[i].IsSymbol() {
				if _, err := vm.arrayPush(arrOff, keys[i]); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
		return value.ObjectRef(arrOff), nil
	}
	if ck != arena.KindObject && ck != arena.KindClosure && !(ck == arena.KindArray && vm.arena.ArrayPropTable(obj.RefOffset()) != arena.NullOffset) {
		return value.ObjectRef(arrOff), nil
	}
	if len(vm.modList) > 0 && ck == arena.KindObject {
		if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil && isDeferred {
			if err := vm.ensureDeferredNamespaceEvaluation(mod); err != nil {
				return value.Undefined(), err
			}
		}
	}
	symKeys := vm.arena.ObjectSymbolKeys(obj.RefOffset())
	symVals := make([]value.Value, len(symKeys))
	for i, sk := range symKeys {
		symVals[i] = value.SymbolRef(sk)
	}
	savedPins := len(vm.pinnedVals)
	for i := range symVals {
		vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
	}
	for i := range symVals {
		if _, err := vm.arrayPush(arrOff, symVals[i]); err != nil {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			return value.Undefined(), err
		}
	}
	vm.pinnedVals = vm.pinnedVals[:savedPins]
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) ensureAtom(name string) (uint32, error) {
	if a, ok := vm.findKeyAtom(name); ok {
		return a, nil
	}
	return vm.internString(name)
}

func (vm *VM) buildDataDescriptorObj(val value.Value, writable, enumerable, configurable bool) (value.Value, error) {
	uV := vm.pinVal(&val)
	defer uV()
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	aVal, err := vm.ensureAtom("value")
	if err != nil {
		return value.Undefined(), err
	}
	u1 := vm.pinOff(&aVal)
	defer u1()
	aWrit, err := vm.ensureAtom("writable")
	if err != nil {
		return value.Undefined(), err
	}
	u2 := vm.pinOff(&aWrit)
	defer u2()
	aEnum, err := vm.ensureAtom("enumerable")
	if err != nil {
		return value.Undefined(), err
	}
	u3 := vm.pinOff(&aEnum)
	defer u3()
	aConf, err := vm.ensureAtom("configurable")
	if err != nil {
		return value.Undefined(), err
	}
	u4 := vm.pinOff(&aConf)
	defer u4()

	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uD := vm.pinOff(&descOff)
	defer uD()
	if err := vm.setSlotNoFuel(descOff, aVal, val); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aWrit, value.Bool(writable)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aEnum, value.Bool(enumerable)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aConf, value.Bool(configurable)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(descOff), nil
}

func (vm *VM) buildAccessorDescriptorObj(getVal, setVal value.Value, enumerable, configurable bool) (value.Value, error) {
	uG := vm.pinVal(&getVal)
	defer uG()
	uS := vm.pinVal(&setVal)
	defer uS()
	if err := vm.chargeFuel(1); err != nil {
		return value.Undefined(), err
	}
	aGet, err := vm.ensureAtom("get")
	if err != nil {
		return value.Undefined(), err
	}
	u1 := vm.pinOff(&aGet)
	defer u1()
	aSet, err := vm.ensureAtom("set")
	if err != nil {
		return value.Undefined(), err
	}
	u2 := vm.pinOff(&aSet)
	defer u2()
	aEnum, err := vm.ensureAtom("enumerable")
	if err != nil {
		return value.Undefined(), err
	}
	u3 := vm.pinOff(&aEnum)
	defer u3()
	aConf, err := vm.ensureAtom("configurable")
	if err != nil {
		return value.Undefined(), err
	}
	u4 := vm.pinOff(&aConf)
	defer u4()

	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uD := vm.pinOff(&descOff)
	defer uD()
	if err := vm.setSlotNoFuel(descOff, aGet, getVal); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aSet, setVal); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aEnum, value.Bool(enumerable)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.setSlotNoFuel(descOff, aConf, value.Bool(configurable)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(descOff), nil
}

func (vm *VM) getOwnPropertyDescriptorObj(obj, key value.Value) (value.Value, error) {
	uO := vm.pinVal(&obj)
	defer uO()
	uK := vm.pinVal(&key)
	defer uK()

	if obj.IsObject() {
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindProxy {
			keyAtom, err := vm.propKeyAtom(key)
			if err != nil {
				return value.Undefined(), err
			}
			return vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), vm.keyAtomToValue(keyAtom))
		}
		if ck == arena.KindObject || ck == arena.KindClosure || ck == arena.KindArray {
			keyAtom, err := vm.propKeyAtom(key)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isInternalKeyAtom(keyAtom) {
				return value.Undefined(), nil
			}
			if len(vm.modList) > 0 && ck == arena.KindObject {
				if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
					return vm.moduleNsGetOwnPropertyDescriptor(mod, isDeferred, keyAtom)
				}
			}
			if ck == arena.KindArray {
				off := obj.RefOffset()
				if keyAtom == vm.atoms.length {
					fl := vm.arena.CellFlagsOf(obj.RefOffset())
					frozen := (fl & objFlagFrozen) != 0
					lenRO := (fl & arrFlagLengthNonWritable) != 0
					return vm.buildDataDescriptorObj(value.NumberOrInt32(float64(vm.arena.ArrayLen(obj.RefOffset()))), !frozen && !lenRO, false, false)
				}
				if vm.arena.ArrayPropTable(off) != arena.NullOffset {
					if val, fl, found := vm.arena.ObjectGetEntry(off, keyAtom); found {
						frozen := (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0
						if (fl & arena.PropFlagAccessor) != 0 {
							var gVal, sVal value.Value = value.Undefined(), value.Undefined()
							if val.IsInternal() {
								gOff, sOff := vm.arena.AccessorHandles(val.RefOffset())
								if gOff != arena.NullOffset {
									gVal = value.ObjectRef(gOff)
								}
								if sOff != arena.NullOffset {
									sVal = value.ObjectRef(sOff)
								}
							}
							return vm.buildAccessorDescriptorObj(gVal, sVal, (fl&arena.PropFlagEnumerable) != 0, !frozen && (fl&arena.PropFlagConfigurable) != 0)
						}
						return vm.buildDataDescriptorObj(val, !frozen && (fl&arena.PropFlagWritable) != 0, (fl&arena.PropFlagEnumerable) != 0, !frozen && (fl&arena.PropFlagConfigurable) != 0)
					}
				}
				if vm.arena.CellKindOf(keyAtom) == arena.KindString {
					if idx, ok := parseArrayIndex(vm.arena.ReadString(keyAtom)); ok {
						if val, has := vm.arena.ArrayHasDenseElem(off, idx); has {
							frozen := (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0
							return vm.buildDataDescriptorObj(val, !frozen, true, !frozen)
						}
					}
				}
				return value.Undefined(), nil
			}
			if ck == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
				if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
					if !isUint32 {
						return value.Undefined(), nil
					}
					_, bufOff, _, elemLen, oob := vm.typedArrayOutOfBounds(obj.RefOffset())
					if oob || idx >= elemLen {
						return value.Undefined(), nil
					}
					val, err := vm.typedArrayGetElem(obj.RefOffset(), idx)
					if err != nil {
						return value.Undefined(), err
					}
					mutable := bufOff == arena.NullOffset || !vm.isArrayBufferImmutable(bufOff)
					return vm.buildDataDescriptorObj(val, mutable, true, mutable)
				}
			}
			if ck == arena.KindClosure && keyAtom == vm.atoms.prototype {
				uKA := vm.pinOff(&keyAtom)
				if err := vm.ensureClosurePrototype(obj.RefOffset()); err != nil {
					uKA()
					return value.Undefined(), err
				}
				uKA()
			}
			if (ck == arena.KindClosure || (ck == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagNativeFn) != 0)) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
				uKA := vm.pinOff(&keyAtom)
				_, err := vm.ensureClosureMeta(obj.RefOffset())
				uKA()
				if err != nil {
					return value.Undefined(), err
				}
			}
			val, fl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom)
			if !found {
				return value.Undefined(), nil
			}
			frozen := (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0
			if (fl & arena.PropFlagAccessor) != 0 {
				var gVal, sVal value.Value = value.Undefined(), value.Undefined()
				if val.IsInternal() {
					gOff, sOff := vm.arena.AccessorHandles(val.RefOffset())
					if gOff != arena.NullOffset {
						gVal = value.ObjectRef(gOff)
					}
					if sOff != arena.NullOffset {
						sVal = value.ObjectRef(sOff)
					}
				}
				return vm.buildAccessorDescriptorObj(gVal, sVal, (fl&arena.PropFlagEnumerable) != 0, !frozen && (fl&arena.PropFlagConfigurable) != 0)
			}
			return vm.buildDataDescriptorObj(val, !frozen && (fl&arena.PropFlagWritable) != 0, (fl&arena.PropFlagEnumerable) != 0, !frozen && (fl&arena.PropFlagConfigurable) != 0)
		}
	}

	// Fallback for Array / String own properties.
	hasVal, err := vm.objectHasOwn(obj, key)
	if err != nil || !hasVal.AsBool() {
		return value.Undefined(), err
	}
	val, err := vm.getElem(obj, key)
	if err != nil {
		return value.Undefined(), err
	}
	frozen := obj.IsObject() && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagFrozen) != 0
	isLen := !key.IsSymbol() && vm.toStringNoAlloc(key) == "length"
	return vm.buildDataDescriptorObj(val, !frozen && !obj.IsString(), !isLen, !frozen && !isLen && !obj.IsString())
}

func (vm *VM) definePropertyFromDesc(obj, key, desc value.Value) error {
	_, err := vm.definePropertyFromDescCore(obj, key, desc, true)
	return err
}

func (vm *VM) definePropertyFromDescCore(obj, key, desc value.Value, throwOnReject bool) (bool, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&key)
	defer uKey()
	uDesc := vm.pinVal(&desc)
	defer uDesc()

	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return false, err
	}
	uKeyAtom := vm.pinOff(&keyAtom)
	defer uKeyAtom()

	if !desc.IsObject() {
		return false, vm.throwNewError("TypeError", "Property description must be an object")
	}

	reject := func(msg string) (bool, error) {
		if throwOnReject {
			return false, vm.throwNewError("TypeError", msg)
		}
		return false, nil
	}

	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck == arena.KindProxy {
		ok, err := vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), desc)
		if err != nil {
			return false, err
		}
		if !ok {
			return reject("'defineProperty' on proxy: trap returned falsish")
		}
		return true, nil
	}
	if (ck == arena.KindClosure || (ck == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagNativeFn) != 0)) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
		if _, err := vm.ensureClosureMeta(obj.RefOffset()); err != nil {
			return false, err
		}
	}

	// Helper to check if a property is present on desc (own or inherited via `in`).
	descIsPlainObj := vm.arena.CellKindOf(desc.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(desc.RefOffset())&objFlagTypedArray) == 0 &&
		vm.arena.ObjectProto(desc.RefOffset()) == vm.arena.GetRoot(arena.RootObjectProto)
	descHas := func(name string) (bool, value.Value, error) {
		if descIsPlainObj {
			na, ok := vm.findKeyAtom(name)
			if !ok {
				return false, value.Undefined(), nil
			}
			if v, fl, found := vm.arena.ObjectGetEntry(desc.RefOffset(), na); found {
				if (fl & arena.PropFlagAccessor) == 0 {
					return true, v, nil
				}
				uNa := vm.pinOff(&na)
				v, err := vm.getPropertyAtom(desc, na)
				uNa()
				return true, v, err
			}
			if !vm.arena.ObjectHas(vm.arena.GetRoot(arena.RootObjectProto), na) {
				return false, value.Undefined(), nil
			}
		}
		na, err := vm.internString(name)
		if err != nil {
			return false, value.Undefined(), err
		}
		uNa := vm.pinOff(&na)
		found, err := vm.opIn(value.StringRef(na), desc)
		if err != nil || !found {
			uNa()
			return false, value.Undefined(), err
		}
		v, err := vm.getPropertyAtom(desc, na)
		uNa()
		return true, v, err
	}

	// ToPropertyDescriptor: evaluate boolean flags immediately so no unpinned Value
	// is held across subsequent descHas calls.
	hasEnum, enumVal, err := descHas("enumerable")
	if err != nil {
		return false, err
	}
	enumBool := hasEnum && vm.isTruthy(enumVal)
	hasConf, confVal, err := descHas("configurable")
	if err != nil {
		return false, err
	}
	confBool := hasConf && vm.isTruthy(confVal)
	hasVal, valField, err := descHas("value")
	if err != nil {
		return false, err
	}
	uValField := vm.pinVal(&valField)
	defer uValField()
	hasWrit, writVal, err := descHas("writable")
	if err != nil {
		return false, err
	}
	writBool := hasWrit && vm.isTruthy(writVal)
	hasGet, getField, err := descHas("get")
	if err != nil {
		return false, err
	}
	uGetField := vm.pinVal(&getField)
	defer uGetField()
	hasSet, setField, err := descHas("set")
	if err != nil {
		return false, err
	}
	uSetField := vm.pinVal(&setField)
	defer uSetField()

	if hasGet && !getField.IsUndefined() && !vm.isCallable(getField) {
		return false, vm.throwNewError("TypeError", "Getter must be a function")
	}
	if hasSet && !setField.IsUndefined() && !vm.isCallable(setField) {
		return false, vm.throwNewError("TypeError", "Setter must be a function")
	}
	isAccessorDesc := hasGet || hasSet
	isDataDesc := hasVal || hasWrit
	if isAccessorDesc && isDataDesc {
		return false, vm.throwNewError("TypeError", "Invalid property descriptor. Cannot both specify accessors and a value or writable attribute")
	}

	if len(vm.modList) > 0 && ck == arena.KindObject {
		if mod, isDeferred := vm.findModuleNamespaceEx(obj.RefOffset()); mod != nil {
			ok, err := vm.moduleNsDefineOwnProperty(mod, isDeferred, keyAtom, hasGet, hasSet, hasVal, hasWrit, hasEnum, hasConf, valField, writBool, enumBool, confBool)
			if err != nil {
				return false, err
			}
			if !ok {
				return reject("Cannot redefine property on module namespace object")
			}
			return true, nil
		}
	}

	if ck == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
		if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
			if !isUint32 {
				return reject("Cannot define invalid integer index on TypedArray")
			}
			_, bufOff, _, elemLen, oob := vm.typedArrayOutOfBounds(obj.RefOffset())
			if oob || idx >= elemLen {
				return reject("Cannot define out-of-bounds index on TypedArray")
			}
			if bufOff != arena.NullOffset && vm.isArrayBufferImmutable(bufOff) {
				if isAccessorDesc {
					return reject("Cannot redefine immutable TypedArray element as accessor")
				}
				if hasConf && confBool {
					return reject("Cannot redefine non-configurable property")
				}
				if hasEnum && !enumBool {
					return reject("Cannot redefine non-configurable property")
				}
				if hasWrit && writBool {
					return reject("Cannot redefine non-writable property")
				}
				if hasVal {
					curVal, err := vm.typedArrayGetElem(obj.RefOffset(), idx)
					if err != nil {
						return false, err
					}
					if !vm.sameValue(curVal, valField) {
						return reject("Cannot redefine non-writable property")
					}
				}
				return true, nil
			}
			if isAccessorDesc {
				return reject("Cannot define accessor property on TypedArray integer index")
			}
			if hasConf && !confBool {
				return reject("Cannot define non-configurable property on TypedArray integer index")
			}
			if hasEnum && !enumBool {
				return reject("Cannot define non-enumerable property on TypedArray integer index")
			}
			if hasWrit && !writBool {
				return reject("Cannot define non-writable property on TypedArray integer index")
			}
			if hasVal {
				if err := vm.typedArraySetElem(obj.RefOffset(), idx, valField); err != nil {
					return false, err
				}
			}
			return true, nil
		}
	}

	if (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0 {
		return reject("Cannot define property on frozen object")
	}
	isArrIdx := false
	var arrIdx uint32
	if ck == arena.KindArray {
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			keyStr := vm.arena.ReadString(keyAtom)
			if keyStr == "length" {
				var hasNewLen bool
				var newLen uint32
				if hasVal {
					lf1, err := vm.toNumberVal(valField)
					if err != nil {
						return false, err
					}
					newLen = vm.toUint32(value.Number(lf1))
					lf2, err := vm.toNumberVal(valField)
					if err != nil {
						return false, err
					}
					if math.IsNaN(lf2) || math.IsInf(lf2, 0) || lf2 != float64(newLen) {
						return false, vm.throwNewError("RangeError", "Invalid array length")
					}
					hasNewLen = true
				}
				curLen := vm.arena.ArrayLen(obj.RefOffset())
				if !hasNewLen {
					newLen = curLen
				}
				if isAccessorDesc || (hasEnum && enumBool) || (hasConf && confBool) {
					return reject("Cannot redefine property: length")
				}
				fl := vm.arena.CellFlagsOf(obj.RefOffset())
				if (fl & arrFlagLengthNonWritable) != 0 {
					if hasWrit && writBool {
						return reject("Cannot redefine property: length")
					}
					if hasVal && newLen != curLen {
						return reject("Cannot redefine property: length")
					}
					return true, nil
				}
				if hasVal {
					if newLen < curLen {
						if !vm.arrayShrinkLength(obj.RefOffset(), newLen) {
							if hasWrit && !writBool {
								vm.arena.SetCellFlags(obj.RefOffset(), vm.arena.CellFlagsOf(obj.RefOffset())|arrFlagLengthNonWritable)
							}
							return reject("Cannot redefine property: length")
						}
					} else if newLen > curLen {
						vm.arena.SetArrayLen(obj.RefOffset(), newLen)
					}
				}
				if hasWrit && !writBool {
					vm.arena.SetCellFlags(obj.RefOffset(), vm.arena.CellFlagsOf(obj.RefOffset())|arrFlagLengthNonWritable)
				}
				return true, nil
			}
			if idx, ok := parseArrayIndex(keyStr); ok {
				isArrIdx = true
				arrIdx = idx
				off := obj.RefOffset()
				if idx >= vm.arena.ArrayLen(off) && (vm.arena.CellFlagsOf(off)&arrFlagLengthNonWritable) != 0 {
					return reject("Cannot define property on array with non-writable length")
				}
				inPropTable := vm.arena.ArrayPropTable(off) != arena.NullOffset && vm.arena.ObjectHas(off, keyAtom)
				if !inPropTable {
					if denseVal, hasDense := vm.arena.ArrayHasDenseElem(off, idx); hasDense {
						if !isAccessorDesc && (!hasEnum || enumBool) && (!hasWrit || writBool) && (!hasConf || confBool) {
							if hasVal {
								if err := vm.arraySet(off, idx, valField); err != nil {
									return false, err
								}
							}
							return true, nil
						}
						// Migrate dense index into PropTable so standard descriptor validation applies.
						if err := vm.objectDefineProp(off, keyAtom, denseVal, arena.PropFlagDefault); err != nil {
							return false, err
						}
						vm.arena.ArrayClearDenseElem(obj.RefOffset(), idx)
					} else {
						if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
							return reject("Cannot define property on non-extensible array")
						}
						if !isAccessorDesc && enumBool && writBool && confBool &&
							vm.arena.ArrayPropTable(off) == arena.NullOffset &&
							(int64(idx) < sparseDenseIndexLimit || int64(idx) <= int64(vm.arena.ArrayDenseLen(off))+1024) {
							v := value.Undefined()
							if hasVal {
								v = valField
							}
							if err := vm.arraySet(off, idx, v); err != nil {
								return false, err
							}
							return true, nil
						}
					}
				}
			}
		}
	} else if ck != arena.KindObject && ck != arena.KindClosure {
		return true, nil
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return true, nil
	}
	finishArrLen := func() {
		if isArrIdx && arrIdx >= vm.arena.ArrayLen(obj.RefOffset()) {
			vm.arena.SetArrayLen(obj.RefOffset(), arrIdx+1)
		}
	}

	curVal, curFlags, exists := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom)
	if !exists {
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return false, err
		}
		if !ext {
			return reject("Cannot define property on non-extensible object")
		}
		flags := arena.PropFlagLive
		if enumBool {
			flags |= arena.PropFlagEnumerable
		}
		if confBool {
			flags |= arena.PropFlagConfigurable
		}
		if isAccessorDesc {
			flags |= arena.PropFlagAccessor
			var gOff, sOff uint32
			if hasGet && getField.IsObject() {
				gOff = getField.RefOffset()
			}
			if hasSet && setField.IsObject() {
				sOff = setField.RefOffset()
			}
			accOff, err := vm.allocAccessor(gOff, sOff)
			if err != nil {
				return false, err
			}
			if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, value.InternalRef(accOff), flags); err != nil {
				return false, err
			}
			finishArrLen()
			return true, nil
		}
		if writBool {
			flags |= arena.PropFlagWritable
		}
		if !hasVal {
			valField = value.Undefined()
		}
		if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, valField, flags); err != nil {
			return false, err
		}
		finishArrLen()
		return true, nil
	}

	// Existing property: validate configurability & mutability rules.
	curConf := (curFlags & arena.PropFlagConfigurable) != 0
	curEnum := (curFlags & arena.PropFlagEnumerable) != 0
	curAcc := (curFlags & arena.PropFlagAccessor) != 0
	curWrit := (curFlags & arena.PropFlagWritable) != 0

	if !curConf {
		if hasConf && confBool {
			return reject("Cannot redefine non-configurable property")
		}
		if hasEnum && enumBool != curEnum {
			return reject("Cannot redefine non-configurable property")
		}
		if isAccessorDesc && !curAcc {
			return reject("Cannot redefine non-configurable property")
		}
		if isDataDesc && curAcc {
			return reject("Cannot redefine non-configurable property")
		}
		if !curAcc {
			if !curWrit {
				if hasWrit && writBool {
					return reject("Cannot redefine non-configurable property")
				}
				if hasVal && !vm.sameValue(valField, curVal) {
					return reject("Cannot redefine non-configurable property")
				}
			}
		} else {
			var curG, curS uint32
			if curVal.IsInternal() {
				curG, curS = vm.arena.AccessorHandles(curVal.RefOffset())
			}
			if hasGet {
				var newG uint32
				if getField.IsObject() {
					newG = getField.RefOffset()
				}
				if newG != curG {
					return reject("Cannot redefine non-configurable property")
				}
			}
			if hasSet {
				var newS uint32
				if setField.IsObject() {
					newS = setField.RefOffset()
				}
				if newS != curS {
					return reject("Cannot redefine non-configurable property")
				}
			}
		}
	}

	newFlags := curFlags
	if hasEnum {
		if enumBool {
			newFlags |= arena.PropFlagEnumerable
		} else {
			newFlags &^= arena.PropFlagEnumerable
		}
	}
	if hasConf {
		if confBool {
			newFlags |= arena.PropFlagConfigurable
		} else {
			newFlags &^= arena.PropFlagConfigurable
		}
	}

	if isAccessorDesc {
		newFlags |= arena.PropFlagAccessor
		newFlags &^= arena.PropFlagWritable
		var gOff, sOff uint32
		if curAcc && curVal.IsInternal() {
			gOff, sOff = vm.arena.AccessorHandles(curVal.RefOffset())
		}
		if hasGet {
			if getField.IsObject() {
				gOff = getField.RefOffset()
			} else {
				gOff = arena.NullOffset
			}
		}
		if hasSet {
			if setField.IsObject() {
				sOff = setField.RefOffset()
			} else {
				sOff = arena.NullOffset
			}
		}
		accOff, err := vm.allocAccessor(gOff, sOff)
		if err != nil {
			return false, err
		}
		if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, value.InternalRef(accOff), newFlags); err != nil {
			return false, err
		}
		return true, nil
	}

	if isDataDesc {
		newFlags &^= arena.PropFlagAccessor
		if hasWrit {
			if writBool {
				newFlags |= arena.PropFlagWritable
			} else {
				newFlags &^= arena.PropFlagWritable
			}
		} else if curAcc {
			newFlags &^= arena.PropFlagWritable
		}
		newVal := curVal
		if curAcc {
			newVal = value.Undefined()
		}
		if hasVal {
			newVal = valField
		}
		if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, newVal, newFlags); err != nil {
			return false, err
		}
		return true, nil
	}

	// Generic descriptor (only enumerable/configurable updated).
	if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, curVal, newFlags); err != nil {
		return false, err
	}
	return true, nil
}

func (vm *VM) testIntegrityLevel(obj value.Value, freeze bool) (bool, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	if (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0 {
		return true, nil
	}
	ext, err := vm.isExtensibleVal(obj)
	if err != nil {
		return false, err
	}
	if ext {
		return false, nil
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck == arena.KindProxy {
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return false, err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		valAtom, err := vm.internString("value")
		if err != nil {
			return false, err
		}
		uVal := vm.pinOff(&valAtom)
		defer uVal()
		writAtom, err := vm.internString("writable")
		if err != nil {
			return false, err
		}
		uWrit := vm.pinOff(&writAtom)
		defer uWrit()
		for i := range keys {
			desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), keys[i])
			if err != nil {
				return false, err
			}
			if !desc.IsObject() {
				continue
			}
			uD := vm.pinVal(&desc)
			confVal, err := vm.getProp(desc, "configurable")
			if err != nil {
				uD()
				return false, err
			}
			if vm.isTruthy(confVal) {
				uD()
				return false, nil
			}
			if freeze {
				hasVal, err := vm.opIn(value.StringRef(valAtom), desc)
				if err != nil {
					uD()
					return false, err
				}
				hasWrit, err := vm.opIn(value.StringRef(writAtom), desc)
				if err != nil {
					uD()
					return false, err
				}
				if hasVal || hasWrit {
					writProp, err := vm.getProp(desc, "writable")
					if err != nil {
						uD()
						return false, err
					}
					if vm.isTruthy(writProp) {
						uD()
						return false, nil
					}
				}
			}
			uD()
		}
		return true, nil
	}
	if ck == arena.KindObject || ck == arena.KindClosure {
		off := obj.RefOffset()
		if len(vm.modList) > 0 && ck == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsTestIntegrityLevel(mod, isDeferred, freeze)
			}
		}
		for i, k := range vm.arena.ObjectKeys(off) {
			if i&31 == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return false, err
				}
			}
			if isInternalKey(vm.arena.ReadString(k)) {
				continue
			}
			_, fl, ok := vm.arena.ObjectGetEntry(off, k)
			if !ok {
				continue
			}
			if (fl&arena.PropFlagConfigurable) != 0 || (freeze && (fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
				return false, nil
			}
		}
		for i, sk := range vm.arena.ObjectSymbolKeys(off) {
			if i&31 == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return false, err
				}
			}
			_, fl, ok := vm.arena.ObjectGetEntry(off, sk)
			if !ok {
				continue
			}
			if (fl&arena.PropFlagConfigurable) != 0 || (freeze && (fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
				return false, nil
			}
		}
		return true, nil
	}
	if ck == arena.KindArray {
		off := obj.RefOffset()
		if freeze && (vm.arena.CellFlagsOf(off)&arrFlagLengthNonWritable) == 0 {
			return false, nil
		}
		hasPropTable := vm.arena.ArrayPropTable(off) != arena.NullOffset
		denseLen := vm.arena.ArrayDenseLen(off)
		for i := uint32(0); i < denseLen; i++ {
			if i&31 == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return false, err
				}
			}
			if _, has := vm.arena.ArrayHasDenseElem(off, i); has {
				if hasPropTable {
					if ka, ok := vm.arena.FindInternedString(strconv.FormatUint(uint64(i), 10)); ok && vm.arena.ObjectHas(off, ka) {
						continue
					}
				}
				return false, nil
			}
		}
		if hasPropTable {
			for i, k := range vm.arena.ObjectKeys(off) {
				if i&31 == 0 {
					if err := vm.chargeFuel(1); err != nil {
						return false, err
					}
				}
				if isInternalKey(vm.arena.ReadString(k)) {
					continue
				}
				_, fl, ok := vm.arena.ObjectGetEntry(off, k)
				if !ok {
					continue
				}
				if (fl&arena.PropFlagConfigurable) != 0 || (freeze && (fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
					return false, nil
				}
			}
			for i, sk := range vm.arena.ObjectSymbolKeys(off) {
				if i&31 == 0 {
					if err := vm.chargeFuel(1); err != nil {
						return false, err
					}
				}
				_, fl, ok := vm.arena.ObjectGetEntry(off, sk)
				if !ok {
					continue
				}
				if (fl&arena.PropFlagConfigurable) != 0 || (freeze && (fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
					return false, nil
				}
			}
		}
		return true, nil
	}
	return false, nil
}

func (vm *VM) setIntegrityLevel(obj value.Value, freeze bool) error {
	if !obj.IsObject() {
		return nil
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	ok, err := vm.preventExtensionsVal(obj)
	if err != nil {
		return err
	}
	if !ok {
		if freeze {
			return vm.throwNewError("TypeError", "Cannot freeze object")
		}
		return vm.throwNewError("TypeError", "Cannot seal object")
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck == arena.KindProxy {
		keys, err := vm.proxyOwnKeys(obj.RefOffset())
		if err != nil {
			return err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		confAtom, err := vm.internString("configurable")
		if err != nil {
			return err
		}
		uConf := vm.pinOff(&confAtom)
		defer uConf()
		writAtom, err := vm.internString("writable")
		if err != nil {
			return err
		}
		uWrit := vm.pinOff(&writAtom)
		defer uWrit()
		getAtom, err := vm.internString("get")
		if err != nil {
			return err
		}
		uGet := vm.pinOff(&getAtom)
		defer uGet()
		setAtom, err := vm.internString("set")
		if err != nil {
			return err
		}
		uSet := vm.pinOff(&setAtom)
		defer uSet()
		for i := range keys {
			k := keys[i]
			if !freeze {
				pDescOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
				if err != nil {
					return err
				}
				uPD := vm.pinOff(&pDescOff)
				_ = vm.objectSet(pDescOff, confAtom, value.Bool(false))
				err = vm.definePropertyFromDesc(obj, k, value.ObjectRef(pDescOff))
				uPD()
				if err != nil {
					return err
				}
				continue
			}
			desc, err := vm.proxyGetOwnPropertyDescriptor(obj.RefOffset(), k)
			if err != nil {
				return err
			}
			if !desc.IsObject() {
				continue
			}
			uD := vm.pinVal(&desc)
			hasGet, err := vm.opIn(value.StringRef(getAtom), desc)
			if err != nil {
				uD()
				return err
			}
			hasSet, err := vm.opIn(value.StringRef(setAtom), desc)
			uD()
			if err != nil {
				return err
			}
			isAccessor := hasGet || hasSet
			pDescOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return err
			}
			uPD := vm.pinOff(&pDescOff)
			_ = vm.objectSet(pDescOff, confAtom, value.Bool(false))
			if !isAccessor {
				_ = vm.objectSet(pDescOff, writAtom, value.Bool(false))
			}
			err = vm.definePropertyFromDesc(obj, k, value.ObjectRef(pDescOff))
			uPD()
			if err != nil {
				return err
			}
		}
		return nil
	}
	if ck == arena.KindObject || ck == arena.KindClosure {
		off := obj.RefOffset()
		if len(vm.modList) > 0 && ck == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsSetIntegrityLevel(mod, isDeferred, freeze)
			}
		}
		if ck == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			off, err = vm.ensureClosureMeta(off)
			if err != nil {
				return err
			}
		}
		uOff := vm.pinOff(&off)
		defer uOff()
		hasAccessor := false
		clearFlags := arena.PropFlagConfigurable
		if freeze {
			clearFlags |= arena.PropFlagWritable
		}
		keys := vm.arena.ObjectKeys(off)
		names := make([]string, 0, len(keys))
		for _, k := range keys {
			ks := vm.arena.ReadString(k)
			if !isInternalKey(ks) {
				names = append(names, ks)
			}
		}
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return err
			}
			val, fl, exists := vm.arena.ObjectGetEntry(off, ka)
			if exists {
				if (fl & arena.PropFlagAccessor) != 0 {
					hasAccessor = true
					if (fl & arena.PropFlagConfigurable) != 0 {
						if err := vm.objectDefineProp(off, ka, val, fl&^arena.PropFlagConfigurable); err != nil {
							return err
						}
					}
				} else if (fl & clearFlags) != 0 {
					if err := vm.objectDefineProp(off, ka, val, fl&^clearFlags); err != nil {
						return err
					}
				}
			}
		}
		symKeys := vm.arena.ObjectSymbolKeys(off)
		symVals := make([]value.Value, len(symKeys))
		for i, sk := range symKeys {
			symVals[i] = value.SymbolRef(sk)
		}
		savedPins := len(vm.pinnedVals)
		for i := range symVals {
			vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
		}
		for i := range symVals {
			sk := symVals[i].RefOffset()
			val, fl, exists := vm.arena.ObjectGetEntry(off, sk)
			if exists {
				if (fl & arena.PropFlagAccessor) != 0 {
					hasAccessor = true
					if (fl & arena.PropFlagConfigurable) != 0 {
						if err := vm.objectDefineProp(off, sk, val, fl&^arena.PropFlagConfigurable); err != nil {
							vm.pinnedVals = vm.pinnedVals[:savedPins]
							return err
						}
					}
				} else if (fl & clearFlags) != 0 {
					if err := vm.objectDefineProp(off, sk, val, fl&^clearFlags); err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						return err
					}
				}
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
		if freeze && !hasAccessor {
			vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|objFlagFrozen)
		}
		return nil
	}
	if ck == arena.KindArray {
		off := obj.RefOffset()
		uOff := vm.pinOff(&off)
		defer uOff()
		if freeze {
			vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|arrFlagLengthNonWritable)
		}
		clearFlags := arena.PropFlagConfigurable
		if freeze {
			clearFlags |= arena.PropFlagWritable
		}
		hasAccessor := false
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			keys := vm.arena.ObjectKeys(off)
			names := make([]string, 0, len(keys))
			for _, k := range keys {
				ks := vm.arena.ReadString(k)
				if !isInternalKey(ks) {
					names = append(names, ks)
				}
			}
			for _, ks := range names {
				ka, err := vm.internString(ks)
				if err != nil {
					return err
				}
				val, fl, ok := vm.arena.ObjectGetEntry(off, ka)
				if ok {
					if (fl & arena.PropFlagAccessor) != 0 {
						hasAccessor = true
						if (fl & arena.PropFlagConfigurable) != 0 {
							if err := vm.objectDefineProp(off, ka, val, fl&^arena.PropFlagConfigurable); err != nil {
								return err
							}
						}
					} else if (fl & clearFlags) != 0 {
						if err := vm.objectDefineProp(off, ka, val, fl&^clearFlags); err != nil {
							return err
						}
					}
				}
			}
			symKeys := vm.arena.ObjectSymbolKeys(off)
			symVals := make([]value.Value, len(symKeys))
			for i, sk := range symKeys {
				symVals[i] = value.SymbolRef(sk)
			}
			savedPins := len(vm.pinnedVals)
			for i := range symVals {
				vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
			}
			for i := range symVals {
				sk := symVals[i].RefOffset()
				val, fl, ok := vm.arena.ObjectGetEntry(off, sk)
				if ok {
					if (fl & arena.PropFlagAccessor) != 0 {
						hasAccessor = true
						if (fl & arena.PropFlagConfigurable) != 0 {
							if err := vm.objectDefineProp(off, sk, val, fl&^arena.PropFlagConfigurable); err != nil {
								vm.pinnedVals = vm.pinnedVals[:savedPins]
								return err
							}
						}
					} else if (fl & clearFlags) != 0 {
						if err := vm.objectDefineProp(off, sk, val, fl&^clearFlags); err != nil {
							vm.pinnedVals = vm.pinnedVals[:savedPins]
							return err
						}
					}
				}
			}
			vm.pinnedVals = vm.pinnedVals[:savedPins]
		}
		if !freeze || hasAccessor {
			denseLen := vm.arena.ArrayDenseLen(off)
			elemFlags := arena.PropFlagLive | arena.PropFlagEnumerable
			if !freeze {
				elemFlags |= arena.PropFlagWritable
			}
			for i := uint32(0); i < denseLen; i++ {
				if v, has := vm.arena.ArrayHasDenseElem(off, i); has {
					uV := vm.pinVal(&v)
					ka, err := vm.internString(strconv.FormatUint(uint64(i), 10))
					if err != nil {
						uV()
						return err
					}
					uKA := vm.pinOff(&ka)
					err = vm.objectDefineProp(off, ka, v, elemFlags)
					uKA()
					uV()
					if err != nil {
						return err
					}
					vm.arena.ArrayClearDenseElem(off, i)
				}
			}
		}
		if freeze && !hasAccessor {
			vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|objFlagFrozen)
		}
	}
	return nil
}

func (vm *VM) definePropertiesObject(obj, props value.Value) error {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uProps := vm.pinVal(&props)
	defer uProps()

	propsObj, err := vm.toObject(props)
	if err != nil {
		return err
	}
	props = propsObj

	savedPins := len(vm.pinnedVals)
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	ck := vm.arena.CellKindOf(props.RefOffset())
	var keys []value.Value
	switch ck {
	case arena.KindProxy:
		keys, err = vm.proxyOwnKeys(props.RefOffset())
		if err != nil {
			return err
		}
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
	case arena.KindArray:
		names, scratch, err := vm.arrayOwnStringKeys(props.RefOffset(), false, false)
		if err != nil {
			return err
		}
		defer vm.releaseHeapScratch(scratch)
		symCount := 0
		if vm.arena.ArrayPropTable(props.RefOffset()) != arena.NullOffset {
			symCount = len(vm.arena.ObjectSymbolKeys(props.RefOffset()))
		}
		keys = make([]value.Value, len(names)+symCount)
		idx := 0
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return err
			}
			keys[idx] = value.StringRef(ka)
			vm.pinnedVals = append(vm.pinnedVals, &keys[idx])
			idx++
		}
		if symCount > 0 && vm.arena.ArrayPropTable(props.RefOffset()) != arena.NullOffset {
			for _, sk := range vm.arena.ObjectSymbolKeys(props.RefOffset()) {
				if idx < len(keys) {
					keys[idx] = value.SymbolRef(sk)
					vm.pinnedVals = append(vm.pinnedVals, &keys[idx])
					idx++
				}
			}
		}
		keys = keys[:idx]
	case arena.KindObject, arena.KindClosure:
		off := props.RefOffset()
		if ck == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			off, err = vm.ensureClosureMeta(off)
			if err != nil {
				return err
			}
		}
		names := vm.objectStringKeys(off, false)
		symCount := len(vm.arena.ObjectSymbolKeys(off))
		keys = make([]value.Value, len(names)+symCount)
		idx := 0
		for _, ks := range names {
			ka, err := vm.internString(ks)
			if err != nil {
				return err
			}
			keys[idx] = value.StringRef(ka)
			vm.pinnedVals = append(vm.pinnedVals, &keys[idx])
			idx++
		}
		for _, sk := range vm.arena.ObjectSymbolKeys(props.RefOffset()) {
			if idx < len(keys) {
				keys[idx] = value.SymbolRef(sk)
				vm.pinnedVals = append(vm.pinnedVals, &keys[idx])
				idx++
			}
		}
		keys = keys[:idx]
	}

	if len(keys) == 0 {
		return nil
	}

	type pendingProp struct {
		key  value.Value
		desc value.Value
	}
	pending := make([]pendingProp, len(keys))
	pendingCount := 0
	for i := range keys {
		var isEnum bool
		if ck == arena.KindProxy {
			propDesc, err := vm.proxyGetOwnPropertyDescriptor(props.RefOffset(), keys[i])
			if err != nil {
				return err
			}
			if !propDesc.IsObject() {
				continue
			}
			uPD := vm.pinVal(&propDesc)
			ev, err := vm.getProp(propDesc, "enumerable")
			uPD()
			if err != nil {
				return err
			}
			isEnum = vm.isTruthy(ev)
		} else {
			pd, err := vm.getOwnPropertyDescriptorObj(props, keys[i])
			if err != nil {
				return err
			}
			if !pd.IsObject() {
				continue
			}
			uPD := vm.pinVal(&pd)
			ev, err := vm.getProp(pd, "enumerable")
			uPD()
			if err != nil {
				return err
			}
			isEnum = vm.isTruthy(ev)
		}
		if !isEnum {
			continue
		}
		descObj, err := vm.getElem(props, keys[i])
		if err != nil {
			return err
		}
		if !descObj.IsObject() {
			return vm.throwNewError("TypeError", "Property description must be an object")
		}
		pending[pendingCount] = pendingProp{key: keys[i], desc: descObj}
		vm.pinnedVals = append(vm.pinnedVals, &pending[pendingCount].key, &pending[pendingCount].desc)
		pendingCount++
	}
	for i := 0; i < pendingCount; i++ {
		if err := vm.definePropertyFromDesc(obj, pending[i].key, pending[i].desc); err != nil {
			return err
		}
	}
	return nil
}

// arrayShrinkLength shrinks a KindArray from its current length down to newLen,
// removing configurable index properties >= newLen. If a non-configurable index
// property exists at >= newLen, it shrinks only to highestNonConfigurable+1 and
// returns false (per ES ArraySetLength).
func (vm *VM) arrayShrinkLength(arrOff, newLen uint32) bool {
	if vm.arena.ArrayPropTable(arrOff) == arena.NullOffset {
		vm.arena.SetArrayLen(arrOff, newLen)
		return true
	}
	type idxEntry struct {
		idx     uint32
		keyAtom uint32
		conf    bool
	}
	var entries []idxEntry
	for _, k := range vm.arena.ObjectKeys(arrOff) {
		ks := vm.arena.ReadString(k)
		if idx, ok := parseArrayIndex(ks); ok && idx >= newLen {
			_, fl, exists := vm.arena.ObjectGetEntry(arrOff, k)
			if exists {
				entries = append(entries, idxEntry{
					idx:     idx,
					keyAtom: k,
					conf:    (fl & arena.PropFlagConfigurable) != 0,
				})
			}
		}
	}
	hasNonConf := false
	var maxNonConf uint32
	for _, e := range entries {
		if !e.conf {
			if !hasNonConf || e.idx > maxNonConf {
				hasNonConf = true
				maxNonConf = e.idx
			}
		}
	}
	targetLen := newLen
	if hasNonConf {
		targetLen = maxNonConf + 1
	}
	for _, e := range entries {
		if e.idx >= targetLen && e.conf {
			vm.arena.ObjectDelete(arrOff, e.keyAtom)
		}
	}
	vm.arena.SetArrayLen(arrOff, targetLen)
	return !hasNonConf
}

func (vm *VM) assignArrayProperties(target, src *value.Value) error {
	names, scratch, err := vm.arrayOwnStringKeys(src.RefOffset(), true, false)
	if err != nil {
		return err
	}
	defer vm.releaseHeapScratch(scratch)
	for _, name := range names {
		ka, err := vm.internString(name)
		if err != nil {
			return err
		}
		uKey := vm.pinOff(&ka)
		v, err := vm.getPropertyAtom(*src, ka)
		if err == nil {
			err = vm.setPropertyAtom(*target, ka, v)
		}
		uKey()
		if err != nil {
			return err
		}
	}
	if vm.arena.ArrayPropTable(src.RefOffset()) != arena.NullOffset {
		pv := len(vm.pinVals)
		defer vm.popPinVals(pv)
		for _, sk := range vm.arena.ObjectSymbolKeysEnumerable(src.RefOffset()) {
			vm.pinVals = append(vm.pinVals, value.SymbolRef(sk))
		}
		for i, end := pv, len(vm.pinVals); i < end; i++ {
			v, err := vm.getPropertyAtom(*src, vm.pinVals[i].RefOffset())
			if err != nil {
				return err
			}
			if err := vm.setPropertyAtom(*target, vm.pinVals[i].RefOffset(), v); err != nil {
				return err
			}
		}
	}
	return nil
}

// arrayOwnStringKeys returns own string keys of a KindArray in ES OrdinaryOwnPropertyKeys order:
// ascending array indices, then "length" (if includeLength && !enumOnly), then non-index string keys.
func (vm *VM) arrayOwnStringKeys(arrOff uint32, enumOnly bool, includeLength bool) ([]string, uint64, error) {
	count := uint64(vm.arena.ArrayDenseLen(arrOff)) + uint64(vm.arena.ObjectCount(arrOff)) + 1
	bytes, err := vm.reserveOwnKeys(count)
	if err != nil {
		return nil, 0, err
	}
	return vm.arrayOwnStringKeysUnchecked(arrOff, enumOnly, includeLength), bytes, nil
}

func (vm *VM) reserveOwnKeys(count uint64) (uint64, error) {
	bytes, err := vm.reserveHeapScratch(count, 96)
	if err != nil {
		return 0, err
	}
	if err := vm.chargeFuel(1 + count/16); err != nil {
		vm.releaseHeapScratch(bytes)
		return 0, err
	}
	return bytes, nil
}

func (vm *VM) arrayOwnStringKeysUnchecked(arrOff uint32, enumOnly bool, includeLength bool) []string {
	denseLen := vm.arena.ArrayDenseLen(arrOff)
	var indices []uint32
	var nonIdx []string
	if vm.arena.ArrayPropTable(arrOff) != arena.NullOffset {
		var propKeys []uint32
		if enumOnly {
			propKeys = vm.arena.ObjectKeysEnumerable(arrOff)
		} else {
			propKeys = vm.arena.ObjectKeys(arrOff)
		}
		for _, k := range propKeys {
			ks := vm.arena.ReadString(k)
			if isInternalKey(ks) {
				continue
			}
			if idx, ok := parseArrayIndex(ks); ok {
				indices = append(indices, idx)
			} else {
				nonIdx = append(nonIdx, ks)
			}
		}
		sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	}
	// Merge sorted sparse indices with the dense prefix. The property
	// table already guarantees uniqueness, so no per-dense-index set is needed.
	out := make([]string, 0, int(denseLen)+len(indices)+len(nonIdx)+1)
	for i := uint32(0); i < denseLen; i++ {
		if len(indices) != 0 && indices[0] == i {
			out = append(out, strconv.FormatUint(uint64(i), 10))
			indices = indices[1:]
		} else if _, has := vm.arena.ArrayHasDenseElem(arrOff, i); has {
			out = append(out, strconv.FormatUint(uint64(i), 10))
		}
	}
	for _, idx := range indices {
		out = append(out, strconv.FormatUint(uint64(idx), 10))
	}
	if includeLength && !enumOnly {
		out = append(out, "length")
	}
	return append(out, nonIdx...)
}

func (vm *VM) unboxPrimitive(v value.Value) (value.Value, bool) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject {
		return value.Undefined(), false
	}
	return vm.objectGetName(v.RefOffset(), slotPrimitiveVal)
}

func (vm *VM) ensureClosurePrototype(clOff uint32) error {
	if vm.arena.CellKindOf(clOff) != arena.KindClosure {
		return nil
	}
	tmplOff, _, _ := vm.arena.ClosureHandles(clOff)
	proto := vm.protoByID(uint32(vm.arena.CellFlagsOf(tmplOff)))
	if proto.IsGenerator {
		_, err := vm.ensureClosureMeta(clOff)
		return err
	}
	if proto.IsArrow || proto.IsAsync || proto.IsMethod || vm.arena.ObjectHas(clOff, vm.atoms.prototype) {
		return nil
	}
	uCl := vm.pinOff(&clOff)
	defer uCl()
	pObj, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	uP := vm.pinOff(&pObj)
	defer uP()
	if err := vm.objectDefineProp(pObj, vm.atoms.constructor, value.ObjectRef(clOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	return vm.objectDefineProp(clOff, vm.atoms.prototype, value.ObjectRef(pObj), arena.PropFlagWritable)
}

func (vm *VM) toObject(v value.Value) (value.Value, error) {
	if v.IsNull() || v.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
	}
	if v.IsObject() {
		return v, nil
	}
	uV := vm.pinVal(&v)
	defer uV()
	var proto uint32
	switch {
	case v.IsNumber():
		proto = vm.getWellKnown(wkNumberProto)
	case v.IsBool():
		proto = vm.getWellKnown(wkBooleanProto)
	case v.IsString():
		proto = vm.arena.GetRoot(arena.RootStringProto)
	case v.IsSymbol():
		proto = vm.getWellKnown(wkSymbolProto)
	case v.IsBigInt():
		proto = vm.getWellKnown(wkBigIntProto)
	default:
		proto = vm.arena.GetRoot(arena.RootObjectProto)
	}
	objOff, err := vm.allocObject(proto)
	if err != nil {
		return value.Undefined(), err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	if err := vm.objectSetName(objOff, slotPrimitiveVal, v); err != nil {
		return value.Undefined(), err
	}
	if v.IsString() {
		s := vm.arena.ReadString(v.RefOffset())
		n := utf16Len(s)
		if err := vm.objectDefineProp(objOff, vm.atoms.length, value.Int32(int32(n)), 0); err != nil {
			return value.Undefined(), err
		}
		for i := 0; i < n; i++ {
			ch, ok := utf16CharAt(s, i)
			if !ok {
				break
			}
			chOff, err := vm.allocString(ch)
			if err != nil {
				return value.Undefined(), err
			}
			uCh := vm.pinOff(&chOff)
			kAtom, err := vm.internString(strconv.Itoa(i))
			if err != nil {
				uCh()
				return value.Undefined(), err
			}
			err = vm.objectDefineProp(objOff, kAtom, value.StringRef(chOff), arena.PropFlagEnumerable)
			uCh()
			if err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(objOff), nil
}

// objectEnumStringKeys returns own enumerable non-internal string keys of objOff
// in ECMAScript OrdinaryOwnPropertyKeys order (ascending array indices, then insertion order).
func (vm *VM) objectEnumStringKeys(objOff uint32) []string {
	return vm.objectStringKeys(objOff, true)
}

func (vm *VM) objectStringKeys(objOff uint32, enumOnly bool) []string {
	var keys []uint32
	if enumOnly {
		keys = vm.arena.ObjectKeysEnumerable(objOff)
	} else {
		keys = vm.arena.ObjectKeys(objOff)
	}
	var indices []uint32
	var nonIdx []string
	for _, k := range keys {
		ks := vm.arena.ReadString(k)
		if isInternalKey(ks) {
			continue
		}
		if idx, ok := parseArrayIndex(ks); ok {
			indices = append(indices, idx)
		} else {
			nonIdx = append(nonIdx, ks)
		}
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	out := make([]string, 0, len(indices)+len(nonIdx))
	for _, idx := range indices {
		out = append(out, strconv.FormatUint(uint64(idx), 10))
	}
	return append(out, nonIdx...)
}

// createDataProperty defines an own writable, enumerable, configurable data property on obj.
func (vm *VM) createDataProperty(obj value.Value, keyAtom uint32, val value.Value, throwOnReject bool) (bool, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKa := vm.pinOff(&keyAtom)
	defer uKa()
	uVal := vm.pinVal(&val)
	defer uVal()
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return false, err
	}
	uDesc := vm.pinOff(&descOff)
	defer uDesc()
	if err := vm.objectSetName(descOff, "value", val); err != nil {
		return false, err
	}
	if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
		return false, err
	}
	if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
		return false, err
	}
	if err := vm.objectSetName(descOff, "configurable", value.Bool(true)); err != nil {
		return false, err
	}
	return vm.definePropertyFromDescCore(obj, vm.keyAtomToValue(keyAtom), value.ObjectRef(descOff), throwOnReject)
}

// setterThatIgnoresPrototypeProperties implements ES262 SetterThatIgnoresPrototypeProperties.
func (vm *VM) setterThatIgnoresPrototypeProperties(thisVal value.Value, homeOff uint32, keyAtom uint32, val value.Value, propLabel string) error {
	if !thisVal.IsObject() {
		return vm.throwNewError("TypeError", "Cannot set property "+propLabel+" on non-object")
	}
	if thisVal.RefOffset() == homeOff {
		return vm.throwNewError("TypeError", "Cannot set property "+propLabel+" directly on prototype")
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	uKa := vm.pinOff(&keyAtom)
	defer uKa()
	uVal := vm.pinVal(&val)
	defer uVal()
	desc, err := vm.getOwnPropertyDescriptorObj(thisVal, vm.keyAtomToValue(keyAtom))
	if err != nil {
		return err
	}
	if desc.IsUndefined() {
		_, err := vm.createDataProperty(thisVal, keyAtom, val, true)
		return err
	}
	return vm.setPropertyAtom(thisVal, keyAtom, val)
}
