package vm

import (
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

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
	_ = symIter
	_ = symAsyncIter
	_ = symToStringTag
	_ = symToPrimitive
	_ = symHasInstance
	_ = symIsConcatSpreadable

	sp := vm.getWellKnown(wkSymbolProto)
	uSp := vm.pinOff(&sp)
	defer uSp()

	// Symbol.prototype.description (getter)
	descGetter, err := vm.registerNative("get description", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsSymbol() {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol.prototype.description requires that 'this' be a Symbol")
		}
		symOff := thisVal.RefOffset()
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
		if !thisVal.IsSymbol() {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol.prototype.toString requires that 'this' be a Symbol")
		}
		sOff, err := vm.allocString(vm.symbolToString(thisVal.RefOffset()))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	// Symbol.prototype.valueOf()
	if err := vm.setMethod(sp, "valueOf", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !thisVal.IsSymbol() {
			return value.Undefined(), vm.throwNewError("TypeError", "Symbol.prototype.valueOf requires that 'this' be a Symbol")
		}
		return thisVal, nil
	}); err != nil {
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
	ctorOff, err := vm.registerNative("Symbol", func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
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
		if args[0].IsSymbol() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert a Symbol value to a string")
		}
		descAtom, err := vm.internString(vm.toStringNoAlloc(args[0]))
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
	if err := vm.setMethod(ctorOff, "for", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		var keyStr string
		if len(args) == 0 {
			keyStr = "undefined"
		} else {
			if args[0].IsSymbol() {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert a Symbol value to a string")
			}
			keyStr = vm.toStringNoAlloc(args[0])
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
	if err := vm.setMethod(ctorOff, "keyFor", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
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

	g := vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "Symbol", value.ObjectRef(ctorOff))
}

func (vm *VM) initBuiltinIterators() error {
	symIter := vm.getWellKnown(wkSymIterator)

	makeIterNextFn := func() (uint32, error) {
		return vm.registerNative("next", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			val, done, err := vm.iterNext(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
			return vm.makeIterResult(val, done)
		})
	}
	iterNextFnOff, err := makeIterNextFn()
	if err != nil {
		return err
	}
	uNext := vm.pinOff(&iterNextFnOff)
	defer uNext()

	selfIterFnOff, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return thisVal, nil
	})
	if err != nil {
		return err
	}
	uSelf := vm.pinOff(&selfIterFnOff)
	defer uSelf()

	wrapIterObj := func(itVal value.Value) (value.Value, error) {
		if !itVal.IsObject() {
			return itVal, nil
		}
		uIt := vm.pinVal(&itVal)
		defer uIt()
		if err := vm.objectSetName(itVal.RefOffset(), "next", value.ObjectRef(iterNextFnOff)); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(itVal.RefOffset(), vm.getWellKnown(wkSymIterator), value.ObjectRef(selfIterFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return value.Undefined(), err
		}
		return itVal, nil
	}

	// Array.prototype[Symbol.iterator]
	arrIterFn, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		kind := iterKindArrayLike
		if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindArray {
			kind = iterKindArray
		}
		it, err := vm.newIteratorObject(kind, thisVal, 0, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		return wrapIterObj(it)
	})
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootArrayProto), symIter, value.ObjectRef(arrIterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// String.prototype[Symbol.iterator]
	strIterFn, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		it, err := vm.newIteratorObject(iterKindString, thisVal, 0, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		return wrapIterObj(it)
	})
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootStringProto), symIter, value.ObjectRef(strIterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Map.prototype[Symbol.iterator]
	mapIterFn, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		it, err := vm.newIteratorObject(iterKindMapEntries, thisVal, 0, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		return wrapIterObj(it)
	})
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkMapProto), symIter, value.ObjectRef(mapIterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Set.prototype[Symbol.iterator]
	setIterFn, err := vm.registerNative("[Symbol.iterator]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		it, err := vm.newIteratorObject(iterKindSetValues, thisVal, 0, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		return wrapIterObj(it)
	})
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkSetProto), symIter, value.ObjectRef(setIterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	// Generator.prototype[Symbol.iterator]
	if err := vm.objectDefineProp(vm.getWellKnown(wkGeneratorProto), symIter, value.ObjectRef(selfIterFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}

	return nil
}
