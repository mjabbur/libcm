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
		tag := "[object Object]"
		if thisVal.IsUndefined() {
			tag = "[object Undefined]"
		} else if thisVal.IsNull() {
			tag = "[object Null]"
		} else if thisVal.IsBool() {
			tag = "[object Boolean]"
		} else if thisVal.IsNumber() {
			tag = "[object Number]"
		} else if thisVal.IsString() {
			tag = "[object String]"
		} else if thisVal.IsObject() {
			switch vm.arena.CellKindOf(thisVal.RefOffset()) {
			case arena.KindArray:
				tag = "[object Array]"
			case arena.KindClosure:
				tag = "[object Function]"
			case arena.KindObject:
				fl := vm.arena.CellFlagsOf(thisVal.RefOffset())
				switch {
				case fl&objFlagNativeFn != 0:
					tag = "[object Function]"
				case fl&objFlagMap != 0:
					tag = "[object Map]"
				case fl&objFlagSet != 0:
					tag = "[object Set]"
				case fl&objFlagRegExp != 0:
					tag = "[object RegExp]"
				case fl&objFlagDate != 0:
					tag = "[object Date]"
				case fl&objFlagError != 0:
					tag = "[object Error]"
				}
			}
		}
		sOff, err := vm.allocString(tag)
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
			if vm.arena.CellKindOf(src.RefOffset()) == arena.KindObject {
				keys := vm.arena.ObjectKeys(src.RefOffset())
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
					v, _ := vm.arena.ObjectGet(src.RefOffset(), ka)
					if err := vm.setPropertyAtom(target, ka, v); err != nil {
						uS()
						return value.Undefined(), err
					}
				}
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
	if err := vm.setMethod(ctorOff, "getOwnPropertyDescriptor", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		if len(args) < 2 {
			return value.Undefined(), nil
		}
		obj := args[0]
		keyStr := vm.toStringNoAlloc(args[1])
		if isInternalKey(keyStr) {
			return value.Undefined(), nil
		}
		uO := vm.pinVal(&obj)
		defer uO()
		hasVal, err := vm.objectHasOwn(obj, args[1])
		if err != nil || !hasVal.AsBool() {
			return value.Undefined(), err
		}
		val, err := vm.getElem(obj, args[1])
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
		_ = vm.objectSetName(descOff, "value", val)
		_ = vm.objectSetName(descOff, "writable", value.Bool(!frozen))
		_ = vm.objectSetName(descOff, "enumerable", value.Bool(true))
		_ = vm.objectSetName(descOff, "configurable", value.Bool(!frozen))
		return value.ObjectRef(descOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethod(ctorOff, "getPrototypeOf", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		v := args[0]
		if v.IsString() {
			return value.ObjectRef(vm.arena.GetRoot(arena.RootStringProto)), nil
		}
		if v.IsNumber() {
			return value.ObjectRef(vm.getWellKnown(wkNumberProto)), nil
		}
		if v.IsBool() {
			return value.ObjectRef(vm.getWellKnown(wkBooleanProto)), nil
		}
		if v.IsObject() {
			p := vm.protoOf(v.RefOffset())
			if p == arena.NullOffset {
				return value.Null(), nil
			}
			return value.ObjectRef(p), nil
		}
		return value.Null(), nil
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
		off, err := vm.allocObject(proto)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(off), nil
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
	case arena.KindObject:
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
	case arena.KindObject:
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
	case arena.KindArray:
		n := vm.arena.ArrayLen(obj.RefOffset())
		for i := uint32(0); i < n; i++ {
			v := vm.arena.ArrayGet(obj.RefOffset(), i)
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				return value.Undefined(), err
			}
		}
	case arena.KindObject:
		keys := vm.arena.ObjectKeys(obj.RefOffset())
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
			v, _ := vm.arena.ObjectGet(obj.RefOffset(), ka)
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
	case arena.KindObject:
		keys := vm.arena.ObjectKeys(obj.RefOffset())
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
			v, _ := vm.arena.ObjectGet(obj.RefOffset(), ka)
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
