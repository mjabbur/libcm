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

// Install the immutable well-known property on the intrinsic. There is no
// separate VM field or snapshot root: the constructor keeps the symbol alive.
func (vm *VM) initDecoratorMetadataSymbol() error {
	key, err := vm.internString("metadata")
	if err != nil {
		return err
	}
	defer vm.pinOff(&key)()
	desc, err := vm.internString("Symbol.metadata")
	if err != nil {
		return err
	}
	sym, err := vm.allocSymbol(desc, arena.SymFlagHasDesc)
	if err != nil {
		return err
	}
	return vm.objectDefineProp(vm.getWellKnown(wkSymbolCtor), key, value.SymbolRef(sym), arena.PropFlagLive)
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
	if _, err := vm.allocWellKnownSymbol(wkSymDispose, "Symbol.dispose"); err != nil {
		return err
	}
	if _, err := vm.allocWellKnownSymbol(wkSymAsyncDispose, "Symbol.asyncDispose"); err != nil {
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
	uAcc := vm.pinOff(&accOff)
	defer uAcc()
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
		{"dispose", wkSymDispose},
		{"asyncDispose", wkSymAsyncDispose},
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
	// Promise registers vm.promiseSpeciesNativeID = nativeCount()-1 immediately after
	// calling defineSpeciesGetter, so Promise must allocate its own native getter.
	pVal, hasProto := vm.arena.ObjectGet(ctorOff, vm.atoms.prototype)
	isPromise := hasProto && pVal.IsObject() && pVal.RefOffset() == vm.getWellKnown(wkPromiseProto)
	if !isPromise {
		if arrCtor := vm.getWellKnown(wkArrayCtor); arrCtor != arena.NullOffset && arrCtor != ctorOff {
			if accVal, fl, ok := vm.arena.ObjectGetEntry(arrCtor, symSpecies); ok && (fl&arena.PropFlagAccessor) != 0 {
				return vm.objectDefineProp(ctorOff, symSpecies, accVal, arena.PropFlagAccessor|arena.PropFlagConfigurable)
			}
		}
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

	if err := vm.initIteratorDisposal(); err != nil {
		return err
	}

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
		if err := vm.setMethodLen(ihp, "next", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return vm.iterHelperProtoNext(thisVal)
		}); err != nil {
			uIHP()
			return err
		}
		if err := vm.setMethodLen(ihp, "return", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return vm.iterHelperProtoReturn(thisVal)
		}); err != nil {
			uIHP()
			return err
		}
		uIHP()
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

	toIterLimit := func(vm *VM, thisVal value.Value, args []value.Value, method string) (float64, error) {
		var arg value.Value = value.Undefined()
		if len(args) > 0 {
			arg = args[0]
		}
		f, err := vm.toNumberVal(arg)
		if err != nil {
			if !isFatalVMError(err) {
				vm.iterCloseBestEffort(thisVal)
			}
			return 0, err
		}
		if math.IsNaN(f) {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit must not be NaN")
		}
		if !math.IsInf(f, 0) && f > 9007199254740991 {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit exceeds MAX_SAFE_INTEGER")
		}
		if math.IsInf(f, 1) {
			return f, nil
		}
		if math.IsInf(f, -1) {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit must not be negative")
		}
		intLim := math.Trunc(f)
		if intLim < 0 {
			vm.iterCloseBestEffort(thisVal)
			return 0, vm.throwNewError("RangeError", "Iterator.prototype."+method+" limit must not be negative")
		}
		if intLim == 0 {
			return 0, nil
		}
		return intLim, nil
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
		return vm.newIteratorHelperObject(iterKindIterMap, thisVal, 0, mapper, nextFn)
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
		return vm.newIteratorHelperObject(iterKindIterFilter, thisVal, 0, pred, nextFn)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "take", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "take"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		lim, err := toIterLimit(vm, thisVal, args, "take")
		if err != nil {
			return value.Undefined(), err
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		return vm.newIteratorHelperObject(iterKindIterTake, thisVal, 0, value.Number(lim), nextFn)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ip, "drop", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "drop"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		lim, err := toIterLimit(vm, thisVal, args, "drop")
		if err != nil {
			return value.Undefined(), err
		}
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		return vm.newIteratorHelperObject(iterKindIterDrop, thisVal, 0, value.Number(lim), nextFn)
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
		return vm.newIteratorHelperObject(iterKindIterFlatMap, thisVal, 0, value.ObjectRef(stateOff), nextFn)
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
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(thisVal)
				}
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
		var acc value.Value = value.Undefined()
		hasInit := len(args) >= 2
		if hasInit {
			acc = args[1]
		}
		uAcc := vm.pinVal(&acc)
		defer uAcc()
		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		var cnt int32
		if !hasInit {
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
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(thisVal)
				}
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
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(thisVal)
				}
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
				if closeErr := vm.iteratorCloseNormal(thisVal); closeErr != nil {
					uV()
					return value.Undefined(), closeErr
				}
				uV()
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

	if err := vm.setMethodLen(ip, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if err := requireIterObj(vm, thisVal, "includes"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var searchVal value.Value = value.Undefined()
		if len(args) > 0 {
			searchVal = args[0]
		}
		uSearch := vm.pinVal(&searchVal)
		defer uSearch()

		var toSkip float64
		if len(args) > 1 && !args[1].IsUndefined() {
			if !args[1].IsNumber() {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.includes skippedElements must be a number")
			}
			f := args[1].AsFloat64()
			if math.IsNaN(f) || (!math.IsInf(f, 0) && math.Trunc(f) != f) {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.includes skippedElements must be an integer or Infinity")
			}
			if f < 0 || (!math.IsInf(f, 1) && f > 9007199254740991) {
				vm.iterCloseBestEffort(thisVal)
				return value.Undefined(), vm.throwNewError("RangeError", "Iterator.prototype.includes skippedElements out of range")
			}
			toSkip = f
		}

		nextFn, err := vm.getIteratorDirect(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uNext := vm.pinVal(&nextFn)
		defer uNext()

		var skipped float64
		for skipped < toSkip {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			done, err := vm.iterStepDoneOnly(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				return value.Bool(false), nil
			}
			if !math.IsInf(toSkip, 1) {
				skipped++
			}
		}

		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := vm.iterStepWithNext(thisVal, nextFn)
			if err != nil {
				return value.Undefined(), err
			}
			if done {
				return value.Bool(false), nil
			}
			if vm.sameValueZero(v, searchVal) {
				if closeErr := vm.iteratorCloseNormal(thisVal); closeErr != nil {
					return value.Undefined(), closeErr
				}
				return value.Bool(true), nil
			}
		}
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
		return vm.newIteratorHelperObject(iterKindIterChunks, thisVal, 0, value.Number(sz), nextFn)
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
		return vm.newIteratorHelperObject(iterKindIterWindows, thisVal, 0, value.ObjectRef(stateOff), nextFn)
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
				return value.Undefined(), vm.iterClosePreservingErr(thisVal, err)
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
					return value.Undefined(), vm.iterClosePreservingErr(thisVal, err)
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
	{
		getCtorOff, err := vm.registerNativeLen("get constructor", 0, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return value.ObjectRef(vm.getWellKnown(wkIteratorCtor)), nil
		})
		if err != nil {
			return err
		}
		uGet := vm.pinOff(&getCtorOff)
		setCtorOff, err := vm.registerNativeLen("set constructor", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			var v value.Value = value.Undefined()
			if len(args) > 0 {
				v = args[0]
			}
			err := vm.setterThatIgnoresPrototypeProperties(thisVal, vm.getWellKnown(wkIteratorProto), vm.atoms.constructor, v, "constructor")
			return value.Undefined(), err
		})
		if err != nil {
			uGet()
			return err
		}
		uSet := vm.pinOff(&setCtorOff)
		accOff, err := vm.allocAccessor(getCtorOff, setCtorOff)
		uSet()
		uGet()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(ip, vm.atoms.constructor, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable); err != nil {
			return err
		}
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

	// Iterator.zip(iterables [, options])
	if err := vm.setMethodLen(ctorOff, "zip", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.iteratorZipImpl(args, false)
	}); err != nil {
		return err
	}

	// Iterator.zipKeyed(iterables [, options])
	if err := vm.setMethodLen(ctorOff, "zipKeyed", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.iteratorZipImpl(args, true)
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

const slotIterExecuting = "\x00iexec"

func (vm *VM) newIteratorHelperObject(kind int32, target value.Value, idx int32, extra, nextFn value.Value) (value.Value, error) {
	uT := vm.pinVal(&target)
	defer uT()
	uE := vm.pinVal(&extra)
	defer uE()
	uN := vm.pinVal(&nextFn)
	defer uN()
	proto := vm.getWellKnown(wkIteratorHelperProto)
	if proto == arena.NullOffset {
		proto = vm.arena.GetRoot(arena.RootObjectProto)
	}
	objOff, err := vm.allocObject(proto)
	if err != nil {
		return value.Undefined(), err
	}
	uO := vm.pinOff(&objOff)
	defer uO()
	if err := vm.objectSetName(objOff, slotIterKind, value.Int32(kind)); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotIterTarget, target); err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectSetName(objOff, slotIterIndex, value.Int32(idx)); err != nil {
		return value.Undefined(), err
	}
	if !extra.IsUndefined() {
		if err := vm.objectSetName(objOff, slotIterExtra, extra); err != nil {
			return value.Undefined(), err
		}
	}
	if !nextFn.IsUndefined() {
		if err := vm.objectSetName(objOff, slotIterNext, nextFn); err != nil {
			return value.Undefined(), err
		}
	}
	if err := vm.objectSetName(objOff, slotIterExecuting, value.Bool(false)); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) iterStepDoneOnly(iterVal, nextFn value.Value) (bool, error) {
	if !iterVal.IsObject() {
		return true, vm.throwNewError("TypeError", "Iterator is not an object")
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	uNext := vm.pinVal(&nextFn)
	defer uNext()
	resObj, err := vm.callValue(nextFn, iterVal, nil)
	if err != nil {
		return true, err
	}
	if !resObj.IsObject() {
		return true, vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	uR := vm.pinVal(&resObj)
	defer uR()
	doneVal, err := vm.getProp(resObj, "done")
	if err != nil {
		return true, err
	}
	return vm.isTruthy(doneVal), nil
}

func (vm *VM) getIteratorFlattenable(obj value.Value) (value.Value, value.Value, error) {
	if !obj.IsObject() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Iterator.prototype.flatMap mapper must return an object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	iterator := obj
	if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
		method, err := vm.getPropertyAtom(obj, symIter)
		if err != nil {
			return value.Undefined(), value.Undefined(), err
		}
		if !method.IsUndefined() && !method.IsNull() {
			if !vm.isCallable(method) {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
			}
			res, err := vm.callValue(method, obj, nil)
			if err != nil {
				return value.Undefined(), value.Undefined(), err
			}
			if !res.IsObject() {
				return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
			}
			iterator = res
		}
	}
	uIt := vm.pinVal(&iterator)
	defer uIt()
	nextFn, err := vm.getIteratorDirect(iterator)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return iterator, nextFn, nil
}

const (
	iterKindIterZip      int32 = 1001
	iterKindIterZipKeyed int32 = 1002
)

const (
	zipModeShortest int32 = 0
	zipModeLongest  int32 = 1
	zipModeStrict   int32 = 2
)

func isIterHelperKind(kind int32) bool {
	switch kind {
	case iterKindIterMap, iterKindIterFilter, iterKindIterTake, iterKindIterDrop,
		iterKindIterFlatMap, iterKindIterChunks, iterKindIterWindows, iterKindConcat,
		iterKindIterZip, iterKindIterZipKeyed:
		return true
	}
	return false
}

func (vm *VM) getIteratorSync(obj value.Value) (value.Value, value.Value, error) {
	if !obj.IsObject() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Value is not iterable")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	symIter := vm.getWellKnown(wkSymIterator)
	if symIter == arena.NullOffset {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Value is not iterable")
	}
	method, err := vm.getPropertyAtom(obj, symIter)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if method.IsUndefined() || method.IsNull() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Value is not iterable")
	}
	if !vm.isCallable(method) {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
	}
	iterator, err := vm.callValue(method, obj, nil)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	if !iterator.IsObject() {
		return value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	uIt := vm.pinVal(&iterator)
	defer uIt()
	nextFn, err := vm.getIteratorDirect(iterator)
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return iterator, nextFn, nil
}

func (vm *VM) iteratorCloseAbrupt(iterVal value.Value) error {
	if !iterVal.IsObject() {
		return nil
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	retFn, err := vm.getProp(iterVal, "return")
	if err != nil {
		if isFatalVMError(err) {
			return err
		}
		return nil
	}
	if retFn.IsUndefined() || retFn.IsNull() || !vm.isCallable(retFn) {
		return nil
	}
	_, err = vm.callValue(retFn, iterVal, nil)
	if err != nil && isFatalVMError(err) {
		return err
	}
	return nil
}

func (vm *VM) iteratorCloseAll(iters []value.Value, completionErr error) error {
	savedPins := len(vm.pinnedVals)
	for j := range iters {
		vm.pinnedVals = append(vm.pinnedVals, &iters[j])
	}
	defer func() {
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	}()
	for j := len(iters) - 1; j >= 0; j-- {
		it := iters[j]
		if !it.IsObject() {
			continue
		}
		if completionErr != nil {
			if fatal := vm.iteratorCloseAbrupt(it); fatal != nil {
				return fatal
			}
		} else {
			if err := vm.iteratorCloseNormal(it); err != nil {
				if isFatalVMError(err) {
					return err
				}
				completionErr = err
			}
		}
	}
	return completionErr
}

func (vm *VM) iteratorZipImpl(args []value.Value, keyed bool) (value.Value, error) {
	if len(args) == 0 || !args[0].IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "Iterator.zip requires an object iterables argument")
	}
	iterables := args[0]
	uIterables := vm.pinVal(&iterables)
	defer uIterables()

	options := value.Undefined()
	if len(args) >= 2 && !args[1].IsUndefined() {
		if !args[1].IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.zip options must be an object")
		}
		options = args[1]
	}
	uOptions := vm.pinVal(&options)
	defer uOptions()

	mode := zipModeShortest
	if options.IsObject() {
		modeVal, err := vm.getProp(options, "mode")
		if err != nil {
			return value.Undefined(), err
		}
		if !modeVal.IsUndefined() {
			if !modeVal.IsString() {
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.zip mode must be 'shortest', 'longest', or 'strict'")
			}
			ms := vm.arena.ReadString(modeVal.RefOffset())
			switch ms {
			case "shortest":
				mode = zipModeShortest
			case "longest":
				mode = zipModeLongest
			case "strict":
				mode = zipModeStrict
			default:
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator.zip mode must be 'shortest', 'longest', or 'strict'")
			}
		}
	}

	paddingOpt := value.Undefined()
	if mode == zipModeLongest && options.IsObject() {
		var err error
		paddingOpt, err = vm.getProp(options, "padding")
		if err != nil {
			return value.Undefined(), err
		}
		if !paddingOpt.IsUndefined() && !paddingOpt.IsObject() {
			return value.Undefined(), vm.throwNewError("TypeError", "Iterator.zip padding must be an object or undefined")
		}
	}
	uPadOpt := vm.pinVal(&paddingOpt)
	defer uPadOpt()

	itersArr, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uIA := vm.pinOff(&itersArr)
	defer uIA()
	nextsArr, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uNA := vm.pinOff(&nextsArr)
	defer uNA()

	var keysArr uint32
	var keysVal = value.Undefined()
	if keyed {
		keysArr, err = vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		keysVal = value.ObjectRef(keysArr)
	}
	uKV := vm.pinVal(&keysVal)
	defer uKV()

	closeCollected := func(extraIter value.Value, completionErr error) error {
		toClose := vm.zipIterOpenIters(itersArr)
		if extraIter.IsObject() {
			// « inputIter » ++ iters -> closed in reverse order: iters..., then inputIter.
			combined := make([]value.Value, 0, len(toClose)+1)
			combined = append(combined, extraIter)
			combined = append(combined, toClose...)
			toClose = combined
		}
		return vm.iteratorCloseAll(toClose, completionErr)
	}

	if !keyed {
		inputIter, inputNext, err := vm.getIteratorSync(iterables)
		if err != nil {
			return value.Undefined(), err
		}
		uII := vm.pinVal(&inputIter)
		uIN := vm.pinVal(&inputNext)
		for {
			if err := vm.chargeFuel(1); err != nil {
				uIN()
				uII()
				return value.Undefined(), err
			}
			elem, done, err := vm.iterStepWithNext(inputIter, inputNext)
			if err != nil {
				uIN()
				uII()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			if done {
				break
			}
			uElem := vm.pinVal(&elem)
			it, nf, err := vm.getIteratorFlattenable(elem)
			uElem()
			if err != nil {
				extra := inputIter
				uIN()
				uII()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(extra, err)
			}
			uIt := vm.pinVal(&it)
			uNf := vm.pinVal(&nf)
			if _, err := vm.arrayPush(itersArr, it); err != nil {
				uNf()
				uIt()
				uIN()
				uII()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(nextsArr, nf); err != nil {
				uNf()
				uIt()
				uIN()
				uII()
				return value.Undefined(), err
			}
			uNf()
			uIt()
		}
		uIN()
		uII()
	} else {
		allKeys, err := vm.ownKeysList(iterables)
		if err != nil {
			return value.Undefined(), err
		}
		allKeysArr, err := vm.valueSliceToArray(allKeys)
		if err != nil {
			return value.Undefined(), err
		}
		uAKA := vm.pinOff(&allKeysArr)
		nKeys := vm.arena.ArrayLen(allKeysArr)
		for i := uint32(0); i < nKeys; i++ {
			if err := vm.chargeFuel(1); err != nil {
				uAKA()
				return value.Undefined(), err
			}
			k := vm.arena.ArrayGet(allKeysArr, i)
			uK := vm.pinVal(&k)
			desc, err := vm.getOwnPropertyDescriptorObj(iterables, k)
			if err != nil {
				uK()
				uAKA()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			if !desc.IsObject() {
				uK()
				continue
			}
			uDesc := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uDesc()
			if err != nil {
				uK()
				uAKA()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			if !vm.isTruthy(enumVal) {
				uK()
				continue
			}
			val, err := vm.getPropertyWithReceiver(iterables, k, iterables)
			if err != nil {
				uK()
				uAKA()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			if val.IsUndefined() {
				uK()
				continue
			}
			uVal := vm.pinVal(&val)
			it, nf, err := vm.getIteratorFlattenable(val)
			uVal()
			if err != nil {
				uK()
				uAKA()
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			uIt := vm.pinVal(&it)
			uNf := vm.pinVal(&nf)
			if _, err := vm.arrayPush(keysVal.RefOffset(), k); err != nil {
				uNf()
				uIt()
				uK()
				uAKA()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(itersArr, it); err != nil {
				uNf()
				uIt()
				uK()
				uAKA()
				return value.Undefined(), err
			}
			if _, err := vm.arrayPush(nextsArr, nf); err != nil {
				uNf()
				uIt()
				uK()
				uAKA()
				return value.Undefined(), err
			}
			uNf()
			uIt()
			uK()
		}
		uAKA()
	}

	iterCount := int(vm.arena.ArrayLen(itersArr))
	padVal := value.Undefined()
	uPV := vm.pinVal(&padVal)
	defer uPV()
	if mode == zipModeLongest {
		padArr, err := vm.allocArray(uint32(iterCount))
		if err != nil {
			return value.Undefined(), err
		}
		padVal = value.ObjectRef(padArr)
		if paddingOpt.IsUndefined() {
			for i := 0; i < iterCount; i++ {
				if _, err := vm.arrayPush(padVal.RefOffset(), value.Undefined()); err != nil {
					return value.Undefined(), err
				}
			}
		} else if !keyed {
			padIter, padNext, err := vm.getIteratorSync(paddingOpt)
			if err != nil {
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
				return value.Undefined(), closeCollected(value.Undefined(), err)
			}
			uPI := vm.pinVal(&padIter)
			uPN := vm.pinVal(&padNext)
			usingIter := true
			for i := 0; i < iterCount; i++ {
				if err := vm.chargeFuel(1); err != nil {
					uPN()
					uPI()
					return value.Undefined(), err
				}
				if usingIter {
					pv, pdone, perr := vm.iterStepWithNext(padIter, padNext)
					if perr != nil {
						uPN()
						uPI()
						if isFatalVMError(perr) {
							return value.Undefined(), perr
						}
						return value.Undefined(), closeCollected(value.Undefined(), perr)
					}
					if pdone {
						usingIter = false
						if _, err := vm.arrayPush(padVal.RefOffset(), value.Undefined()); err != nil {
							uPN()
							uPI()
							return value.Undefined(), err
						}
					} else {
						if _, err := vm.arrayPush(padVal.RefOffset(), pv); err != nil {
							uPN()
							uPI()
							return value.Undefined(), err
						}
					}
				} else {
					if _, err := vm.arrayPush(padVal.RefOffset(), value.Undefined()); err != nil {
						uPN()
						uPI()
						return value.Undefined(), err
					}
				}
			}
			if usingIter {
				cerr := vm.iteratorCloseNormal(padIter)
				uPN()
				uPI()
				if cerr != nil {
					if isFatalVMError(cerr) {
						return value.Undefined(), cerr
					}
					return value.Undefined(), closeCollected(value.Undefined(), cerr)
				}
			} else {
				uPN()
				uPI()
			}
		} else {
			for i := 0; i < iterCount; i++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				k := vm.arena.ArrayGet(keysVal.RefOffset(), uint32(i))
				pv, err := vm.getPropertyWithReceiver(paddingOpt, k, paddingOpt)
				if err != nil {
					if isFatalVMError(err) {
						return value.Undefined(), err
					}
					return value.Undefined(), closeCollected(value.Undefined(), err)
				}
				if _, err := vm.arrayPush(padVal.RefOffset(), pv); err != nil {
					return value.Undefined(), err
				}
			}
		}
	}

	stateArr, err := vm.allocArray(7)
	if err != nil {
		return value.Undefined(), err
	}
	uSA := vm.pinOff(&stateArr)
	defer uSA()
	if _, err := vm.arrayPush(stateArr, value.Int32(mode)); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, value.Int32(int32(iterCount))); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, value.Int32(int32(iterCount))); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, value.ObjectRef(itersArr)); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, value.ObjectRef(nextsArr)); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, padVal); err != nil {
		return value.Undefined(), err
	}
	if _, err := vm.arrayPush(stateArr, keysVal); err != nil {
		return value.Undefined(), err
	}

	kind := iterKindIterZip
	if keyed {
		kind = iterKindIterZipKeyed
	}
	return vm.newIteratorHelperObject(kind, value.Undefined(), 0, value.ObjectRef(stateArr), value.Undefined())
}

func (vm *VM) zipIterOpenIters(itersArrOff uint32) []value.Value {
	n := int(vm.arena.ArrayLen(itersArrOff))
	open := make([]value.Value, 0, n)
	for i := 0; i < n; i++ {
		it := vm.arena.ArrayGet(itersArrOff, uint32(i))
		if it.IsObject() {
			open = append(open, it)
		}
	}
	return open
}

func (vm *VM) zipIterNext(itVal value.Value, keyed bool) (value.Value, error) {
	uIt := vm.pinVal(&itVal)
	defer uIt()
	extra, ok := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
	if !ok || !extra.IsObject() || vm.arena.CellKindOf(extra.RefOffset()) != arena.KindArray {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		return vm.makeIterResult(value.Undefined(), true)
	}
	uExtra := vm.pinVal(&extra)
	defer uExtra()

	// Transition suspended-start -> suspended-yield.
	if idxVal, ok := vm.arena.ObjectGet(itVal.RefOffset(), vm.atoms.slotIterIndex); ok && idxVal.AsInt32() == 0 {
		_ = vm.arena.ObjectSet(itVal.RefOffset(), vm.atoms.slotIterIndex, value.Int32(1))
	}

	mode := vm.arena.ArrayGet(extra.RefOffset(), 0).AsInt32()
	iterCount := int(vm.arena.ArrayGet(extra.RefOffset(), 1).AsInt32())
	openCount := int(vm.arena.ArrayGet(extra.RefOffset(), 2).AsInt32())
	itersArr := vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
	nextsArr := vm.arena.ArrayGet(extra.RefOffset(), 4).RefOffset()
	padArrVal := vm.arena.ArrayGet(extra.RefOffset(), 5)
	keysArrVal := vm.arena.ArrayGet(extra.RefOffset(), 6)

	markZipDone := func() {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
	}

	if iterCount == 0 || openCount == 0 {
		markZipDone()
		return vm.makeIterResult(value.Undefined(), true)
	}

	results := make([]value.Value, iterCount)
	savedPins := len(vm.pinnedVals)
	for i := range results {
		results[i] = value.Undefined()
		vm.pinnedVals = append(vm.pinnedVals, &results[i])
	}
	defer func() {
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	}()

	for i := 0; i < iterCount; i++ {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		itersArr = vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
		nextsArr = vm.arena.ArrayGet(extra.RefOffset(), 4).RefOffset()
		padArrVal = vm.arena.ArrayGet(extra.RefOffset(), 5)
		it := vm.arena.ArrayGet(itersArr, uint32(i))
		if !it.IsObject() {
			if padArrVal.IsObject() {
				results[i] = vm.arena.ArrayGet(padArrVal.RefOffset(), uint32(i))
			}
			continue
		}
		nf := vm.arena.ArrayGet(nextsArr, uint32(i))
		v, done, err := vm.iterStepWithNext(it, nf)
		itersArr = vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
		nextsArr = vm.arena.ArrayGet(extra.RefOffset(), 4).RefOffset()
		padArrVal = vm.arena.ArrayGet(extra.RefOffset(), 5)
		keysArrVal = vm.arena.ArrayGet(extra.RefOffset(), 6)
		if err != nil {
			_ = vm.arena.ArraySet(itersArr, uint32(i), value.Undefined())
			openIters := vm.zipIterOpenIters(itersArr)
			markZipDone()
			if isFatalVMError(err) {
				return value.Undefined(), err
			}
			return value.Undefined(), vm.iteratorCloseAll(openIters, err)
		}
		if done {
			_ = vm.arena.ArraySet(itersArr, uint32(i), value.Undefined())
			openCount--
			_ = vm.arena.ArraySet(extra.RefOffset(), 2, value.Int32(int32(openCount)))
			switch mode {
			case zipModeShortest:
				openIters := vm.zipIterOpenIters(itersArr)
				markZipDone()
				if cerr := vm.iteratorCloseAll(openIters, nil); cerr != nil {
					return value.Undefined(), cerr
				}
				return vm.makeIterResult(value.Undefined(), true)
			case zipModeStrict:
				if i != 0 {
					openIters := vm.zipIterOpenIters(itersArr)
					markZipDone()
					typeErr := vm.throwNewError("TypeError", "Iterator.zip strict mode length mismatch")
					return value.Undefined(), vm.iteratorCloseAll(openIters, typeErr)
				}
				for k := 1; k < iterCount; k++ {
					itersArr = vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
					nextsArr = vm.arena.ArrayGet(extra.RefOffset(), 4).RefOffset()
					kit := vm.arena.ArrayGet(itersArr, uint32(k))
					knf := vm.arena.ArrayGet(nextsArr, uint32(k))
					kdone, kerr := vm.iterStepDoneOnly(kit, knf)
					itersArr = vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
					if kerr != nil {
						_ = vm.arena.ArraySet(itersArr, uint32(k), value.Undefined())
						openIters := vm.zipIterOpenIters(itersArr)
						markZipDone()
						if isFatalVMError(kerr) {
							return value.Undefined(), kerr
						}
						return value.Undefined(), vm.iteratorCloseAll(openIters, kerr)
					}
					if !kdone {
						openIters := vm.zipIterOpenIters(itersArr)
						markZipDone()
						typeErr := vm.throwNewError("TypeError", "Iterator.zip strict mode length mismatch")
						return value.Undefined(), vm.iteratorCloseAll(openIters, typeErr)
					}
					_ = vm.arena.ArraySet(itersArr, uint32(k), value.Undefined())
				}
				markZipDone()
				return vm.makeIterResult(value.Undefined(), true)
			case zipModeLongest:
				if openCount == 0 {
					markZipDone()
					return vm.makeIterResult(value.Undefined(), true)
				}
				if padArrVal.IsObject() {
					results[i] = vm.arena.ArrayGet(padArrVal.RefOffset(), uint32(i))
				}
			}
		} else {
			results[i] = v
		}
	}

	if !keyed {
		outOff, err := vm.allocArray(uint32(iterCount))
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i := 0; i < iterCount; i++ {
			if err := vm.arraySetNoFuel(outOff, uint32(i), results[i]); err != nil {
				return value.Undefined(), err
			}
		}
		return vm.makeIterResult(value.ObjectRef(outOff), false)
	}

	outOff, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return value.Undefined(), err
	}
	uOut := vm.pinOff(&outOff)
	defer uOut()
	for i := 0; i < iterCount; i++ {
		keysArrVal = vm.arena.ArrayGet(extra.RefOffset(), 6)
		keysArr := keysArrVal.RefOffset()
		k := vm.arena.ArrayGet(keysArr, uint32(i))
		ka, err := vm.propKeyAtom(k)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(outOff, ka, results[i], arena.PropFlagDefault); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.makeIterResult(value.ObjectRef(outOff), false)
}

func (vm *VM) zipIterReturn(itVal value.Value, idx int32) (value.Value, error) {
	extra, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
	uExtra := vm.pinVal(&extra)
	defer uExtra()

	_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
	_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())

	if !extra.IsObject() || vm.arena.CellKindOf(extra.RefOffset()) != arena.KindArray {
		return vm.makeIterResult(value.Undefined(), true)
	}
	itersArr := vm.arena.ArrayGet(extra.RefOffset(), 3).RefOffset()
	openIters := vm.zipIterOpenIters(itersArr)
	if len(openIters) == 0 {
		return vm.makeIterResult(value.Undefined(), true)
	}
	if idx > 0 {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(true))
		defer func() {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(false))
		}()
	}
	if cerr := vm.iteratorCloseAll(openIters, nil); cerr != nil {
		return value.Undefined(), cerr
	}
	return vm.makeIterResult(value.Undefined(), true)
}

func (vm *VM) iterHelperProtoNext(itVal value.Value) (value.Value, error) {
	if !itVal.IsObject() || vm.arena.CellKindOf(itVal.RefOffset()) != arena.KindObject {
		return value.Undefined(), vm.throwNewError("TypeError", "Method %IteratorHelperPrototype%.next called on incompatible receiver")
	}
	kindVal, ok := vm.objectGetName(itVal.RefOffset(), slotIterKind)
	if !ok || !isIterHelperKind(kindVal.AsInt32()) {
		return value.Undefined(), vm.throwNewError("TypeError", "Method %IteratorHelperPrototype%.next called on incompatible receiver")
	}
	kind := kindVal.AsInt32()
	if kind == iterKindConcat {
		val, done, err := vm.iterNext(itVal)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.makeIterResult(val, done)
	}

	uIt := vm.pinVal(&itVal)
	defer uIt()
	if execVal, ok := vm.objectGetName(itVal.RefOffset(), slotIterExecuting); ok && execVal.AsBool() {
		return value.Undefined(), vm.throwNewError("TypeError", "Generator is already executing")
	}
	idxVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterIndex)
	idx := idxVal.AsInt32()
	if idx < 0 {
		return vm.makeIterResult(value.Undefined(), true)
	}
	if err := vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(true)); err != nil {
		return value.Undefined(), err
	}
	defer func() {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(false))
	}()

	if kind == iterKindIterZip || kind == iterKindIterZipKeyed {
		return vm.zipIterNext(itVal, kind == iterKindIterZipKeyed)
	}

	target, _ := vm.objectGetName(itVal.RefOffset(), slotIterTarget)
	if !target.IsObject() {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		return vm.makeIterResult(value.Undefined(), true)
	}
	uTarget := vm.pinVal(&target)
	defer uTarget()
	nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
	uNext := vm.pinVal(&nextFn)
	defer uNext()

	markDone := func() {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
		_ = vm.objectSetName(itVal.RefOffset(), slotIterNext, value.Undefined())
	}

	stepNext := func() (value.Value, bool, error) {
		if hasNext {
			return vm.iterStepWithNext(target, nextFn)
		}
		return vm.iterStepRaw(target)
	}

	switch kind {
	case iterKindIterMap:
		mapper, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		uM := vm.pinVal(&mapper)
		defer uM()
		v, done, err := stepNext()
		if err != nil {
			markDone()
			return value.Undefined(), err
		}
		if done {
			markDone()
			return vm.makeIterResult(value.Undefined(), true)
		}
		uV := vm.pinVal(&v)
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+1))
		res, err := vm.callValue(mapper, value.Undefined(), []value.Value{v, value.Int32(idx)})
		uV()
		if err != nil {
			markDone()
			if !isFatalVMError(err) {
				vm.iterCloseBestEffort(target)
			}
			return value.Undefined(), err
		}
		return vm.makeIterResult(res, false)

	case iterKindIterFilter:
		pred, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		uP := vm.pinVal(&pred)
		defer uP()
		cur := idx
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, err := stepNext()
			if err != nil {
				markDone()
				return value.Undefined(), err
			}
			if done {
				markDone()
				return vm.makeIterResult(value.Undefined(), true)
			}
			uV := vm.pinVal(&v)
			okVal, err := vm.callValue(pred, value.Undefined(), []value.Value{v, value.Int32(cur)})
			cur++
			if err != nil {
				uV()
				markDone()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(target)
				}
				return value.Undefined(), err
			}
			if vm.isTruthy(okVal) {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(cur))
				resObj, err := vm.makeIterResult(v, false)
				uV()
				return resObj, err
			}
			uV()
		}

	case iterKindIterTake:
		remVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		rem := remVal.AsFloat64()
		if rem <= 0 {
			markDone()
			if err := vm.iteratorCloseNormal(target); err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(value.Undefined(), true)
		}
		if !math.IsInf(rem, 1) {
			if err := vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Number(rem-1)); err != nil {
				return value.Undefined(), err
			}
		}
		v, done, err := stepNext()
		if err != nil || done {
			markDone()
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(value.Undefined(), true)
		}
		return vm.makeIterResult(v, false)

	case iterKindIterDrop:
		remVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		rem := remVal.AsFloat64()
		for rem > 0 {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			var done bool
			var err error
			if hasNext {
				done, err = vm.iterStepDoneOnly(target, nextFn)
			} else {
				_, done, err = vm.iterStepRaw(target)
			}
			if err != nil || done {
				markDone()
				if err != nil {
					return value.Undefined(), err
				}
				return vm.makeIterResult(value.Undefined(), true)
			}
			if !math.IsInf(rem, 1) {
				rem--
				_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Number(rem))
			}
		}
		v, done, err := stepNext()
		if err != nil || done {
			markDone()
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(value.Undefined(), true)
		}
		return vm.makeIterResult(v, false)

	case iterKindIterFlatMap:
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			markDone()
			return vm.makeIterResult(value.Undefined(), true)
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		cur := idx
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			inner := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1)
			if !inner.IsUndefined() {
				innerNext := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2)
				iv, idone, ierr := vm.iterStepWithNext(inner, innerNext)
				if ierr != nil {
					markDone()
					_ = vm.arraySet(stateArrVal.RefOffset(), 1, value.Undefined())
					_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
					if !isFatalVMError(ierr) {
						vm.iterCloseBestEffort(target)
					}
					return value.Undefined(), ierr
				}
				if !idone {
					return vm.makeIterResult(iv, false)
				}
				_ = vm.arraySet(stateArrVal.RefOffset(), 1, value.Undefined())
				_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
			}
			v, done, err := stepNext()
			if err != nil || done {
				markDone()
				if err != nil {
					return value.Undefined(), err
				}
				return vm.makeIterResult(value.Undefined(), true)
			}
			mapper := vm.arena.ArrayGet(stateArrVal.RefOffset(), 0)
			uM := vm.pinVal(&mapper)
			mapped, err := vm.callValue(mapper, value.Undefined(), []value.Value{v, value.Int32(cur)})
			uM()
			cur++
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(cur))
			if err != nil {
				markDone()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(target)
				}
				return value.Undefined(), err
			}
			innerIter, innerNext, err := vm.getIteratorFlattenable(mapped)
			if err != nil {
				markDone()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(target)
				}
				return value.Undefined(), err
			}
			uII := vm.pinVal(&innerIter)
			uIN := vm.pinVal(&innerNext)
			_ = vm.arraySet(stateArrVal.RefOffset(), 1, innerIter)
			_ = vm.arraySet(stateArrVal.RefOffset(), 2, innerNext)
			uIN()
			uII()
		}

	case iterKindIterChunks:
		sizeVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		chunkSize := int64(sizeVal.AsFloat64())
		arrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		var count int64
		for count < chunkSize {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			v, done, stepErr := stepNext()
			if stepErr != nil {
				markDone()
				return value.Undefined(), stepErr
			}
			if done {
				markDone()
				if count > 0 {
					return vm.makeIterResult(value.ObjectRef(arrOff), false)
				}
				return vm.makeIterResult(value.Undefined(), true)
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				markDone()
				if !isFatalVMError(err) {
					vm.iterCloseBestEffort(target)
				}
				return value.Undefined(), err
			}
			count++
		}
		return vm.makeIterResult(value.ObjectRef(arrOff), false)

	case iterKindIterWindows:
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			markDone()
			return vm.makeIterResult(value.Undefined(), true)
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		winSize := int64(vm.arena.ArrayGet(stateArrVal.RefOffset(), 0).AsFloat64())
		allowPartial := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1).AsBool()
		bufVal := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2)
		if !bufVal.IsObject() || vm.arena.CellKindOf(bufVal.RefOffset()) != arena.KindArray {
			markDone()
			return vm.makeIterResult(value.Undefined(), true)
		}
		uBuf := vm.pinVal(&bufVal)
		defer uBuf()
		copyWindowArray := func() (value.Value, error) {
			n := vm.arena.ArrayLen(bufVal.RefOffset())
			outOff, err := vm.allocArray(n)
			if err != nil {
				return value.Undefined(), err
			}
			uOut := vm.pinOff(&outOff)
			defer uOut()
			for i := uint32(0); i < n; i++ {
				if _, err := vm.arrayPush(outOff, vm.arena.ArrayGet(bufVal.RefOffset(), i)); err != nil {
					return value.Undefined(), err
				}
			}
			return value.ObjectRef(outOff), nil
		}
		curLen := int64(vm.arena.ArrayLen(bufVal.RefOffset()))
		if curLen == 0 {
			for curLen < winSize {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				v, done, stepErr := stepNext()
				if stepErr != nil {
					markDone()
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), stepErr
				}
				if done {
					markDone()
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					if allowPartial && curLen > 0 {
						outArr, err := copyWindowArray()
						if err != nil {
							return value.Undefined(), err
						}
						return vm.makeIterResult(outArr, false)
					}
					return vm.makeIterResult(value.Undefined(), true)
				}
				if _, err := vm.arrayPush(bufVal.RefOffset(), v); err != nil {
					markDone()
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					if !isFatalVMError(err) {
						vm.iterCloseBestEffort(target)
					}
					return value.Undefined(), err
				}
				curLen++
			}
			outArr, err := copyWindowArray()
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(outArr, false)
		}
		v, done, stepErr := stepNext()
		if stepErr != nil || done {
			markDone()
			_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
			if stepErr != nil {
				return value.Undefined(), stepErr
			}
			return vm.makeIterResult(value.Undefined(), true)
		}
		uV := vm.pinVal(&v)
		n := vm.arena.ArrayLen(bufVal.RefOffset())
		for i := uint32(0); i+1 < n; i++ {
			_ = vm.arraySet(bufVal.RefOffset(), i, vm.arena.ArrayGet(bufVal.RefOffset(), i+1))
		}
		if n > 0 {
			_ = vm.arraySet(bufVal.RefOffset(), n-1, v)
		}
		uV()
		outArr, err := copyWindowArray()
		if err != nil {
			if !isFatalVMError(err) {
				vm.iterCloseBestEffort(target)
			}
			return value.Undefined(), err
		}
		return vm.makeIterResult(outArr, false)
	}
	return vm.makeIterResult(value.Undefined(), true)
}

func (vm *VM) iterHelperProtoReturn(itVal value.Value) (value.Value, error) {
	if !itVal.IsObject() || vm.arena.CellKindOf(itVal.RefOffset()) != arena.KindObject {
		return value.Undefined(), vm.throwNewError("TypeError", "Method %IteratorHelperPrototype%.return called on incompatible receiver")
	}
	kindVal, ok := vm.objectGetName(itVal.RefOffset(), slotIterKind)
	if !ok || !isIterHelperKind(kindVal.AsInt32()) {
		return value.Undefined(), vm.throwNewError("TypeError", "Method %IteratorHelperPrototype%.return called on incompatible receiver")
	}
	kind := kindVal.AsInt32()
	if kind == iterKindConcat {
		return vm.iterHelperReturn(itVal)
	}
	uIt := vm.pinVal(&itVal)
	defer uIt()
	if execVal, ok := vm.objectGetName(itVal.RefOffset(), slotIterExecuting); ok && execVal.AsBool() {
		return value.Undefined(), vm.throwNewError("TypeError", "Generator is already executing")
	}
	idxVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterIndex)
	if idxVal.AsInt32() < 0 {
		return vm.makeIterResult(value.Undefined(), true)
	}
	if kind == iterKindIterZip || kind == iterKindIterZipKeyed {
		return vm.zipIterReturn(itVal, idxVal.AsInt32())
	}
	if err := vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(true)); err != nil {
		return value.Undefined(), err
	}
	defer func() {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExecuting, value.Bool(false))
	}()
	target, _ := vm.objectGetName(itVal.RefOffset(), slotIterTarget)
	extra, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
	uT := vm.pinVal(&target)
	defer uT()
	uE := vm.pinVal(&extra)
	defer uE()

	_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
	_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
	_ = vm.objectSetName(itVal.RefOffset(), slotIterNext, value.Undefined())
	_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())

	var innerCloseErr error
	if kind == iterKindIterFlatMap && extra.IsObject() && vm.arena.CellKindOf(extra.RefOffset()) == arena.KindArray {
		inner := vm.arena.ArrayGet(extra.RefOffset(), 1)
		_ = vm.arraySet(extra.RefOffset(), 1, value.Undefined())
		_ = vm.arraySet(extra.RefOffset(), 2, value.Undefined())
		if inner.IsObject() {
			innerCloseErr = vm.iteratorCloseNormal(inner)
		}
	}
	if innerCloseErr != nil {
		if target.IsObject() && !isFatalVMError(innerCloseErr) {
			vm.iterCloseBestEffort(target)
		}
		return value.Undefined(), innerCloseErr
	}
	if target.IsObject() {
		if err := vm.iteratorCloseNormal(target); err != nil {
			return value.Undefined(), err
		}
	}
	return vm.makeIterResult(value.Undefined(), true)
}

func (vm *VM) initIteratorDisposal() error {
	for _, method := range []struct {
		name           string
		wkProto, wkSym uint32
		fn             nativeFn
	}{
		{"[Symbol.dispose]", wkIteratorProto, wkSymDispose, iteratorDispose},
		{"[Symbol.asyncDispose]", wkAsyncIteratorProto, wkSymAsyncDispose, asyncIteratorDispose},
	} {
		off, err := vm.registerNative(method.name, method.fn)
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(vm.getWellKnown(method.wkProto), vm.getWellKnown(method.wkSym), value.ObjectRef(off), builtinMethodFlags); err != nil {
			return err
		}
	}
	return nil
}

func (vm *VM) iteratorReturnMethod(receiver value.Value) (value.Value, error) {
	defer vm.pinVal(&receiver)()
	key, err := vm.internString("return")
	if err != nil {
		return value.Undefined(), err
	}
	return vm.getMethodAtom(receiver, key)
}

func iteratorDispose(vm *VM, receiver value.Value, _ []value.Value, _ bool) (value.Value, error) {
	defer vm.pinVal(&receiver)()
	method, err := vm.iteratorReturnMethod(receiver)
	if err == nil && !method.IsUndefined() {
		_, err = vm.callValue(method, receiver, nil)
	}
	return value.Undefined(), err
}

func asyncIteratorDispose(vm *VM, receiver value.Value, _ []value.Value, _ bool) (value.Value, error) {
	defer vm.pinVal(&receiver)()
	pid, promise, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinVal(&promise)()
	method, err := vm.iteratorReturnMethod(receiver)
	if err == nil {
		if method.IsUndefined() {
			vm.fulfillPromise(pid, value.Undefined())
			return promise, nil
		}
		var result value.Value
		result, err = vm.callValue(method, receiver, nil)
		if err == nil {
			var awaited int32
			awaited, _, err = vm.promiseResolveBuiltin(result)
			if err == nil {
				// The empty continuation discards fulfillment values and forwards rejection.
				vm.attachReaction(awaited, disposalReaction(pid, value.Undefined(), disposalCompletion{val: value.Undefined()}, 0))
				return promise, nil
			}
		}
	}
	err = vm.rejectDisposalPromise(pid, err)
	return promise, err
}
