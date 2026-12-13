package vm

import (
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) initCollectionsStdlib() error {
	if err := vm.initErrorStdlib(); err != nil {
		return err
	}
	if err := vm.initMapStdlib(); err != nil {
		return err
	}
	if err := vm.initSetStdlib(); err != nil {
		return err
	}
	if err := vm.initRegExpStdlib(); err != nil {
		return err
	}
	if err := vm.initDateStdlib(); err != nil {
		return err
	}
	if err := vm.initURIStdlib(); err != nil {
		return err
	}
	return vm.initConsoleStdlib()
}

// ---- Error Hierarchy ----

func (vm *VM) initErrorStdlib() error {
	ep := vm.arena.GetRoot(arena.RootErrorProto)
	uEP := vm.pinOff(&ep)
	defer uEP()
	_ = vm.setMethod(ep, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.toString called on non-object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		nameVal, err := vm.getPropertyAtom(thisVal, vm.atoms.name)
		if err != nil {
			return value.Undefined(), err
		}
		name := "Error"
		if !nameVal.IsUndefined() {
			name, err = vm.toStringVal(nameVal)
			if err != nil {
				return value.Undefined(), err
			}
		}
		msgVal, err := vm.getPropertyAtom(thisVal, vm.atoms.message)
		if err != nil {
			return value.Undefined(), err
		}
		msg := ""
		if !msgVal.IsUndefined() {
			msg, err = vm.toStringVal(msgVal)
			if err != nil {
				return value.Undefined(), err
			}
		}
		out := msg
		if name != "" && msg != "" {
			out = name + ": " + msg
		} else if msg == "" {
			out = name
		}
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})

	registerErrCtor := func(name string, proto uint32, wkCtor uint32, isSub bool) error {
		uP := vm.pinOff(&proto)
		defer uP()
		nameOff, err := vm.internString(name)
		if err != nil {
			return err
		}
		uName := vm.pinOff(&nameOff)
		if err := vm.objectDefineProp(proto, vm.atoms.name, value.StringRef(nameOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uName()
			return err
		}
		uName()
		msgAtom, err := vm.internString("message")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(proto, msgAtom, value.StringRef(vm.atoms.empty), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}

		ctorOff, err := vm.registerNativeCtor(name, 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			msg := ""
			hasMsg := false
			if len(args) > 0 && !args[0].IsUndefined() {
				var err error
				msg, err = vm.toStringVal(args[0])
				if err != nil {
					return value.Undefined(), err
				}
				hasMsg = true
			}
			opts := value.Undefined()
			if len(args) > 1 {
				opts = args[1]
			}
			return vm.newErrorObjectOpts(name, msg, hasMsg, opts)
		})
		if err != nil {
			return err
		}
		vm.setWellKnown(wkCtor, ctorOff)
		u := vm.pinOff(&ctorOff)
		defer u()
		if isSub {
			if errCtor := vm.getWellKnown(wkErrorCtor); errCtor != arena.NullOffset {
				vm.arena.SetObjectProto(ctorOff, errCtor)
			}
		}
		if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(proto), arena.PropFlagLive); err != nil {
			return err
		}
		if err := vm.objectDefineProp(proto, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
		g := vm.arena.GetRoot(arena.RootGlobalObject)
		return vm.objectDefineProp(g, nameOff, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
	}

	if err := registerErrCtor("Error", vm.arena.GetRoot(arena.RootErrorProto), wkErrorCtor, false); err != nil {
		return err
	}
	if err := vm.setMethodLen(vm.getWellKnown(wkErrorCtor), "isError", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsObject() {
			return value.Bool(false), nil
		}
		off := args[0].RefOffset()
		return value.Bool(vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagError) != 0), nil
	}); err != nil {
		return err
	}
	if err := registerErrCtor("TypeError", vm.getWellKnown(wkTypeErrorProto), wkTypeErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("RangeError", vm.getWellKnown(wkRangeErrorProto), wkRangeErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("SyntaxError", vm.getWellKnown(wkSyntaxErrorProto), wkSyntaxErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("ReferenceError", vm.getWellKnown(wkReferenceErrorProto), wkReferenceErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("URIError", vm.getWellKnown(wkURIErrorProto), wkURIErrorCtor, true); err != nil {
		return err
	}
	if err := registerErrCtor("EvalError", vm.getWellKnown(wkEvalErrorProto), wkEvalErrorCtor, true); err != nil {
		return err
	}

	// AggregateError(errors, message?, options?)
	aggProto := vm.getWellKnown(wkAggregateErrorProto)
	uAggProto := vm.pinOff(&aggProto)
	nameOff, err := vm.internString("AggregateError")
	if err != nil {
		uAggProto()
		return err
	}
	uAggName := vm.pinOff(&nameOff)
	if err := vm.objectDefineProp(aggProto, vm.atoms.name, value.StringRef(nameOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		uAggName()
		uAggProto()
		return err
	}
	msgAtom, err := vm.internString("message")
	if err != nil {
		uAggName()
		uAggProto()
		return err
	}
	if err := vm.objectDefineProp(aggProto, msgAtom, value.StringRef(vm.atoms.empty), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		uAggName()
		uAggProto()
		return err
	}
	uAggProto()

	aggCtor, err := vm.registerNativeCtor("AggregateError", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var iterArg value.Value = value.Undefined()
		if len(args) > 0 {
			iterArg = args[0]
		}
		uIterArg := vm.pinVal(&iterArg)
		defer uIterArg()

		// ES262 20.5.7.1.1: Evaluate message and options before iterating errors.
		msg := ""
		hasMsg := false
		if len(args) > 1 && !args[1].IsUndefined() {
			var err error
			msg, err = vm.toStringVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			hasMsg = true
		}
		opts := value.Undefined()
		if len(args) > 2 {
			opts = args[2]
		}
		uOpts := vm.pinVal(&opts)
		defer uOpts()

		// Pre-create the error object (installing message + cause from options) before IterableToList.
		emptyArr, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uEmpty := vm.pinOff(&emptyArr)
		errObj, err := vm.newAggregateErrorObjectOpts(emptyArr, msg, hasMsg, opts)
		uEmpty()
		if err != nil {
			return value.Undefined(), err
		}
		uErrObj := vm.pinVal(&errObj)
		defer uErrObj()

		itVal, err := vm.createIterator(iterArg)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&itVal)
		arrOff, err := vm.allocArray(4)
		if err != nil {
			uIt()
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		var idx uint32
		for {
			v, done, err := vm.iterNext(itVal)
			if err != nil {
				uArr()
				uIt()
				return value.Undefined(), err
			}
			if done {
				break
			}
			if err := vm.arraySet(arrOff, idx, v); err != nil {
				uArr()
				uIt()
				return value.Undefined(), err
			}
			idx++
		}
		uIt()

		errorsAtom, err := vm.internString("errors")
		if err != nil {
			uArr()
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(errObj.RefOffset(), errorsAtom, value.ObjectRef(arrOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uArr()
			return value.Undefined(), err
		}
		uArr()
		return errObj, nil
	})
	if err != nil {
		uAggName()
		return err
	}
	vm.setWellKnown(wkAggregateErrorCtor, aggCtor)
	uAgg := vm.pinOff(&aggCtor)
	defer uAgg()
	defer uAggName()
	if errCtor := vm.getWellKnown(wkErrorCtor); errCtor != arena.NullOffset {
		vm.arena.SetObjectProto(aggCtor, errCtor)
	}
	if err := vm.objectDefineProp(aggCtor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkAggregateErrorProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkAggregateErrorProto), vm.atoms.constructor, value.ObjectRef(aggCtor), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectDefineProp(g, nameOff, value.ObjectRef(aggCtor), arena.PropFlagWritable|arena.PropFlagConfigurable)
}

// ---- Map ----

func (vm *VM) requireMap(v value.Value, method string) (uint32, error) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(v.RefOffset())&objFlagMap) == 0 {
		return arena.NullOffset, vm.throwNewError("TypeError", "Map.prototype."+method+" called on non-Map")
	}
	return v.RefOffset(), nil
}

func (vm *VM) mapSize(mapOff uint32) int32 {
	ev, ok := vm.objectGetName(mapOff, slotMapEntries)
	if !ok || !ev.IsInternal() {
		return 0
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	var count int32
	for i := uint32(0); i < n; i += 2 {
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count
}

func (vm *VM) mapGetEntry(mapOff uint32, key value.Value) (value.Value, bool) {
	ev, ok := vm.objectGetName(mapOff, slotMapEntries)
	if !ok || !ev.IsInternal() {
		return value.Undefined(), false
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i += 2 {
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			return vm.arena.ValueArrayGet(va, i+1), true
		}
	}
	return value.Undefined(), false
}

func (vm *VM) mapSetEntry(mapVal *value.Value, key, val value.Value) error {
	uK := vm.pinVal(&key)
	defer uK()
	uV := vm.pinVal(&val)
	defer uV()

	ev, ok := vm.objectGetName(mapVal.RefOffset(), slotMapEntries)
	if !ok || !ev.IsInternal() {
		va, err := vm.allocValueArrayCap(0, 8)
		if err != nil {
			return err
		}
		ev = value.InternalRef(va)
		if err := vm.objectSetName(mapVal.RefOffset(), slotMapEntries, ev); err != nil {
			return err
		}
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i += 2 {
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			vm.arena.ValueArraySet(va, i+1, val)
			return nil
		}
	}
	capVal := vm.arena.ValueArrayCap(va)
	if n+2 > capVal {
		newCap := capVal * 2
		if newCap < 8 {
			newCap = 8
		}
		newVA, err := vm.allocValueArrayCap(n+2, newCap)
		if err != nil {
			return err
		}
		ev, _ = vm.objectGetName(mapVal.RefOffset(), slotMapEntries)
		oldVA := ev.RefOffset()
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newVA, i, vm.arena.ValueArrayGet(oldVA, i))
		}
		vm.arena.ValueArraySet(newVA, n, key)
		vm.arena.ValueArraySet(newVA, n+1, val)
		return vm.objectSetName(mapVal.RefOffset(), slotMapEntries, value.InternalRef(newVA))
	}
	vm.arena.SetValueArrayLen(va, n+2)
	vm.arena.ValueArraySet(va, n, key)
	vm.arena.ValueArraySet(va, n+1, val)
	return nil
}

func (vm *VM) initMapStdlib() error {
	mp := vm.getWellKnown(wkMapProto)
	uMP := vm.pinOff(&mp)
	defer uMP()
	_ = vm.setMethodLen(mp, "get", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "get")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		ev, ok := vm.objectGetName(off, slotMapEntries)
		if !ok || !ev.IsInternal() {
			return value.Undefined(), nil
		}
		va := ev.RefOffset()
		n := vm.arena.ValueArrayLen(va)
		for i := uint32(0); i < n; i += 2 {
			k := vm.arena.ValueArrayGet(va, i)
			if !k.IsHole() && vm.sameValueZero(k, key) {
				return vm.arena.ValueArrayGet(va, i+1), nil
			}
		}
		return value.Undefined(), nil
	})
	_ = vm.setMethodLen(mp, "set", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "set"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		var key, val value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		if len(args) > 1 {
			val = args[1]
		}
		if err := vm.mapSetEntry(&thisVal, key, val); err != nil {
			return value.Undefined(), err
		}
		return thisVal, nil
	})
	_ = vm.setMethodLen(mp, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "has")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		ev, ok := vm.objectGetName(off, slotMapEntries)
		if !ok || !ev.IsInternal() {
			return value.Bool(false), nil
		}
		va := ev.RefOffset()
		n := vm.arena.ValueArrayLen(va)
		for i := uint32(0); i < n; i += 2 {
			k := vm.arena.ValueArrayGet(va, i)
			if !k.IsHole() && vm.sameValueZero(k, key) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	})
	_ = vm.setMethodLen(mp, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "delete")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		ev, ok := vm.objectGetName(off, slotMapEntries)
		if !ok || !ev.IsInternal() {
			return value.Bool(false), nil
		}
		va := ev.RefOffset()
		n := vm.arena.ValueArrayLen(va)
		for i := uint32(0); i < n; i += 2 {
			k := vm.arena.ValueArrayGet(va, i)
			if !k.IsHole() && vm.sameValueZero(k, key) {
				vm.arena.ValueArraySet(va, i, value.Hole())
				vm.arena.ValueArraySet(va, i+1, value.Hole())
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	})
	_ = vm.setMethod(mp, "clear", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "clear")
		if err != nil {
			return value.Undefined(), err
		}
		if ev, ok := vm.objectGetName(off, slotMapEntries); ok && ev.IsInternal() {
			vm.arena.SetValueArrayLen(ev.RefOffset(), 0)
		}
		return value.Undefined(), nil
	})
	_ = vm.setMethod(mp, "keys", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "keys"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapKeys, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethod(mp, "values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "values"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapValues, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethod(mp, "entries", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "entries"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindMapEntries, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethodLen(mp, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.forEach requires a callback")
		}
		cb := args[0]
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for idx := uint32(0); ; idx += 2 {
			ev, ok := vm.objectGetName(thisVal.RefOffset(), slotMapEntries)
			if !ok || !ev.IsInternal() {
				break
			}
			va := ev.RefOffset()
			if idx >= vm.arena.ValueArrayLen(va) {
				break
			}
			k := vm.arena.ValueArrayGet(va, idx)
			if k.IsHole() {
				continue
			}
			v := vm.arena.ValueArrayGet(va, idx+1)
			if _, err := vm.callValue(cb, cbThis, []value.Value{v, k, thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	})

	ctorOff, err := vm.registerNativeCtor("Map", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Map requires 'new'")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkMapProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagMap)
		mapVal := value.ObjectRef(objOff)
		uM := vm.pinVal(&mapVal)
		defer uM()

		if len(args) > 0 && !args[0].IsNull() && !args[0].IsUndefined() {
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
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
				err = vm.mapSetEntry(&mapVal, k, v)
				uK()
				uE()
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
		return mapVal, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkMapCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkMapProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkMapProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "groupBy", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.groupBy called on null or undefined")
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.groupBy requires a callback function")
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
		mapOff, err := vm.allocObject(vm.getWellKnown(wkMapProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(mapOff, objFlagMap)
		mapVal := value.ObjectRef(mapOff)
		uMap := vm.pinVal(&mapVal)
		defer uMap()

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
			if key.IsNumber() && key.AsFloat64() == 0 {
				key = value.Int32(0) // normalize -0 to +0 per AddValueToKeyedGroup
			}
			uKey := vm.pinVal(&key)
			existing, ok := vm.mapGetEntry(mapVal.RefOffset(), key)
			var groupArr uint32
			if ok && existing.IsObject() {
				groupArr = existing.RefOffset()
			} else {
				groupArr, err = vm.allocArray(4)
				if err != nil {
					uKey()
					uItem()
					return value.Undefined(), err
				}
				uGA := vm.pinOff(&groupArr)
				if err := vm.mapSetEntry(&mapVal, key, value.ObjectRef(groupArr)); err != nil {
					uGA()
					uKey()
					uItem()
					return value.Undefined(), err
				}
				uGA()
			}
			_, err = vm.arrayPush(groupArr, item)
			uKey()
			uItem()
			if err != nil {
				return value.Undefined(), err
			}
			idx++
		}
		return mapVal, nil
	}); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Map")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(vm.getWellKnown(wkMapProto), tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}
	return vm.defineGlobal("Map", value.ObjectRef(ctorOff))
}

// ---- Set ----

func (vm *VM) requireSet(v value.Value, method string) (uint32, error) {
	if !v.IsObject() || vm.arena.CellKindOf(v.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(v.RefOffset())&objFlagSet) == 0 {
		return arena.NullOffset, vm.throwNewError("TypeError", "Set.prototype."+method+" called on non-Set")
	}
	return v.RefOffset(), nil
}

func (vm *VM) setSize(setOff uint32) int32 {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return 0
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	var count int32
	for i := uint32(0); i < n; i++ {
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count
}

func (vm *VM) normalizeSetKey(val value.Value) value.Value {
	if val.IsNumber() && val.AsFloat64() == 0 {
		return value.Int32(0)
	}
	return val
}

func (vm *VM) newEmptySet() (value.Value, error) {
	objOff, err := vm.allocObject(vm.getWellKnown(wkSetProto))
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagSet)
	return value.ObjectRef(objOff), nil
}

func (vm *VM) setHasValue(setOff uint32, val value.Value) bool {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return false
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			return true
		}
	}
	return false
}

func (vm *VM) setRemoveValue(setOff uint32, val value.Value) bool {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return false
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			vm.arena.ValueArraySet(va, i, value.Hole())
			return true
		}
	}
	return false
}

func (vm *VM) copySetEntriesTo(srcOff uint32, dst *value.Value) error {
	ev, ok := vm.objectGetName(srcOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return nil
	}
	n := vm.arena.ValueArrayLen(ev.RefOffset())
	for i := uint32(0); i < n; i++ {
		ev, ok = vm.objectGetName(srcOff, slotSetEntries)
		if !ok || !ev.IsInternal() || i >= vm.arena.ValueArrayLen(ev.RefOffset()) {
			break
		}
		v := vm.arena.ValueArrayGet(ev.RefOffset(), i)
		if v.IsHole() {
			continue
		}
		if err := vm.setAddEntry(dst, v); err != nil {
			return err
		}
	}
	return nil
}

type setRecord struct {
	obj  value.Value
	size float64
	has  value.Value
	keys value.Value
}

func (vm *VM) getSetRecord(obj value.Value) (setRecord, error) {
	if !obj.IsObject() {
		return setRecord{}, vm.throwNewError("TypeError", "Set operation argument must be an object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	rawSize, err := vm.getProp(obj, "size")
	if err != nil {
		return setRecord{}, err
	}
	numSize, err := vm.toNumberVal(rawSize)
	if err != nil {
		return setRecord{}, err
	}
	if math.IsNaN(numSize) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like size is NaN")
	}
	intSize := numSize
	if !math.IsInf(numSize, 0) {
		if numSize == 0 {
			intSize = 0
		} else {
			intSize = math.Trunc(numSize)
		}
	}
	if intSize < 0 {
		return setRecord{}, vm.throwNewError("RangeError", "Set-like size must be non-negative")
	}
	hasFn, err := vm.getProp(obj, "has")
	if err != nil {
		return setRecord{}, err
	}
	if !vm.isCallable(hasFn) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like object must have a callable 'has' method")
	}
	uHas := vm.pinVal(&hasFn)
	defer uHas()
	keysFn, err := vm.getProp(obj, "keys")
	if err != nil {
		return setRecord{}, err
	}
	if !vm.isCallable(keysFn) {
		return setRecord{}, vm.throwNewError("TypeError", "Set-like object must have a callable 'keys' method")
	}
	return setRecord{obj: obj, size: intSize, has: hasFn, keys: keysFn}, nil
}

func (vm *VM) getSetIteratorFromMethod(obj, method value.Value) (value.Value, value.Value, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	uMethod := vm.pinVal(&method)
	defer uMethod()
	iterVal, err := vm.callValue(method, obj, nil)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if !iterVal.IsObject() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Iterator is not an object")
	}
	uIter := vm.pinVal(&iterVal)
	defer uIter()
	nextFn, err := vm.getProp(iterVal, "next")
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return iterVal, nextFn, nil
}

func (vm *VM) iteratorCloseNormal(iterVal value.Value) error {
	if !iterVal.IsObject() {
		return nil
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	retFn, err := vm.getProp(iterVal, "return")
	if err != nil {
		return err
	}
	if retFn.IsUndefined() || retFn.IsNull() {
		return nil
	}
	if !vm.isCallable(retFn) {
		return vm.throwNewError("TypeError", "Iterator .return is not a function")
	}
	res, err := vm.callValue(retFn, iterVal, nil)
	if err != nil {
		return err
	}
	if !res.IsObject() {
		return vm.throwNewError("TypeError", "Iterator .return() did not return an object")
	}
	return nil
}

func (vm *VM) setAddEntry(setVal *value.Value, val value.Value) error {
	val = vm.normalizeSetKey(val)
	uV := vm.pinVal(&val)
	defer uV()
	ev, ok := vm.objectGetName(setVal.RefOffset(), slotSetEntries)
	if !ok || !ev.IsInternal() {
		va, err := vm.allocValueArrayCap(0, 8)
		if err != nil {
			return err
		}
		ev = value.InternalRef(va)
		if err := vm.objectSetName(setVal.RefOffset(), slotSetEntries, ev); err != nil {
			return err
		}
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			return nil
		}
	}
	capVal := vm.arena.ValueArrayCap(va)
	if n+1 > capVal {
		newCap := capVal * 2
		if newCap < 8 {
			newCap = 8
		}
		newVA, err := vm.allocValueArrayCap(n+1, newCap)
		if err != nil {
			return err
		}
		ev, _ = vm.objectGetName(setVal.RefOffset(), slotSetEntries)
		oldVA := ev.RefOffset()
		for i := uint32(0); i < n; i++ {
			vm.arena.ValueArraySet(newVA, i, vm.arena.ValueArrayGet(oldVA, i))
		}
		vm.arena.ValueArraySet(newVA, n, val)
		return vm.objectSetName(setVal.RefOffset(), slotSetEntries, value.InternalRef(newVA))
	}
	vm.arena.SetValueArrayLen(va, n+1)
	vm.arena.ValueArraySet(va, n, val)
	return nil
}

func (vm *VM) forEachSetLive(thisSet *value.Value, fn func(v value.Value) (bool, error)) error {
	for idx := uint32(0); ; idx++ {
		ev, ok := vm.objectGetName(thisSet.RefOffset(), slotSetEntries)
		if !ok || !ev.IsInternal() {
			return nil
		}
		va := ev.RefOffset()
		if idx >= vm.arena.ValueArrayLen(va) {
			return nil
		}
		v := vm.arena.ValueArrayGet(va, idx)
		if v.IsHole() {
			continue
		}
		stop, err := fn(v)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
}

func (vm *VM) initSetStdlib() error {
	sp := vm.getWellKnown(wkSetProto)
	uSP := vm.pinOff(&sp)
	defer uSP()
	_ = vm.setMethodLen(sp, "add", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "add"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		if err := vm.setAddEntry(&thisVal, val); err != nil {
			return value.Undefined(), err
		}
		return thisVal, nil
	})
	_ = vm.setMethodLen(sp, "has", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "has")
		if err != nil {
			return value.Undefined(), err
		}
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		ev, ok := vm.objectGetName(off, slotSetEntries)
		if !ok || !ev.IsInternal() {
			return value.Bool(false), nil
		}
		va := ev.RefOffset()
		n := vm.arena.ValueArrayLen(va)
		for i := uint32(0); i < n; i++ {
			existing := vm.arena.ValueArrayGet(va, i)
			if !existing.IsHole() && vm.sameValueZero(existing, val) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	})
	_ = vm.setMethodLen(sp, "delete", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "delete")
		if err != nil {
			return value.Undefined(), err
		}
		var val value.Value = value.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		ev, ok := vm.objectGetName(off, slotSetEntries)
		if !ok || !ev.IsInternal() {
			return value.Bool(false), nil
		}
		va := ev.RefOffset()
		n := vm.arena.ValueArrayLen(va)
		for i := uint32(0); i < n; i++ {
			existing := vm.arena.ValueArrayGet(va, i)
			if !existing.IsHole() && vm.sameValueZero(existing, val) {
				vm.arena.ValueArraySet(va, i, value.Hole())
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	})
	_ = vm.setMethod(sp, "clear", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "clear")
		if err != nil {
			return value.Undefined(), err
		}
		if ev, ok := vm.objectGetName(off, slotSetEntries); ok && ev.IsInternal() {
			vm.arena.SetValueArrayLen(ev.RefOffset(), 0)
		}
		return value.Undefined(), nil
	})
	_ = vm.setMethod(sp, "values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "values"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindSetValues, thisVal, 0, value.Undefined())
	})
	if valsFn, ok := vm.objectGetName(sp, "values"); ok {
		keysAtom, err := vm.internString("keys")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(sp, keysAtom, valsFn, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}
	_ = vm.setMethod(sp, "entries", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "entries"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindSetEntries, thisVal, 0, value.Undefined())
	})
	_ = vm.setMethodLen(sp, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Set.prototype.forEach requires a callback")
		}
		cb := args[0]
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for idx := uint32(0); ; idx++ {
			ev, ok := vm.objectGetName(thisVal.RefOffset(), slotSetEntries)
			if !ok || !ev.IsInternal() {
				break
			}
			va := ev.RefOffset()
			if idx >= vm.arena.ValueArrayLen(va) {
				break
			}
			v := vm.arena.ValueArrayGet(va, idx)
			if v.IsHole() {
				continue
			}
			if _, err := vm.callValue(cb, cbThis, []value.Value{v, v, thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	})

	getArg0 := func(args []value.Value) value.Value {
		if len(args) > 0 {
			return args[0]
		}
		return value.Undefined()
	}

	_ = vm.setMethodLen(sp, "union", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "union"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if err := vm.setAddEntry(&resSet, nextVal); err != nil {
				return value.Undefined(), err
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "intersection", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "intersection"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		thisSize := float64(vm.setSize(thisVal.RefOffset()))
		if thisSize <= rec.size {
			if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
				uE := vm.pinVal(&e)
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				uE()
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					if err := vm.setAddEntry(&resSet, e); err != nil {
						return false, err
					}
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
		} else {
			keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&keysIter)
			defer uIt()
			uNext := vm.pinVal(&nextFn)
			defer uNext()
			for {
				nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				nextVal = vm.normalizeSetKey(nextVal)
				if vm.setHasValue(thisVal.RefOffset(), nextVal) {
					if err := vm.setAddEntry(&resSet, nextVal); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "difference", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "difference"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(vm.setSize(thisVal.RefOffset()))
		if thisSize <= rec.size {
			if err := vm.forEachSetLive(&resSet, func(e value.Value) (bool, error) {
				uE := vm.pinVal(&e)
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				uE()
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					vm.setRemoveValue(resSet.RefOffset(), e)
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
		} else {
			keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&keysIter)
			defer uIt()
			uNext := vm.pinVal(&nextFn)
			defer uNext()
			for {
				nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				vm.setRemoveValue(resSet.RefOffset(), vm.normalizeSetKey(nextVal))
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "symmetricDifference", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "symmetricDifference"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		resSet, err := vm.newEmptySet()
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinVal(&resSet)
		defer uRes()
		if err := vm.copySetEntriesTo(thisVal.RefOffset(), &resSet); err != nil {
			return value.Undefined(), err
		}
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			nextVal = vm.normalizeSetKey(nextVal)
			inResult := vm.setHasValue(resSet.RefOffset(), nextVal)
			if vm.setHasValue(thisVal.RefOffset(), nextVal) {
				if inResult {
					vm.setRemoveValue(resSet.RefOffset(), nextVal)
				}
			} else if !inResult {
				if err := vm.setAddEntry(&resSet, nextVal); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return resSet, nil
	})

	_ = vm.setMethodLen(sp, "isSubsetOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isSubsetOf"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		thisSize := float64(vm.setSize(thisVal.RefOffset()))
		if thisSize > rec.size {
			return value.Bool(false), nil
		}
		isSub := true
		if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
			inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(inOther) {
				isSub = false
				return true, nil
			}
			return false, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(isSub), nil
	})

	_ = vm.setMethodLen(sp, "isSupersetOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isSupersetOf"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		thisSize := float64(vm.setSize(thisVal.RefOffset()))
		if thisSize < rec.size {
			return value.Bool(false), nil
		}
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if !vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal)) {
				if closeErr := vm.iteratorCloseNormal(keysIter); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
	})

	_ = vm.setMethodLen(sp, "isDisjointFrom", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireSet(thisVal, "isDisjointFrom"); err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		rec, err := vm.getSetRecord(getArg0(args))
		if err != nil {
			return value.Undefined(), err
		}
		uRecObj := vm.pinVal(&rec.obj)
		defer uRecObj()
		uRecHas := vm.pinVal(&rec.has)
		defer uRecHas()
		uRecKeys := vm.pinVal(&rec.keys)
		defer uRecKeys()
		thisSize := float64(vm.setSize(thisVal.RefOffset()))
		if thisSize <= rec.size {
			disjoint := true
			if err := vm.forEachSetLive(&thisVal, func(e value.Value) (bool, error) {
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					disjoint = false
					return true, nil
				}
				return false, nil
			}); err != nil {
				return value.Undefined(), err
			}
			return value.Bool(disjoint), nil
		}
		keysIter, nextFn, err := vm.getSetIteratorFromMethod(rec.obj, rec.keys)
		if err != nil {
			return value.Undefined(), err
		}
		uIt := vm.pinVal(&keysIter)
		defer uIt()
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		for {
			nextVal, done, err := vm.iterStepWithNext(keysIter, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal)) {
				if closeErr := vm.iteratorCloseNormal(keysIter); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
	})

	ctorOff, err := vm.registerNativeCtor("Set", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor Set requires 'new'")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkSetProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagSet)
		setVal := value.ObjectRef(objOff)
		uS := vm.pinVal(&setVal)
		defer uS()
		if len(args) > 0 && !args[0].IsNull() && !args[0].IsUndefined() {
			it, err := vm.createIterator(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			for {
				el, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if err := vm.setAddEntry(&setVal, el); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return setVal, nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSetCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkSetProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkSetProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("Set")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(vm.getWellKnown(wkSetProto), tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}
	return vm.defineGlobal("Set", value.ObjectRef(ctorOff))
}

// ---- RegExp (Go stdlib RE2, LRU-cached, linear-time, fail-closed) ----

func (vm *VM) compileRE2(pattern, flags string) (*regexp.Regexp, error) {
	// Validate flags (JS subset supported by RE2: g, i, m, s, u, y).
	seen := make(map[rune]bool)
	var goFlags strings.Builder
	for _, r := range flags {
		if seen[r] {
			return nil, vm.throwNewError("SyntaxError", "Invalid regular expression flags")
		}
		seen[r] = true
		switch r {
		case 'i':
			goFlags.WriteByte('i')
		case 'm':
			goFlags.WriteByte('m')
		case 's':
			goFlags.WriteByte('s')
		case 'g', 'u', 'y', 'd':
			// Handled at VM layer or default UTF-8 in Go RE2.
		default:
			return nil, vm.throwNewError("SyntaxError", "Invalid regular expression flag: "+string(r))
		}
	}

	cacheKey := flags + "\x00" + pattern
	if re, ok := vm.regexCache[cacheKey]; ok {
		return re, nil
	}

	goPat, err := compiler.TranslateRegExpPattern(pattern, flags)
	if err != nil {
		return nil, vm.throwNewError("SyntaxError", err.Error())
	}
	if goFlags.Len() > 0 {
		goPat = "(?" + goFlags.String() + ")" + goPat
	}
	re, err := regexp.Compile(goPat)
	if err != nil {
		return nil, vm.throwNewError("SyntaxError", "Invalid regular expression: "+err.Error())
	}

	if len(vm.regexOrder) >= maxRegexCacheEntries {
		evict := vm.regexOrder[0]
		vm.regexOrder = vm.regexOrder[1:]
		delete(vm.regexCache, evict)
	}
	vm.regexCache[cacheKey] = re
	vm.regexOrder = append(vm.regexOrder, cacheKey)
	return re, nil
}

func (vm *VM) newRegExpObject(pattern, flags string) (value.Value, error) {
	if _, err := vm.compileRE2(pattern, flags); err != nil {
		return value.Undefined(), err
	}
	objOff, err := vm.allocObject(vm.getWellKnown(wkRegExpProto))
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.SetCellFlags(objOff, objFlagRegExp)
	uO := vm.pinOff(&objOff)
	defer uO()
	srcOff, err := vm.allocString(pattern)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotRegexSource, value.StringRef(srcOff)); err != nil {
		return value.Undefined(), err
	}
	flgOff, err := vm.allocString(flags)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotRegexFlags, value.StringRef(flgOff)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(objOff, vm.atoms.lastIndex, value.Int32(0), arena.PropFlagWritable); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) getCompiledRegExp(reOff uint32) (*regexp.Regexp, string, error) {
	srcV, _ := vm.objectGetName(reOff, slotRegexSource)
	flgV, _ := vm.objectGetName(reOff, slotRegexFlags)
	pat := vm.toStringNoAlloc(srcV)
	flags := vm.toStringNoAlloc(flgV)
	re, err := vm.compileRE2(pat, flags)
	return re, flags, err
}

func (vm *VM) buildMatchArray(input string, loc []int) (value.Value, error) {
	groups := len(loc) / 2
	arrOff, err := vm.allocArray(uint32(groups))
	if err != nil {
		return value.Undefined(), err
	}
	uA := vm.pinOff(&arrOff)
	defer uA()
	for i := 0; i < groups; i++ {
		s, e := loc[2*i], loc[2*i+1]
		if s < 0 {
			if _, err := vm.arrayPush(arrOff, value.Undefined()); err != nil {
				return value.Undefined(), err
			}
		} else {
			gOff, err := vm.allocString(input[s:e])
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(gOff)); err != nil {
				return value.Undefined(), err
			}
		}
	}
	idxAtom, err := vm.internString("index")
	if err != nil {
		return value.Undefined(), err
	}
	uIdx := vm.pinOff(&idxAtom)
	defer uIdx()
	idxU16 := byteOffsetToUTF16(input, loc[0])
	if err := vm.objectDefineProp(arrOff, idxAtom, value.Int32(int32(idxU16)), arena.PropFlagLive); err != nil {
		return value.Undefined(), err
	}
	inAtom, err := vm.internString("input")
	if err != nil {
		return value.Undefined(), err
	}
	uIn := vm.pinOff(&inAtom)
	defer uIn()
	inOff, err := vm.allocString(input)
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(arrOff, inAtom, value.StringRef(inOff), arena.PropFlagLive); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) execRegExpOnce(re *regexp.Regexp, input string, startIdx int) (value.Value, error) {
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx > len(input) {
		return value.Null(), nil
	}
	loc := re.FindStringSubmatchIndex(input[startIdx:])
	if loc == nil {
		return value.Null(), nil
	}
	for i := range loc {
		if loc[i] >= 0 {
			loc[i] += startIdx
		}
	}
	return vm.buildMatchArray(input, loc)
}

func (vm *VM) regExpBuiltinExec(thisVal value.Value, input string) (value.Value, error) {
	if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagRegExp) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "RegExpBuiltinExec called on non-RegExp")
	}
	re, flags, err := vm.getCompiledRegExp(thisVal.RefOffset())
	if err != nil {
		return value.Undefined(), err
	}
	liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
	if err != nil {
		return value.Undefined(), err
	}
	lastIndex, err := vm.toLengthVal(liVal)
	if err != nil {
		return value.Undefined(), err
	}
	isGlobal := strings.Contains(flags, "g")
	isSticky := strings.Contains(flags, "y")
	useLastIndex := isGlobal || isSticky
	if !useLastIndex {
		lastIndex = 0
	}
	var startByte int
	var ok bool
	if lastIndex <= int64(len(input)*2) {
		startByte, ok = utf16ToByteOffset(input, int(lastIndex))
	}
	if !ok {
		if useLastIndex {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	loc := re.FindStringSubmatchIndex(input[startByte:])
	if loc == nil || (isSticky && loc[0] != 0) {
		if useLastIndex {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	for i := range loc {
		if loc[i] >= 0 {
			loc[i] += startByte
		}
	}
	if useLastIndex {
		endU16 := byteOffsetToUTF16(input, loc[1])
		if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(int32(endU16))); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.buildMatchArray(input, loc)
}

func (vm *VM) initRegExpStdlib() error {
	rp := vm.getWellKnown(wkRegExpProto)
	uRP := vm.pinOff(&rp)
	defer uRP()
	_ = vm.setMethod(rp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.toString requires that 'this' be an Object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		srcVal, err := vm.getPropertyAtom(thisVal, vm.atoms.source)
		if err != nil {
			return value.Undefined(), err
		}
		src, err := vm.toStringVal(srcVal)
		if err != nil {
			return value.Undefined(), err
		}
		flgVal, err := vm.getPropertyAtom(thisVal, vm.atoms.flags)
		if err != nil {
			return value.Undefined(), err
		}
		flg, err := vm.toStringVal(flgVal)
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString("/" + src + "/" + flg)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})
	_ = vm.setMethodLen(rp, "test", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.test called on non-object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		input := "undefined"
		if len(args) > 0 {
			var err error
			input, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		inOff, err := vm.allocString(input)
		if err != nil {
			return value.Undefined(), err
		}
		inVal := value.StringRef(inOff)
		uIn := vm.pinVal(&inVal)
		defer uIn()
		execAtom, err := vm.internString("exec")
		if err != nil {
			return value.Undefined(), err
		}
		uEx := vm.pinOff(&execAtom)
		execFn, err := vm.getPropertyAtom(thisVal, execAtom)
		uEx()
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isCallable(execFn) {
			res, err := vm.callValue(execFn, thisVal, []value.Value{inVal})
			if err != nil {
				return value.Undefined(), err
			}
			if !res.IsNull() && !res.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp exec method must return an object or null")
			}
			return value.Bool(!res.IsNull()), nil
		}
		res, err := vm.regExpBuiltinExec(thisVal, input)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(!res.IsNull()), nil
	})

	_ = vm.setMethodLen(rp, "exec", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagRegExp) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.exec called on non-RegExp")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		input := "undefined"
		if len(args) > 0 {
			var err error
			input, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		return vm.regExpBuiltinExec(thisVal, input)
	})

	ctorOff, err := vm.registerNativeCtor("RegExp", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		pat := ""
		flags := ""
		if len(args) > 0 && !args[0].IsUndefined() {
			if args[0].IsObject() && (vm.arena.CellFlagsOf(args[0].RefOffset())&objFlagRegExp) != 0 {
				sv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexSource)
				fv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexFlags)
				pat = vm.toStringNoAlloc(sv)
				flags = vm.toStringNoAlloc(fv)
			} else {
				pat = vm.toStringNoAlloc(args[0])
			}
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			flags = vm.toStringNoAlloc(args[1])
		}
		return vm.newRegExpObject(pat, flags)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkRegExpCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkRegExpProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkRegExpProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "escape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.escape requires a string argument")
		}
		s := vm.arena.ReadString(args[0].RefOffset())
		var sb strings.Builder
		sb.Grow(len(s))
		const hexDigits = "0123456789abcdef"
		writeHex2 := func(b byte) {
			sb.WriteString(`\x`)
			sb.WriteByte(hexDigits[b>>4])
			sb.WriteByte(hexDigits[b&0x0f])
		}
		writeUnicode4 := func(u uint16) {
			sb.WriteString(`\u`)
			sb.WriteByte(hexDigits[(u>>12)&0x0f])
			sb.WriteByte(hexDigits[(u>>8)&0x0f])
			sb.WriteByte(hexDigits[(u>>4)&0x0f])
			sb.WriteByte(hexDigits[u&0x0f])
		}
		for i, r := range s {
			if i == 0 && ((r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
				writeHex2(byte(r))
				continue
			}
			switch r {
			case '^', '$', '\\', '.', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|', '/':
				sb.WriteByte('\\')
				sb.WriteByte(byte(r))
			case '\t':
				sb.WriteString(`\t`)
			case '\n':
				sb.WriteString(`\n`)
			case '\v':
				sb.WriteString(`\v`)
			case '\f':
				sb.WriteString(`\f`)
			case '\r':
				sb.WriteString(`\r`)
			case ',', '-', '=', '<', '>', '#', '&', '!', '%', ':', ';', '@', '~', '\'', '`', '"', 0x0020, 0x00A0:
				writeHex2(byte(r))
			case 0xFEFF, 0x2028, 0x2029:
				writeUnicode4(uint16(r))
			default:
				if (r >= 0xD800 && r <= 0xDFFF) || unicode.Is(unicode.Zs, r) {
					if r <= 0xFF {
						writeHex2(byte(r))
					} else if r <= 0xFFFF {
						writeUnicode4(uint16(r))
					} else {
						r1, r2 := utf16.EncodeRune(r)
						writeUnicode4(uint16(r1))
						writeUnicode4(uint16(r2))
					}
				} else {
					sb.WriteRune(r)
				}
			}
		}
		sOff, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}
	return vm.defineGlobal("RegExp", value.ObjectRef(ctorOff))
}

// ---- Date (Host-Seeded Deterministic Clock) ----

func (vm *VM) dateToISOString(dateOff uint32) (string, error) {
	msVal, ok := vm.objectGetName(dateOff, slotDateMs)
	if !ok {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	f := msVal.AsFloat64()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	ms := int64(f)
	t := time.UnixMilli(ms).UTC()
	return t.Format("2006-01-02T15:04:05.000Z"), nil
}

func (vm *VM) initDateStdlib() error {
	dp := vm.getWellKnown(wkDateProto)
	uDP := vm.pinOff(&dp)
	defer uDP()
	_ = vm.setMethod(dp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.valueOf called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return value.Number(math.NaN()), nil
		}
		return msVal, nil
	})
	_ = vm.setMethod(dp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.toString called on non-Date")
		}
		s, err := vm.dateToISOString(thisVal.RefOffset())
		if err != nil {
			s = "Invalid Date"
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})
	_ = vm.setMethod(dp, "getTime", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.getTime called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return value.Number(math.NaN()), nil
		}
		return msVal, nil
	})
	_ = vm.setMethod(dp, "toISOString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype.toISOString called on non-Date")
		}
		s, err := vm.dateToISOString(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})

	getDateMs := func(vm *VM, thisVal value.Value, method string) (float64, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagDate) == 0 {
			return 0, vm.throwNewError("TypeError", "Date.prototype."+method+" called on non-Date")
		}
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		if !ok {
			return math.NaN(), nil
		}
		return msVal.AsFloat64(), nil
	}
	timeClip := func(ms float64) float64 {
		if math.IsNaN(ms) || math.IsInf(ms, 0) || math.Abs(ms) > 8.64e15 {
			return math.NaN()
		}
		ms = math.Trunc(ms)
		if ms == 0 {
			return 0
		}
		return ms
	}
	makeDateMs := func(y, m, d, h, min, sec, ms float64, loc *time.Location) float64 {
		if math.IsNaN(y) || math.IsInf(y, 0) ||
			math.IsNaN(m) || math.IsInf(m, 0) ||
			math.IsNaN(d) || math.IsInf(d, 0) ||
			math.IsNaN(h) || math.IsInf(h, 0) ||
			math.IsNaN(min) || math.IsInf(min, 0) ||
			math.IsNaN(sec) || math.IsInf(sec, 0) ||
			math.IsNaN(ms) || math.IsInf(ms, 0) {
			return math.NaN()
		}
		y = math.Trunc(y)
		m = math.Trunc(m)
		d = math.Trunc(d)
		h = math.Trunc(h)
		min = math.Trunc(min)
		sec = math.Trunc(sec)
		ms = math.Trunc(ms)
		if math.Abs(y) > 1e8 || math.Abs(m) > 1e9 || math.Abs(d) > 1e10 ||
			math.Abs(h) > 1e12 || math.Abs(min) > 1e14 || math.Abs(sec) > 1e15 || math.Abs(ms) > 1e17 {
			return math.NaN()
		}
		t := time.Date(int(y), time.Month(int(m)+1), int(d), int(h), int(min), int(sec), 0, loc)
		return timeClip(float64(t.UnixMilli()) + ms)
	}
	setDateMs := func(vm *VM, thisVal value.Value, ms float64) (value.Value, error) {
		ms = timeClip(ms)
		if err := vm.objectSetName(thisVal.RefOffset(), slotDateMs, value.Number(ms)); err != nil {
			return value.Undefined(), err
		}
		return value.Number(ms), nil
	}
	dateGetter := func(name string, utc bool, extract func(time.Time) int) {
		_ = vm.setMethodLen(dp, name, 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsNaN(ms) || math.IsInf(ms, 0) {
				return value.Number(math.NaN()), nil
			}
			t := time.UnixMilli(int64(ms))
			if utc {
				t = t.UTC()
			}
			return value.Int32(int32(extract(t))), nil
		})
	}
	dateGetter("getFullYear", false, func(t time.Time) int { return t.Year() })
	dateGetter("getUTCFullYear", true, func(t time.Time) int { return t.Year() })
	dateGetter("getMonth", false, func(t time.Time) int { return int(t.Month()) - 1 })
	dateGetter("getUTCMonth", true, func(t time.Time) int { return int(t.Month()) - 1 })
	dateGetter("getDate", false, func(t time.Time) int { return t.Day() })
	dateGetter("getUTCDate", true, func(t time.Time) int { return t.Day() })
	dateGetter("getDay", false, func(t time.Time) int { return int(t.Weekday()) })
	dateGetter("getUTCDay", true, func(t time.Time) int { return int(t.Weekday()) })
	dateGetter("getHours", false, func(t time.Time) int { return t.Hour() })
	dateGetter("getUTCHours", true, func(t time.Time) int { return t.Hour() })
	dateGetter("getMinutes", false, func(t time.Time) int { return t.Minute() })
	dateGetter("getUTCMinutes", true, func(t time.Time) int { return t.Minute() })
	dateGetter("getSeconds", false, func(t time.Time) int { return t.Second() })
	dateGetter("getUTCSeconds", true, func(t time.Time) int { return t.Second() })
	dateGetter("getMilliseconds", false, func(t time.Time) int { return t.Nanosecond() / 1e6 })
	dateGetter("getUTCMilliseconds", true, func(t time.Time) int { return t.Nanosecond() / 1e6 })
	_ = vm.setMethodLen(dp, "getTimezoneOffset", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		ms, err := getDateMs(vm, thisVal, "getTimezoneOffset")
		if err != nil {
			return value.Undefined(), err
		}
		if math.IsNaN(ms) || math.IsInf(ms, 0) {
			return value.Number(math.NaN()), nil
		}
		_, offSec := time.UnixMilli(int64(ms)).Zone()
		return value.Int32(int32(-offSec / 60)), nil
	})
	_ = vm.setMethodLen(dp, "setTime", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := getDateMs(vm, thisVal, "setTime"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		ms := math.NaN()
		if len(args) > 0 {
			var err error
			ms, err = vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		return setDateMs(vm, thisVal, ms)
	})
	dateSetter := func(name string, length int32, utc bool, resetNaN bool, apply func(t time.Time, nums []float64) float64) {
		_ = vm.setMethodLen(dp, name, length, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			uThis := vm.pinVal(&thisVal)
			defer uThis()
			maxArgs := int(length)
			if len(args) < maxArgs {
				maxArgs = len(args)
			}
			nums := make([]float64, maxArgs)
			for i := 0; i < maxArgs; i++ {
				f, err := vm.toNumberVal(args[i])
				if err != nil {
					return value.Undefined(), err
				}
				nums[i] = f
			}
			wasInvalid := math.IsNaN(ms) || math.IsInf(ms, 0)
			if wasInvalid && !resetNaN {
				return value.Number(math.NaN()), nil
			}
			if len(nums) == 0 {
				return setDateMs(vm, thisVal, math.NaN())
			}
			for _, f := range nums {
				if math.IsNaN(f) || math.IsInf(f, 0) {
					return setDateMs(vm, thisVal, math.NaN())
				}
			}
			loc := time.Local
			if utc {
				loc = time.UTC
			}
			var t time.Time
			if wasInvalid && resetNaN {
				t = time.Date(1970, time.January, 1, 0, 0, 0, 0, loc)
			} else {
				t = time.UnixMilli(int64(ms))
				if utc {
					t = t.UTC()
				}
			}
			return setDateMs(vm, thisVal, apply(t, nums))
		})
	}
	dateSetter("setMilliseconds", 1, false, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), float64(t.Second()), a[0], t.Location())
	})
	dateSetter("setUTCMilliseconds", 1, true, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), float64(t.Second()), a[0], time.UTC)
	})
	dateSetter("setSeconds", 2, false, false, func(t time.Time, a []float64) float64 {
		ms := float64(t.Nanosecond() / 1e6)
		if len(a) > 1 {
			ms = a[1]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), a[0], ms, t.Location())
	})
	dateSetter("setUTCSeconds", 2, true, false, func(t time.Time, a []float64) float64 {
		ms := float64(t.Nanosecond() / 1e6)
		if len(a) > 1 {
			ms = a[1]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), float64(t.Minute()), a[0], ms, time.UTC)
	})
	dateSetter("setMinutes", 3, false, false, func(t time.Time, a []float64) float64 {
		s, ms := float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			s = a[1]
		}
		if len(a) > 2 {
			ms = a[2]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), a[0], s, ms, t.Location())
	})
	dateSetter("setUTCMinutes", 3, true, false, func(t time.Time, a []float64) float64 {
		s, ms := float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			s = a[1]
		}
		if len(a) > 2 {
			ms = a[2]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), float64(t.Hour()), a[0], s, ms, time.UTC)
	})
	dateSetter("setHours", 4, false, false, func(t time.Time, a []float64) float64 {
		m, s, ms := float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			s = a[2]
		}
		if len(a) > 3 {
			ms = a[3]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), a[0], m, s, ms, t.Location())
	})
	dateSetter("setUTCHours", 4, true, false, func(t time.Time, a []float64) float64 {
		m, s, ms := float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6)
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			s = a[2]
		}
		if len(a) > 3 {
			ms = a[3]
		}
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), float64(t.Day()), a[0], m, s, ms, time.UTC)
	})
	dateSetter("setDate", 1, false, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), a[0], float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCDate", 1, true, false, func(t time.Time, a []float64) float64 {
		return makeDateMs(float64(t.Year()), float64(t.Month()-1), a[0], float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateSetter("setMonth", 2, false, false, func(t time.Time, a []float64) float64 {
		d := float64(t.Day())
		if len(a) > 1 {
			d = a[1]
		}
		return makeDateMs(float64(t.Year()), a[0], d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCMonth", 2, true, false, func(t time.Time, a []float64) float64 {
		d := float64(t.Day())
		if len(a) > 1 {
			d = a[1]
		}
		return makeDateMs(float64(t.Year()), a[0], d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateSetter("setFullYear", 3, false, true, func(t time.Time, a []float64) float64 {
		m, d := float64(t.Month()-1), float64(t.Day())
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			d = a[2]
		}
		return makeDateMs(a[0], m, d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), t.Location())
	})
	dateSetter("setUTCFullYear", 3, true, true, func(t time.Time, a []float64) float64 {
		m, d := float64(t.Month()-1), float64(t.Day())
		if len(a) > 1 {
			m = a[1]
		}
		if len(a) > 2 {
			d = a[2]
		}
		return makeDateMs(a[0], m, d, float64(t.Hour()), float64(t.Minute()), float64(t.Second()), float64(t.Nanosecond()/1e6), time.UTC)
	})
	dateFormatMethod := func(name string, format func(time.Time) string) {
		_ = vm.setMethodLen(dp, name, 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			ms, err := getDateMs(vm, thisVal, name)
			if err != nil {
				return value.Undefined(), err
			}
			s := "Invalid Date"
			if !math.IsNaN(ms) && !math.IsInf(ms, 0) {
				s = format(time.UnixMilli(int64(ms)))
			}
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		})
	}
	dateFormatMethod("toDateString", func(t time.Time) string { return t.Format("Mon Jan 02 2006") })
	dateFormatMethod("toTimeString", func(t time.Time) string { return t.Format("15:04:05 GMT-0700 (MST)") })
	dateFormatMethod("toUTCString", func(t time.Time) string { return t.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT") })
	dateFormatMethod("toLocaleString", func(t time.Time) string { return t.Format(time.RFC3339) })
	dateFormatMethod("toLocaleDateString", func(t time.Time) string { return t.Format("2006-01-02") })
	dateFormatMethod("toLocaleTimeString", func(t time.Time) string { return t.Format("15:04:05") })
	_ = vm.setMethodLen(dp, "toJSON", 1, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		tv, err := vm.toPrimitive(thisVal, "number")
		if err != nil {
			return value.Undefined(), err
		}
		if tv.IsNumber() && (math.IsNaN(tv.AsFloat64()) || math.IsInf(tv.AsFloat64(), 0)) {
			return value.Null(), nil
		}
		toISO, err := vm.getProp(thisVal, "toISOString")
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isCallable(toISO) {
			return value.Undefined(), vm.throwNewError("TypeError", "toISOString is not a function")
		}
		return vm.callValue(toISO, thisVal, nil)
	})
	if primSym := vm.getWellKnown(wkSymToPrimitive); primSym != arena.NullOffset {
		uP := vm.pinOff(&primSym)
		primFn, err := vm.registerNativeLen("[Symbol.toPrimitive]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Date.prototype[Symbol.toPrimitive] called on non-object")
			}
			hint := ""
			if len(args) > 0 && args[0].IsString() {
				hint = vm.arena.ReadString(args[0].RefOffset())
			}
			var methodNames [2]string
			switch hint {
			case "string", "default":
				methodNames = [2]string{"toString", "valueOf"}
			case "number":
				methodNames = [2]string{"valueOf", "toString"}
			default:
				return value.Undefined(), vm.throwNewError("TypeError", "Invalid hint")
			}
			uThis := vm.pinVal(&thisVal)
			defer uThis()
			for _, mName := range methodNames {
				m, err := vm.getProp(thisVal, mName)
				if err != nil {
					return value.Undefined(), err
				}
				if vm.isCallable(m) {
					res, err := vm.callValue(m, thisVal, nil)
					if err != nil {
						return value.Undefined(), err
					}
					if !res.IsObject() {
						return res, nil
					}
				}
			}
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert object to primitive value")
		})
		uP()
		if err != nil {
			return err
		}
		_ = vm.objectDefineProp(vm.getWellKnown(wkDateProto), primSym, value.ObjectRef(primFn), arena.PropFlagConfigurable)
	}

	parseDateString := func(s string) float64 {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return math.NaN()
		}
		return timeClip(float64(t.UnixMilli()))
	}
	ctorOff, err := vm.registerNativeCtor("Date", 7, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			t := vm.nowFn().UTC()
			off, err := vm.allocString(t.Format(time.RFC3339))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		var ms float64
		switch len(args) {
		case 0:
			ms = timeClip(float64(vm.nowFn().UnixMilli()))
		case 1:
			arg := args[0]
			if arg.IsObject() && (vm.arena.CellFlagsOf(arg.RefOffset())&objFlagDate) != 0 {
				if msVal, ok := vm.objectGetName(arg.RefOffset(), slotDateMs); ok {
					ms = timeClip(msVal.AsFloat64())
				} else {
					ms = math.NaN()
				}
			} else {
				v, err := vm.toPrimitive(arg, "default")
				if err != nil {
					return value.Undefined(), err
				}
				if v.IsString() {
					ms = parseDateString(vm.arena.ReadString(v.RefOffset()))
				} else {
					tv, err := vm.toNumberVal(v)
					if err != nil {
						return value.Undefined(), err
					}
					ms = timeClip(tv)
				}
			}
		default:
			maxArgs := len(args)
			if maxArgs > 7 {
				maxArgs = 7
			}
			vals := make([]float64, maxArgs)
			for i := 0; i < maxArgs; i++ {
				f, err := vm.toNumberVal(args[i])
				if err != nil {
					return value.Undefined(), err
				}
				vals[i] = f
			}
			y := vals[0]
			if !math.IsNaN(y) && !math.IsInf(y, 0) {
				yi := math.Trunc(y)
				if yi >= 0 && yi <= 99 {
					y = 1900 + yi
				}
			}
			m := vals[1]
			d, h, min, sec, milli := 1.0, 0.0, 0.0, 0.0, 0.0
			if len(vals) > 2 {
				d = vals[2]
			}
			if len(vals) > 3 {
				h = vals[3]
			}
			if len(vals) > 4 {
				min = vals[4]
			}
			if len(vals) > 5 {
				sec = vals[5]
			}
			if len(vals) > 6 {
				milli = vals[6]
			}
			ms = makeDateMs(y, m, d, h, min, sec, milli, time.Local)
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkDateProto))
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetCellFlags(objOff, objFlagDate)
		uO := vm.pinOff(&objOff)
		defer uO()
		if err := vm.objectSetName(objOff, slotDateMs, value.Number(ms)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkDateCtor, ctorOff)
	uC := vm.pinOff(&ctorOff)
	defer uC()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkDateProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkDateProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	_ = vm.setMethodLen(ctorOff, "now", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Number(float64(vm.nowFn().UnixMilli())), nil
	})
	_ = vm.setMethodLen(ctorOff, "parse", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		s, err := vm.toStringVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Number(parseDateString(s)), nil
	})
	_ = vm.setMethodLen(ctorOff, "UTC", 7, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Number(math.NaN()), nil
		}
		maxArgs := len(args)
		if maxArgs > 7 {
			maxArgs = 7
		}
		vals := make([]float64, maxArgs)
		for i := 0; i < maxArgs; i++ {
			f, err := vm.toNumberVal(args[i])
			if err != nil {
				return value.Undefined(), err
			}
			vals[i] = f
		}
		y := vals[0]
		if !math.IsNaN(y) && !math.IsInf(y, 0) {
			yi := math.Trunc(y)
			if yi >= 0 && yi <= 99 {
				y = 1900 + yi
			}
		}
		m, d, h, min, sec, milli := 0.0, 1.0, 0.0, 0.0, 0.0, 0.0
		if len(vals) > 1 {
			m = vals[1]
		}
		if len(vals) > 2 {
			d = vals[2]
		}
		if len(vals) > 3 {
			h = vals[3]
		}
		if len(vals) > 4 {
			min = vals[4]
		}
		if len(vals) > 5 {
			sec = vals[5]
		}
		if len(vals) > 6 {
			milli = vals[6]
		}
		return value.Number(makeDateMs(y, m, d, h, min, sec, milli, time.UTC)), nil
	})
	return vm.defineGlobal("Date", value.ObjectRef(ctorOff))
}

// ---- Minimal Console Stub (no ambient I/O) ----

func (vm *VM) initConsoleStdlib() error {
	cOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkConsoleObj, cOff)
	uC := vm.pinOff(&cOff)
	defer uC()
	noop := func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), nil
	}
	for _, m := range []string{"log", "info", "warn", "error", "debug"} {
		if err := vm.setMethod(cOff, m, noop); err != nil {
			return err
		}
	}
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "console", value.ObjectRef(cOff))
}

// ---- URI Global Functions (ES262 19.2.6) ----

func isURIUnescaped(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '_' || b == '.' || b == '!' || b == '~' || b == '*' || b == '\'' || b == '(' || b == ')'
}

func isURIReservedOrHash(b byte) bool {
	switch b {
	case ';', '/', '?', ':', '@', '&', '=', '+', '$', ',', '#':
		return true
	}
	return false
}

func hexDigitVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	}
	return 0, false
}

func encodeURIString(s string, keepReserved bool) (string, bool) {
	const hex = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if isURIUnescaped(b) || (keepReserved && isURIReservedOrHash(b)) {
				sb.WriteByte(b)
			} else {
				sb.WriteByte('%')
				sb.WriteByte(hex[b>>4])
				sb.WriteByte(hex[b&0x0f])
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			return "", false
		}
		if r >= 0xD800 && r <= 0xDFFF {
			return "", false
		}
		var buf [4]byte
		n := utf8.EncodeRune(buf[:], r)
		for j := 0; j < n; j++ {
			sb.WriteByte('%')
			sb.WriteByte(hex[buf[j]>>4])
			sb.WriteByte(hex[buf[j]&0x0f])
		}
		i += width
	}
	return sb.String(), true
}

func decodeURIString(s string, keepReserved bool) (string, bool) {
	var sb strings.Builder
	sb.Grow(len(s))
	parseHexByte := func(pos int) (byte, bool) {
		if pos+2 >= len(s) || s[pos] != '%' {
			return 0, false
		}
		hi, ok1 := hexDigitVal(s[pos+1])
		lo, ok2 := hexDigitVal(s[pos+2])
		if !ok1 || !ok2 {
			return 0, false
		}
		return (hi << 4) | lo, true
	}
	for i := 0; i < len(s); {
		if s[i] != '%' {
			sb.WriteByte(s[i])
			i++
			continue
		}
		start := i
		b0, ok := parseHexByte(i)
		if !ok {
			return "", false
		}
		if (b0 & 0x80) == 0 {
			i += 3
			if keepReserved && isURIReservedOrHash(b0) {
				sb.WriteString(s[start:i])
			} else {
				sb.WriteByte(b0)
			}
			continue
		}
		var n int
		switch {
		case (b0 & 0xE0) == 0xC0:
			n = 2
		case (b0 & 0xF0) == 0xE0:
			n = 3
		case (b0 & 0xF8) == 0xF0:
			n = 4
		default:
			return "", false
		}
		var octets [4]byte
		octets[0] = b0
		for j := 1; j < n; j++ {
			b, ok := parseHexByte(start + j*3)
			if !ok || (b&0xC0) != 0x80 {
				return "", false
			}
			octets[j] = b
		}
		r, width := utf8.DecodeRune(octets[:n])
		if r == utf8.RuneError || width != n || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
			return "", false
		}
		sb.Write(octets[:n])
		i += n * 3
	}
	return sb.String(), true
}

func (vm *VM) initURIStdlib() error {
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	uG := vm.pinOff(&g)
	defer uG()

	regURI := func(name string, encode bool, keepReserved bool) error {
		return vm.setMethodLen(g, name, 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			in := "undefined"
			if len(args) > 0 {
				var err error
				in, err = vm.toStringVal(args[0])
				if err != nil {
					return value.Undefined(), err
				}
			}
			var out string
			var ok bool
			if encode {
				out, ok = encodeURIString(in, keepReserved)
			} else {
				out, ok = decodeURIString(in, keepReserved)
			}
			if !ok {
				return value.Undefined(), vm.throwNewError("URIError", "URI malformed")
			}
			off, err := vm.allocString(out)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		})
	}

	if err := regURI("encodeURI", true, true); err != nil {
		return err
	}
	if err := regURI("decodeURI", false, true); err != nil {
		return err
	}
	if err := regURI("encodeURIComponent", true, false); err != nil {
		return err
	}
	if err := regURI("decodeURIComponent", false, false); err != nil {
		return err
	}

	// Annex B.2.1.1 escape(string) and B.2.1.2 unescape(string)
	if err := vm.setMethodLen(g, "escape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		in := "undefined"
		if len(args) > 0 {
			var err error
			in, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		out := escapeUTF16String(in)
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	return vm.setMethodLen(g, "unescape", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		in := "undefined"
		if len(args) > 0 {
			var err error
			in, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		out := unescapeUTF16String(in)
		off, err := vm.allocString(out)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	});
}

func isEscapeSafe(c uint16) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '@' || c == '*' || c == '_' || c == '+' || c == '-' || c == '.' || c == '/'
}

func escapeUTF16String(s string) string {
	const hex = "0123456789ABCDEF"
	u16 := utf16.Encode([]rune(s))
	var sb strings.Builder
	sb.Grow(len(u16))
	for _, c := range u16 {
		if c < 256 {
			if isEscapeSafe(c) {
				sb.WriteByte(byte(c))
			} else {
				sb.WriteByte('%')
				sb.WriteByte(hex[(c>>4)&0xF])
				sb.WriteByte(hex[c&0xF])
			}
		} else {
			sb.WriteString("%u")
			sb.WriteByte(hex[(c>>12)&0xF])
			sb.WriteByte(hex[(c>>8)&0xF])
			sb.WriteByte(hex[(c>>4)&0xF])
			sb.WriteByte(hex[c&0xF])
		}
	}
	return sb.String()
}

func parseHexU16(u16 []uint16, pos, count int) (uint16, bool) {
	if pos+count > len(u16) {
		return 0, false
	}
	var acc uint16
	for i := 0; i < count; i++ {
		c := u16[pos+i]
		if c > 0xFF {
			return 0, false
		}
		v, ok := hexDigitVal(byte(c))
		if !ok {
			return 0, false
		}
		acc = (acc << 4) | uint16(v)
	}
	return acc, true
}

func unescapeUTF16String(s string) string {
	u16 := utf16.Encode([]rune(s))
	out := make([]uint16, 0, len(u16))
	for k := 0; k < len(u16); k++ {
		c := u16[k]
		if c == '%' {
			if k+1 < len(u16) && u16[k+1] == 'u' {
				if val, ok := parseHexU16(u16, k+2, 4); ok {
					c = val
					k += 5
				}
			} else if val, ok := parseHexU16(u16, k+1, 2); ok {
				c = val
				k += 2
			}
		}
		out = append(out, c)
	}
	return string(utf16.Decode(out))
}
