package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/internal/jsregexp"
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

	stackGetOff, err := vm.registerNativeLen("get stack", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack getter called on non-object")
		}
		off := thisVal.RefOffset()
		if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagError) == 0 {
			return value.Undefined(), nil
		}
		if sv, ok := vm.objectGetName(off, slotErrorStack); ok {
			return sv, nil
		}
		return value.StringRef(vm.atoms.empty), nil
	})
	if err != nil {
		return err
	}
	uSG := vm.pinOff(&stackGetOff)
	stackSetOff, err := vm.registerNativeLen("set stack", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack setter called on non-object")
		}
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Error.prototype.stack setter requires a string value")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uV := vm.pinVal(&args[0])
		defer uV()
		stackAtom, err := vm.internString("stack")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.setterThatIgnoresPrototypeProperties(thisVal, vm.arena.GetRoot(arena.RootErrorProto), stackAtom, args[0], "stack"); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	})
	if err != nil {
		uSG()
		return err
	}
	uSS := vm.pinOff(&stackSetOff)
	stackAccOff, err := vm.allocAccessor(stackGetOff, stackSetOff)
	uSS()
	uSG()
	if err != nil {
		return err
	}
	stackAtom, err := vm.internString("stack")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(ep, stackAtom, value.InternalRef(stackAccOff), arena.PropFlagAccessor|arena.PropFlagConfigurable); err != nil {
		return err
	}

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

func (vm *VM) mapSize(mapOff uint32) (int32, error) {
	ev, ok := vm.objectGetName(mapOff, slotMapEntries)
	if !ok || !ev.IsInternal() {
		return 0, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	var count int32
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count, nil
}

func (vm *VM) mapGetEntry(mapOff uint32, key value.Value) (value.Value, bool, error) {
	ev, ok := vm.objectGetName(mapOff, slotMapEntries)
	if !ok || !ev.IsInternal() {
		return value.Undefined(), false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), false, err
			}
		}
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			return vm.arena.ValueArrayGet(va, i+1), true, nil
		}
	}
	return value.Undefined(), false, nil
}

func (vm *VM) mapDeleteEntry(mapOff uint32, key value.Value) (bool, error) {
	ev, ok := vm.objectGetName(mapOff, slotMapEntries)
	if !ok || !ev.IsInternal() {
		return false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		k := vm.arena.ValueArrayGet(va, i)
		if !k.IsHole() && vm.sameValueZero(k, key) {
			vm.arena.ValueArraySet(va, i, value.Hole())
			vm.arena.ValueArraySet(va, i+1, value.Hole())
			return true, nil
		}
	}
	return false, nil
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
		ev, _ = vm.objectGetName(mapVal.RefOffset(), slotMapEntries)
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i += 2 {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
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
		if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
			return err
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
	if err := vm.setGetter(mp, "size", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "size")
		if err != nil {
			return value.Undefined(), err
		}
		sz, err := vm.mapSize(off)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(sz), nil
	}); err != nil {
		return err
	}
	_ = vm.setMethodLen(mp, "get", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "get")
		if err != nil {
			return value.Undefined(), err
		}
		var key value.Value = value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		v, _, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return v, nil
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
		_, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(ok), nil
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
		deleted, err := vm.mapDeleteEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(deleted), nil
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
	_ = vm.setMethodLen(mp, "getOrInsert", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "getOrInsert")
		if err != nil {
			return value.Undefined(), err
		}
		var key, val value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			key = args[0]
		}
		if len(args) > 1 {
			val = args[1]
		}
		key = vm.normalizeSetKey(key)
		existing, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		if ok {
			return existing, nil
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		uK := vm.pinVal(&key)
		defer uK()
		uV := vm.pinVal(&val)
		defer uV()
		if err := vm.mapSetEntry(&thisVal, key, val); err != nil {
			return value.Undefined(), err
		}
		return val, nil
	})
	_ = vm.setMethodLen(mp, "getOrInsertComputed", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireMap(thisVal, "getOrInsertComputed")
		if err != nil {
			return value.Undefined(), err
		}
		if len(args) < 2 || !vm.isCallable(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.getOrInsertComputed requires a callable callbackfn")
		}
		key := vm.normalizeSetKey(args[0])
		existing, ok, err := vm.mapGetEntry(off, key)
		if err != nil {
			return value.Undefined(), err
		}
		if ok {
			return existing, nil
		}
		cb := args[1]
		uT := vm.pinVal(&thisVal)
		defer uT()
		uK := vm.pinVal(&key)
		defer uK()
		uCb := vm.pinVal(&cb)
		defer uCb()
		val, err := vm.callValue(cb, value.Undefined(), []value.Value{key})
		if err != nil {
			return value.Undefined(), err
		}
		uV := vm.pinVal(&val)
		defer uV()
		if err := vm.mapSetEntry(&thisVal, key, val); err != nil {
			return value.Undefined(), err
		}
		return val, nil
	})
	_ = vm.setMethodLen(mp, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.requireMap(thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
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
			if (idx & 63) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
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
			adder, err := vm.getProp(mapVal, "set")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "Map.prototype.set is not a function")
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
			existing, ok, err := vm.mapGetEntry(mapVal.RefOffset(), key)
			if err != nil {
				uKey()
				uItem()
				return value.Undefined(), err
			}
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

func (vm *VM) setSize(setOff uint32) (int32, error) {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return 0, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	var count int32
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		if !vm.arena.ValueArrayGet(va, i).IsHole() {
			count++
		}
	}
	return count, nil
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

func (vm *VM) setHasValue(setOff uint32, val value.Value) (bool, error) {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			return true, nil
		}
	}
	return false, nil
}

func (vm *VM) setRemoveValue(setOff uint32, val value.Value) (bool, error) {
	ev, ok := vm.objectGetName(setOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return false, nil
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
		}
		existing := vm.arena.ValueArrayGet(va, i)
		if !existing.IsHole() && vm.sameValueZero(existing, val) {
			vm.arena.ValueArraySet(va, i, value.Hole())
			return true, nil
		}
	}
	return false, nil
}

func (vm *VM) copySetEntriesTo(srcOff uint32, dst *value.Value) error {
	uSrc := vm.pinOff(&srcOff)
	defer uSrc()
	ev, ok := vm.objectGetName(srcOff, slotSetEntries)
	if !ok || !ev.IsInternal() {
		return nil
	}
	n := vm.arena.ValueArrayLen(ev.RefOffset())
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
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
		ev, _ = vm.objectGetName(setVal.RefOffset(), slotSetEntries)
	}
	va := ev.RefOffset()
	n := vm.arena.ValueArrayLen(va)
	for i := uint32(0); i < n; i++ {
		if (i & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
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
		if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
			return err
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
		if (idx & 63) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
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
	if err := vm.setGetter(sp, "size", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.requireSet(thisVal, "size")
		if err != nil {
			return value.Undefined(), err
		}
		sz, err := vm.setSize(off)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(sz), nil
	}); err != nil {
		return err
	}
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
		has, err := vm.setHasValue(off, val)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(has), nil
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
		removed, err := vm.setRemoveValue(off, val)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(removed), nil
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
		if len(args) == 0 || !vm.isCallable(args[0]) {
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
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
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
				has, err := vm.setHasValue(thisVal.RefOffset(), nextVal)
				if err != nil {
					return value.Undefined(), err
				}
				if has {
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
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
		if thisSize <= rec.size {
			if err := vm.forEachSetLive(&resSet, func(e value.Value) (bool, error) {
				uE := vm.pinVal(&e)
				inOther, err := vm.callValue(rec.has, rec.obj, []value.Value{e})
				uE()
				if err != nil {
					return false, err
				}
				if vm.isTruthy(inOther) {
					if _, err := vm.setRemoveValue(resSet.RefOffset(), e); err != nil {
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
				if _, err := vm.setRemoveValue(resSet.RefOffset(), vm.normalizeSetKey(nextVal)); err != nil {
					return value.Undefined(), err
				}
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
			inResult, err := vm.setHasValue(resSet.RefOffset(), nextVal)
			if err != nil {
				return value.Undefined(), err
			}
			inThis, err := vm.setHasValue(thisVal.RefOffset(), nextVal)
			if err != nil {
				return value.Undefined(), err
			}
			if inThis {
				if inResult {
					if _, err := vm.setRemoveValue(resSet.RefOffset(), nextVal); err != nil {
						return value.Undefined(), err
					}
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
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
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
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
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
			has, err := vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal))
			if err != nil {
				return value.Undefined(), err
			}
			if !has {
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
		thisSz, err := vm.setSize(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		thisSize := float64(thisSz)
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
			has, err := vm.setHasValue(thisVal.RefOffset(), vm.normalizeSetKey(nextVal))
			if err != nil {
				return value.Undefined(), err
			}
			if has {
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
			adder, err := vm.getProp(setVal, "add")
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isCallable(adder) {
				return value.Undefined(), vm.throwNewError("TypeError", "Set.prototype.add is not a function")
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
				el, done, err := vm.iterNext(it)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				uEl := vm.pinVal(&el)
				_, err = vm.callValue(adder, setVal, []value.Value{el})
				uEl()
				if err != nil {
					return closeOnErr(err)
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

// ---- RegExp (Pure-Go jsregexp, bounded cache, fuel-metered) ----

func (vm *VM) regexCacheByteLimit() int {
	limit := maxRegexCacheBytes
	if mem := vm.maxGoAllocBytes() / 4; mem > 0 && mem < limit {
		limit = mem
	}
	if limit < 64*1024 {
		limit = 64 * 1024
	}
	return limit
}

func (vm *VM) compileJSRegExp(pattern, flags string) (*jsregexp.Program, error) {
	if len(pattern) > maxRegexPatternBytes {
		return nil, vm.throwNewError("SyntaxError", "Regular expression pattern exceeds maximum length")
	}
	if err := vm.chargeFuel(1 + uint64(len(pattern))/64); err != nil {
		return nil, err
	}
	cacheKey := flags + "\x00" + pattern
	if entry, ok := vm.regexCache[cacheKey]; ok {
		return entry.prog, nil
	}
	if err := vm.chargeFuel(1 + uint64(len(pattern))/8); err != nil {
		return nil, err
	}

	prog, err := jsregexp.Compile(pattern, flags)
	if err != nil {
		return nil, vm.throwNewError("SyntaxError", err.Error())
	}
	if err := vm.chargeFuel(uint64(len(prog.Instructions)) / 8); err != nil {
		return nil, err
	}

	entryBytes := len(cacheKey) + prog.ApproxBytes()
	byteLimit := vm.regexCacheByteLimit()
	if entryBytes <= byteLimit {
		for len(vm.regexOrder) > 0 && (len(vm.regexOrder) >= maxRegexCacheEntries || vm.regexCacheBytes+entryBytes > byteLimit) {
			evict := vm.regexOrder[0]
			vm.regexOrder = vm.regexOrder[1:]
			if old, ok := vm.regexCache[evict]; ok {
				vm.regexCacheBytes -= old.bytes
				delete(vm.regexCache, evict)
			}
		}
		if vm.regexCacheBytes < 0 {
			vm.regexCacheBytes = 0
		}
		if vm.regexCache == nil {
			vm.regexCache = make(map[string]regexCacheEntry)
		}
		vm.regexCache[cacheKey] = regexCacheEntry{prog: prog, bytes: entryBytes}
		vm.regexCacheBytes += entryBytes
		vm.regexOrder = append(vm.regexOrder, cacheKey)
	}
	return prog, nil
}

func appendWTF8(buf []byte, s string) []byte {
	if len(s) == 0 {
		return buf
	}
	if len(s) >= 3 && s[0] == 0xED && s[1] >= 0xB0 && s[1] <= 0xBF && s[2] >= 0x80 && s[2] <= 0xBF {
		if hi, ok := bufEndsWithHighSurrogateWTF8(buf); ok {
			lo := uint32(0xD000 | (uint32(s[1]&0x3F) << 6) | uint32(s[2]&0x3F))
			astral := rune(0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00))
			buf = utf8.AppendRune(buf[:len(buf)-3], astral)
			return append(buf, s[3:]...)
		}
	}
	return append(buf, s...)
}

func canonicalRegExpFlags(flags string) string {
	const order = "dgimsuy"
	var sb strings.Builder
	for i := 0; i < len(order); i++ {
		if strings.IndexByte(flags, order[i]) >= 0 {
			sb.WriteByte(order[i])
		}
	}
	return sb.String()
}

func escapeRegExpPattern(pat string) string {
	if pat == "" {
		return "(?:)"
	}
	var sb strings.Builder
	sb.Grow(len(pat))
	escaped := false
	for pos := 0; pos < len(pat); {
		r, sz := decodeWTF8Unit(pat, pos)
		if r == '\\' {
			sb.WriteByte('\\')
			escaped = !escaped
			pos += sz
			continue
		}
		if r == '/' && !escaped {
			sb.WriteString(`\/`)
		} else if r == '\n' {
			sb.WriteString(`\n`)
		} else if r == '\r' {
			sb.WriteString(`\r`)
		} else if r == '\u2028' {
			sb.WriteString(`\u2028`)
		} else if r == '\u2029' {
			sb.WriteString(`\u2029`)
		} else {
			sb.WriteString(pat[pos : pos+sz])
		}
		escaped = false
		pos += sz
	}
	return sb.String()
}

func (vm *VM) newRegExpObject(pattern, flags string) (value.Value, error) {
	prog, err := vm.compileJSRegExp(pattern, flags)
	if err != nil {
		return value.Undefined(), err
	}
	flags = prog.Flags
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

func (vm *VM) getCompiledRegExp(reOff uint32) (*jsregexp.Program, string, error) {
	srcV, _ := vm.objectGetName(reOff, slotRegexSource)
	flgV, _ := vm.objectGetName(reOff, slotRegexFlags)
	pat := vm.toStringNoAlloc(srcV)
	flags := vm.toStringNoAlloc(flgV)
	prog, err := vm.compileJSRegExp(pat, flags)
	return prog, flags, err
}

func (vm *VM) buildMatchArray(prog *jsregexp.Program, input string, caps []int) (value.Value, error) {
	groups := len(caps) / 2
	arrOff, err := vm.allocArray(uint32(groups))
	if err != nil {
		return value.Undefined(), err
	}
	uA := vm.pinOff(&arrOff)
	defer uA()
	for i := 0; i < groups; i++ {
		s, e := caps[2*i], caps[2*i+1]
		if s < 0 {
			if _, err := vm.arrayPush(arrOff, value.Undefined()); err != nil {
				return value.Undefined(), err
			}
		} else {
			gOff, err := vm.allocString(SliceWTF8ByUTF16(input, s, e))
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
	if err := vm.objectDefineProp(arrOff, idxAtom, value.NumberOrInt32(float64(caps[0])), arena.PropFlagDefault); err != nil {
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
	if err := vm.objectDefineProp(arrOff, inAtom, value.StringRef(inOff), arena.PropFlagDefault); err != nil {
		return value.Undefined(), err
	}

	groupsVal := value.Undefined()
	if prog != nil && len(prog.GroupIndex) > 0 {
		grpOff, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			return value.Undefined(), err
		}
		uG := vm.pinOff(&grpOff)
		for i, name := range prog.GroupNames {
			if name == "" {
				continue
			}
			capIdx := uint32(i + 1)
			if int(capIdx) >= groups {
				continue
			}
			val := vm.arena.ArrayGet(arrOff, capIdx)
			uV := vm.pinVal(&val)
			nameAtom, err := vm.internString(name)
			if err != nil {
				uV()
				uG()
				return value.Undefined(), err
			}
			uNA := vm.pinOff(&nameAtom)
			err = vm.objectDefineProp(grpOff, nameAtom, val, arena.PropFlagDefault)
			uNA()
			uV()
			if err != nil {
				uG()
				return value.Undefined(), err
			}
		}
		groupsVal = value.ObjectRef(grpOff)
		uG()
	}
	uGV := vm.pinVal(&groupsVal)
	defer uGV()
	grpAtom, err := vm.internString("groups")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(arrOff, grpAtom, groupsVal, arena.PropFlagDefault); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(arrOff), nil
}

func (vm *VM) regExpBuiltinExec(thisVal value.Value, input string) (value.Value, error) {
	if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagRegExp) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "RegExpBuiltinExec called on non-RegExp")
	}
	uT := vm.pinVal(&thisVal)
	defer uT()
	prog, flags, err := vm.getCompiledRegExp(thisVal.RefOffset())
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
	isGlobal := strings.IndexByte(flags, 'g') >= 0
	isSticky := strings.IndexByte(flags, 'y') >= 0
	useLastIndex := isGlobal || isSticky
	if !useLastIndex {
		lastIndex = 0
	}
	if err := vm.chargeFuel(1 + uint64(len(input))/32); err != nil {
		return value.Undefined(), err
	}
	var u16Buf [64]uint16
	u16, _ := jsregexp.DecodeWTF8ToUTF16Into(input, u16Buf[:0])
	if lastIndex > int64(len(u16)) {
		if useLastIndex {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	caps, matched, err := prog.FindIndex(u16, int(lastIndex), isSticky, vm.chargeFuel)
	if err != nil {
		if errors.Is(err, jsregexp.ErrOutOfFuel) || errors.Is(err, libcm.ErrOutOfFuel) {
			return value.Undefined(), libcm.ErrOutOfFuel
		}
		if errors.Is(err, jsregexp.ErrBacktrackLimit) {
			return value.Undefined(), vm.throwNewError("RangeError", "Regular expression backtrack limit exceeded")
		}
		return value.Undefined(), err
	}
	if !matched {
		if useLastIndex {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Null(), nil
	}
	if useLastIndex {
		if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.NumberOrInt32(float64(caps[1]))); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.buildMatchArray(prog, input, caps)
}

func (vm *VM) regExpExecVal(rx, inputVal value.Value) (value.Value, error) {
	uRx := vm.pinVal(&rx)
	defer uRx()
	uIn := vm.pinVal(&inputVal)
	defer uIn()
	execAtom, err := vm.internString("exec")
	if err != nil {
		return value.Undefined(), err
	}
	uEx := vm.pinOff(&execAtom)
	execFn, err := vm.getPropertyAtom(rx, execAtom)
	uEx()
	if err != nil {
		return value.Undefined(), err
	}
	if vm.isCallable(execFn) {
		res, err := vm.callValue(execFn, rx, []value.Value{inputVal})
		if err != nil {
			return value.Undefined(), err
		}
		if !res.IsNull() && !res.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp exec method must return an object or null")
		}
		return res, nil
	}
	if !rx.IsObject() || vm.arena.CellKindOf(rx.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(rx.RefOffset())&objFlagRegExp) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "RegExpExec called on non-RegExp without callable exec")
	}
	return vm.regExpBuiltinExec(rx, vm.arena.ReadString(inputVal.RefOffset()))
}

func (vm *VM) getSubstitutionUTF16(matched, str string, posU16 int, captures []string, hasCaptures []bool, namedCaptures value.Value, repl string) (string, error) {
	return vm.getSubstitutionUTF16Bounded(matched, str, utf16Len(str), posU16, captures, hasCaptures, namedCaptures, repl, vm.maxGoAllocBytes())
}

func sliceWTF8ByUTF16Fast(s string, sLenU16, startU16, endU16 int) string {
	if len(s) == sLenU16 {
		if startU16 < 0 {
			startU16 = 0
		}
		if endU16 > len(s) {
			endU16 = len(s)
		}
		if startU16 >= endU16 {
			return ""
		}
		return s[startU16:endU16]
	}
	return SliceWTF8ByUTF16(s, startU16, endU16)
}

func (vm *VM) getSubstitutionUTF16Bounded(matched, str string, strLenU16, posU16 int, captures []string, hasCaptures []bool, namedCaptures value.Value, repl string, maxBytes int) (string, error) {
	uNamed := vm.pinVal(&namedCaptures)
	defer uNamed()
	if maxBytes < 0 {
		maxBytes = 0
	}
	out := make([]byte, 0, min(len(repl), maxBytes))
	nCaps := len(captures)
	matchedLenU16 := -1
	appendChunk := func(chunk string) error {
		if len(chunk) > maxBytes-len(out) {
			return libcm.ErrOutOfMemory
		}
		if len(chunk) >= 32 {
			if err := vm.chargeFuel(uint64(len(chunk)) / 32); err != nil {
				return err
			}
		}
		out = appendWTF8(out, chunk)
		return nil
	}
	appendByte := func(c byte) error {
		if 1 > maxBytes-len(out) {
			return libcm.ErrOutOfMemory
		}
		out = append(out, c)
		return nil
	}
	for i := 0; i < len(repl); i++ {
		if repl[i] != '$' || i+1 >= len(repl) {
			j := strings.IndexByte(repl[i+1:], '$')
			if j < 0 {
				if err := appendChunk(repl[i:]); err != nil {
					return "", err
				}
				break
			}
			if err := appendChunk(repl[i : i+1+j]); err != nil {
				return "", err
			}
			i += j
			continue
		}
		next := repl[i+1]
		switch {
		case next == '$':
			if err := appendByte('$'); err != nil {
				return "", err
			}
			i++
		case next == '&':
			if err := appendChunk(matched); err != nil {
				return "", err
			}
			i++
		case next == '`':
			if posU16 > maxBytes-len(out) {
				return "", libcm.ErrOutOfMemory
			}
			if len(str) != strLenU16 && posU16 > 0 {
				if err := vm.chargeFuel(1 + uint64(posU16)/64); err != nil {
					return "", err
				}
			}
			if err := appendChunk(sliceWTF8ByUTF16Fast(str, strLenU16, 0, posU16)); err != nil {
				return "", err
			}
			i++
		case next == '\'':
			if matchedLenU16 < 0 {
				matchedLenU16 = utf16Len(matched)
			}
			tailU16 := posU16 + matchedLenU16
			if tailU16 < strLenU16 {
				if strLenU16-tailU16 > maxBytes-len(out) {
					return "", libcm.ErrOutOfMemory
				}
				if len(str) != strLenU16 {
					if err := vm.chargeFuel(1 + uint64(strLenU16)/64); err != nil {
						return "", err
					}
				}
				if err := appendChunk(sliceWTF8ByUTF16Fast(str, strLenU16, tailU16, strLenU16)); err != nil {
					return "", err
				}
			}
			i++
		case next >= '0' && next <= '9':
			if i+2 < len(repl) && repl[i+2] >= '0' && repl[i+2] <= '9' {
				nn := int(next-'0')*10 + int(repl[i+2]-'0')
				if nn >= 1 && nn <= nCaps {
					if hasCaptures[nn-1] {
						if err := appendChunk(captures[nn-1]); err != nil {
							return "", err
						}
					}
					i += 2
					continue
				}
			}
			n := int(next - '0')
			if n >= 1 && n <= nCaps {
				if hasCaptures[n-1] {
					if err := appendChunk(captures[n-1]); err != nil {
						return "", err
					}
				}
				i++
			} else {
				if err := appendByte('$'); err != nil {
					return "", err
				}
			}
		case next == '<':
			if !namedCaptures.IsObject() {
				if err := appendChunk("$<"); err != nil {
					return "", err
				}
				i++
				continue
			}
			end := strings.IndexByte(repl[i+2:], '>')
			if end < 0 {
				if err := appendChunk("$<"); err != nil {
					return "", err
				}
				i++
				continue
			}
			gName := repl[i+2 : i+2+end]
			gVal, err := vm.getProp(namedCaptures, gName)
			if err != nil {
				return "", err
			}
			if !gVal.IsUndefined() {
				gs, err := vm.toStringVal(gVal)
				if err != nil {
					return "", err
				}
				if err := appendChunk(gs); err != nil {
					return "", err
				}
			}
			i += 2 + end
		default:
			if err := appendByte('$'); err != nil {
				return "", err
			}
		}
	}
	return string(out), nil
}

func (vm *VM) initRegExpStdlib() error {
	rp := vm.getWellKnown(wkRegExpProto)
	uRP := vm.pinOff(&rp)
	defer uRP()

	if err := vm.setGetter(rp, "source", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.source called on non-object")
		}
		if thisVal.RefOffset() == vm.getWellKnown(wkRegExpProto) {
			sOff, err := vm.allocString("(?:)")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		}
		if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagRegExp) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.source called on incompatible receiver")
		}
		sv, _ := vm.objectGetName(thisVal.RefOffset(), slotRegexSource)
		esc := escapeRegExpPattern(vm.toStringNoAlloc(sv))
		sOff, err := vm.allocString(esc)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(rp, "flags", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype.flags called on non-object")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		flagProps := [8]struct {
			name string
			ch   byte
		}{
			{"hasIndices", 'd'},
			{"global", 'g'},
			{"ignoreCase", 'i'},
			{"multiline", 'm'},
			{"dotAll", 's'},
			{"unicode", 'u'},
			{"unicodeSets", 'v'},
			{"sticky", 'y'},
		}
		var sb strings.Builder
		for _, fp := range flagProps {
			v, err := vm.getProp(thisVal, fp.name)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(v) {
				sb.WriteByte(fp.ch)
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

	regExpFlagGetters := []struct {
		name string
		ch   byte
	}{
		{"hasIndices", 'd'},
		{"global", 'g'},
		{"ignoreCase", 'i'},
		{"multiline", 'm'},
		{"dotAll", 's'},
		{"unicode", 'u'},
		{"unicodeSets", 'v'},
		{"sticky", 'y'},
	}
	for _, fg := range regExpFlagGetters {
		fg := fg
		if err := vm.setGetter(rp, fg.name, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype."+fg.name+" called on non-object")
			}
			if thisVal.RefOffset() == vm.getWellKnown(wkRegExpProto) {
				return value.Undefined(), nil
			}
			if (vm.arena.CellFlagsOf(thisVal.RefOffset()) & objFlagRegExp) == 0 {
				return value.Undefined(), vm.throwNewError("TypeError", "get RegExp.prototype."+fg.name+" called on incompatible receiver")
			}
			fv, _ := vm.objectGetName(thisVal.RefOffset(), slotRegexFlags)
			return value.Bool(strings.IndexByte(vm.toStringNoAlloc(fv), fg.ch) >= 0), nil
		}); err != nil {
			return err
		}
	}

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

	if symMatch := vm.getWellKnown(wkSymMatch); symMatch != arena.NullOffset {
		uSym := vm.pinOff(&symMatch)
		matchFn, err := vm.registerNativeLen("[Symbol.match]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.match] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()
			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			if strings.IndexByte(flagsStr, 'g') < 0 {
				return vm.regExpExecVal(thisVal, sVal)
			}
			fullUnicode := strings.IndexByte(flagsStr, 'u') >= 0 || strings.IndexByte(flagsStr, 'v') >= 0
			if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			uA := vm.pinOff(&arrOff)
			defer uA()
			var u16 []uint16
			haveU16 := false
			for {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				res, err := vm.regExpExecVal(thisVal, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if res.IsNull() {
					if vm.arena.ArrayLen(arrOff) == 0 {
						return value.Null(), nil
					}
					return value.ObjectRef(arrOff), nil
				}
				uRes := vm.pinVal(&res)
				m0, err := vm.getElem(res, value.Int32(0))
				uRes()
				if err != nil {
					return value.Undefined(), err
				}
				mStr, err := vm.toStringVal(m0)
				if err != nil {
					return value.Undefined(), err
				}
				mOff, err := vm.allocString(mStr)
				if err != nil {
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(mOff)); err != nil {
					return value.Undefined(), err
				}
				if mStr == "" {
					liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
					if err != nil {
						return value.Undefined(), err
					}
					thisIdx, err := vm.toLengthVal(liVal)
					if err != nil {
						return value.Undefined(), err
					}
					if !haveU16 {
						u16, _ = jsregexp.DecodeWTF8ToUTF16(vm.arena.ReadString(sVal.RefOffset()))
						haveU16 = true
					}
					var nextIdx int64
					if thisIdx >= int64(len(u16)) {
						nextIdx = thisIdx + 1
					} else {
						nextIdx = int64(jsregexp.AdvanceStringIndex(u16, int(thisIdx), fullUnicode))
					}
					if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.NumberOrInt32(float64(nextIdx))); err != nil {
						return value.Undefined(), err
					}
				}
			}
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symMatch, value.ObjectRef(matchFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symMatchAll := vm.getWellKnown(wkSymMatchAll); symMatchAll != arena.NullOffset {
		uSym := vm.pinOff(&symMatchAll)
		matchAllFn, err := vm.registerNativeLen("[Symbol.matchAll]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.matchAll] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			ctor, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkRegExpCtor)))
			if err != nil {
				return value.Undefined(), err
			}
			uC := vm.pinVal(&ctor)
			defer uC()

			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			flagsOff, err := vm.allocString(flagsStr)
			if err != nil {
				return value.Undefined(), err
			}
			flagsArg := value.StringRef(flagsOff)
			uF := vm.pinVal(&flagsArg)
			defer uF()

			matcher, err := vm.constructValue(ctor, ctor, []value.Value{thisVal, flagsArg})
			if err != nil {
				return value.Undefined(), err
			}
			uM := vm.pinVal(&matcher)
			defer uM()

			liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			lastIndex, err := vm.toLengthVal(liVal)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.setPropertyAtom(matcher, vm.atoms.lastIndex, value.NumberOrInt32(float64(lastIndex))); err != nil {
				return value.Undefined(), err
			}

			global := strings.Contains(flagsStr, "g")
			fullUnicode := strings.Contains(flagsStr, "u") || strings.Contains(flagsStr, "v")
			stateArr, err := vm.allocArray(3)
			if err != nil {
				return value.Undefined(), err
			}
			uSA := vm.pinOff(&stateArr)
			defer uSA()
			_ = vm.arraySet(stateArr, 0, sVal)
			_ = vm.arraySet(stateArr, 1, value.Bool(global))
			_ = vm.arraySet(stateArr, 2, value.Bool(fullUnicode))
			return vm.newIteratorObject(iterKindRegExpMatchAll, matcher, 0, value.ObjectRef(stateArr))
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symMatchAll, value.ObjectRef(matchAllFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symSearch := vm.getWellKnown(wkSymSearch); symSearch != arena.NullOffset {
		uSym := vm.pinOff(&symSearch)
		searchFn, err := vm.registerNativeLen("[Symbol.search]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.search] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var argVal value.Value = value.Undefined()
			if len(args) > 0 {
				argVal = args[0]
			}
			s, err := vm.toStringVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			prevLI, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			uPrev := vm.pinVal(&prevLI)
			defer uPrev()
			if !vm.sameValue(prevLI, value.Int32(0)) {
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
					return value.Undefined(), err
				}
			}

			res, err := vm.regExpExecVal(thisVal, sVal)
			if err != nil {
				return value.Undefined(), err
			}
			uRes := vm.pinVal(&res)
			defer uRes()

			curLI, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.sameValue(curLI, prevLI) {
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, prevLI); err != nil {
					return value.Undefined(), err
				}
			}
			if res.IsNull() {
				return value.Int32(-1), nil
			}
			idxAtom, err := vm.internString("index")
			if err != nil {
				return value.Undefined(), err
			}
			return vm.getPropertyAtom(res, idxAtom)
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symSearch, value.ObjectRef(searchFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symReplace := vm.getWellKnown(wkSymReplace); symReplace != arena.NullOffset {
		uSym := vm.pinOff(&symReplace)
		replaceFn, err := vm.registerNativeLen("[Symbol.replace]", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.replace] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var strArg, replArg value.Value = value.Undefined(), value.Undefined()
			if len(args) > 0 {
				strArg = args[0]
			}
			if len(args) > 1 {
				replArg = args[1]
			}
			uRepl := vm.pinVal(&replArg)
			defer uRepl()
			s, err := vm.toStringVal(strArg)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			functionalReplace := vm.isCallable(replArg)
			var replStr string
			if !functionalReplace {
				replStr, err = vm.toStringVal(replArg)
				if err != nil {
					return value.Undefined(), err
				}
			}

			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			global := strings.IndexByte(flagsStr, 'g') >= 0
			fullUnicode := false
			if global {
				fullUnicode = strings.IndexByte(flagsStr, 'u') >= 0 || strings.IndexByte(flagsStr, 'v') >= 0
				if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.Int32(0)); err != nil {
					return value.Undefined(), err
				}
			}

			resArrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			uRA := vm.pinOff(&resArrOff)
			defer uRA()

			var u16 []uint16
			haveU16 := false
			for {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				res, err := vm.regExpExecVal(thisVal, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if res.IsNull() {
					break
				}
				uRes := vm.pinVal(&res)
				_, err = vm.arrayPush(resArrOff, res)
				uRes()
				if err != nil {
					return value.Undefined(), err
				}
				if !global {
					break
				}
				m0, err := vm.getElem(res, value.Int32(0))
				if err != nil {
					return value.Undefined(), err
				}
				mStr, err := vm.toStringVal(m0)
				if err != nil {
					return value.Undefined(), err
				}
				if mStr == "" {
					liVal, err := vm.getPropertyAtom(thisVal, vm.atoms.lastIndex)
					if err != nil {
						return value.Undefined(), err
					}
					thisIdx, err := vm.toLengthVal(liVal)
					if err != nil {
						return value.Undefined(), err
					}
					if !haveU16 {
						u16, _ = jsregexp.DecodeWTF8ToUTF16(vm.arena.ReadString(sVal.RefOffset()))
						haveU16 = true
					}
					var nextIdx int64
					if thisIdx >= int64(len(u16)) {
						nextIdx = thisIdx + 1
					} else {
						nextIdx = int64(jsregexp.AdvanceStringIndex(u16, int(thisIdx), fullUnicode))
					}
					if err := vm.setPropertyAtom(thisVal, vm.atoms.lastIndex, value.NumberOrInt32(float64(nextIdx))); err != nil {
						return value.Undefined(), err
					}
				}
			}

			srcStr := vm.arena.ReadString(sVal.RefOffset())
			srcLenU16 := utf16Len(srcStr)
			nextSrcPos := 0
			var out []byte
			idxAtom, err := vm.internString("index")
			if err != nil {
				return value.Undefined(), err
			}
			uIdxAtom := vm.pinOff(&idxAtom)
			defer uIdxAtom()
			grpAtom, err := vm.internString("groups")
			if err != nil {
				return value.Undefined(), err
			}
			uGrpAtom := vm.pinOff(&grpAtom)
			defer uGrpAtom()

			nResults := vm.arena.ArrayLen(resArrOff)
			for ri := uint32(0); ri < nResults; ri++ {
				res := vm.arena.ArrayGet(resArrOff, ri)
				uRes := vm.pinVal(&res)

				lenVal, err := vm.getPropertyAtom(res, vm.atoms.length)
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				resLen, err := vm.toLengthVal(lenVal)
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				nCaptures := resLen - 1
				if nCaptures < 0 {
					nCaptures = 0
				}
				if nCaptures > 10000 {
					nCaptures = 10000
				}

				m0, err := vm.getElem(res, value.Int32(0))
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				matched, err := vm.toStringVal(m0)
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				matchLenU16 := utf16Len(matched)

				posVal, err := vm.getPropertyAtom(res, idxAtom)
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				posF, err := vm.toIntegerOrInfinity(posVal)
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				pos := 0
				if posF > float64(srcLenU16) {
					pos = srcLenU16
				} else if posF > 0 {
					pos = int(posF)
				}

				capArrOff, err := vm.allocArray(uint32(nCaptures))
				if err != nil {
					uRes()
					return value.Undefined(), err
				}
				uCapArr := vm.pinOff(&capArrOff)
				for ci := int64(1); ci <= nCaptures; ci++ {
					cv, err := vm.getElem(res, value.NumberOrInt32(float64(ci)))
					if err != nil {
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
					if !cv.IsUndefined() {
						uCV := vm.pinVal(&cv)
						cs, err := vm.toStringVal(cv)
						uCV()
						if err != nil {
							uCapArr()
							uRes()
							return value.Undefined(), err
						}
						csOff, err := vm.allocString(cs)
						if err != nil {
							uCapArr()
							uRes()
							return value.Undefined(), err
						}
						cv = value.StringRef(csOff)
					}
					if _, err := vm.arrayPush(capArrOff, cv); err != nil {
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
				}

				namedCaps, err := vm.getPropertyAtom(res, grpAtom)
				if err != nil {
					uCapArr()
					uRes()
					return value.Undefined(), err
				}
				uNamed := vm.pinVal(&namedCaps)

				var replacement string
				if functionalReplace {
					mOff, err := vm.allocString(matched)
					if err != nil {
						uNamed()
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
					cbArgs := make([]value.Value, 0, int(nCaptures)+4)
					cbArgs = append(cbArgs, value.StringRef(mOff))
					for ci := uint32(0); ci < uint32(nCaptures); ci++ {
						cbArgs = append(cbArgs, vm.arena.ArrayGet(capArrOff, ci))
					}
					cbArgs = append(cbArgs, value.Int32(int32(pos)), sVal)
					if !namedCaps.IsUndefined() {
						cbArgs = append(cbArgs, namedCaps)
					}
					retVal, err := vm.callValue(replArg, value.Undefined(), cbArgs)
					if err != nil {
						uNamed()
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
					replacement, err = vm.toStringVal(retVal)
					if err != nil {
						uNamed()
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
				} else {
					if !namedCaps.IsUndefined() {
						if !namedCaps.IsObject() {
							uNamed()
							uCapArr()
							uRes()
							return value.Undefined(), vm.throwNewError("TypeError", "RegExp groups must be an object")
						}
					}
					caps := make([]string, nCaptures)
					hasCaps := make([]bool, nCaptures)
					for ci := uint32(0); ci < uint32(nCaptures); ci++ {
						cv := vm.arena.ArrayGet(capArrOff, ci)
						if !cv.IsUndefined() {
							caps[ci] = vm.arena.ReadString(cv.RefOffset())
							hasCaps[ci] = true
						}
					}
					subMax := vm.maxGoAllocBytes()
					if pos >= nextSrcPos {
						subMax -= len(out)
					}
					replacement, err = vm.getSubstitutionUTF16Bounded(matched, srcStr, srcLenU16, pos, caps, hasCaps, namedCaps, replStr, subMax)
					if err != nil {
						uNamed()
						uCapArr()
						uRes()
						return value.Undefined(), err
					}
				}
				uNamed()
				uCapArr()
				uRes()

				if pos >= nextSrcPos {
					maxBytes := vm.maxGoAllocBytes()
					if pos-nextSrcPos > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if len(srcStr) != srcLenU16 && pos > nextSrcPos {
						if err := vm.chargeFuel(1 + uint64(pos)/64); err != nil {
							return value.Undefined(), err
						}
					}
					prefix := sliceWTF8ByUTF16Fast(srcStr, srcLenU16, nextSrcPos, pos)
					if len(prefix) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					out = appendWTF8(out, prefix)
					if len(replacement) > maxBytes-len(out) {
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1 + uint64(len(prefix)+len(replacement))/32); err != nil {
						return value.Undefined(), err
					}
					out = appendWTF8(out, replacement)
					nextSrcPos = pos + matchLenU16
				}
			}
			if nextSrcPos < srcLenU16 {
				maxBytes := vm.maxGoAllocBytes()
				if srcLenU16-nextSrcPos > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				tail := sliceWTF8ByUTF16Fast(srcStr, srcLenU16, nextSrcPos, srcLenU16)
				if len(tail) > maxBytes-len(out) {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if err := vm.chargeFuel(1 + uint64(len(tail))/32); err != nil {
					return value.Undefined(), err
				}
				out = appendWTF8(out, tail)
			}
			outOff, err := vm.allocString(string(out))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(outOff), nil
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symReplace, value.ObjectRef(replaceFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if symSplit := vm.getWellKnown(wkSymSplit); symSplit != arena.NullOffset {
		uSym := vm.pinOff(&symSplit)
		splitFn, err := vm.registerNativeLen("[Symbol.split]", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype[Symbol.split] called on non-object")
			}
			uT := vm.pinVal(&thisVal)
			defer uT()
			var strArg value.Value = value.Undefined()
			if len(args) > 0 {
				strArg = args[0]
			}
			s, err := vm.toStringVal(strArg)
			if err != nil {
				return value.Undefined(), err
			}
			sOff, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			sVal := value.StringRef(sOff)
			uS := vm.pinVal(&sVal)
			defer uS()

			ctor, _, err := vm.speciesConstructor(thisVal, value.ObjectRef(vm.getWellKnown(wkRegExpCtor)))
			if err != nil {
				return value.Undefined(), err
			}
			uCtor := vm.pinVal(&ctor)
			defer uCtor()

			flagsVal, err := vm.getProp(thisVal, "flags")
			if err != nil {
				return value.Undefined(), err
			}
			flagsStr, err := vm.toStringVal(flagsVal)
			if err != nil {
				return value.Undefined(), err
			}
			unicodeMatching := strings.Contains(flagsStr, "u") || strings.Contains(flagsStr, "v")
			newFlags := flagsStr
			if !strings.Contains(newFlags, "y") {
				newFlags += "y"
			}
			nfOff, err := vm.allocString(newFlags)
			if err != nil {
				return value.Undefined(), err
			}
			nfVal := value.StringRef(nfOff)
			uNF := vm.pinVal(&nfVal)
			defer uNF()

			splitter, err := vm.constructValue(ctor, ctor, []value.Value{thisVal, nfVal})
			if err != nil {
				return value.Undefined(), err
			}
			uSp := vm.pinVal(&splitter)
			defer uSp()

			arrOff, err := vm.allocArray(0)
			if err != nil {
				return value.Undefined(), err
			}
			uArr := vm.pinOff(&arrOff)
			defer uArr()

			lim := uint32(0xFFFFFFFF)
			if len(args) > 1 && !args[1].IsUndefined() {
				lf, err := vm.toNumberVal(args[1])
				if err != nil {
					return value.Undefined(), err
				}
				if math.IsNaN(lf) || math.IsInf(lf, 0) || lf == 0 {
					lim = 0
				} else {
					lim = uint32(int64(math.Trunc(lf)))
				}
			}
			if lim == 0 {
				return value.ObjectRef(arrOff), nil
			}

			srcStr := vm.arena.ReadString(sVal.RefOffset())
			u16, _ := jsregexp.DecodeWTF8ToUTF16(srcStr)
			sizeU16 := int64(len(u16))
			if sizeU16 == 0 {
				z, err := vm.regExpExecVal(splitter, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if !z.IsNull() {
					return value.ObjectRef(arrOff), nil
				}
				if _, err := vm.arrayPush(arrOff, sVal); err != nil {
					return value.Undefined(), err
				}
				return value.ObjectRef(arrOff), nil
			}

			var arrLen uint32
			p := int64(0)
			q := int64(0)
			for q < sizeU16 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				if err := vm.setPropertyAtom(splitter, vm.atoms.lastIndex, value.NumberOrInt32(float64(q))); err != nil {
					return value.Undefined(), err
				}
				z, err := vm.regExpExecVal(splitter, sVal)
				if err != nil {
					return value.Undefined(), err
				}
				if z.IsNull() {
					q = int64(jsregexp.AdvanceStringIndex(u16, int(q), unicodeMatching))
					continue
				}
				uZ := vm.pinVal(&z)
				liVal, err := vm.getPropertyAtom(splitter, vm.atoms.lastIndex)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				e, err := vm.toLengthVal(liVal)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				if e > sizeU16 {
					e = sizeU16
				}
				if e == p {
					uZ()
					q = int64(jsregexp.AdvanceStringIndex(u16, int(q), unicodeMatching))
					continue
				}
				curSrc := vm.arena.ReadString(sVal.RefOffset())
				subOff, err := vm.allocString(SliceWTF8ByUTF16(curSrc, int(p), int(q)))
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				if _, err := vm.arrayPush(arrOff, value.StringRef(subOff)); err != nil {
					uZ()
					return value.Undefined(), err
				}
				arrLen++
				if arrLen == lim {
					uZ()
					return value.ObjectRef(arrOff), nil
				}
				p = e

				lenVal, err := vm.getPropertyAtom(z, vm.atoms.length)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				zLen, err := vm.toLengthVal(lenVal)
				if err != nil {
					uZ()
					return value.Undefined(), err
				}
				numCaps := zLen - 1
				if numCaps < 0 {
					numCaps = 0
				}
				for i := int64(1); i <= numCaps; i++ {
					capVal, err := vm.getElem(z, value.NumberOrInt32(float64(i)))
					if err != nil {
						uZ()
						return value.Undefined(), err
					}
					uCap := vm.pinVal(&capVal)
					_, err = vm.arrayPush(arrOff, capVal)
					uCap()
					if err != nil {
						uZ()
						return value.Undefined(), err
					}
					arrLen++
					if arrLen == lim {
						uZ()
						return value.ObjectRef(arrOff), nil
					}
				}
				uZ()
				q = p
			}

			curSrc := vm.arena.ReadString(sVal.RefOffset())
			tailOff, err := vm.allocString(SliceWTF8ByUTF16(curSrc, int(p), int(sizeU16)))
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(arrOff, value.StringRef(tailOff)); err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(rp, symSplit, value.ObjectRef(splitFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtor("RegExp", 2, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		pat := ""
		flags := ""
		flagsUndefined := len(args) < 2 || args[1].IsUndefined()
		if len(args) > 0 && !args[0].IsUndefined() {
			uA0 := vm.pinVal(&args[0])
			var uA1 func()
			if len(args) > 1 {
				uA1 = vm.pinVal(&args[1])
			}
			isRE, err := vm.isRegExpVal(args[0])
			if err != nil {
				if uA1 != nil {
					uA1()
				}
				uA0()
				return value.Undefined(), err
			}
			if isRE && !isNew && flagsUndefined {
				ctorProp, err := vm.getPropertyAtom(args[0], vm.atoms.constructor)
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
				if ctorProp.IsObject() && ctorProp.RefOffset() == vm.getWellKnown(wkRegExpCtor) {
					ret := args[0]
					if uA1 != nil {
						uA1()
					}
					uA0()
					return ret, nil
				}
			}
			if args[0].IsObject() && (vm.arena.CellFlagsOf(args[0].RefOffset())&objFlagRegExp) != 0 {
				sv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexSource)
				fv, _ := vm.objectGetName(args[0].RefOffset(), slotRegexFlags)
				pat = vm.toStringNoAlloc(sv)
				flags = vm.toStringNoAlloc(fv)
			} else if isRE {
				sv, err := vm.getPropertyAtom(args[0], vm.atoms.source)
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
				if !sv.IsUndefined() {
					pat, err = vm.toStringVal(sv)
					if err != nil {
						if uA1 != nil {
							uA1()
						}
						uA0()
						return value.Undefined(), err
					}
				}
				if flagsUndefined {
					fv, err := vm.getPropertyAtom(args[0], vm.atoms.flags)
					if err != nil {
						if uA1 != nil {
							uA1()
						}
						uA0()
						return value.Undefined(), err
					}
					if !fv.IsUndefined() {
						flags, err = vm.toStringVal(fv)
						if err != nil {
							if uA1 != nil {
								uA1()
							}
							uA0()
							return value.Undefined(), err
						}
					}
				}
			} else {
				var err error
				pat, err = vm.toStringVal(args[0])
				if err != nil {
					if uA1 != nil {
						uA1()
					}
					uA0()
					return value.Undefined(), err
				}
			}
			if uA1 != nil {
				uA1()
			}
			uA0()
		}
		if !flagsUndefined {
			var err error
			flags, err = vm.toStringVal(args[1])
			if err != nil {
				return value.Undefined(), err
			}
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
		for pos := 0; pos < len(s); {
			r, sz := decodeWTF8Unit(s, pos)
			isFirst := pos == 0
			pos += sz
			if isFirst && ((r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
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

func makeUTCDateMsRaw(y, m, d, h, min, sec, ms float64) float64 {
	ym := y + math.Floor(m/12)
	mn := int(m - math.Floor(m/12)*12)
	if mn < 0 {
		mn += 12
	}
	dayFromYear := func(yr float64) float64 {
		return 365*(yr-1970) + math.Floor((yr-1969)/4) - math.Floor((yr-1901)/100) + math.Floor((yr-1601)/400)
	}
	var monthDays = [12]float64{0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334}
	day := dayFromYear(ym) + monthDays[mn]
	if mn >= 2 && dayFromYear(ym+1)-dayFromYear(ym) == 366 {
		day++
	}
	day += d - 1
	makeTime := ((h*3600000 + min*60000) + sec*1000) + ms
	return day*86400000 + makeTime
}

func formatJSYear(y int) string {
	if y < 0 {
		return fmt.Sprintf("-%04d", -y)
	}
	return fmt.Sprintf("%04d", y)
}

func formatToDateString(ms float64) string {
	if math.IsNaN(ms) || math.IsInf(ms, 0) || math.Abs(ms) > 8.64e15 {
		return "Invalid Date"
	}
	t := time.UnixMilli(int64(ms))
	return fmt.Sprintf("%s %s %02d %s %s",
		t.Format("Mon"), t.Format("Jan"), t.Day(), formatJSYear(t.Year()),
		t.Format("15:04:05 GMT-0700 (MST)"))
}

func parseJSISODate(s string, timeClip func(float64) float64) (float64, bool) {
	pos := 0
	parseDigits := func(n int) (int, bool) {
		if pos+n > len(s) {
			return 0, false
		}
		v := 0
		for i := 0; i < n; i++ {
			c := s[pos+i]
			if c < '0' || c > '9' {
				return 0, false
			}
			v = v*10 + int(c-'0')
		}
		pos += n
		return v, true
	}

	var year int
	if pos < len(s) && (s[pos] == '+' || s[pos] == '-') {
		neg := s[pos] == '-'
		pos++
		y, ok := parseDigits(6)
		if !ok {
			return 0, false
		}
		if neg && y == 0 {
			return math.NaN(), true
		}
		if neg {
			year = -y
		} else {
			year = y
		}
	} else {
		y, ok := parseDigits(4)
		if !ok {
			return 0, false
		}
		year = y
	}

	month, day := 1, 1
	if pos < len(s) && s[pos] == '-' {
		pos++
		m, ok := parseDigits(2)
		if !ok || m < 1 || m > 12 {
			return math.NaN(), true
		}
		month = m
		if pos < len(s) && s[pos] == '-' {
			pos++
			d, ok := parseDigits(2)
			if !ok || d < 1 || d > 31 {
				return math.NaN(), true
			}
			day = d
		}
	}

	hasTime := false
	hour, min, sec, ms := 0, 0, 0, 0
	if pos < len(s) && s[pos] == 'T' {
		hasTime = true
		pos++
		h, ok := parseDigits(2)
		if !ok || pos >= len(s) || s[pos] != ':' {
			return math.NaN(), true
		}
		pos++
		m, ok := parseDigits(2)
		if !ok {
			return math.NaN(), true
		}
		hour, min = h, m
		if pos < len(s) && s[pos] == ':' {
			pos++
			sc, ok := parseDigits(2)
			if !ok {
				return math.NaN(), true
			}
			sec = sc
			if pos < len(s) && s[pos] == '.' {
				pos++
				fDigits := 0
				mul := 100
				for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
					if mul > 0 {
						ms += int(s[pos]-'0') * mul
						mul /= 10
					}
					pos++
					fDigits++
				}
				if fDigits == 0 {
					return math.NaN(), true
				}
			}
		}
		if hour > 24 || min > 59 || sec > 59 || (hour == 24 && (min != 0 || sec != 0 || ms != 0)) {
			return math.NaN(), true
		}
	}

	hasZone := !hasTime
	tzOffsetMs := 0.0
	if pos < len(s) {
		switch s[pos] {
		case 'Z':
			pos++
			hasZone = true
			tzOffsetMs = 0
		case '+', '-':
			if !hasTime {
				return math.NaN(), true
			}
			sign := 1
			if s[pos] == '-' {
				sign = -1
			}
			pos++
			tzH, ok := parseDigits(2)
			if !ok || pos >= len(s) || s[pos] != ':' {
				return math.NaN(), true
			}
			pos++
			tzM, ok := parseDigits(2)
			if !ok || tzH > 23 || tzM > 59 {
				return math.NaN(), true
			}
			hasZone = true
			tzOffsetMs = float64(sign*(tzH*3600+tzM*60)) * 1000
		default:
			return 0, false
		}
	}
	if pos != len(s) {
		return 0, false
	}

	if hasZone {
		raw := makeUTCDateMsRaw(float64(year), float64(month-1), float64(day), float64(hour), float64(min), float64(sec), float64(ms)) - tzOffsetMs
		return timeClip(raw), true
	}
	if math.Abs(float64(year)) > 300000 {
		return math.NaN(), true
	}
	t := time.Date(year, time.Month(month), day, hour, min, sec, ms*1e6, time.Local)
	return timeClip(float64(t.UnixMilli())), true
}

func (vm *VM) dateToISOString(dateOff uint32) (string, error) {
	msVal, ok := vm.objectGetName(dateOff, slotDateMs)
	if !ok {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	f := msVal.AsFloat64()
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > 8.64e15 {
		return "", vm.throwNewError("RangeError", "Invalid time value")
	}
	ms := int64(f)
	t := time.UnixMilli(ms).UTC()
	y := t.Year()
	var yearStr string
	if y < 0 {
		yearStr = fmt.Sprintf("-%06d", -y)
	} else if y > 9999 {
		yearStr = fmt.Sprintf("+%06d", y)
	} else {
		yearStr = fmt.Sprintf("%04d", y)
	}
	return fmt.Sprintf("%s-%02d-%02dT%02d:%02d:%02d.%03dZ",
		yearStr, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond()/1e6), nil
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
		msVal, ok := vm.objectGetName(thisVal.RefOffset(), slotDateMs)
		s := "Invalid Date"
		if ok {
			s = formatToDateString(msVal.AsFloat64())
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
		if loc == time.UTC {
			return timeClip(makeUTCDateMsRaw(y, m, d, h, min, sec, ms))
		}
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
		return value.NumberOrInt32(float64(-offSec) / 60.0), nil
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
	dateFormatMethod("toDateString", func(t time.Time) string {
		return fmt.Sprintf("%s %s %02d %s", t.Format("Mon"), t.Format("Jan"), t.Day(), formatJSYear(t.Year()))
	})
	dateFormatMethod("toTimeString", func(t time.Time) string { return t.Format("15:04:05 GMT-0700 (MST)") })
	dateFormatMethod("toUTCString", func(t time.Time) string {
		u := t.UTC()
		return fmt.Sprintf("%s, %02d %s %s %02d:%02d:%02d GMT", u.Format("Mon"), u.Day(), u.Format("Jan"), formatJSYear(u.Year()), u.Hour(), u.Minute(), u.Second())
	})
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
		s = strings.TrimSpace(s)
		if s == "" {
			return math.NaN()
		}
		if ms, ok := parseJSISODate(s, timeClip); ok {
			return ms
		}
		// Strip optional parenthesized timezone description from toString() format.
		trimmed := s
		if idx := strings.LastIndexByte(trimmed, '('); idx > 0 && strings.HasSuffix(trimmed, ")") {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC1123,
			time.RFC1123Z,
			"Mon Jan 02 2006 15:04:05 GMT-0700",
			"Mon Jan _2 2006 15:04:05 GMT-0700",
			"Mon Jan 02 2006 15:04:05 GMT",
			"Mon, 02 Jan 2006 15:04:05 GMT-0700",
			"Mon Jan 02 2006",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, trimmed); err == nil {
				return timeClip(float64(t.UnixMilli()))
			}
		}
		return math.NaN()
	}
	ctorOff, err := vm.registerNativeCtor("Date", 7, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			off, err := vm.allocString(formatToDateString(float64(vm.nowFn().UnixMilli())))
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
	// Fast scan: if every byte is unescaped (or allowed reserved), return s with zero allocations.
	allSafe := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x80 || (!isURIUnescaped(b) && !(keepReserved && isURIReservedOrHash(b))) {
			allSafe = false
			break
		}
	}
	if allSafe {
		return s, true
	}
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
		for j := 0; j < width; j++ {
			c := s[i+j]
			sb.WriteByte('%')
			sb.WriteByte(hex[c>>4])
			sb.WriteByte(hex[c&0x0f])
		}
		i += width
	}
	return sb.String(), true
}

func decodeURIString(s string, keepReserved bool) (string, bool) {
	if strings.IndexByte(s, '%') < 0 {
		return s, true
	}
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
		if width != n || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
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
			argIsStr := false
			if len(args) > 0 {
				if args[0].IsString() {
					in = vm.arena.ReadString(args[0].RefOffset())
					argIsStr = true
				} else {
					var err error
					in, err = vm.toStringVal(args[0])
					if err != nil {
						return value.Undefined(), err
					}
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
			if argIsStr && out == in {
				return args[0], nil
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
	})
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
