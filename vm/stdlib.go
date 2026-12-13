package vm

import (
	"math"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) registerNative(name string, fn nativeFn) (uint32, error) {
	return vm.registerNativeKind(name, NativeStdlib, fn)
}

func (vm *VM) registerNativeKind(name string, kind NativeKind, fn nativeFn) (uint32, error) {
	id := int32(len(vm.natives))
	vm.natives = append(vm.natives, nativeEntry{name: name, kind: kind, fn: fn})
	return vm.newNativeObject(name, id)
}

func (vm *VM) registerInternalNativeID(name string) int32 {
	id := int32(len(vm.natives))
	vm.natives = append(vm.natives, nativeEntry{
		name: name,
		kind: NativeStdlib,
		fn: func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return value.Undefined(), nil
		},
	})
	return id
}

func (vm *VM) newNativeObject(name string, id int32) (uint32, error) {
	fnProto := vm.arena.GetRoot(arena.RootFunctionProto)
	off, err := vm.allocObject(fnProto)
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(off, objFlagNativeFn)
	u := vm.pinOff(&off)
	defer u()
	if err := vm.objectSetName(off, slotNativeID, value.Int32(id)); err != nil {
		return arena.NullOffset, err
	}
	nameOff, err := vm.internString(name)
	if err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(off, "name", value.StringRef(nameOff)); err != nil {
		return arena.NullOffset, err
	}
	return off, nil
}

func (vm *VM) setMethod(objOff uint32, name string, fn nativeFn) error {
	u := vm.pinOff(&objOff)
	defer u()
	fnOff, err := vm.registerNative(name, fn)
	if err != nil {
		return err
	}
	return vm.objectSetName(objOff, name, value.ObjectRef(fnOff))
}

func (vm *VM) initStdlib() error {
	// Pre-intern internal slot keys and hot property names so read-only lookups never allocate.
	preIntern := []string{
		slotNativeID, slotMapEntries, slotSetEntries, slotRegexSource, slotRegexFlags,
		slotDateMs, slotIterKind, slotIterTarget, slotIterIndex, slotIterExtra,
		slotFuncName, slotFuncLength, slotBoundTarget, slotBoundThis, slotBoundArgs,
		slotPromiseID, slotAlreadyResolved, slotGenID,
		slotAsyncGenQueue, slotBufData, slotViewBuf, slotViewOff, slotViewLen, slotViewKind,
		slotURLHref, slotURLParams, slotURLParamsOwner,
		slotWeakData, slotRevokeProxy, slotNonExtensible,
		"name", "message", "stack", "prototype", "length", "lastIndex", "size",
		"value", "writable", "enumerable", "configurable", "constructor", "index", "input",
	}
	for _, s := range preIntern {
		if _, err := vm.internString(s); err != nil {
			return err
		}
	}

	// Allocate well-known root array (RootUser0) and template table (RootUser1).
	wkArr, err := vm.allocValueArray(wkCount)
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootUser0, wkArr)

	tmplTbl, err := vm.allocValueArrayCap(0, 32)
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootUser1, tmplTbl)

	// Allocate base prototypes.
	objProto, err := vm.allocObject(arena.NullOffset)
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootObjectProto, objProto)

	fnProto, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootFunctionProto, fnProto)

	arrProto, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootArrayProto, arrProto)

	strProto, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootStringProto, strProto)

	errProto, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootErrorProto, errProto)

	// Allocate extra prototypes into RootUser0.
	allocProto := func(wkIdx uint32, parent uint32) error {
		p, err := vm.allocObject(parent)
		if err != nil {
			return err
		}
		vm.setWellKnown(wkIdx, p)
		return nil
	}
	if err := allocProto(wkNumberProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkBooleanProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkTypeErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkRangeErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkSyntaxErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkReferenceErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkMapProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkSetProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkRegExpProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkDateProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkPromiseProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkGeneratorProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkSymbolProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkBigIntProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkAggregateErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkAsyncGeneratorProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkArrayBufferProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkTypedArrayProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	for _, wkTA := range []uint32{
		wkUint8ArrayProto, wkUint8ClampedArrayProto, wkInt8ArrayProto,
		wkInt16ArrayProto, wkUint16ArrayProto, wkInt32ArrayProto,
		wkUint32ArrayProto, wkFloat32ArrayProto, wkFloat64ArrayProto,
	} {
		if err := allocProto(wkTA, vm.getWellKnown(wkTypedArrayProto)); err != nil {
			return err
		}
	}
	if err := allocProto(wkDataViewProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkTextEncoderProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkTextDecoderProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkURLProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkURLSearchParamsProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkWeakMapProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkWeakSetProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkWeakRefProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := allocProto(wkFinalizationRegistryProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}

	// Global object.
	globalObj, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.arena.SetRoot(arena.RootGlobalObject, globalObj)

	// Populate Function.prototype.{call,apply,bind}.
	if err := vm.initFunctionProto(); err != nil {
		return err
	}
	// Populate Symbol & well-known symbols first so other stdlib modules can reference them.
	if err := vm.initSymbolStdlib(); err != nil {
		return err
	}
	// Populate each core stdlib module.
	if err := vm.initObjectStdlib(); err != nil {
		return err
	}
	if err := vm.initArrayStdlib(); err != nil {
		return err
	}
	if err := vm.initStringStdlib(); err != nil {
		return err
	}
	if err := vm.initMathNumStdlib(); err != nil {
		return err
	}
	if err := vm.initJSONStdlib(); err != nil {
		return err
	}
	if err := vm.initCollectionsStdlib(); err != nil {
		return err
	}
	if err := vm.initPromiseStdlib(); err != nil {
		return err
	}
	if err := vm.initGeneratorStdlib(); err != nil {
		return err
	}
	if err := vm.initBigIntStdlib(); err != nil {
		return err
	}
	if err := vm.initBinaryStdlib(); err != nil {
		return err
	}
	if err := vm.initWebStdlib(); err != nil {
		return err
	}
	if err := vm.initWeakStdlib(); err != nil {
		return err
	}
	if err := vm.initProxyReflectStdlib(); err != nil {
		return err
	}

	// Wire [Symbol.iterator] onto built-in iterable prototypes.
	if err := vm.initBuiltinIterators(); err != nil {
		return err
	}

	// Global constants.
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	if err := vm.objectSetName(g, "undefined", value.Undefined()); err != nil {
		return err
	}
	if err := vm.objectSetName(g, "NaN", value.Number(math.NaN())); err != nil {
		return err
	}
	if err := vm.objectSetName(g, "Infinity", value.Number(math.Inf(1))); err != nil {
		return err
	}
	if err := vm.objectSetName(g, "globalThis", value.ObjectRef(g)); err != nil {
		return err
	}

	// Freeze built-in prototypes to prevent prototype pollution.
	protosToFreeze := []uint32{
		vm.arena.GetRoot(arena.RootObjectProto),
		vm.arena.GetRoot(arena.RootArrayProto),
		vm.arena.GetRoot(arena.RootFunctionProto),
		vm.arena.GetRoot(arena.RootStringProto),
		vm.arena.GetRoot(arena.RootErrorProto),
		vm.getWellKnown(wkNumberProto),
		vm.getWellKnown(wkBooleanProto),
		vm.getWellKnown(wkTypeErrorProto),
		vm.getWellKnown(wkRangeErrorProto),
		vm.getWellKnown(wkSyntaxErrorProto),
		vm.getWellKnown(wkReferenceErrorProto),
		vm.getWellKnown(wkMapProto),
		vm.getWellKnown(wkSetProto),
		vm.getWellKnown(wkRegExpProto),
		vm.getWellKnown(wkDateProto),
		vm.getWellKnown(wkPromiseProto),
		vm.getWellKnown(wkGeneratorProto),
		vm.getWellKnown(wkSymbolProto),
		vm.getWellKnown(wkBigIntProto),
		vm.getWellKnown(wkAggregateErrorProto),
		vm.getWellKnown(wkAsyncGeneratorProto),
		vm.getWellKnown(wkArrayBufferProto),
		vm.getWellKnown(wkTypedArrayProto),
		vm.getWellKnown(wkUint8ArrayProto),
		vm.getWellKnown(wkUint8ClampedArrayProto),
		vm.getWellKnown(wkInt8ArrayProto),
		vm.getWellKnown(wkInt16ArrayProto),
		vm.getWellKnown(wkUint16ArrayProto),
		vm.getWellKnown(wkInt32ArrayProto),
		vm.getWellKnown(wkUint32ArrayProto),
		vm.getWellKnown(wkFloat32ArrayProto),
		vm.getWellKnown(wkFloat64ArrayProto),
		vm.getWellKnown(wkDataViewProto),
		vm.getWellKnown(wkTextEncoderProto),
		vm.getWellKnown(wkTextDecoderProto),
		vm.getWellKnown(wkURLProto),
		vm.getWellKnown(wkURLSearchParamsProto),
		vm.getWellKnown(wkWeakMapProto),
		vm.getWellKnown(wkWeakSetProto),
		vm.getWellKnown(wkWeakRefProto),
		vm.getWellKnown(wkFinalizationRegistryProto),
		vm.getWellKnown(wkReflectObj),
	}
	for _, p := range protosToFreeze {
		if p != arena.NullOffset {
			vm.arena.SetCellFlags(p, vm.arena.CellFlagsOf(p)|objFlagFrozen)
		}
	}

	// Register fixed internal native IDs used by dynamic function objects
	// (bound functions, Promise resolve/reject, Promise.finally continuation)
	// so runtime execution never mutates vm.natives and snapshots remain 100% portable.
	vm.boundNativeID = vm.registerInternalNativeID("bound")
	vm.resolveNativeID = vm.registerInternalNativeID("resolve")
	vm.rejectNativeID = vm.registerInternalNativeID("reject")
	vm.finallyPassNativeID = vm.registerInternalNativeID("finallyPass")
	vm.revokeProxyNativeID = vm.registerInternalNativeID("revokeProxy")
	vm.stdlibNativeCount = uint32(len(vm.natives))

	// Reset fuel counter after stdlib bootstrap so user script gets its full FuelLimit.
	vm.fuelUsed = 0
	return nil
}

func (vm *VM) initFunctionProto() error {
	fp := vm.arena.GetRoot(arena.RootFunctionProto)
	if err := vm.setMethod(fp, "call", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var callThis value.Value = value.Undefined()
		var callArgs []value.Value
		if len(args) > 0 {
			callThis = args[0]
			callArgs = args[1:]
		}
		return vm.callValue(thisVal, callThis, callArgs)
	}); err != nil {
		return err
	}
	if err := vm.setMethod(fp, "apply", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		var callThis value.Value = value.Undefined()
		var callArgs []value.Value
		if len(args) > 0 {
			callThis = args[0]
		}
		if len(args) > 1 && args[1].IsObject() && vm.arena.CellKindOf(args[1].RefOffset()) == arena.KindArray {
			arrOff := args[1].RefOffset()
			n := vm.arena.ArrayLen(arrOff)
			callArgs = make([]value.Value, n)
			for i := uint32(0); i < n; i++ {
				callArgs[i] = vm.arena.ArrayGet(arrOff, i)
			}
		}
		return vm.callValue(thisVal, callThis, callArgs)
	}); err != nil {
		return err
	}
	if err := vm.setMethod(fp, "bind", func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		savedVals := len(vm.pinnedVals)
		vm.pinnedVals = append(vm.pinnedVals, &thisVal)
		bThis := value.Undefined()
		var rest []value.Value
		if len(args) > 0 {
			bThis = args[0]
			rest = args[1:]
		}
		vm.pinnedVals = append(vm.pinnedVals, &bThis)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()

		boundOff, err := vm.newNativeObject("bound", vm.boundNativeID)
		if err != nil {
			return value.Undefined(), err
		}
		savedOffs := len(vm.pinnedOffs)
		vm.pinnedOffs = append(vm.pinnedOffs, &boundOff)
		defer func() { vm.pinnedOffs = vm.pinnedOffs[:savedOffs] }()

		if err := vm.objectSetName(boundOff, slotBoundTarget, thisVal); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(boundOff, slotBoundThis, bThis); err != nil {
			return value.Undefined(), err
		}
		arrOff, err := vm.allocArray(uint32(len(rest)))
		if err != nil {
			return value.Undefined(), err
		}
		vm.pinnedOffs = append(vm.pinnedOffs, &arrOff)
		for i := range rest {
			if err := vm.arraySet(arrOff, uint32(i), rest[i]); err != nil {
				return value.Undefined(), err
			}
		}
		if err := vm.objectSetName(boundOff, slotBoundArgs, value.ObjectRef(arrOff)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(boundOff), nil
	}); err != nil {
		return err
	}

	// Global `Function` constructor. Dynamic code construction is excluded from
	// the fail-closed cut-list, so every call returns ErrUnsupportedSyntax: guest
	// strings are never compiled or evaluated, even through an indirect alias.
	ctorOff, err := vm.registerNative("Function", func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), libcm.ErrUnsupportedSyntax
	})
	if err != nil {
		return err
	}
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(fp), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(fp, vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.objectDefineProp(ctorOff, vm.atoms.length, value.Int32(1), arena.PropFlagLive); err != nil {
		return err
	}
	vm.arena.SetCellFlags(ctorOff, vm.arena.CellFlagsOf(ctorOff)|objFlagFrozen)

	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), "Function", value.ObjectRef(ctorOff))
}
