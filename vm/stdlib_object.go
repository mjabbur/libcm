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
		targetOff := thisVal.RefOffset()
		for steps := 0; steps < 64; steps++ {
			p, err := vm.getPrototypeOfVal(cur)
			if err != nil {
				return value.Undefined(), err
			}
			if !p.IsObject() {
				return value.Bool(false), nil
			}
			if p.RefOffset() == targetOff {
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
				case fl&objFlagGenerator != 0:
					tag = "Generator"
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
		return thisVal, nil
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
			for cur := obj.RefOffset(); cur != arena.NullOffset; cur = vm.protoOf(cur) {
				if vm.arena.CellKindOf(cur) == arena.KindProxy {
					desc, err := vm.proxyGetOwnPropertyDescriptor(cur, vm.keyAtomToValue(ka))
					if err != nil {
						return value.Undefined(), err
					}
					if desc.IsObject() {
						field := "get"
						if isSet {
							field = "set"
						}
						return vm.getProp(desc, field)
					}
					continue
				}
				if v, fl, ok := vm.arena.ObjectGetEntry(cur, ka); ok {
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

	ctorOff, err := vm.registerNativeCtor("Object", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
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
	if err := vm.setMethodLen(ctorOff, "assign", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
				names := vm.objectEnumStringKeys(src.RefOffset())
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
	if err := vm.setMethodLen(ctorOff, "hasOwn", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		var key value.Value = value.Undefined()
		if len(args) > 1 {
			key = args[1]
		}
		return vm.objectHasOwn(args[0], key)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "freeze", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		if args[0].IsObject() {
			uA := vm.pinVal(&args[0])
			off := args[0].RefOffset()
			if vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
				var err error
				off, err = vm.ensureClosureMeta(off)
				if err != nil {
					uA()
					return value.Undefined(), err
				}
			}
			uA()
			vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|objFlagFrozen)
		}
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isFrozen", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(true), nil
		}
		obj := args[0]
		if (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0 {
			return value.Bool(true), nil
		}
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return value.Undefined(), err
		}
		if ext {
			return value.Bool(false), nil
		}
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindObject || ck == arena.KindClosure {
			off := obj.RefOffset()
			for _, k := range vm.arena.ObjectKeys(off) {
				if isInternalKey(vm.arena.ReadString(k)) {
					continue
				}
				_, fl, ok := vm.arena.ObjectGetEntry(off, k)
				if !ok {
					continue
				}
				if (fl&arena.PropFlagConfigurable) != 0 || ((fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
					return value.Bool(false), nil
				}
			}
			for _, sk := range vm.arena.ObjectSymbolKeys(off) {
				_, fl, ok := vm.arena.ObjectGetEntry(off, sk)
				if !ok {
					continue
				}
				if (fl&arena.PropFlagConfigurable) != 0 || ((fl&arena.PropFlagAccessor) == 0 && (fl&arena.PropFlagWritable) != 0) {
					return value.Bool(false), nil
				}
			}
			return value.Bool(true), nil
		}
		return value.Bool(false), nil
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
		obj := args[0]
		uObj := vm.pinVal(&obj)
		defer uObj()
		ok, err := vm.preventExtensionsVal(obj)
		if err != nil {
			return value.Undefined(), err
		}
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot seal object")
		}
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindObject || ck == arena.KindClosure {
			off := obj.RefOffset()
			if ck == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
				off, err = vm.ensureClosureMeta(off)
				if err != nil {
					return value.Undefined(), err
				}
			}
			uOff := vm.pinOff(&off)
			defer uOff()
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
					return value.Undefined(), err
				}
				val, fl, exists := vm.arena.ObjectGetEntry(off, ka)
				if exists && (fl&arena.PropFlagConfigurable) != 0 {
					if err := vm.objectDefineProp(off, ka, val, fl&^arena.PropFlagConfigurable); err != nil {
						return value.Undefined(), err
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
				if exists && (fl&arena.PropFlagConfigurable) != 0 {
					if err := vm.objectDefineProp(off, sk, val, fl&^arena.PropFlagConfigurable); err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						return value.Undefined(), err
					}
				}
			}
			vm.pinnedVals = vm.pinnedVals[:savedPins]
		}
		return obj, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isSealed", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(true), nil
		}
		obj := args[0]
		if (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0 {
			return value.Bool(true), nil
		}
		ext, err := vm.isExtensibleVal(obj)
		if err != nil {
			return value.Undefined(), err
		}
		if ext {
			return value.Bool(false), nil
		}
		ck := vm.arena.CellKindOf(obj.RefOffset())
		if ck == arena.KindObject || ck == arena.KindClosure {
			off := obj.RefOffset()
			for _, k := range vm.arena.ObjectKeys(off) {
				if isInternalKey(vm.arena.ReadString(k)) {
					continue
				}
				_, fl, ok := vm.arena.ObjectGetEntry(off, k)
				if ok && (fl&arena.PropFlagConfigurable) != 0 {
					return value.Bool(false), nil
				}
			}
			for _, sk := range vm.arena.ObjectSymbolKeys(off) {
				_, fl, ok := vm.arena.ObjectGetEntry(off, sk)
				if ok && (fl&arena.PropFlagConfigurable) != 0 {
					return value.Bool(false), nil
				}
			}
		}
		return value.Bool(true), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "getOwnPropertyDescriptors", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		obj := args[0]
		uObj := vm.pinVal(&obj)
		defer uObj()
		resOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()

		keysVal, err := vm.objectOwnPropNamesArray(obj)
		if err != nil {
			return value.Undefined(), err
		}
		uKeys := vm.pinVal(&keysVal)
		defer uKeys()
		symsVal, err := vm.objectOwnPropSymbolsArray(obj)
		if err != nil {
			return value.Undefined(), err
		}
		uSyms := vm.pinVal(&symsVal)
		defer uSyms()

		addDescs := func(arrOff uint32) error {
			n := vm.arena.ArrayLen(arrOff)
			for i := uint32(0); i < n; i++ {
				k := vm.arena.ArrayGet(arrOff, i)
				uK := vm.pinVal(&k)
				desc, err := vm.getOwnPropertyDescriptorObj(obj, k)
				if err != nil {
					uK()
					return err
				}
				if !desc.IsUndefined() {
					uD := vm.pinVal(&desc)
					ka, err := vm.propKeyAtom(k)
					if err != nil {
						uD()
						uK()
						return err
					}
					err = vm.objectDefineProp(resOff, ka, desc, arena.PropFlagLive|arena.PropFlagWritable|arena.PropFlagEnumerable|arena.PropFlagConfigurable)
					uD()
					if err != nil {
						uK()
						return err
					}
				}
				uK()
			}
			return nil
		}
		if err := addDescs(keysVal.RefOffset()); err != nil {
			return value.Undefined(), err
		}
		if err := addDescs(symsVal.RefOffset()); err != nil {
			return value.Undefined(), err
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
	if obj.IsObject() && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindObject {
		if vm.findModuleNamespace(obj.RefOffset()) != nil {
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
		names := vm.arrayOwnStringKeys(obj.RefOffset(), true, false)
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
		names := vm.arrayOwnStringKeys(obj.RefOffset(), true, false)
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
	case arena.KindObject, arena.KindClosure:
		names := vm.objectEnumStringKeys(obj.RefOffset())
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
		names := vm.arrayOwnStringKeys(obj.RefOffset(), true, false)
		for _, ks := range names {
			kOff, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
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
		names := vm.objectEnumStringKeys(obj.RefOffset())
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
		names := vm.arrayOwnStringKeys(obj.RefOffset(), false, true)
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
		if ck == arena.KindObject || ck == arena.KindClosure || ck == arena.KindArray {
			keyAtom, err := vm.propKeyAtom(key)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isInternalKeyAtom(keyAtom) {
				return value.Undefined(), nil
			}
			if ck == arena.KindObject {
				if mod := vm.findModuleNamespace(obj.RefOffset()); mod != nil && vm.arena.CellKindOf(keyAtom) == arena.KindString {
					name := vm.toStringNoAlloc(value.StringRef(keyAtom))
					boxOff, ok := mod.exportBoxes[name]
					if !ok {
						return value.Undefined(), nil
					}
					val := vm.arena.BoxGet(boxOff)
					if val.IsTDZ() {
						return value.Undefined(), vm.throwNewError("ReferenceError", "Cannot access '"+name+"' before initialization")
					}
					uV := vm.pinVal(&val)
					defer uV()
					descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
					if err != nil {
						return value.Undefined(), err
					}
					uD := vm.pinOff(&descOff)
					defer uD()
					if err := vm.objectSetName(descOff, "value", val); err != nil {
						return value.Undefined(), err
					}
					if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
						return value.Undefined(), err
					}
					if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
						return value.Undefined(), err
					}
					if err := vm.objectSetName(descOff, "configurable", value.Bool(false)); err != nil {
						return value.Undefined(), err
					}
					return value.ObjectRef(descOff), nil
				}
			}
			if ck == arena.KindArray {
				off := obj.RefOffset()
				if keyAtom == vm.atoms.length {
					descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
					if err != nil {
						return value.Undefined(), err
					}
					uD := vm.pinOff(&descOff)
					defer uD()
					fl := vm.arena.CellFlagsOf(obj.RefOffset())
					frozen := (fl & objFlagFrozen) != 0
					lenRO := (fl & arrFlagLengthNonWritable) != 0
					_ = vm.objectSetName(descOff, "value", value.Int32(int32(vm.arena.ArrayLen(obj.RefOffset()))))
					_ = vm.objectSetName(descOff, "writable", value.Bool(!frozen && !lenRO))
					_ = vm.objectSetName(descOff, "enumerable", value.Bool(false))
					_ = vm.objectSetName(descOff, "configurable", value.Bool(false))
					return value.ObjectRef(descOff), nil
				}
				if vm.arena.ArrayPropTable(off) != arena.NullOffset {
					if val, fl, found := vm.arena.ObjectGetEntry(off, keyAtom); found {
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
				if vm.arena.CellKindOf(keyAtom) == arena.KindString {
					if idx, ok := parseArrayIndex(vm.arena.ReadString(keyAtom)); ok {
						if val, has := vm.arena.ArrayHasDenseElem(off, idx); has {
							uV := vm.pinVal(&val)
							defer uV()
							descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
							if err != nil {
								return value.Undefined(), err
							}
							uD := vm.pinOff(&descOff)
							defer uD()
							frozen := (vm.arena.CellFlagsOf(obj.RefOffset()) & objFlagFrozen) != 0
							_ = vm.objectSetName(descOff, "value", val)
							_ = vm.objectSetName(descOff, "writable", value.Bool(!frozen))
							_ = vm.objectSetName(descOff, "enumerable", value.Bool(true))
							_ = vm.objectSetName(descOff, "configurable", value.Bool(!frozen))
							return value.ObjectRef(descOff), nil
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
					uV := vm.pinVal(&val)
					defer uV()
					descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
					if err != nil {
						return value.Undefined(), err
					}
					uD := vm.pinOff(&descOff)
					defer uD()
					mutable := bufOff == arena.NullOffset || !vm.isArrayBufferImmutable(bufOff)
					_ = vm.objectSetName(descOff, "value", val)
					_ = vm.objectSetName(descOff, "writable", value.Bool(mutable))
					_ = vm.objectSetName(descOff, "enumerable", value.Bool(true))
					_ = vm.objectSetName(descOff, "configurable", value.Bool(mutable))
					return value.ObjectRef(descOff), nil
				}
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
	if (ck == arena.KindClosure || (ck == arena.KindObject && (vm.arena.CellFlagsOf(obj.RefOffset())&objFlagNativeFn) != 0)) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
		if _, err := vm.ensureClosureMeta(obj.RefOffset()); err != nil {
			return false, err
		}
	}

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

	if ck == arena.KindObject && vm.arena.CellKindOf(keyAtom) == arena.KindString {
		if mod := vm.findModuleNamespace(obj.RefOffset()); mod != nil {
			name := vm.toStringNoAlloc(value.StringRef(keyAtom))
			boxOff, ok := mod.exportBoxes[name]
			if !ok {
				return reject("Cannot define property on module namespace object")
			}
			curVal := vm.arena.BoxGet(boxOff)
			if curVal.IsTDZ() {
				return false, vm.throwNewError("ReferenceError", "Cannot access '"+name+"' before initialization")
			}
			if isAccessorDesc || (hasConf && confBool) || (hasEnum && !enumBool) || (hasWrit && !writBool) {
				return reject("Cannot redefine property on module namespace object")
			}
			if hasVal && !vm.sameValue(valField, curVal) {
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
				curLen := vm.arena.ArrayLen(obj.RefOffset())
				newLen := curLen
				if hasVal {
					lf, err := vm.toNumberVal(valField)
					if err != nil {
						return false, err
					}
					if math.IsNaN(lf) || math.IsInf(lf, 0) || lf < 0 || math.Trunc(lf) != lf || lf > float64(math.MaxUint32) {
						return false, vm.throwNewError("RangeError", "Invalid array length")
					}
					newLen = uint32(lf)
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

// arrayOwnStringKeys returns own string keys of a KindArray in ES OrdinaryOwnPropertyKeys order:
// ascending array indices, then "length" (if includeLength && !enumOnly), then non-index string keys.
func (vm *VM) arrayOwnStringKeys(arrOff uint32, enumOnly bool, includeLength bool) []string {
	denseLen := vm.arena.ArrayDenseLen(arrOff)
	if vm.arena.ArrayPropTable(arrOff) == arena.NullOffset {
		out := make([]string, 0, int(denseLen)+1)
		for i := uint32(0); i < denseLen; i++ {
			if _, has := vm.arena.ArrayHasDenseElem(arrOff, i); has {
				out = append(out, strconv.FormatUint(uint64(i), 10))
			}
		}
		if includeLength && !enumOnly {
			out = append(out, "length")
		}
		return out
	}

	idxSet := make(map[uint32]struct{}, int(denseLen)+4)
	var indices []uint32
	for i := uint32(0); i < denseLen; i++ {
		if _, has := vm.arena.ArrayHasDenseElem(arrOff, i); has {
			idxSet[i] = struct{}{}
			indices = append(indices, i)
		}
	}
	var propKeys []uint32
	if enumOnly {
		propKeys = vm.arena.ObjectKeysEnumerable(arrOff)
	} else {
		propKeys = vm.arena.ObjectKeys(arrOff)
	}
	var nonIdx []string
	for _, k := range propKeys {
		ks := vm.arena.ReadString(k)
		if isInternalKey(ks) {
			continue
		}
		if idx, ok := parseArrayIndex(ks); ok {
			if _, seen := idxSet[idx]; !seen {
				idxSet[idx] = struct{}{}
				indices = append(indices, idx)
			}
		} else {
			nonIdx = append(nonIdx, ks)
		}
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	out := make([]string, 0, len(indices)+len(nonIdx)+1)
	for _, idx := range indices {
		out = append(out, strconv.FormatUint(uint64(idx), 10))
	}
	if includeLength && !enumOnly {
		out = append(out, "length")
	}
	out = append(out, nonIdx...)
	return out
}

func (vm *VM) unboxPrimitive(v value.Value) (value.Value, bool) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject {
		return value.Undefined(), false
	}
	return vm.objectGetName(v.RefOffset(), slotPrimitiveVal)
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

