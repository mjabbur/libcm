package vm

import (
	"strconv"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initObjectStdlib() error {
	op := vm.arena.GetRoot(arena.RootObjectProto)
	if err := vm.setMethod(op, "hasOwnProperty", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		return vm.objectHasOwn(thisVal, args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(op, "toString", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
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
		} else if thisVal.IsSymbol() {
			tag = "Symbol"
		} else if thisVal.IsBigInt() {
			tag = "BigInt"
		} else if thisVal.IsObject() {
			switch vm.arena.CellKindOf(thisVal.RefOffset()) {
			case arena.KindArray:
				tag = "Array"
			case arena.KindClosure:
				tag = "Function"
			case arena.KindProxy:
				if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & proxyFlagCallable) != 0 {
					tag = "Function"
				}
			case arena.KindObject:
				fl := vm.arena.CellFlagsOf(thisVal.RefOffset())
				switch {
				case fl&objFlagNativeFn != 0:
					tag = "Function"
				case fl&objFlagMap != 0:
					tag = "Map"
				case fl&objFlagSet != 0:
					tag = "Set"
				case fl&objFlagRegExp != 0:
					tag = "RegExp"
				case fl&objFlagDate != 0:
					tag = "Date"
				case fl&objFlagError != 0:
					tag = "Error"
				case fl&objFlagPromise != 0:
					tag = "Promise"
				case fl&objFlagGenerator != 0:
					tag = "Generator"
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
	}
	if err := vm.setMethod(op, "valueOf", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		return thisVal, nil
	}); err != nil {
		return err
	}

	ctorOff, err := vm.registerNative("Object", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			off, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(off), nil
		}
		return args[0], nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkObjectCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.arena.GetRoot(arena.RootObjectProto))); err != nil {
		return err
	}

	if err := vm.setMethod(ctorOff, "keys", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnKeysArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "values", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnValuesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "entries", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnEntriesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "fromEntries", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator value is not an entry object")
			}
			uE := vm.pinVal(&entry)
			k, err := vm.getElem(entry, value.Int32(0))
			if err != nil {
				uE()
				return value.Undefined(), err
			}
			uK := vm.pinVal(&k)
			v, err := vm.getElem(entry, value.Int32(1))
			if err != nil {
				uK()
				uE()
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			keyAtom, err := vm.internString(vm.toStringNoAlloc(k))
			if err != nil {
				uV()
				uK()
				uE()
				return value.Undefined(), err
			}
			if err := vm.objectSet(resOff, keyAtom, v); err != nil {
				uV()
				uK()
				uE()
				return value.Undefined(), err
			}
			uV()
			uK()
			uE()
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "assign", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		target := args[0]
		if !target.IsObject() {
			return target, nil
		}
		uT := vm.pinVal(&target)
		defer uT()
		if (vm.arena.CellFlagsOf(target.RefOffset()) & objFlagFrozen) != 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot assign to frozen object")
		}
		for i := 1; i < len(args); i++ {
			src := args[i]
			if src.IsNull() || src.IsUndefined() || !src.IsObject() {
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
			} else if ck == arena.KindObject || ck == arena.KindClosure {
				keys := vm.arena.ObjectKeysEnumerable(src.RefOffset())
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
						uS()
						return value.Undefined(), err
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
	if err := vm.setMethod(ctorOff, "hasOwn", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectHasOwn(args[0], args[1])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "freeze", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		if args[0].IsObject() {
			off := args[0].RefOffset()
			vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|objFlagFrozen)
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "isFrozen", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(true), nil
		}
		return value.Bool((vm.arena.CellFlagsOf(args[0].RefOffset()) & objFlagFrozen) != 0), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "isExtensible", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "preventExtensions", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "defineProperty", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "defineProperties", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "getOwnPropertyDescriptor", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		if len(args) < 2 {
			return value.Undefined(), nil
		}
		return vm.getOwnPropertyDescriptorObj(args[0], args[1])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "getOwnPropertyNames", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnPropNamesArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "getOwnPropertySymbols", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.objectOwnPropSymbolsArray(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "getPrototypeOf", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.getPrototypeOfVal(args[0])
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "setPrototypeOf", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "create", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	if err := vm.setMethod(ctorOff, "is", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "Object", value.ObjectRef(ctorOff))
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
	if key.IsSymbol() {
		if !obj.IsObject() {
			return value.Bool(false), nil
		}
		if (vm.arena.CellFlagsOf(key.RefOffset()) & arena.SymFlagPrivate) != 0 {
			return value.Bool(false), nil
		}
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindObject || ck == arena.KindClosure {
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
		if idx, ok := parseArrayIndex(keyStr); ok && idx < vm.arena.ArrayLen(off) {
			return value.Bool(true), nil
		}
		return value.Bool(false), nil
	case arena.KindObject, arena.KindClosure:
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
		n := vm.arena.ArrayLen(obj.RefOffset())
		for i := uint32(0); i < n; i++ {
			sOff, err := vm.internString(strconv.FormatUint(uint64(i), 10))
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		keys := vm.arena.ObjectKeysEnumerable(obj.RefOffset())
		names := make([]string, 0, len(keys))
		for _, k := range keys {
			ks := vm.arena.ReadString(k)
			if !isInternalKey(ks) {
				names = append(names, ks)
			}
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
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keysArr, err := vm.objectOwnKeysArray(obj)
		if err != nil {
			return value.Undefined(), err
		}
		uKA := vm.pinVal(&keysArr)
		n := vm.arena.ArrayLen(keysArr.RefOffset())
		for i := uint32(0); i < n; i++ {
			k := vm.arena.ArrayGet(keysArr.RefOffset(), i)
			v, err := vm.getElem(obj, k)
			if err != nil {
				uKA()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				uKA()
				return value.Undefined(), err
			}
		}
		uKA()
	case arena.KindArray:
		n := vm.arena.ArrayLen(obj.RefOffset())
		for i := uint32(0); i < n; i++ {
			v := vm.arena.ArrayGet(obj.RefOffset(), i)
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		keys := vm.arena.ObjectKeysEnumerable(obj.RefOffset())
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
				return value.Undefined(), err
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
	if !obj.IsObject() {
		return value.ObjectRef(arrOff), nil
	}
	switch vm.arena.CellKindOf(obj.RefOffset()) {
	case arena.KindProxy:
		keysArr, err := vm.objectOwnKeysArray(obj)
		if err != nil {
			return value.Undefined(), err
		}
		uKA := vm.pinVal(&keysArr)
		n := vm.arena.ArrayLen(keysArr.RefOffset())
		for i := uint32(0); i < n; i++ {
			k := vm.arena.ArrayGet(keysArr.RefOffset(), i)
			uK := vm.pinVal(&k)
			v, err := vm.getElem(obj, k)
			if err != nil {
				uK()
				uKA()
				return value.Undefined(), err
			}
			uV := vm.pinVal(&v)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uV()
				uK()
				uKA()
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, k)
			_ = vm.arraySet(pairOff, 1, v)
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uV()
			uK()
			if err != nil {
				uKA()
				return value.Undefined(), err
			}
		}
		uKA()
	case arena.KindArray:
		n := vm.arena.ArrayLen(obj.RefOffset())
		for i := uint32(0); i < n; i++ {
			v := vm.arena.ArrayGet(obj.RefOffset(), i)
			uV := vm.pinVal(&v)
			kOff, err := vm.internString(strconv.FormatUint(uint64(i), 10))
			if err != nil {
				uV()
				return value.Undefined(), err
			}
			uK := vm.pinOff(&kOff)
			pairOff, err := vm.allocArray(2)
			if err != nil {
				uK()
				uV()
				return value.Undefined(), err
			}
			uP := vm.pinOff(&pairOff)
			_ = vm.arraySet(pairOff, 0, value.StringRef(kOff))
			_ = vm.arraySet(pairOff, 1, v)
			_, err = vm.arrayPush(arrOff, value.ObjectRef(pairOff))
			uP()
			uK()
			uV()
			if err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject, arena.KindClosure:
		keys := vm.arena.ObjectKeysEnumerable(obj.RefOffset())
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
				return value.Undefined(), err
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
		n := vm.arena.ArrayLen(obj.RefOffset())
		for i := uint32(0); i < n; i++ {
			sOff, err := vm.internString(strconv.FormatUint(uint64(i), 10))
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
	case arena.KindObject, arena.KindClosure:
		keys := vm.arena.ObjectKeys(obj.RefOffset())
		names := make([]string, 0, len(keys))
		for _, k := range keys {
			ks := vm.arena.ReadString(k)
			if !isInternalKey(ks) {
				names = append(names, ks)
			}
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
	if ck != arena.KindObject && ck != arena.KindClosure {
		return value.ObjectRef(arrOff), nil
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
		if ck == arena.KindObject || ck == arena.KindClosure {
			keyAtom, err := vm.propKeyAtom(key)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isInternalKeyAtom(keyAtom) {
				return value.Undefined(), nil
			}
			val, fl, found := vm.arena.ObjectGetEntry(obj.RefOffset(), keyAtom)
			if !found {
				return value.Undefined(), nil
			}
			uV := vm.pinVal(&val)
			defer uV()
			descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
			if err != nil {
				return value.Undefined(), err
			}
			uD := vm.pinOff(&descOff)
			defer uD()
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
				uS := vm.pinVal(&sVal)
				_ = vm.objectSetName(descOff, "get", gVal)
				uS()
				_ = vm.objectSetName(descOff, "set", sVal)
				_ = vm.objectSetName(descOff, "enumerable", value.Bool((fl&arena.PropFlagEnumerable) != 0))
				_ = vm.objectSetName(descOff, "configurable", value.Bool(!frozen && (fl&arena.PropFlagConfigurable) != 0))
			} else {
				_ = vm.objectSetName(descOff, "value", val)
				_ = vm.objectSetName(descOff, "writable", value.Bool(!frozen && (fl&arena.PropFlagWritable) != 0))
				_ = vm.objectSetName(descOff, "enumerable", value.Bool((fl&arena.PropFlagEnumerable) != 0))
				_ = vm.objectSetName(descOff, "configurable", value.Bool(!frozen && (fl&arena.PropFlagConfigurable) != 0))
			}
			return value.ObjectRef(descOff), nil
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
	uV := vm.pinVal(&val)
	defer uV()
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uD := vm.pinOff(&descOff)
	defer uD()
	frozen := obj.IsObject() && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagFrozen) != 0
	isLen := !key.IsSymbol() && vm.toStringNoAlloc(key) == "length"
	_ = vm.objectSetName(descOff, "value", val)
	_ = vm.objectSetName(descOff, "writable", value.Bool(!frozen && !obj.IsString()))
	_ = vm.objectSetName(descOff, "enumerable", value.Bool(!isLen))
	_ = vm.objectSetName(descOff, "configurable", value.Bool(!frozen && !isLen && !obj.IsString()))
	return value.ObjectRef(descOff), nil
}

func (vm *VM) definePropertyFromDesc(obj, key, desc value.Value) error {
	_, err := vm.definePropertyFromDescCore(obj, key, desc, true)
	return err
}

func (vm *VM) definePropertyFromDescCore(obj, key, desc value.Value, throwOnReject bool) (bool, error) {
	if !desc.IsObject() {
		return false, vm.throwNewError("TypeError", "Property description must be an object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&key)
	defer uKey()
	uDesc := vm.pinVal(&desc)
	defer uDesc()

	reject := func(msg string) (bool, error) {
		if throwOnReject {
			return false, vm.throwNewError("TypeError", msg)
		}
		return false, nil
	}

	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck == arena.KindProxy {
		keyAtom, err := vm.propKeyAtom(key)
		if err != nil {
			return false, err
		}
		ok, err := vm.proxyDefineProperty(obj.RefOffset(), vm.keyAtomToValue(keyAtom), desc)
		if err != nil {
			return false, err
		}
		if !ok {
			return reject("'defineProperty' on proxy: trap returned falsish")
		}
		return true, nil
	}

	keyAtom, err := vm.propKeyAtom(key)
	if err != nil {
		return false, err
	}
	uKeyAtom := vm.pinOff(&keyAtom)
	defer uKeyAtom()

	// Helper to check if a property is present on desc (own or inherited via `in`).
	descHas := func(name string) (bool, value.Value, error) {
		na, err := vm.internString(name)
		if err != nil {
			return false, value.Undefined(), err
		}
		found, err := vm.opIn(value.StringRef(na), desc)
		if err != nil || !found {
			return false, value.Undefined(), err
		}
		v, err := vm.getPropertyAtom(desc, na)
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

	if (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0 {
		return reject("Cannot define property on frozen object")
	}
	if ck != arena.KindObject && ck != arena.KindClosure {
		return true, nil
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return true, nil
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

func (vm *VM) definePropertiesObject(obj, props value.Value) error {
	if !props.IsObject() {
		return nil
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uProps := vm.pinVal(&props)
	defer uProps()

	ck := vm.arena.CellKindOf(props.RefOffset())
	if ck != arena.KindObject && ck != arena.KindClosure {
		return nil
	}
	keys := vm.arena.ObjectKeysEnumerable(props.RefOffset())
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
		uK := vm.pinOff(&ka)
		desc, err := vm.getPropertyAtom(props, ka)
		if err != nil {
			uK()
			return err
		}
		err = vm.definePropertyFromDesc(obj, value.StringRef(ka), desc)
		uK()
		if err != nil {
			return err
		}
	}
	symKeys := vm.arena.ObjectSymbolKeysEnumerable(props.RefOffset())
	symVals := make([]value.Value, len(symKeys))
	for i, sk := range symKeys {
		symVals[i] = value.SymbolRef(sk)
	}
	savedPins := len(vm.pinnedVals)
	for i := range symVals {
		vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
	}
	for i := range symVals {
		desc, err := vm.getPropertyAtom(props, symVals[i].RefOffset())
		if err != nil {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			return err
		}
		if err := vm.definePropertyFromDesc(obj, symVals[i], desc); err != nil {
			vm.pinnedVals = vm.pinnedVals[:savedPins]
			return err
		}
	}
	vm.pinnedVals = vm.pinnedVals[:savedPins]
	return nil
}
