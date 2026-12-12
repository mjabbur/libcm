package vm

import (
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/mjabbur/libcm/arena"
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
	return vm.initConsoleStdlib()
}

// ---- Error Hierarchy ----

func (vm *VM) initErrorStdlib() error {
	ep := vm.arena.GetRoot(arena.RootErrorProto)
	_ = vm.setMethod(ep, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		off, err := vm.allocString(vm.toStringNoAlloc(thisVal))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	})

	registerErrCtor := func(name string, proto uint32, wkCtor uint32) error {
		ctorOff, err := vm.registerNative(name, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			msg := ""
			if len(args) > 0 && !args[0].IsUndefined() {
				msg = vm.toStringNoAlloc(args[0])
			}
			return vm.newErrorObject(name, msg)
		})
		if err != nil {
			return err
		}
		vm.setWellKnown(wkCtor, ctorOff)
		u := vm.pinOff(&ctorOff)
		defer u()
		if err := vm.objectSetName(ctorOff, "prototype", value.ObjectRef(proto)); err != nil {
			return err
		}
		g := vm.arena.GetRoot(arena.RootGlobalObject)
		return vm.objectSetName(g, name, value.ObjectRef(ctorOff))
	}

	if err := registerErrCtor("Error", vm.arena.GetRoot(arena.RootErrorProto), wkErrorCtor); err != nil {
		return err
	}
	if err := registerErrCtor("TypeError", vm.getWellKnown(wkTypeErrorProto), wkTypeErrorCtor); err != nil {
		return err
	}
	if err := registerErrCtor("RangeError", vm.getWellKnown(wkRangeErrorProto), wkRangeErrorCtor); err != nil {
		return err
	}
	if err := registerErrCtor("SyntaxError", vm.getWellKnown(wkSyntaxErrorProto), wkSyntaxErrorCtor); err != nil {
		return err
	}
	if err := registerErrCtor("ReferenceError", vm.getWellKnown(wkReferenceErrorProto), wkReferenceErrorCtor); err != nil {
		return err
	}

	// AggregateError(errors, message?)
	aggProto := vm.getWellKnown(wkAggregateErrorProto)
	uAggProto := vm.pinOff(&aggProto)
	nameOff, err := vm.internString("AggregateError")
	if err != nil {
		uAggProto()
		return err
	}
	if err := vm.objectSetName(aggProto, "name", value.StringRef(nameOff)); err != nil {
		uAggProto()
		return err
	}
	uAggProto()
	aggCtor, err := vm.registerNative("AggregateError", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		arrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		if len(args) > 0 && !args[0].IsUndefined() {
			iterArg := args[0]
			uIterArg := vm.pinVal(&iterArg)
			itVal, err := vm.createIterator(iterArg)
			uIterArg()
			if err != nil {
				return value.Undefined(), err
			}
			uIt := vm.pinVal(&itVal)
			var idx uint32
			for {
				v, done, err := vm.iterNext(itVal)
				if err != nil {
					uIt()
					return value.Undefined(), err
				}
				if done {
					break
				}
				if err := vm.arraySet(arrOff, idx, v); err != nil {
					uIt()
					return value.Undefined(), err
				}
				idx++
			}
			uIt()
		}
		msg := ""
		if len(args) > 1 && !args[1].IsUndefined() {
			msg = vm.toStringNoAlloc(args[1])
		}
		return vm.newAggregateErrorObject(arrOff, msg)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkAggregateErrorCtor, aggCtor)
	uAgg := vm.pinOff(&aggCtor)
	defer uAgg()
	if err := vm.objectSetName(aggCtor, "prototype", value.ObjectRef(vm.getWellKnown(wkAggregateErrorProto))); err != nil {
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "AggregateError", value.ObjectRef(aggCtor))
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
	_ = vm.setMethod(mp, "get", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(mp, "set", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(mp, "has", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(mp, "delete", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(mp, "forEach", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	ctorOff, err := vm.registerNative("Map", func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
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
	_ = vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkMapProto)))
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "Map", value.ObjectRef(ctorOff))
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

func (vm *VM) setAddEntry(setVal *value.Value, val value.Value) error {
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

func (vm *VM) initSetStdlib() error {
	sp := vm.getWellKnown(wkSetProto)
	_ = vm.setMethod(sp, "add", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(sp, "has", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(sp, "delete", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.setMethod(sp, "forEach", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	ctorOff, err := vm.registerNative("Set", func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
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
	_ = vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkSetProto)))
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "Set", value.ObjectRef(ctorOff))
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
		case 'g', 'u', 'y':
			// Handled at VM layer or default UTF-8 in Go RE2.
		default:
			return nil, vm.throwNewError("SyntaxError", "Invalid regular expression flag: "+string(r))
		}
	}

	cacheKey := flags + "\x00" + pattern
	if re, ok := vm.regexCache[cacheKey]; ok {
		return re, nil
	}

	goPat := pattern
	if goFlags.Len() > 0 {
		goPat = "(?" + goFlags.String() + ")" + pattern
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
	if err := vm.objectSetName(objOff, "lastIndex", value.Int32(0)); err != nil {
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

func (vm *VM) initRegExpStdlib() error {
	rp := vm.getWellKnown(wkRegExpProto)
	_ = vm.setMethod(rp, "test", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagRegExp) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.test called on non-RegExp")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		re, flags, err := vm.getCompiledRegExp(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		input := "undefined"
		if len(args) > 0 {
			input = vm.toStringNoAlloc(args[0])
		}
		isGlobal := strings.Contains(flags, "g")
		isSticky := strings.Contains(flags, "y")
		useLastIndex := isGlobal || isSticky
		startU16 := 0
		if useLastIndex {
			if li, ok := vm.arena.ObjectGet(thisVal.RefOffset(), vm.atoms.lastIndex); ok {
				startU16 = int(vm.toInt32(li))
				if startU16 < 0 {
					startU16 = 0
				}
			}
		}
		startByte, ok := utf16ToByteOffset(input, startU16)
		if !ok {
			if useLastIndex {
				_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(0))
			}
			return value.Bool(false), nil
		}
		loc := re.FindStringIndex(input[startByte:])
		if loc == nil || (isSticky && loc[0] != 0) {
			if useLastIndex {
				_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(0))
			}
			return value.Bool(false), nil
		}
		if useLastIndex {
			endU16 := byteOffsetToUTF16(input, startByte+loc[1])
			_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(int32(endU16)))
		}
		return value.Bool(true), nil
	})

	_ = vm.setMethod(rp, "exec", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsObject() || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagRegExp) == 0 {
			return value.Undefined(), vm.throwNewError("TypeError", "RegExp.prototype.exec called on non-RegExp")
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		re, flags, err := vm.getCompiledRegExp(thisVal.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		input := "undefined"
		if len(args) > 0 {
			input = vm.toStringNoAlloc(args[0])
		}
		isGlobal := strings.Contains(flags, "g")
		isSticky := strings.Contains(flags, "y")
		useLastIndex := isGlobal || isSticky
		startU16 := 0
		if useLastIndex {
			if li, ok := vm.arena.ObjectGet(thisVal.RefOffset(), vm.atoms.lastIndex); ok {
				startU16 = int(vm.toInt32(li))
				if startU16 < 0 {
					startU16 = 0
				}
			}
		}
		startByte, ok := utf16ToByteOffset(input, startU16)
		if !ok {
			if useLastIndex {
				_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(0))
			}
			return value.Null(), nil
		}
		loc := re.FindStringSubmatchIndex(input[startByte:])
		if loc == nil || (isSticky && loc[0] != 0) {
			if useLastIndex {
				_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(0))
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
			_ = vm.objectSet(thisVal.RefOffset(), vm.atoms.lastIndex, value.Int32(int32(endU16)))
		}
		return vm.buildMatchArray(input, loc)
	})

	ctorOff, err := vm.registerNative("RegExp", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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
	_ = vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkRegExpProto)))
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "RegExp", value.ObjectRef(ctorOff))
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

	ctorOff, err := vm.registerNative("Date", func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var ms float64
		if len(args) == 0 {
			ms = float64(vm.nowFn().UnixMilli())
		} else if args[0].IsString() {
			s := vm.arena.ReadString(args[0].RefOffset())
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				ms = math.NaN()
			} else {
				ms = float64(t.UnixMilli())
			}
		} else {
			ms = vm.toNumber(args[0])
		}
		if !isNew {
			t := time.UnixMilli(int64(ms)).UTC()
			off, err := vm.allocString(t.Format(time.RFC3339))
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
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
	_ = vm.objectSetName(ctorOff, "prototype", value.ObjectRef(vm.getWellKnown(wkDateProto)))
	_ = vm.setMethod(ctorOff, "now", func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Number(float64(vm.nowFn().UnixMilli())), nil
	})
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "Date", value.ObjectRef(ctorOff))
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
