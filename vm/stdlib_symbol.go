package vm

import (
	"math"
	"strings"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) thisSymbolValue(v value.Value, method string) (value.Value, error) {
	if v.IsSymbol() {
		return v, nil
	}
	if prim, ok := vm.unboxPrimitive(v); ok && prim.IsSymbol() {
		return prim, nil
	}
	return value.Undefined(), vm.throwNewError("TypeError", "Symbol.prototype."+method+" requires that 'this' be a Symbol")
}

func (vm *VM) symbolDescriptionString(symOff uint32) (string, bool) {
	if (vm.arena.CellFlagsOf(symOff) & arena.SymFlagHasDesc) == 0 {
		return "", false
	}
	descAtom := vm.arena.SymbolDesc(symOff)
	if descAtom == arena.NullOffset {
		return "", true
	}
	return vm.arena.ReadString(descAtom), true
}

func (vm *VM) symbolToString(symOff uint32) string {
	if desc, ok := vm.symbolDescriptionString(symOff); ok {
		return "Symbol(" + desc + ")"
	}
	return "Symbol()"
}

func (vm *VM) allocWellKnownSymbol(wkSlot uint32, desc string) (uint32, error) {
	descAtom, err := vm.internString(desc)
	if err != nil {
		return arena.NullOffset, err
	}
	symOff, err := vm.allocSymbol(descAtom, arena.SymFlagHasDesc)
	if err != nil {
		return arena.NullOffset, err
	}
	vm.setWellKnownVal(wkSlot, value.SymbolRef(symOff))
	return symOff, nil
}

func (vm *VM) initSymbolStdlib() error {
	// Allocate global symbol registry (null-prototype object) and well-known symbols first
	// so other stdlib initializers can attach [Symbol.iterator] / [Symbol.toStringTag].
	regOff, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSymbolRegistry, regOff)

	symIter, err := vm.allocWellKnownSymbol(wkSymIterator, "Symbol.iterator")
	if err != nil {
		return err
	}
	symAsyncIter, err := vm.allocWellKnownSymbol(wkSymAsyncIterator, "Symbol.asyncIterator")
	if err != nil {
		return err
	}
	symToStringTag, err := vm.allocWellKnownSymbol(wkSymToStringTag, "Symbol.toStringTag")
	if err != nil {
		return err
	}
	symToPrimitive, err := vm.allocWellKnownSymbol(wkSymToPrimitive, "Symbol.toPrimitive")
	if err != nil {
		return err
	}
	symHasInstance, err := vm.allocWellKnownSymbol(wkSymHasInstance, "Symbol.hasInstance")
	if err != nil {
		return err
	}
	symIsConcatSpreadable, err := vm.allocWellKnownSymbol(wkSymIsConcatSpreadable, "Symbol.isConcatSpreadable")
	if err != nil {
		return err
	}
	symSpecies, err := vm.allocWellKnownSymbol(wkSymSpecies, "Symbol.species")
	if err != nil {
		return err
	}
	symUnscopables, err := vm.allocWellKnownSymbol(wkSymUnscopables, "Symbol.unscopables")
	if err != nil {
		return err
	}
	symMatch, err := vm.allocWellKnownSymbol(wkSymMatch, "Symbol.match")
	if err != nil {
		return err
	}
	symMatchAll, err := vm.allocWellKnownSymbol(wkSymMatchAll, "Symbol.matchAll")
	if err != nil {
		return err
	}
	symReplace, err := vm.allocWellKnownSymbol(wkSymReplace, "Symbol.replace")
	if err != nil {
		return err
	}
	symSearch, err := vm.allocWellKnownSymbol(wkSymSearch, "Symbol.search")
	if err != nil {
		return err
	}
	symSplit, err := vm.allocWellKnownSymbol(wkSymSplit, "Symbol.split")
	if err != nil {
		return err
	}
	_ = symIter
	_ = symAsyncIter
	_ = symToStringTag
	_ = symToPrimitive
	_ = symHasInstance
	_ = symIsConcatSpreadable
	_ = symSpecies
	_ = symUnscopables
	_ = symMatch
	_ = symMatchAll
	_ = symReplace
	_ = symSearch
	_ = symSplit

	sp := vm.getWellKnown(wkSymbolProto)
	uSp := vm.pinOff(&sp)
	defer uSp()

	// Symbol.prototype.description (getter)
	descGetter, err := vm.registerNative("get description", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		symVal, err := vm.thisSymbolValue(thisVal, "description")
		if err != nil {
			return value.Undefined(), err
		}
		symOff := symVal.RefOffset()
		if (vm.arena.CellFlagsOf(symOff) & arena.SymFlagHasDesc) == 0 {
			return value.Undefined(), nil
		}
		descAtom := vm.arena.SymbolDesc(symOff)
		if descAtom == arena.NullOffset {
			return value.StringRef(vm.atoms.empty), nil
		}
		return value.StringRef(descAtom), nil
	})
	if err != nil {
		return err
	}
	accOff, err := vm.allocAccessor(descGetter, arena.NullOffset)
	if err != nil {
		return err
	}
	descKey, err := vm.internString("description")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(sp, descKey, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Symbol.prototype.toString()
	if err := vm.setMethod(sp, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		symVal, err := vm.thisSymbolValue(thisVal, "toString")
		if err != nil {
			return value.Undefined(), err
		}
		sOff, err := vm.allocString(vm.symbolToString(symVal.RefOffset()))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	// Symbol.prototype.valueOf()
	if err := vm.setMethod(sp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.thisSymbolValue(thisVal, "valueOf")
	}); err != nil {
		return err
	}

	// Symbol.prototype[Symbol.toPrimitive](hint)
	if toPrimFn, err := vm.registerNativeLen("[Symbol.toPrimitive]", 1, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.thisSymbolValue(thisVal, "[Symbol.toPrimitive]")
	}); err != nil {
		return err
	} else if err := vm.objectDefineProp(sp, vm.getWellKnown(wkSymToPrimitive), value.ObjectRef(toPrimFn), arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Symbol.prototype[Symbol.toStringTag] = "Symbol"
	symTagStr, err := vm.internString("Symbol")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(sp, vm.getWellKnown(wkSymToStringTag), value.StringRef(symTagStr), arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Symbol(description?)
	ctorOff, err := vm.registerNativeCtor("Symbol", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol is not a constructor")
		}
		if len(args) == 0 || args[0].IsUndefined() {
			symOff, err := vm.allocSymbol(arena.NullOffset, 0)
			if err != nil {
				return value.Undefined(), err
			}
			return value.SymbolRef(symOff), nil
		}
		descStr, err := vm.toStringVal(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		descAtom, err := vm.internString(descStr)
		if err != nil {
			return value.Undefined(), err
		}
		symOff, err := vm.allocSymbol(descAtom, arena.SymFlagHasDesc)
		if err != nil {
			return value.Undefined(), err
		}
		return value.SymbolRef(symOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkSymbolCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(sp), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(sp, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Well-known static properties on Symbol (non-writable, non-enumerable, non-configurable).
	wkSyms := []struct {
		name string
		slot uint32
	}{
		{"iterator", wkSymIterator},
		{"asyncIterator", wkSymAsyncIterator},
		{"toStringTag", wkSymToStringTag},
		{"toPrimitive", wkSymToPrimitive},
		{"hasInstance", wkSymHasInstance},
		{"isConcatSpreadable", wkSymIsConcatSpreadable},
		{"species", wkSymSpecies},
		{"unscopables", wkSymUnscopables},
		{"match", wkSymMatch},
		{"matchAll", wkSymMatchAll},
		{"replace", wkSymReplace},
		{"search", wkSymSearch},
		{"split", wkSymSplit},
	}
	for _, ws := range wkSyms {
		ka, err := vm.internString(ws.name)
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(ctorOff, ka, value.SymbolRef(vm.getWellKnown(ws.slot)), arena.PropFlagLive); err != nil {
			return err
		}
	}

	// Symbol.for(key)
	if err := vm.setMethodLen(ctorOff, "for", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var keyStr string
		if len(args) == 0 {
			keyStr = "undefined"
		} else {
			var err error
			keyStr, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		ka, err := vm.internString(keyStr)
		if err != nil {
			return value.Undefined(), err
		}
		reg := vm.getWellKnown(wkSymbolRegistry)
		if existing, ok := vm.arena.ObjectGet(reg, ka); ok && existing.IsSymbol() {
			return existing, nil
		}
		uKa := vm.pinOff(&ka)
		defer uKa()
		symOff, err := vm.allocSymbol(ka, arena.SymFlagHasDesc|arena.SymFlagRegistered)
		if err != nil {
			return value.Undefined(), err
		}
		symVal := value.SymbolRef(symOff)
		uSym := vm.pinVal(&symVal)
		defer uSym()
		reg = vm.getWellKnown(wkSymbolRegistry)
		if err := vm.objectSet(reg, ka, symVal); err != nil {
			return value.Undefined(), err
		}
		return symVal, nil
	}); err != nil {
		return err
	}

	// Symbol.keyFor(sym)
	if err := vm.setMethodLen(ctorOff, "keyFor", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsSymbol() {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol.keyFor requires a symbol argument")
		}
		symOff := args[0].RefOffset()
		if (vm.arena.CellFlagsOf(symOff) & arena.SymFlagRegistered) == 0 {
			return value.Undefined(), nil
		}
		descAtom := vm.arena.SymbolDesc(symOff)
		if descAtom == arena.NullOffset {
			return value.StringRef(vm.atoms.empty), nil
		}
		return value.StringRef(descAtom), nil
	}); err != nil {
		return err
	}

	return vm.defineGlobal("Symbol", value.ObjectRef(ctorOff))
}

// defineSpeciesGetter installs `[Symbol.species]` (`get [Symbol.species]() { return this; }`)
// on ctorOff per ES262 (enumerable: false, configurable: true).
func (vm *VM) defineSpeciesGetter(ctorOff uint32) error {
	symSpecies := vm.getWellKnown(wkSymSpecies)
	if symSpecies == arena.NullOffset {
		return nil
	}
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	uSym := vm.pinOff(&symSpecies)
	defer uSym()
	getter, err := vm.registerNativeLen("get [Symbol.species]", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return thisVal, nil
	})
	if err != nil {
		return err
	}
	uGet := vm.pinOff(&getter)
	defer uGet()
	accOff, err := vm.allocAccessor(getter, arena.NullOffset)
	if err != nil {
		return err
	}
	return vm.objectDefineProp(ctorOff, symSpecies, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
}

func (vm *VM) initIteratorStdlib() error {
	nextFnOff, err := vm.registerNative("next", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		val, done, err := vm.iterNext(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.makeIterResult(val, done)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkIterNextFn, nextFnOff)

	asyncNextFnOff, err := vm.registerNative("next", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.asyncIterNext(thisVal)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkAsyncIterNextFn, asyncNextFnOff)

	retFnOff, err := vm.registerNative("return", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.iterHelperReturn(thisVal)
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkIterReturnFn, retFnOff)

	ip := vm.getWellKnown(wkIteratorProto)
	uIP := vm.pinOff(&ip)
	defer uIP()

	aip := vm.getWellKnown(wkAsyncIteratorProto)
	uAIP := vm.pinOff(&aip)
	defer uAIP()

	selfIterFnOff, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return thisVal, nil
	})
	if err != nil {
		return err
	}
	uSelf := vm.pinOff(&selfIterFnOff)
	if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
		if err := vm.objectDefineProp(ip, symIter, value.ObjectRef(selfIterFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uSelf()
			return err
		}
	}
	uSelf()

	selfAsyncIterFnOff, err := vm.registerNative("[Symbol.asyncIterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return thisVal, nil
	})
	if err != nil {
		return err
	}
	uASelf := vm.pinOff(&selfAsyncIterFnOff)
	if symAsyncIter := vm.getWellKnown(wkSymAsyncIterator); symAsyncIter != arena.NullOffset {
		if err := vm.objectDefineProp(aip, symAsyncIter, value.ObjectRef(selfAsyncIterFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uASelf()
			return err
		}
	}
	uASelf()

	if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		tagGetOff, err := vm.registerNativeLen("get [Symbol.toStringTag]", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
			sOff, err := vm.internString("Iterator")
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		})
		if err != nil {
			uTag()
			return err
		}
		uGet := vm.pinOff(&tagGetOff)
		tagSetOff, err := vm.registerNativeLen("set [Symbol.toStringTag]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			var v value.Value = value.Undefined()
			if len(args) > 0 {
				v = args[0]
			}
			err := vm.setterThatIgnoresPrototypeProperties(thisVal, vm.getWellKnown(wkIteratorProto), vm.getWellKnown(wkSymToStringTag), v, "[Symbol.toStringTag]")
			return value.Undefined(), err
		})
		if err != nil {
			uGet()
			uTag()
			return err
		}
		uSet := vm.pinOff(&tagSetOff)
		accOff, err := vm.allocAccessor(tagGetOff, tagSetOff)
		uSet()
		uGet()
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(ip, tagSym, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	initConcreteIterProto := func(protoWK, nextWK uint32, tag string, matchKind func(int32) bool) error {
		p := vm.getWellKnown(protoWK)
		uP := vm.pinOff(&p)
		defer uP()
		if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
			uTag := vm.pinOff(&tagSym)
			sOff, err := vm.internString(tag)
			if err != nil {
				uTag()
				return err
			}
			err = vm.objectDefineProp(p, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
			uTag()
			if err != nil {
				return err
			}
		}
		nextOff, err := vm.registerNativeLen("next", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() || vm.arena.CellKindOf(thisVal.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagIter) == 0 {
				return value.Undefined(), vm.throwNewError("TypeError", "Method "+tag+".prototype.next called on incompatible receiver")
			}
			kv, ok := vm.objectGetName(thisVal.RefOffset(), slotIterKind)
			if !ok || !matchKind(kv.AsInt32()) {
				return value.Undefined(), vm.throwNewError("TypeError", "Method "+tag+".prototype.next called on incompatible receiver")
			}
			val, done, err := vm.iterNext(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(val, done)
		})
		if err != nil {
			return err
		}
		vm.setWellKnown(nextWK, nextOff)
		uN := vm.pinOff(&nextOff)
		defer uN()
		nextAtom, err := vm.internString("next")
		if err != nil {
			return err
		}
		return vm.objectDefineProp(p, nextAtom, value.ObjectRef(nextOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
	}

	if err := initConcreteIterProto(wkArrayIteratorProto, wkArrayIterNextFn, "Array Iterator", func(k int32) bool {
		switch k {
		case iterKindArray, iterKindArrayLike, iterKindArrayKeys, iterKindArrayEntries,
			iterKindTypedArray, iterKindTypedArrayKeys, iterKindTypedArrayEntries:
			return true
		}
		return false
	}); err != nil {
		return err
	}
	if err := initConcreteIterProto(wkStringIteratorProto, wkStringIterNextFn, "String Iterator", func(k int32) bool {
		return k == iterKindString
	}); err != nil {
		return err
	}
	if err := initConcreteIterProto(wkMapIteratorProto, wkMapIterNextFn, "Map Iterator", func(k int32) bool {
		return k == iterKindMapEntries || k == iterKindMapKeys || k == iterKindMapValues
	}); err != nil {
		return err
	}
	if err := initConcreteIterProto(wkSetIteratorProto, wkSetIterNextFn, "Set Iterator", func(k int32) bool {
		return k == iterKindSetValues || k == iterKindSetEntries
	}); err != nil {
		return err
	}

	// %RegExpStringIteratorPrototype%
	{
		reIterProto := vm.getWellKnown(wkRegExpStringIteratorProto)
		uReIP := vm.pinOff(&reIterProto)
		if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
			uTag := vm.pinOff(&tagSym)
			sOff, err := vm.internString("RegExp String Iterator")
			if err != nil {
				uTag()
				uReIP()
				return err
			}
			err = vm.objectDefineProp(reIterProto, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
			uTag()
			if err != nil {
				uReIP()
				return err
			}
		}
		err := vm.setMethodLen(reIterProto, "next", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !thisVal.IsObject() || vm.arena.CellKindOf(thisVal.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagIter) == 0 {
				return value.Undefined(), vm.throwNewError("TypeError", "Method %RegExpStringIteratorPrototype%.next called on incompatible receiver")
			}
			kv, ok := vm.objectGetName(thisVal.RefOffset(), slotIterKind)
			if !ok || (kv.AsInt32() != iterKindRegExpMatchAll && kv.AsInt32() != iterKindMatchAll) {
				return value.Undefined(), vm.throwNewError("TypeError", "Method %RegExpStringIteratorPrototype%.next called on incompatible receiver")
			}
			val, done, err := vm.iterNext(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(val, done)
		})
		uReIP()
		if err != nil {
			return err
		}
	}

	// %IteratorHelperPrototype%
	{
		ihp := vm.getWellKnown(wkIteratorHelperProto)
		uIHP := vm.pinOff(&ihp)
		if tagSym := vm.getWellKnown(wkSymToStringTag); tagSym != arena.NullOffset {
			uTag := vm.pinOff(&tagSym)
			sOff, err := vm.internString("Iterator Helper")
			if err != nil {
				uTag()
				uIHP()
				return err
			}
			err = vm.objectDefineProp(ihp, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
			uTag()
			if err != nil {
				uIHP()
				return err
			}
		}
		nextAtom, err := vm.internString("next")
		if err != nil {
			uIHP()
			return err
		}
		if err := vm.objectDefineProp(ihp, nextAtom, value.ObjectRef(vm.getWellKnown(wkIterNextFn)), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uIHP()
			return err
		}
		retAtom, err := vm.internString("return")
		if err != nil {
			uIHP()
			return err
		}
		err = vm.objectDefineProp(ihp, retAtom, value.ObjectRef(vm.getWellKnown(wkIterReturnFn)), arena.PropFlagWritable|arena.PropFlagConfigurable)
		uIHP()
		if err != nil {
			return err
		}
	}

	// %WrapForValidIteratorPrototype%
	{
		wp := vm.getWellKnown(wkWrapForValidIteratorProto)
		uWP := vm.pinOff(&wp)
		requireWrapIter := func(vm *VM, thisVal value.Value, method string) (value.Value, value.Value, error) {
			if !thisVal.IsObject() || vm.arena.CellKindOf(thisVal.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(thisVal.RefOffset())&objFlagIter) == 0 {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Method %WrapForValidIteratorPrototype%."+method+" called on incompatible receiver")
			}
			kv, ok := vm.objectGetName(thisVal.RefOffset(), slotIterKind)
			if !ok || kv.AsInt32() != iterKindWrap {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Method %WrapForValidIteratorPrototype%."+method+" called on incompatible receiver")
			}
			target, _ := vm.objectGetName(thisVal.RefOffset(), slotIterTarget)
			nextFn, _ := vm.objectGetName(thisVal.RefOffset(), slotIterExtra)
			return target, nextFn, nil
		}
		wrapNextOff, err := vm.registerNativeLen("next", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			target, nextFn, err := requireWrapIter(vm, thisVal, "next")
			if err != nil {
				return value.Undefined(), err
			}
			uT := vm.pinVal(&target)
			defer uT()
			uN := vm.pinVal(&nextFn)
			defer uN()
			return vm.callValue(nextFn, target, nil)
		})
		if err != nil {
			uWP()
			return err
		}
		vm.setWellKnown(wkWrapIterNextFn, wrapNextOff)
		uWN := vm.pinOff(&wrapNextOff)
		nextAtom, err := vm.internString("next")
		if err != nil {
			uWN()
			uWP()
			return err
		}
		if err := vm.objectDefineProp(wp, nextAtom, value.ObjectRef(wrapNextOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uWN()
			uWP()
			return err
		}
		uWN()
		err = vm.setMethodLen(wp, "return", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			target, _, err := requireWrapIter(vm, thisVal, "return")
			if err != nil {
				return value.Undefined(), err
			}
			if !target.IsObject() {
				return vm.makeIterResult(value.Undefined(), true)
			}
			uT := vm.pinVal(&target)
			defer uT()
			retFn, err := vm.getProp(target, "return")
			if err != nil {
				return value.Undefined(), err
			}
			if retFn.IsUndefined() || retFn.IsNull() {
				return vm.makeIterResult(value.Undefined(), true)
			}
			if !vm.isCallable(retFn) {
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator .return is not a function")
			}
			return vm.callValue(retFn, target, nil)
		})
		uWP()
		if err != nil {
			return err
		}
	}

	requireIterObj := func(vm *VM, v value.Value, method string) error {
		if !v.IsObject() {
			return vm.throwNewError("TypeError", "Iterator.prototype."+method+" called on non-object")
		}
		return nil
	}

	toIterLimit := func(vm *VM, args []value.Value, method string) (float64, error) {
		if len(args) == 0 {
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit must not be NaN or negative")
		}
		f, err := vm.toNumberVal(args[0])
		if err != nil {
			return 0, err
		}
		if math.IsNaN(f) || f < 0 {
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit must not be NaN or negative")
		}
		if math.IsInf(f, 1) {
			return f, nil
		}
		return math.Trunc(f), nil
	}

	if err := vm.setMethodLen(ip, "map", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "map"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.map requires a callable mapper")
		}
		mapper := args[0]
		uMap := vm.pinVal(&mapper)
		defer uMap()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		itObj, err := vm.newIteratorObject(iterKindIterMap, thisVal, 0, mapper)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "filter", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "filter"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.filter requires a callable predicate")
		}
		pred := args[0]
		uPred := vm.pinVal(&pred)
		defer uPred()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		itObj, err := vm.newIteratorObject(iterKindIterFilter, thisVal, 0, pred)
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "take", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "take"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		lim, err := toIterLimit(vm, args, "take")
		if err != nil {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), err
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		itObj, err := vm.newIteratorObject(iterKindIterTake, thisVal, 0, value.Number(lim))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "drop", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "drop"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		lim, err := toIterLimit(vm, args, "drop")
		if err != nil {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), err
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		itObj, err := vm.newIteratorObject(iterKindIterDrop, thisVal, 0, value.Number(lim))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "flatMap", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "flatMap"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.flatMap requires a callable mapper")
		}
		mapper := args[0]
		uMap := vm.pinVal(&mapper)
		defer uMap()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		stateOff, err := vm.allocArray(3)
		if err != nil {
			return value.Undefined(), err
		}
		uS := vm.pinOff(&stateOff)
		defer uS()
		_ = vm.arraySet(stateOff, 0, mapper)
		_ = vm.arraySet(stateOff, 1, value.Undefined())
		_ = vm.arraySet(stateOff, 2, value.Undefined())
		itObj, err := vm.newIteratorObject(iterKindIterFlatMap, thisVal, 0, value.ObjectRef(stateOff))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "toArray", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "toArray"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		arrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "forEach"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.forEach requires a callable fn")
		}
		fn := args[0]
		uFn := vm.pinVal(&fn)
		defer uFn()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		var cnt int32
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if _, err := vm.callValue(fn, value.Undefined(), []value.Value{v, value.Int32(cnt)}); err != nil {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), err
			}
			cnt++
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "reduce", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "reduce"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.reduce requires a callable reducer")
		}
		fn := args[0]
		uFn := vm.pinVal(&fn)
		defer uFn()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		var acc value.Value
		var cnt int32
		if len(args) >= 2 {
			acc = args[1]
		} else {
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				return value.Undefined(), vm.throwNewError("TypeError", "Reduce of empty iterator with no initial value")
			}
			acc = v
			cnt = 1
		}
		uAcc := vm.pinVal(&acc)
		defer uAcc()
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			acc, err = vm.callValue(fn, value.Undefined(), []value.Value{acc, v, value.Int32(cnt)})
			if err != nil {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), err
			}
			cnt++
		}
		return acc, nil
	}); err != nil {
		return err
	}

	iterPredLoop := func(vm *VM, thisVal value.Value, args []value.Value, method string, mode int) (value.Value, error) {
		// mode: 0 = some, 1 = every, 2 = find
		if err := requireIterObj(vm, thisVal, method); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		if len(args) == 0 || !vm.isCallable(args[0]) {
			vm.iterCloseBestEffort(thisVal)
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype."+method+" requires a callable predicate")
		}
		pred := args[0]
		uPred := vm.pinVal(&pred)
		defer uPred()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		var cnt int32
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			uV := vm.pinVal(&v)
			res, err := vm.callValue(pred, value.Undefined(), []value.Value{v, value.Int32(cnt)})
			if err != nil {
				uV()
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), err
			}
			ok := vm.isTruthy(res)
			if mode == 0 && ok {
				uV()
				if closeErr := vm.iteratorCloseNormal(thisVal); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(true), nil
			}
			if mode == 1 && !ok {
				uV()
				if closeErr := vm.iteratorCloseNormal(thisVal); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(false), nil
			}
			if mode == 2 && ok {
				uV()
				if closeErr := vm.iteratorCloseNormal(thisVal); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return v, nil
			}
			uV()
			cnt++
		}
		if mode == 1 {
			return value.Bool(true), nil
		}
		if mode == 2 {
			return value.Undefined(), nil
		}
		return value.Bool(false), nil
	}

	if err := vm.setMethodLen(ip, "some", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return iterPredLoop(vm, thisVal, args, "some", 0)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ip, "every", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return iterPredLoop(vm, thisVal, args, "every", 1)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ip, "find", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return iterPredLoop(vm, thisVal, args, "find", 2)
	}); err != nil {
		return err
	}

	validateChunkWinSize := func(vm *VM, thisVal value.Value, args []value.Value, method string) (float64, error) {
		var szVal value.Value = value.Undefined()
		if len(args) > 0 {
			szVal = args[0]
		}
		if !szVal.IsNumber() {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("TypeError", "Iterator.prototype."+method+" size must be an integral number")
		}
		f := szVal.AsFloat64()
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("TypeError", "Iterator.prototype."+method+" size must be an integral number")
		}
		if f < 1 || f > 4294967295 {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" size must be between 1 and 2**32 - 1")
		}
		return f, nil
	}

	if err := vm.setMethodLen(ip, "chunks", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "chunks"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		sz, err := validateChunkWinSize(vm, thisVal, args, "chunks")
		if err != nil {
			return value.Undefined(), err
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		itObj, err := vm.newIteratorObject(iterKindIterChunks, thisVal, 0, value.Number(sz))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "windows", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "windows"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		sz, err := validateChunkWinSize(vm, thisVal, args, "windows")
		if err != nil {
			return value.Undefined(), err
		}
		allowPartial := false
		if len(args) > 1 && !args[1].IsUndefined() {
			if !args[1].IsString() {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.windows undersized must be 'only-full' or 'allow-partial'")
			}
			mode := vm.arena.ReadString(args[1].RefOffset())
			switch mode {
			case "only-full":
				allowPartial = false
			case "allow-partial":
				allowPartial = true
			default:
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.windows undersized must be 'only-full' or 'allow-partial'")
			}
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		stateOff, err := vm.allocArray(3)
		if err != nil {
			return value.Undefined(), err
		}
		uState := vm.pinOff(&stateOff)
		defer uState()
		bufOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		_ = vm.arraySet(stateOff, 0, value.Number(sz))
		_ = vm.arraySet(stateOff, 1, value.Bool(allowPartial))
		_ = vm.arraySet(stateOff, 2, value.ObjectRef(bufOff))
		itObj, err := vm.newIteratorObject(iterKindIterWindows, thisVal, 0, value.ObjectRef(stateOff))
		if err != nil {
			return value.Undefined(), err
		}
		uObj := vm.pinVal(&itObj)
		defer uObj()
		if err := vm.objectSetName(itObj.RefOffset(), slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
		return itObj, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "join", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "join"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			var err error
			sep, err = vm.toStringVal(args[0])
			if err != nil {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), err
			}
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		var sb strings.Builder
		first := true
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				break
			}
			if first {
				first = false
			} else {
				sb.WriteString(sep)
			}
			if !v.IsUndefined() && !v.IsNull() {
				uV := vm.pinVal(&v)
				s, err := vm.toStringVal(v)
				uV()
				if err != nil {
					vm.iterCloseBestEffort(thisVal)
					return value.Undefined(), err
				}
				sb.WriteString(s)
			}
		}
		off, err := vm.allocString(sb.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	ctorOff, err := vm.registerNativeCtor("Iterator", 0, func(vm *VM, thisVal value.Value, _ []value.Value, isNew bool) (value.Value, error) {
		if !isNew || (thisVal.IsObject() && thisVal.RefOffset() == vm.getWellKnown(wkIteratorCtor)) {
			return value.Undefined(), vm.throwNewError("TypeError", "Abstract class Iterator not directly constructable")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkIteratorProto))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkIteratorCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(ip), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(ip, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Iterator.from(O)
	if err := vm.setMethodLen(ctorOff, "from", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || (!args[0].IsObject() && !args[0].IsString()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.from requires an object or string")
		}
		o := args[0]
		uO := vm.pinVal(&o)
		defer uO()

		var iterator value.Value
		hasMethod := false
		if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
			m, err := vm.getPropertyAtom(o, symIter)
			if err != nil {
				return value.Undefined(), err
			}
			if !m.IsUndefined() && !m.IsNull() {
				if !vm.isCallable(m) {
					return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
				}
				res, err := vm.callValue(m, o, nil)
				if err != nil {
					return value.Undefined(), err
				}
				if !res.IsObject() {
					return value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
				}
				iterator = res
				hasMethod = true
			}
		}
		if !hasMethod {
			if !o.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Value is not an iterator")
			}
			iterator = o
		}
		uIt := vm.pinVal(&iterator)
		defer uIt()

		// ES262 GetIteratorDirect(iterator): eagerly fetch .next once.
		nextMethod, err := vm.getProp(iterator, "next")
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextMethod)
		defer uNext()

		// ES262 Iterator.from step 2: OrdinaryHasInstance(%Iterator%, iterator).
		hasInst, err := vm.ordinaryHasInstance(value.ObjectRef(vm.getWellKnown(wkIteratorCtor)), iterator)
		if err != nil {
			return value.Undefined(), err
		}
		if hasInst {
			return iterator, nil
		}
		return vm.newIteratorObject(iterKindWrap, iterator, 0, nextMethod)
	}); err != nil {
		return err
	}

	// Iterator.concat(...items)
	if err := vm.setMethodLen(ctorOff, "concat", 0, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		symIter := vm.getWellKnown(wkSymIterator)
		uSym := vm.pinOff(&symIter)
		defer uSym()

		va, err := vm.allocValueArray(uint32(len(args) * 2))
		if err != nil {
			return value.Undefined(), err
		}
		uVA := vm.pinOff(&va)
		defer uVA()

		for i, item := range args {
			if !item.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.concat requires object arguments")
			}
			method, err := vm.getPropertyAtom(item, symIter)
			if err != nil {
				return value.Undefined(), err
			}
			if method.IsUndefined() || method.IsNull() {
				return value.Undefined(), vm.throwNewError("TypeError", "Argument is not iterable")
			}
			if !vm.isCallable(method) {
				return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
			}
			vm.arena.ValueArraySet(va, uint32(i*2), item)
			vm.arena.ValueArraySet(va, uint32(i*2+1), method)
		}

		stateArr, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uState := vm.pinOff(&stateArr)
		defer uState()
		_ = vm.arraySet(stateArr, 0, value.Int32(0))
		_ = vm.arraySet(stateArr, 1, value.InternalRef(va))
		_ = vm.arraySet(stateArr, 2, value.Undefined())
		_ = vm.arraySet(stateArr, 3, value.Undefined())
		return vm.newIteratorObject(iterKindConcat, value.Undefined(), 0, value.ObjectRef(stateArr))
	}); err != nil {
		return err
	}

	g := vm.arena.GetRoot(arena.RootGlobalObject)
	nameAtom, err := vm.internString("Iterator")
	if err != nil {
		return err
	}
	return vm.objectDefineProp(g, nameAtom, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
}

func (vm *VM) initBuiltinIterators() error {
	symIter := vm.getWellKnown(wkSymIterator)
	uSym := vm.pinOff(&symIter)
	defer uSym()

	// Array.prototype[Symbol.iterator] === Array.prototype.values
	arrProto := vm.arena.GetRoot(arena.RootArrayProto)
	if valsFn, ok := vm.objectGetName(arrProto, "values"); ok {
		if valsFn.IsObject() {
			vm.setWellKnown(wkArrayValuesFn, valsFn.RefOffset())
		}
		if err := vm.objectDefineProp(arrProto, symIter, valsFn, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	// String.prototype[Symbol.iterator]
	strIterFn, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "String.prototype[Symbol.iterator] called on null or undefined")
		}
		s, err := vm.toStringVal(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		sOff, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindString, value.StringRef(sOff), 0, value.Undefined())
	})
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootStringProto), symIter, value.ObjectRef(strIterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Map.prototype[Symbol.iterator] === Map.prototype.entries
	mapProto := vm.getWellKnown(wkMapProto)
	if entriesFn, ok := vm.objectGetName(mapProto, "entries"); ok {
		if err := vm.objectDefineProp(mapProto, symIter, entriesFn, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	// Set.prototype[Symbol.iterator] === Set.prototype.values
	setProto := vm.getWellKnown(wkSetProto)
	if valsFn, ok := vm.objectGetName(setProto, "values"); ok {
		if err := vm.objectDefineProp(setProto, symIter, valsFn, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	return nil
}
