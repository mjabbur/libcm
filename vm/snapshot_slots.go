package vm

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

type restoredInternalSlotSummary struct {
	weakData      value.Value
	hasWeakData   bool
	syncStack     value.Value
	hasSyncStack  bool
	asyncStack    value.Value
	hasAsyncStack bool
	nativeID      value.Value
	hasNativeID   bool
	genID         value.Value
	hasGenID      bool
	bufData       value.Value
	hasBufData    bool
	bufMaxLen     value.Value
	hasBufMaxLen  bool
	bufImmutable  value.Value
	hasBufImm     bool
	viewBuf       value.Value
	hasViewBuf    bool
	viewOff       value.Value
	hasViewOff    bool
	viewLen       value.Value
	hasViewLen    bool
	viewKind      value.Value
	hasViewKind   bool
	agq           value.Value
	hasAGQ        bool
	finallyMode   value.Value
	hasFinMode    bool
	iterKind      value.Value
	hasIterKind   bool
	iterExecuting value.Value
	hasIterExec   bool
}

func summarizeRestoredInternalSlots(a *arena.Arena, entries []arena.PropEntry, sum *restoredInternalSlotSummary) {
	*sum = restoredInternalSlotSummary{}
	// First pass over the small slice of internal slots (typically 1-4) to collect
	// cross-referenced slot values without FindInternedString / ObjectGet lookups.
	for _, e := range entries {
		nb := a.StringBytes(e.KeyOff)
		name := unsafe.String(unsafe.SliceData(nb), len(nb))
		switch name {
		case slotWeakData:
			sum.weakData, sum.hasWeakData = e.Val, true
		case slotDisposableStack:
			sum.syncStack, sum.hasSyncStack = e.Val, true
		case slotAsyncDisposableStack:
			sum.asyncStack, sum.hasAsyncStack = e.Val, true
		case slotNativeID:
			sum.nativeID, sum.hasNativeID = e.Val, true
		case slotGenID:
			sum.genID, sum.hasGenID = e.Val, true
		case slotBufData:
			sum.bufData, sum.hasBufData = e.Val, true
		case slotBufMaxLen:
			sum.bufMaxLen, sum.hasBufMaxLen = e.Val, true
		case slotBufImmutable:
			sum.bufImmutable, sum.hasBufImm = e.Val, true
		case slotViewBuf:
			sum.viewBuf, sum.hasViewBuf = e.Val, true
		case slotViewOff:
			sum.viewOff, sum.hasViewOff = e.Val, true
		case slotViewLen:
			sum.viewLen, sum.hasViewLen = e.Val, true
		case slotViewKind:
			sum.viewKind, sum.hasViewKind = e.Val, true
		case slotAsyncGenQueue:
			sum.agq, sum.hasAGQ = e.Val, true
		case slotFinallyMode:
			sum.finallyMode, sum.hasFinMode = e.Val, true
		case slotIterKind:
			sum.iterKind, sum.hasIterKind = e.Val, true
		case slotIterExecuting:
			sum.iterExecuting, sum.hasIterExec = e.Val, true
		}
	}
}

func (vm *VM) checkRestoredInternalSlots(
	a *arena.Arena,
	off uint32,
	kind arena.CellKind,
	entries []arena.PropEntry,
	sum *restoredInternalSlotSummary,
	validCell func(uint32, arena.CellKind) bool,
) error {
	for _, e := range entries {
		nb := a.StringBytes(e.KeyOff)
		name := unsafe.String(unsafe.SliceData(nb), len(nb))
		if !vm.validRestoredSlotWithSummary(a, off, kind, name, e.Val, sum, validCell) {
			return fmt.Errorf("%w: invalid internal property %q (key cell %d) on cell %d", libcm.ErrSnapshotCorrupt, nb, e.KeyOff, off)
		}
	}
	return nil
}

func (vm *VM) validRestoredSlotWithSummary(
	a *arena.Arena,
	off uint32,
	kind arena.CellKind,
	name string,
	v value.Value,
	sum *restoredInternalSlotSummary,
	validCell func(uint32, arena.CellKind) bool,
) bool {
	ref := v.RefOffset()
	internal := func(k arena.CellKind) bool { return v == value.InternalRef(ref) && validCell(ref, k) }
	isObj := func(k arena.CellKind) bool { return v == value.ObjectRef(ref) && validCell(ref, k) }
	branded := func(flag uint16) bool { return isObj(arena.KindObject) && a.CellFlagsOf(ref)&^objFlagFrozen == flag }
	// Flags on Arrays and Closures have meanings independent of Object flags.
	var flags uint16
	if kind == arena.KindObject {
		flags = a.CellFlagsOf(off) &^ objFlagFrozen
	}
	plain := kind == arena.KindObject && flags == 0
	isNative := func(id int32) bool {
		return flags == objFlagNativeFn && sum.hasNativeID && sum.nativeID == value.Int32(id)
	}
	resolver := func() bool { return isNative(vm.resolveNativeID) || isNative(vm.rejectNativeID) }
	jsValue := !v.IsInternal() && !v.IsHole()
	trueValue := v == value.Bool(true)
	nonnegativeInt := v.IsInt32() && v.AsInt32() >= 0
	switch name {
	case slotMapEntries: // Map and Set intentionally use the same key.
		return (flags == objFlagMap || flags == objFlagSet) && internal(arena.KindValueArray) &&
			(flags == objFlagSet || a.ValueArrayLen(ref)%2 == 0)
	case slotURLParams:
		return flags == objFlagURLParams && internal(arena.KindValueArray) && a.ValueArrayLen(ref)%2 == 0
	case slotURLHref:
		return flags == objFlagURL && v.IsString()
	case slotURLParamsOwner:
		return flags == objFlagURLParams && branded(objFlagURL)
	case slotBufData:
		return flags == objFlagArrayBuffer && (v.IsNull() || internal(arena.KindByteArray))
	case slotBufMaxLen:
		return flags == objFlagArrayBuffer && v.IsNumber() // Range checked with the backing bytes.
	case slotBufImmutable:
		return flags == objFlagArrayBuffer && trueValue
	case slotViewBuf:
		return (flags == objFlagTypedArray || flags == objFlagDataView) && branded(objFlagArrayBuffer)
	case slotViewOff, slotViewLen:
		return (flags == objFlagTypedArray || flags == objFlagDataView) && v.IsInt32()
	case slotViewKind:
		return flags == objFlagTypedArray && nonnegativeInt
	case slotRegexSource, slotRegexFlags:
		return flags == objFlagRegExp && v.IsString()
	case slotDateMs:
		return flags == objFlagDate && v.IsNumber()
	case slotErrorStack:
		return flags == objFlagError && v.IsString()
	case slotGenID:
		return (flags == objFlagGenerator|objFlagIter || flags == objFlagGenerator|objFlagAsyncGen) && nonnegativeInt
	case slotAsyncGenQueue:
		return flags == objFlagGenerator|objFlagAsyncGen && internal(arena.KindValueArray)
	case slotNativeID:
		return flags == objFlagNativeFn && nonnegativeInt // Range checked against the native directory.
	case slotFuncName:
		return (kind == arena.KindClosure || flags == objFlagNativeFn) && trueValue
	case slotBoundTarget:
		return isNative(vm.boundNativeID) && isCallableInArena(a, v)
	case slotBoundThis:
		return isNative(vm.boundNativeID) && jsValue
	case slotBoundArgs:
		return isNative(vm.boundNativeID) && isObj(arena.KindArray)
	case slotPromiseID:
		return nonnegativeInt && (flags == objFlagPromise || resolver() ||
			(isNative(vm.finallyPassNativeID) && (!sum.hasFinMode || sum.finallyMode.IsUndefined())))
	case slotPromiseObj:
		return resolver() && branded(objFlagPromise)
	case slotAlreadyResolved:
		return resolver() && internal(arena.KindBoxCell) && a.BoxGet(ref).IsBool()
	case combElemGateSlot:
		return isNative(vm.combElemNativeID) && internal(arena.KindBoxCell) && a.BoxGet(ref).IsBool()
	case slotCapabilityState:
		if !isObj(arena.KindArray) {
			return false
		}
		if isNative(vm.capExecNativeID) {
			// A custom constructor may retain the executor without calling it.
			return true
		}
		return isNative(vm.combElemNativeID) && a.ArrayLen(ref) >= 4 &&
			a.ArrayGet(ref, 0).IsObject() && validCell(a.ArrayGet(ref, 0).RefOffset(), arena.KindArray)
	case slotCombinatorIndex:
		return isNative(vm.combElemNativeID) && nonnegativeInt
	case slotCombinatorMode:
		return isNative(vm.combElemNativeID) && nonnegativeInt && v.AsInt32() <= 6
	case slotFinallyMode:
		return isNative(vm.finallyPassNativeID) && v.IsInt32() && v.AsInt32() >= 1 && v.AsInt32() <= 4
	case slotFinallyCtor, slotFinallyHandler:
		return isNative(vm.finallyPassNativeID) && isCallableInArena(a, v)
	case slotFinallyValue:
		return isNative(vm.finallyPassNativeID) && jsValue
	case slotRevokeProxy:
		return isNative(vm.revokeProxyNativeID) && isObj(arena.KindProxy)
	case slotWeakData:
		return plain && (internal(arena.KindWeakMap) || internal(arena.KindWeakSet) ||
			internal(arena.KindWeakRef) || internal(arena.KindFinalizationRegistry))
	case slotDisposableStack, slotAsyncDisposableStack:
		return plain && (v.IsUndefined() || internal(arena.KindValueArray)) // Capability contents checked by restoredDisposal.
	case slotNonExtensible:
		return trueValue
	case slotPrimitiveVal:
		return plain && (v.IsBool() || v.IsNumber() || v.IsString() || v.IsSymbol() || v.IsBigInt())
	case slotArguments:
		return plain && trueValue
	case slotModuleSourceClassName:
		return plain && v.IsString()
	case slotRawJSON:
		return plain && a.CellFlagsOf(off)&objFlagFrozen != 0 && a.ObjectProto(off) == arena.NullOffset && v.IsString()
	case slotIterKind, slotIterIndex, slotIterTarget, slotIterExtra, slotIterNext, slotIterExecuting:
		if !sum.hasIterKind || !sum.iterKind.IsInt32() {
			return false
		}
		ik := sum.iterKind.AsInt32()
		helper := isIterHelperKind(ik) && sum.hasIterExec && sum.iterExecuting.IsBool()
		if (flags != objFlagIter && flags != objFlagIter|objFlagGenerator && !(plain && helper)) ||
			(ik < iterKindArray || ik > iterKindIterWindows) && ik != iterKindAsyncFromSyncReturn && !helper {
			return false
		}
		switch name {
		case slotIterKind:
			return v.IsInt32()
		case slotIterIndex:
			n := v.AsFloat64()
			return v.IsNumber() && n >= -2 && n <= float64(maxSafeInteger) && math.Trunc(n) == n &&
				(ik < iterKindMapEntries || ik > iterKindSetEntries || n <= math.MaxInt32)
		case slotIterTarget:
			if v.IsUndefined() {
				return true // Exhausted iterator (or a helper with multiple sources).
			}
			switch ik {
			case iterKindString:
				return v.IsString()
			case iterKindArray, iterKindKeysArray, iterKindMatchAll:
				return isObj(arena.KindArray)
			case iterKindMapEntries, iterKindMapKeys, iterKindMapValues:
				return branded(objFlagMap)
			case iterKindSetEntries, iterKindSetValues:
				return branded(objFlagSet)
			case iterKindTypedArray, iterKindTypedArrayKeys, iterKindTypedArrayEntries:
				return branded(objFlagTypedArray)
			case iterKindURLParamsEntries, iterKindURLParamsKeys, iterKindURLParamsValues:
				return branded(objFlagURLParams)
			case iterKindArrayLike, iterKindArrayKeys, iterKindArrayEntries:
				return jsValue && !v.IsNull()
			default:
				return v.IsObject()
			}
		case slotIterExecuting:
			return isIterHelperKind(ik) && v.IsBool()
		case slotIterNext:
			return (helper && jsValue) || (ik == iterKindAsyncFromSync && (v.IsUndefined() || isCallableInArena(a, v)))
		case slotIterExtra:
			if v.IsUndefined() {
				return true
			}
			switch ik {
			case iterKindIterTake, iterKindIterDrop, iterKindIterChunks:
				return v.IsNumber()
			case iterKindConcat:
				if !isObj(arena.KindArray) || a.ArrayLen(ref) < 4 {
					return false
				}
				items, pos := a.ArrayGet(ref, 1), a.ArrayGet(ref, 0)
				return items == value.InternalRef(items.RefOffset()) && validCell(items.RefOffset(), arena.KindValueArray) &&
					a.ValueArrayLen(items.RefOffset())%2 == 0 && pos.IsInt32() && pos.AsInt32() >= 0 &&
					uint32(pos.AsInt32()) <= a.ValueArrayLen(items.RefOffset())
			case iterKindRegExpMatchAll:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3 && a.ArrayGet(ref, 0).IsString() &&
					a.ArrayGet(ref, 1).IsBool() && a.ArrayGet(ref, 2).IsBool()
			case iterKindIterFlatMap:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3
			case iterKindIterWindows:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3 &&
					a.ArrayGet(ref, 2).IsObject() && validCell(a.ArrayGet(ref, 2).RefOffset(), arena.KindArray)
			case iterKindIterZip, iterKindIterZipKeyed:
				return isObj(arena.KindArray) && validZipState(a, ref, ik == iterKindIterZipKeyed, validCell)
			case iterKindIterMap, iterKindIterFilter:
				return isCallableInArena(a, v)
			case iterKindKeysArray, iterKindCustom, iterKindWrap, iterKindAsyncFromSync, iterKindAsyncFromSyncReturn, iterKindAsyncDelegate:
				// for-in saves its input; iterator wrappers cache .next even
				// when it is not callable (the error occurs on advancement).
				return jsValue
			}
		}
	}
	// In particular, do not allow unused slot names (e.g. slotFuncLength)
	// or internal references on new slots without a matching schema here.
	return false
}

// Check physical entries (including symbols), not property lookups. An accessor
// is the only public property allowed to hold an internal reference.
func (vm *VM) validateRestoredSlots(a *arena.Arena, off uint32, kind arena.CellKind, validCell func(uint32, arena.CellKind) bool) error {
	var badKey uint32
	var badName []byte
	ok := a.ObjectVisitProperties(off, func(key uint32, v value.Value, desc uint32) bool {
		var name []byte
		if a.CellKindOf(key) == arena.KindString {
			name = a.StringBytes(key)
		}
		var valid bool
		if len(name) != 0 && name[0] == 0 {
			valid = desc&arena.PropFlagAccessor == 0 && vm.validRestoredSlot(a, off, kind, string(name), v, validCell)
		} else {
			valid = !v.IsInternal() || (desc&arena.PropFlagAccessor != 0 &&
				v == value.InternalRef(v.RefOffset()) && validCell(v.RefOffset(), arena.KindAccessor))
		}
		badKey, badName = key, name
		return valid
	})
	if !ok {
		return fmt.Errorf("%w: invalid internal property %q (key cell %d) on cell %d", libcm.ErrSnapshotCorrupt, badName, badKey, off)
	}
	return nil
}

func (vm *VM) validRestoredSlot(a *arena.Arena, off uint32, kind arena.CellKind, name string, v value.Value, validCell func(uint32, arena.CellKind) bool) bool {
	ref := v.RefOffset()
	internal := func(k arena.CellKind) bool { return v == value.InternalRef(ref) && validCell(ref, k) }
	isObj := func(k arena.CellKind) bool { return v == value.ObjectRef(ref) && validCell(ref, k) }
	branded := func(flag uint16) bool { return isObj(arena.KindObject) && a.CellFlagsOf(ref)&^objFlagFrozen == flag }
	// Flags on Arrays and Closures have meanings independent of Object flags.
	var flags uint16
	if kind == arena.KindObject {
		flags = a.CellFlagsOf(off) &^ objFlagFrozen
	}
	plain := kind == arena.KindObject && flags == 0
	get := func(slot string) value.Value {
		atom, _ := a.FindInternedString(slot)
		if x, ok := a.ObjectGet(off, atom); ok {
			return x
		}
		return value.Undefined()
	}
	isNative := func(id int32) bool {
		return flags == objFlagNativeFn && get(slotNativeID) == value.Int32(id)
	}
	resolver := func() bool { return isNative(vm.resolveNativeID) || isNative(vm.rejectNativeID) }
	jsValue := !v.IsInternal() && !v.IsHole()
	trueValue := v == value.Bool(true)
	nonnegativeInt := v.IsInt32() && v.AsInt32() >= 0
	switch name {
	case slotMapEntries: // Map and Set intentionally use the same key.
		return (flags == objFlagMap || flags == objFlagSet) && internal(arena.KindValueArray) &&
			(flags == objFlagSet || a.ValueArrayLen(ref)%2 == 0)
	case slotURLParams:
		return flags == objFlagURLParams && internal(arena.KindValueArray) && a.ValueArrayLen(ref)%2 == 0
	case slotURLHref:
		return flags == objFlagURL && v.IsString()
	case slotURLParamsOwner:
		return flags == objFlagURLParams && branded(objFlagURL)
	case slotBufData:
		return flags == objFlagArrayBuffer && (v.IsNull() || internal(arena.KindByteArray))
	case slotBufMaxLen:
		return flags == objFlagArrayBuffer && v.IsNumber() // Range checked with the backing bytes.
	case slotBufImmutable:
		return flags == objFlagArrayBuffer && trueValue
	case slotViewBuf:
		return (flags == objFlagTypedArray || flags == objFlagDataView) && branded(objFlagArrayBuffer)
	case slotViewOff, slotViewLen:
		return (flags == objFlagTypedArray || flags == objFlagDataView) && v.IsInt32()
	case slotViewKind:
		return flags == objFlagTypedArray && nonnegativeInt
	case slotRegexSource, slotRegexFlags:
		return flags == objFlagRegExp && v.IsString()
	case slotDateMs:
		return flags == objFlagDate && v.IsNumber()
	case slotErrorStack:
		return flags == objFlagError && v.IsString()
	case slotGenID:
		return (flags == objFlagGenerator|objFlagIter || flags == objFlagGenerator|objFlagAsyncGen) && nonnegativeInt
	case slotAsyncGenQueue:
		return flags == objFlagGenerator|objFlagAsyncGen && internal(arena.KindValueArray)
	case slotNativeID:
		return flags == objFlagNativeFn && nonnegativeInt // Range checked against the native directory.
	case slotFuncName:
		return (kind == arena.KindClosure || flags == objFlagNativeFn) && trueValue
	case slotBoundTarget:
		return isNative(vm.boundNativeID) && isCallableInArena(a, v)
	case slotBoundThis:
		return isNative(vm.boundNativeID) && jsValue
	case slotBoundArgs:
		return isNative(vm.boundNativeID) && isObj(arena.KindArray)
	case slotPromiseID:
		return nonnegativeInt && (flags == objFlagPromise || resolver() ||
			(isNative(vm.finallyPassNativeID) && get(slotFinallyMode).IsUndefined()))
	case slotPromiseObj:
		return resolver() && branded(objFlagPromise)
	case slotAlreadyResolved:
		return resolver() && internal(arena.KindBoxCell) && a.BoxGet(ref).IsBool()
	case combElemGateSlot:
		return isNative(vm.combElemNativeID) && internal(arena.KindBoxCell) && a.BoxGet(ref).IsBool()
	case slotCapabilityState:
		if !isObj(arena.KindArray) {
			return false
		}
		if isNative(vm.capExecNativeID) {
			// A custom constructor may retain the executor without calling it.
			return true
		}
		return isNative(vm.combElemNativeID) && a.ArrayLen(ref) >= 4 &&
			a.ArrayGet(ref, 0).IsObject() && validCell(a.ArrayGet(ref, 0).RefOffset(), arena.KindArray)
	case slotCombinatorIndex:
		return isNative(vm.combElemNativeID) && nonnegativeInt
	case slotCombinatorMode:
		return isNative(vm.combElemNativeID) && nonnegativeInt && v.AsInt32() <= 6
	case slotFinallyMode:
		return isNative(vm.finallyPassNativeID) && v.IsInt32() && v.AsInt32() >= 1 && v.AsInt32() <= 4
	case slotFinallyCtor, slotFinallyHandler:
		return isNative(vm.finallyPassNativeID) && isCallableInArena(a, v)
	case slotFinallyValue:
		return isNative(vm.finallyPassNativeID) && jsValue
	case slotRevokeProxy:
		return isNative(vm.revokeProxyNativeID) && isObj(arena.KindProxy)
	case slotWeakData:
		return plain && (internal(arena.KindWeakMap) || internal(arena.KindWeakSet) ||
			internal(arena.KindWeakRef) || internal(arena.KindFinalizationRegistry))
	case slotDisposableStack, slotAsyncDisposableStack:
		return plain && (v.IsUndefined() || internal(arena.KindValueArray)) // Capability contents checked by restoredDisposal.
	case slotNonExtensible:
		return trueValue
	case slotPrimitiveVal:
		return plain && (v.IsBool() || v.IsNumber() || v.IsString() || v.IsSymbol() || v.IsBigInt())
	case slotArguments:
		return plain && trueValue
	case slotModuleSourceClassName:
		return plain && v.IsString()
	case slotRawJSON:
		return plain && a.CellFlagsOf(off)&objFlagFrozen != 0 && a.ObjectProto(off) == arena.NullOffset && v.IsString()
	case slotIterKind, slotIterIndex, slotIterTarget, slotIterExtra, slotIterNext, slotIterExecuting:
		k := get(slotIterKind)
		if !k.IsInt32() {
			return false
		}
		ik := k.AsInt32()
		helper := isIterHelperKind(ik) && get(slotIterExecuting).IsBool()
		if (flags != objFlagIter && flags != objFlagIter|objFlagGenerator && !(plain && helper)) ||
			(ik < iterKindArray || ik > iterKindIterWindows) && ik != iterKindAsyncFromSyncReturn && !helper {
			return false
		}
		switch name {
		case slotIterKind:
			return v.IsInt32()
		case slotIterIndex:
			n := v.AsFloat64()
			return v.IsNumber() && n >= -2 && n <= float64(maxSafeInteger) && math.Trunc(n) == n &&
				(ik < iterKindMapEntries || ik > iterKindSetEntries || n <= math.MaxInt32)
		case slotIterTarget:
			if v.IsUndefined() {
				return true // Exhausted iterator (or a helper with multiple sources).
			}
			switch ik {
			case iterKindString:
				return v.IsString()
			case iterKindArray, iterKindKeysArray, iterKindMatchAll:
				return isObj(arena.KindArray)
			case iterKindMapEntries, iterKindMapKeys, iterKindMapValues:
				return branded(objFlagMap)
			case iterKindSetEntries, iterKindSetValues:
				return branded(objFlagSet)
			case iterKindTypedArray, iterKindTypedArrayKeys, iterKindTypedArrayEntries:
				return branded(objFlagTypedArray)
			case iterKindURLParamsEntries, iterKindURLParamsKeys, iterKindURLParamsValues:
				return branded(objFlagURLParams)
			case iterKindArrayLike, iterKindArrayKeys, iterKindArrayEntries:
				return jsValue && !v.IsNull()
			default:
				return v.IsObject()
			}
		case slotIterExecuting:
			return isIterHelperKind(ik) && v.IsBool()
		case slotIterNext:
			return (helper && jsValue) || (ik == iterKindAsyncFromSync && (v.IsUndefined() || isCallableInArena(a, v)))
		case slotIterExtra:
			if v.IsUndefined() {
				return true
			}
			switch ik {
			case iterKindIterTake, iterKindIterDrop, iterKindIterChunks:
				return v.IsNumber()
			case iterKindConcat:
				if !isObj(arena.KindArray) || a.ArrayLen(ref) < 4 {
					return false
				}
				items, pos := a.ArrayGet(ref, 1), a.ArrayGet(ref, 0)
				return items == value.InternalRef(items.RefOffset()) && validCell(items.RefOffset(), arena.KindValueArray) &&
					a.ValueArrayLen(items.RefOffset())%2 == 0 && pos.IsInt32() && pos.AsInt32() >= 0 &&
					uint32(pos.AsInt32()) <= a.ValueArrayLen(items.RefOffset())
			case iterKindRegExpMatchAll:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3 && a.ArrayGet(ref, 0).IsString() &&
					a.ArrayGet(ref, 1).IsBool() && a.ArrayGet(ref, 2).IsBool()
			case iterKindIterFlatMap:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3
			case iterKindIterWindows:
				return isObj(arena.KindArray) && a.ArrayLen(ref) >= 3 &&
					a.ArrayGet(ref, 2).IsObject() && validCell(a.ArrayGet(ref, 2).RefOffset(), arena.KindArray)
			case iterKindIterZip, iterKindIterZipKeyed:
				return isObj(arena.KindArray) && validZipState(a, ref, ik == iterKindIterZipKeyed, validCell)
			case iterKindIterMap, iterKindIterFilter:
				return isCallableInArena(a, v)
			case iterKindKeysArray, iterKindCustom, iterKindWrap, iterKindAsyncFromSync, iterKindAsyncFromSyncReturn, iterKindAsyncDelegate:
				// for-in saves its input; iterator wrappers cache .next even
				// when it is not callable (the error occurs on advancement).
				return jsValue
			}
		}
	}
	// In particular, do not allow unused slot names (e.g. slotFuncLength)
	// or internal references on new slots without a matching schema here.
	return false
}

func validZipState(a *arena.Arena, off uint32, keyed bool, validCell func(uint32, arena.CellKind) bool) bool {
	if a.ArrayLen(off) < 7 {
		return false
	}
	mode, count, open := a.ArrayGet(off, 0), a.ArrayGet(off, 1), a.ArrayGet(off, 2)
	if !mode.IsInt32() || mode.AsInt32() < zipModeShortest || mode.AsInt32() > zipModeStrict ||
		!count.IsInt32() || count.AsInt32() < 0 || !open.IsInt32() || open.AsInt32() < 0 || open.AsInt32() > count.AsInt32() {
		return false
	}
	arrayOfCount := func(v value.Value) bool {
		return v.IsObject() && validCell(v.RefOffset(), arena.KindArray) &&
			a.ArrayDenseLen(v.RefOffset()) == uint32(count.AsInt32())
	}
	pad, keys := a.ArrayGet(off, 5), a.ArrayGet(off, 6)
	return arrayOfCount(a.ArrayGet(off, 3)) && arrayOfCount(a.ArrayGet(off, 4)) &&
		(pad.IsUndefined() || arrayOfCount(pad)) && (!keyed || arrayOfCount(keys))
}

func validCombElem(a *arena.Arena, off, gateAtom, stateAtom, idxAtom, modeAtom uint32, validCell func(uint32, arena.CellKind) bool) error {
	gate, desc, ok := a.ObjectGetEntry(off, gateAtom)
	if gateAtom == arena.NullOffset || !ok || desc&arena.PropFlagAccessor != 0 ||
		!snapshotBoxRef(gate, validCell) || !a.BoxGet(gate.RefOffset()).IsBool() {
		return fmt.Errorf("%w: combinator element %d has no valid gate box", libcm.ErrSnapshotCorrupt, off)
	}
	modeVal, desc, ok := a.ObjectGetEntry(off, modeAtom)
	if modeAtom == arena.NullOffset || !ok || desc&arena.PropFlagAccessor != 0 ||
		!modeVal.IsInt32() || modeVal.AsInt32() < 0 || modeVal.AsInt32() > 6 {
		return fmt.Errorf("%w: combinator element %d has invalid mode", libcm.ErrSnapshotCorrupt, off)
	}
	mode := modeVal.AsInt32()
	stateVal, desc, ok := a.ObjectGetEntry(off, stateAtom)
	if stateAtom == arena.NullOffset || !ok || desc&arena.PropFlagAccessor != 0 ||
		stateVal != value.ObjectRef(stateVal.RefOffset()) || !validCell(stateVal.RefOffset(), arena.KindArray) {
		return fmt.Errorf("%w: combinator element %d has invalid capability state", libcm.ErrSnapshotCorrupt, off)
	}
	stateOff := stateVal.RefOffset()
	keyedMode := mode == 4 || mode == 5 || mode == 6
	minLen := uint32(4)
	if keyedMode {
		minLen = 5
	}
	if a.ArrayLen(stateOff) < minLen {
		return fmt.Errorf("%w: combinator element %d capability state length %d < %d", libcm.ErrSnapshotCorrupt, off, a.ArrayLen(stateOff), minLen)
	}
	resArr := a.ArrayGet(stateOff, 0)
	if resArr != value.ObjectRef(resArr.RefOffset()) || !validCell(resArr.RefOffset(), arena.KindArray) {
		return fmt.Errorf("%w: combinator element %d has invalid results array", libcm.ErrSnapshotCorrupt, off)
	}
	resLen := a.ArrayLen(resArr.RefOffset())
	for slot := uint32(1); slot <= 2; slot++ {
		fn := a.ArrayGet(stateOff, slot)
		if fn != value.ObjectRef(fn.RefOffset()) || !validCell(fn.RefOffset(), arena.KindInvalid) || !isCallableInArena(a, fn) {
			return fmt.Errorf("%w: combinator element %d capability slot %d is not callable", libcm.ErrSnapshotCorrupt, off, slot)
		}
	}
	rem := a.ArrayGet(stateOff, 3)
	if !rem.IsInt32() || rem.AsInt32() < 0 {
		return fmt.Errorf("%w: combinator element %d has invalid remaining count", libcm.ErrSnapshotCorrupt, off)
	}
	if keyedMode {
		keysArr := a.ArrayGet(stateOff, 4)
		if keysArr != value.ObjectRef(keysArr.RefOffset()) || !validCell(keysArr.RefOffset(), arena.KindArray) ||
			a.ArrayLen(keysArr.RefOffset()) != resLen {
			return fmt.Errorf("%w: combinator element %d has invalid keys array", libcm.ErrSnapshotCorrupt, off)
		}
	}
	idxVal, desc, ok := a.ObjectGetEntry(off, idxAtom)
	if idxAtom == arena.NullOffset || !ok || desc&arena.PropFlagAccessor != 0 ||
		!idxVal.IsInt32() || idxVal.AsInt32() < 0 || uint32(idxVal.AsInt32()) >= resLen {
		return fmt.Errorf("%w: combinator element %d has invalid index", libcm.ErrSnapshotCorrupt, off)
	}
	return nil
}
