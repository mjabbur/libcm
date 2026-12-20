package vm

import (
	"errors"
	"fmt"
	"math"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

const builtinMethodFlags = arena.PropFlagWritable | arena.PropFlagConfigurable

func builtinArg(args []value.Value, i int) value.Value {
	if i >= len(args) {
		return value.Undefined()
	}
	return args[i]
}

func (vm *VM) linkBuiltinConstructorPrototype(ctor, wkProto uint32) error {
	defer vm.pinOff(&ctor)()
	if err := vm.objectDefineProp(ctor, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkProto)), arena.PropFlagLive); err != nil {
		return err
	}
	return vm.objectDefineProp(vm.getWellKnown(wkProto), vm.atoms.constructor, value.ObjectRef(ctor), builtinMethodFlags)
}

func (vm *VM) registerNative(name string, fn nativeFn) (uint32, error) {
	return vm.registerNativeKind(name, NativeStdlib, fn)
}

func (vm *VM) registerNativeLen(name string, length int32, fn nativeFn) (uint32, error) {
	id := vm.appendNative(nativeEntry{name: name, kind: NativeStdlib, length: length, fn: fn})
	return vm.newNativeObjectLen(name, id, length)
}

func (vm *VM) registerNativeCtor(name string, length int32, fn nativeFn) (uint32, error) {
	id := vm.appendNative(nativeEntry{name: name, kind: NativeStdlib, isCtor: true, length: length, fn: fn})
	return vm.newNativeObjectLen(name, id, length)
}

func (vm *VM) registerNativeCtorWithNewTarget(name string, length int32, fn nativeFn) (uint32, error) {
	id := vm.appendNative(nativeEntry{name: name, kind: NativeStdlib, isCtor: true, handlesNewTarget: true, length: length, fn: fn})
	return vm.newNativeObjectLen(name, id, length)
}

func (vm *VM) registerNativeKind(name string, kind NativeKind, fn nativeFn) (uint32, error) {
	id := vm.appendNative(nativeEntry{name: name, kind: kind, length: 0, fn: fn})
	return vm.newNativeObjectLen(name, id, 0)
}

func (vm *VM) registerInternalNativeID(name string) int32 {
	return vm.registerInternalNativeIDLen(name, 0)
}

func (vm *VM) registerInternalNativeIDLen(name string, length int32) int32 {
	return vm.appendNative(nativeEntry{
		name:   name,
		length: length,
		kind:   NativeStdlib,
		fn: func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return value.Undefined(), nil
		},
	})
}

func (vm *VM) newNativeObject(name string, id int32) (uint32, error) {
	return vm.newNativeObjectLen(name, id, 0)
}

func (vm *VM) newNativeObjectLen(name string, id int32, length int32) (uint32, error) {
	fnProto := vm.arena.GetRoot(arena.RootFunctionProto)
	off, err := vm.arena.AllocObjectWithPropCap(fnProto, 2)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		fnProto = vm.arena.GetRoot(arena.RootFunctionProto)
		off, err = vm.arena.AllocObjectWithPropCap(fnProto, 2)
	}
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(off, objFlagNativeFn)
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, off)
	if err := vm.objectDefineProp(off, vm.atoms.slotNativeID, value.Int32(id), arena.PropFlagDefault); err != nil {
		vm.pinOffs = vm.pinOffs[:po]
		return arena.NullOffset, err
	}
	off = vm.pinOffs[po]
	if entry, ok := vm.nativeAt(int(id)); ok {
		if name != entry.name {
			sOff, err := vm.internString(name)
			if err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return arena.NullOffset, err
			}
			off = vm.pinOffs[po]
			if err := vm.objectDefineProp(off, vm.atoms.name, value.StringRef(sOff), arena.PropFlagConfigurable); err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return arena.NullOffset, err
			}
			off = vm.pinOffs[po]
		}
		if length != entry.length {
			if err := vm.objectDefineProp(off, vm.atoms.length, value.Int32(length), arena.PropFlagConfigurable); err != nil {
				vm.pinOffs = vm.pinOffs[:po]
				return arena.NullOffset, err
			}
			off = vm.pinOffs[po]
		}
	}
	vm.pinOffs = vm.pinOffs[:po]
	return off, nil
}

func (vm *VM) setMethod(objOff uint32, name string, fn nativeFn) error {
	return vm.setMethodLen(objOff, name, 0, fn)
}

func (vm *VM) setMethodLen(objOff uint32, name string, length int32, fn nativeFn) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff, arena.NullOffset)
	fnOff, err := vm.registerNativeLen(name, length, fn)
	if err != nil {
		vm.pinOffs = vm.pinOffs[:po]
		return err
	}
	vm.pinOffs[po+1] = fnOff
	ka, err := vm.internString(name)
	objOff = vm.pinOffs[po]
	fnOff = vm.pinOffs[po+1]
	vm.pinOffs = vm.pinOffs[:po]
	if err != nil {
		return err
	}
	return vm.objectDefineProp(objOff, ka, value.ObjectRef(fnOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
}

func (vm *VM) initStdlib() error {
	// Pre-intern internal slot keys and hot property names so read-only lookups never allocate.
	preIntern := []string{
		slotNativeID, slotMapEntries, slotSetEntries, slotRegexSource, slotRegexFlags,
		slotDateMs, slotIterKind, slotIterTarget, slotIterIndex, slotIterExtra,
		slotFuncName, slotFuncLength, slotBoundTarget, slotBoundThis, slotBoundArgs,
		slotPromiseID, slotPromiseObj, slotAlreadyResolved, slotGenID,
		slotAsyncGenQueue, slotBufData, slotViewBuf, slotViewOff, slotViewLen, slotViewKind,
		slotURLHref, slotURLParams, slotURLParamsOwner,
		slotWeakData, slotRevokeProxy, slotNonExtensible, slotErrorStack,
		slotDisposableStack, slotAsyncDisposableStack,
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

	arrProto, err := vm.allocArray(0)
	if err != nil {
		return err
	}
	vm.arena.SetArrayProto(arrProto, vm.arena.GetRoot(arena.RootObjectProto))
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
	if err := allocProto(wkURIErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkEvalErrorProto, vm.arena.GetRoot(arena.RootErrorProto)); err != nil {
		return err
	}
	if err := allocProto(wkIteratorProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	for _, wkIter := range []uint32{
		wkArrayIteratorProto,
		wkStringIteratorProto,
		wkMapIteratorProto,
		wkSetIteratorProto,
		wkWrapForValidIteratorProto,
		wkIteratorHelperProto,
		wkRegExpStringIteratorProto,
	} {
		if err := allocProto(wkIter, vm.getWellKnown(wkIteratorProto)); err != nil {
			return err
		}
	}
	if err := allocProto(wkAsyncIteratorProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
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
	if err := allocProto(wkGeneratorProto, vm.getWellKnown(wkIteratorProto)); err != nil {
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
	if err := allocProto(wkAsyncGeneratorProto, vm.getWellKnown(wkAsyncIteratorProto)); err != nil {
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
		wkUint32ArrayProto, wkFloat16ArrayProto, wkFloat32ArrayProto, wkFloat64ArrayProto,
		wkBigInt64ArrayProto, wkBigUint64ArrayProto,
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
	if err := allocProto(wkGeneratorFunctionProto, vm.arena.GetRoot(arena.RootFunctionProto)); err != nil {
		return err
	}
	if err := allocProto(wkAsyncGeneratorFunctionProto, vm.arena.GetRoot(arena.RootFunctionProto)); err != nil {
		return err
	}
	if err := allocProto(wkAsyncFunctionProto, vm.arena.GetRoot(arena.RootFunctionProto)); err != nil {
		return err
	}
	if err := allocProto(wkAbstractModuleSourceProto, vm.arena.GetRoot(arena.RootObjectProto)); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkGeneratorFunctionProto), vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkGeneratorProto)), arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkGeneratorProto), vm.atoms.constructor, value.ObjectRef(vm.getWellKnown(wkGeneratorFunctionProto)), arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkAsyncGeneratorFunctionProto), vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkAsyncGeneratorProto)), arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkAsyncGeneratorProto), vm.atoms.constructor, value.ObjectRef(vm.getWellKnown(wkAsyncGeneratorFunctionProto)), arena.PropFlagConfigurable); err != nil {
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
	// Install [Symbol.toStringTag] on GeneratorFunction.prototype, AsyncGeneratorFunction.prototype, AsyncFunction.prototype.
	if symTag := vm.getWellKnown(wkSymToStringTag); symTag != arena.NullOffset {
		uTag := vm.pinOff(&symTag)
		for _, pair := range []struct {
			wk  uint32
			tag string
		}{
			{wkGeneratorFunctionProto, "GeneratorFunction"},
			{wkAsyncGeneratorFunctionProto, "AsyncGeneratorFunction"},
			{wkAsyncFunctionProto, "AsyncFunction"},
		} {
			protoOff := vm.getWellKnown(pair.wk)
			if protoOff == arena.NullOffset {
				continue
			}
			uP := vm.pinOff(&protoOff)
			tagStr, err := vm.internString(pair.tag)
			if err != nil {
				uP()
				uTag()
				return err
			}
			err = vm.objectDefineProp(protoOff, symTag, value.StringRef(tagStr), arena.PropFlagConfigurable)
			uP()
			if err != nil {
				uTag()
				return err
			}
		}
		uTag()
	}
	// Populate Function.prototype[Symbol.hasInstance] (ES262 20.2.3.6).
	if symHasInst := vm.getWellKnown(wkSymHasInstance); symHasInst != arena.NullOffset {
		uSym := vm.pinOff(&symHasInst)
		hasInstFn, err := vm.registerNativeLen("[Symbol.hasInstance]", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
			v := value.Undefined()
			if len(args) > 0 {
				v = args[0]
			}
			ok, err := vm.ordinaryHasInstance(thisVal, v)
			if err != nil {
				return value.Undefined(), err
			}
			return value.Bool(ok), nil
		})
		uSym()
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootFunctionProto), symHasInst, value.ObjectRef(hasInstFn), arena.PropFlagLive); err != nil {
			return err
		}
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
	if err := vm.initIteratorStdlib(); err != nil {
		return err
	}
	if err := vm.initDisposableStacks(); err != nil {
		return err
	}
	if err := vm.initAbstractModuleSourceStdlib(); err != nil {
		return err
	}

	// Wire [Symbol.iterator] onto built-in iterable prototypes.
	if err := vm.initBuiltinIterators(); err != nil {
		return err
	}

	// Global constants and aliases.
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	uG := vm.pinOff(&g)
	defer uG()
	if err := vm.defineBuiltinProp(g, "undefined", value.Undefined(), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.defineBuiltinProp(g, "NaN", value.Number(math.NaN()), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.defineBuiltinProp(g, "Infinity", value.Number(math.Inf(1)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.defineGlobal("globalThis", value.ObjectRef(g)); err != nil {
		return err
	}
	if err := vm.defineGlobal("global", value.ObjectRef(g)); err != nil {
		return err
	}

	// Global `eval` stub (ES262 19.2.1). Dynamic evaluation is excluded by the
	// docs/SPEC.md fail-closed cut-list: referencing `eval` (e.g. `this === eval`)
	// succeeds without ReferenceError, while any runtime call (indirect eval,
	// `.call`, `.apply`) returns ErrUnsupportedSyntax just like `Function`.
	evalOff, err := vm.registerNativeLen("eval", 1, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), fmt.Errorf("%w: dynamic code evaluation ('eval') is not supported", libcm.ErrUnsupportedSyntax)
	})
	if err != nil {
		return err
	}
	if err := vm.defineGlobal("eval", value.ObjectRef(evalOff)); err != nil {
		return err
	}

	// Built-in prototypes and constructors remain mutable per ECMAScript; per-VM
	// isolation is guaranteed by BaseImage arena cloning (NewFromBase).

	// Register fixed internal native IDs used by dynamic function objects
	// (bound functions, Promise resolve/reject, Promise.finally continuation)
	// so runtime execution never mutates vm.natives and snapshots remain 100% portable.
	vm.boundNativeID = vm.registerInternalNativeID("bound")
	vm.resolveNativeID = vm.registerInternalNativeIDLen("", 1)
	vm.rejectNativeID = vm.registerInternalNativeIDLen("", 1)
	vm.finallyPassNativeID = vm.registerInternalNativeIDLen("", 1)
	vm.revokeProxyNativeID = vm.registerInternalNativeIDLen("", 0)
	vm.capExecNativeID = vm.registerInternalNativeIDLen("", 2)
	vm.combElemNativeID = vm.registerInternalNativeIDLen("", 1)
	vm.stdlibNativeCount = uint32(vm.nativeCount())

	if err := vm.initDecoratorMetadataSymbol(); err != nil {
		return err
	}

	// Reset fuel counter after stdlib bootstrap so user script gets its full FuelLimit.
	vm.fuelUsed = 0
	return nil
}

func (vm *VM) initFunctionProto() error {
	fp := vm.arena.GetRoot(arena.RootFunctionProto)
	// Per ES262 20.2.3, Function.prototype is itself a callable non-constructor
	// function object returning undefined, with own length=0 and name="".
	fpID := vm.registerInternalNativeID("")
	vm.arena.SetCellFlags(fp, objFlagNativeFn)
	if err := vm.objectSetName(fp, slotNativeID, value.Int32(fpID)); err != nil {
		return err
	}
	if err := vm.objectDefineProp(fp, vm.atoms.length, value.Int32(0), arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.objectDefineProp(fp, vm.atoms.name, value.StringRef(vm.atoms.empty), arena.PropFlagConfigurable); err != nil {
		return err
	}
	throwTypeErrFn, err := vm.registerNative("", func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), vm.throwNewError("TypeError", "'caller', 'callee', and 'arguments' properties may not be accessed on strict mode functions or the arguments objects for calls to them")
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkThrowTypeErrorFn, throwTypeErrFn)
	uTTE := vm.pinOff(&throwTypeErrFn)
	defer uTTE()
	if err := vm.objectDefineProp(throwTypeErrFn, vm.atoms.length, value.Int32(0), 0); err != nil {
		return err
	}
	if err := vm.objectDefineProp(throwTypeErrFn, vm.atoms.name, value.StringRef(vm.atoms.empty), 0); err != nil {
		return err
	}
	if err := vm.objectSetName(throwTypeErrFn, slotFuncName, value.Bool(true)); err != nil {
		return err
	}
	if err := vm.setIntegrityLevel(value.ObjectRef(throwTypeErrFn), true); err != nil {
		return err
	}
	for _, pname := range []string{"caller", "arguments"} {
		accOff, err := vm.allocAccessor(throwTypeErrFn, throwTypeErrFn)
		if err != nil {
			return err
		}
		uAcc := vm.pinOff(&accOff)
		ka, err := vm.internString(pname)
		if err != nil {
			uAcc()
			return err
		}
		err = vm.objectDefineProp(fp, ka, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
		uAcc()
		if err != nil {
			return err
		}
	}
	if err := vm.setMethodLen(fp, "toString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isCallable(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "Function.prototype.toString requires that 'this' be a Function")
		}
		if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindClosure {
			tmplOff, _, _ := vm.arena.ClosureHandles(thisVal.RefOffset())
			pid := int(vm.arena.CellFlagsOf(tmplOff))
			if p, ok := vm.protoAt(pid); ok && p != nil && p.SourceText != "" {
				off, err := vm.allocString(p.SourceText)
				if err != nil {
					return value.Undefined(), err
				}
				return value.StringRef(off), nil
			}
		}
		off, err := vm.allocString("function () { [native code] }")
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(fp, "call", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !vm.isCallable(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "Function.prototype.call called on non-function")
		}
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
	if err := vm.setMethodLen(fp, "apply", 2, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !vm.isCallable(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "Function.prototype.apply called on non-function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var callThis value.Value = value.Undefined()
		var callArgs []value.Value
		if len(args) > 0 {
			callThis = args[0]
		}
		uCallThis := vm.pinVal(&callThis)
		defer uCallThis()
		if len(args) > 1 && !args[1].IsUndefined() && !args[1].IsNull() {
			argArray := args[1]
			if !argArray.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "CreateListFromArrayLike called on non-object")
			}
			uArr := vm.pinVal(&argArray)
			defer uArr()
			if vm.arena.CellKindOf(argArray.RefOffset()) == arena.KindArray {
				arrOff := argArray.RefOffset()
				n := vm.arena.ArrayLen(arrOff)
				if n > maxApplyArgs {
					return value.Undefined(), vm.throwNewError("RangeError", "Too many arguments passed to Function.prototype.apply")
				}
				if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
					return value.Undefined(), err
				}
				callArgs = make([]value.Value, n)
				for i := uint32(0); i < n; i++ {
					v := vm.arena.ArrayGet(arrOff, i)
					if v.IsHole() {
						v = value.Undefined()
					}
					callArgs[i] = v
				}
			} else {
				lenVal, err := vm.getPropertyAtom(argArray, vm.atoms.length)
				if err != nil {
					return value.Undefined(), err
				}
				lf, err := vm.toNumberVal(lenVal)
				if err != nil {
					return value.Undefined(), err
				}
				var n uint32
				if !math.IsNaN(lf) && lf > 0 {
					if math.IsInf(lf, 1) || lf > maxApplyArgs {
						return value.Undefined(), vm.throwNewError("RangeError", "Too many arguments passed to Function.prototype.apply")
					}
					n = uint32(math.Trunc(lf))
				}
				if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
					return value.Undefined(), err
				}
				callArgs = make([]value.Value, n)
				for i := uint32(0); i < n; i++ {
					el, err := vm.getElem(argArray, value.Int32(int32(i)))
					if err != nil {
						return value.Undefined(), err
					}
					callArgs[i] = el
				}
			}
		}
		return vm.callValue(thisVal, callThis, callArgs)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(fp, "bind", 1, func(vm *VM, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !vm.isCallable(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "Bind must be called on a function")
		}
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

		// ES262 20.2.3.2 steps 5-11: compute bound length and name from Target.
		var boundLen float64
		hasLen, err := vm.objectHasOwn(thisVal, value.StringRef(vm.atoms.length))
		if err != nil {
			return value.Undefined(), err
		}
		if hasLen.AsBool() {
			tLen, err := vm.getPropertyAtom(thisVal, vm.atoms.length)
			if err != nil {
				return value.Undefined(), err
			}
			if tLen.IsNumber() {
				f := tLen.AsFloat64()
				if !math.IsNaN(f) {
					if math.IsInf(f, 1) {
						boundLen = f
					} else if !math.IsInf(f, -1) {
						l := math.Trunc(f) - float64(len(rest))
						if l > 0 {
							boundLen = l
						}
					}
				}
			}
		}
		tNameVal, err := vm.getPropertyAtom(thisVal, vm.atoms.name)
		if err != nil {
			return value.Undefined(), err
		}
		boundName := "bound "
		if tNameVal.IsString() {
			boundName += vm.arena.ReadString(tNameVal.RefOffset())
		}

		boundOff, err := vm.newNativeObjectLen(boundName, vm.boundNativeID, 0)
		if err != nil {
			return value.Undefined(), err
		}
		savedOffs := len(vm.pinnedOffs)
		vm.pinnedOffs = append(vm.pinnedOffs, &boundOff)
		defer func() { vm.pinnedOffs = vm.pinnedOffs[:savedOffs] }()
		if err := vm.objectDefineProp(boundOff, vm.atoms.length, value.NumberOrInt32(boundLen), arena.PropFlagConfigurable); err != nil {
			return value.Undefined(), err
		}
		bNameOff, err := vm.internString(boundName)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(boundOff, vm.atoms.name, value.StringRef(bNameOff), arena.PropFlagConfigurable); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(boundOff, slotFuncName, value.Bool(true)); err != nil {
			return value.Undefined(), err
		}

		// Preserve Target's [[Prototype]] per ES262 BoundFunctionCreate.
		if thisVal.IsObject() {
			if tp := vm.protoOf(thisVal.RefOffset()); tp != arena.NullOffset {
				vm.arena.SetObjectProto(boundOff, tp)
			}
		}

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
	ctorOff, err := vm.registerNativeCtor("Function", 1, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return value.Undefined(), fmt.Errorf("%w: dynamic code evaluation ('Function') is not supported", libcm.ErrUnsupportedSyntax)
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

	// Intrinsic-only function-family constructors (%GeneratorFunction%, %AsyncGeneratorFunction%, %AsyncFunction%).
	// Fail-closed on invocation/construction, matching `Function`.
	for _, spec := range []struct {
		name string
		wk   uint32
	}{
		{"GeneratorFunction", wkGeneratorFunctionProto},
		{"AsyncGeneratorFunction", wkAsyncGeneratorFunctionProto},
		{"AsyncFunction", wkAsyncFunctionProto},
	} {
		subCtorOff, err := vm.registerNativeCtor(spec.name, 1, func(vm *VM, _ value.Value, _ []value.Value, _ bool) (value.Value, error) {
			return value.Undefined(), fmt.Errorf("%w: dynamic code evaluation ('%s') is not supported", libcm.ErrUnsupportedSyntax, spec.name)
		})
		if err != nil {
			return err
		}
		uSub := vm.pinOff(&subCtorOff)
		if _, err := vm.setPrototypeOfBool(value.ObjectRef(subCtorOff), value.ObjectRef(ctorOff)); err != nil {
			uSub()
			return err
		}
		subProtoOff := vm.getWellKnown(spec.wk)
		if subProtoOff != arena.NullOffset {
			uProto := vm.pinOff(&subProtoOff)
			if err := vm.objectDefineProp(subCtorOff, vm.atoms.prototype, value.ObjectRef(subProtoOff), arena.PropFlagLive); err != nil {
				uProto()
				uSub()
				return err
			}
			if err := vm.objectDefineProp(subProtoOff, vm.atoms.constructor, value.ObjectRef(subCtorOff), arena.PropFlagConfigurable); err != nil {
				uProto()
				uSub()
				return err
			}
			uProto()
		}
		uSub()
	}

	return vm.defineGlobal("Function", value.ObjectRef(ctorOff))
}

func (vm *VM) defineBuiltinProp(objOff uint32, name string, val value.Value, flags uint32) error {
	po := len(vm.pinOffs)
	pv := len(vm.pinVals)
	vm.pinOffs = append(vm.pinOffs, objOff)
	vm.pinVals = append(vm.pinVals, val)
	ka, err := vm.internString(name)
	objOff = vm.pinOffs[po]
	val = vm.pinVals[pv]
	vm.pinOffs = vm.pinOffs[:po]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return err
	}
	return vm.objectDefineProp(objOff, ka, val, flags)
}

func (vm *VM) defineGlobal(name string, val value.Value) error {
	return vm.defineBuiltinProp(vm.arena.GetRoot(arena.RootGlobalObject), name, val, arena.PropFlagWritable|arena.PropFlagConfigurable)
}
