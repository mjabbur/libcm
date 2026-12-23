package vm

import (
	"math"
	"strconv"
	"strings"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

const (
	maxSafeInt            int64 = (1 << 53) - 1 // 9007199254740991
	sparseSkipThreshold   int64 = 256
	sparseDenseIndexLimit int64 = 1 << 16
)

func (vm *VM) toIntegerOrInfinity(v value.Value) (float64, error) {
	f, err := vm.toNumberVal(v)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || f == 0 {
		return 0, nil
	}
	if math.IsInf(f, 0) {
		return f, nil
	}
	return math.Trunc(f), nil
}

func clampIndex(idx, length int) int {
	if idx < 0 {
		idx = length + idx
		if idx < 0 {
			return 0
		}
		return idx
	}
	if idx > length {
		return length
	}
	return idx
}

func clampRelativeIndex(rel float64, length int64) int64 {
	if math.IsInf(rel, -1) {
		return 0
	}
	if math.IsInf(rel, 1) {
		return length
	}
	if rel < 0 {
		k := float64(length) + rel
		if k <= 0 {
			return 0
		}
		return int64(k)
	}
	if rel >= float64(length) {
		return length
	}
	return int64(rel)
}

// arrayCreateWithLen implements ES262 ArrayCreate(length).
// Throws RangeError if length > 2^32 - 1, and avoids pre-allocating huge backing storage for sparse lengths.
func (vm *VM) arrayCreateWithLen(length int64) (uint32, error) {
	if length < 0 || length > math.MaxUint32 {
		return arena.NullOffset, vm.throwNewError("RangeError", "Invalid array length")
	}
	initCap := uint32(length)
	if initCap > 4096 {
		initCap = 0
	}
	arrOff, err := vm.allocArray(initCap)
	if err != nil {
		return arena.NullOffset, err
	}
	if length > 0 {
		vm.arena.SetArrayLen(arrOff, uint32(length))
	}
	return arrOff, nil
}

func parseCanonicalIndex(s string) (int64, bool) {
	if len(s) == 0 || len(s) > 16 {
		return 0, false
	}
	if s == "0" {
		return 0, true
	}
	if s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	var v int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	if v > maxSafeInt {
		return 0, false
	}
	return v, true
}

// compareStringUTF16Metered compares two WTF-8 strings lexicographically by
// UTF-16 code units with zero heap allocations and fuel metering proportional
// to compared code units.
func (vm *VM) compareStringUTF16Metered(a, b string) (int, error) {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	i := 0
	for i < minLen && a[i] < 0x80 && b[i] < 0x80 {
		if (i & 31) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1, nil
			}
			return 1, nil
		}
		i++
	}
	if i == len(a) && i == len(b) {
		return 0, nil
	}
	if i == len(a) {
		return -1, nil
	}
	if i == len(b) {
		return 1, nil
	}
	ia, ib := i, i
	var pendA, pendB uint16
	steps := 0
	for {
		if (steps & 31) == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return 0, err
			}
		}
		steps++
		ua, nextA, nextPendA, okA := nextUTF16CodeUnit(a, ia, pendA)
		ub, nextB, nextPendB, okB := nextUTF16CodeUnit(b, ib, pendB)
		if !okA && !okB {
			return 0, nil
		}
		if !okA {
			return -1, nil
		}
		if !okB {
			return 1, nil
		}
		if ua < ub {
			return -1, nil
		}
		if ua > ub {
			return 1, nil
		}
		ia, pendA = nextA, nextPendA
		ib, pendB = nextB, nextPendB
	}
}

func (vm *VM) isArrayValue(v value.Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	cur := v.RefOffset()
	for vm.arena.CellKindOf(cur) == arena.KindProxy {
		targetOff, _, err := vm.proxyParts(cur, "Array.isArray")
		if err != nil {
			return false, err
		}
		cur = targetOff
	}
	return vm.arena.CellKindOf(cur) == arena.KindArray, nil
}

// isPristineArraySpecies returns true when orig is an ordinary dense-header KindArray
// inheriting directly from Array.prototype, Array.prototype.constructor === Array, and
// Array[Symbol.species] is still the original built-in getter.
func (vm *VM) isPristineArraySpecies(orig value.Value) bool {
	if !orig.IsObject() || !vm.collectionIDs.ready || vm.restoredFromSnapshot {
		return false
	}
	off := orig.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindArray || vm.arena.ArrayPropTable(off) != arena.NullOffset {
		return false
	}
	hot := vm.hot
	gcEpoch := vm.gcEpoch
	protoEpoch := vm.arena.PrototypeEpoch()
	if hot.arraySpeciesGCEpoch == gcEpoch && hot.arraySpeciesProtoEpoch == protoEpoch {
		if vm.arena.ArrayProto(off) != hot.arraySpeciesArrProto {
			return false
		}
		spVal, spFlags, ok := vm.arena.ObjectGetEntry(hot.arraySpeciesArrCtor, hot.arraySpeciesSym)
		if !ok || (spFlags&arena.PropFlagAccessor) == 0 || !spVal.IsInternal() || spVal.RefOffset() != hot.arraySpeciesAccOff {
			return false
		}
		g, _ := vm.arena.AccessorHandles(hot.arraySpeciesAccOff)
		return g == hot.arraySpeciesGetter
	}
	return vm.checkAndCachePristineArraySpecies(off, gcEpoch)
}

//go:noinline
func (vm *VM) checkAndCachePristineArraySpecies(off, gcEpoch uint32) bool {
	hot := vm.hot
	if !vm.ensureMethodProtosWatched(gcEpoch) {
		return false
	}
	arrProto := hot.methodProtos[1]
	if vm.arena.ArrayProto(off) != arrProto {
		return false
	}
	arrCtor := vm.getWellKnown(wkArrayCtor)
	if arrCtor == arena.NullOffset {
		return false
	}
	ctorVal, ctorFlags, ok := vm.arena.ObjectGetEntry(arrProto, vm.atoms.constructor)
	if !ok || (ctorFlags&arena.PropFlagAccessor) != 0 || !ctorVal.IsObject() || ctorVal.RefOffset() != arrCtor {
		return false
	}
	symSpecies := vm.getWellKnown(wkSymSpecies)
	if symSpecies == arena.NullOffset {
		return false
	}
	spVal, spFlags, ok := vm.arena.ObjectGetEntry(arrCtor, symSpecies)
	if !ok || (spFlags&arena.PropFlagAccessor) == 0 || !spVal.IsInternal() {
		return false
	}
	accOff := spVal.RefOffset()
	if vm.arena.CellKindOf(accOff) != arena.KindAccessor {
		return false
	}
	getterOff, _ := vm.arena.AccessorHandles(accOff)
	if getterOff == arena.NullOffset {
		return false
	}
	nidVal, ok := vm.arena.ObjectGet(getterOff, vm.atoms.slotNativeID)
	if !ok || !nidVal.IsInt32() || nidVal.AsInt32() != vm.collectionIDs.arraySpecies {
		return false
	}
	hot.arraySpeciesGCEpoch = gcEpoch
	hot.arraySpeciesProtoEpoch = vm.arena.PrototypeEpoch()
	hot.arraySpeciesArrProto = arrProto
	hot.arraySpeciesArrCtor = arrCtor
	hot.arraySpeciesSym = symSpecies
	hot.arraySpeciesAccOff = accOff
	hot.arraySpeciesGetter = getterOff
	return true
}

// arraySpeciesCreate implements ES262 ArraySpeciesCreate(originalArray, length).
// Returns (resultObj, isPlainArray, err).
func (vm *VM) arraySpeciesCreate(orig value.Value, length int64) (value.Value, bool, error) {
	return vm.arraySpeciesCreateWithCap(orig, length, 0)
}

func (vm *VM) arraySpeciesCreateWithCap(orig value.Value, length int64, capHint uint32) (value.Value, bool, error) {
	if vm.isPristineArraySpecies(orig) {
		var arrOff uint32
		var err error
		if length == 0 && capHint > 0 {
			arrOff, err = vm.allocArrayWithCapHint(0, capHint)
		} else {
			arrOff, err = vm.arrayCreateWithLen(length)
		}
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, orig, value.Undefined())
	defer vm.popPinVals(pv)

	isArr, err := vm.isArrayValue(orig)
	orig = vm.pinVals[pv]
	if err != nil {
		return value.Undefined(), false, err
	}
	if !isArr {
		arrOff, err := vm.arrayCreateWithLen(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}

	cVal, err := vm.getPropertyAtom(orig, vm.atoms.constructor)
	if err != nil {
		return value.Undefined(), false, err
	}
	vm.pinVals[pv+1] = cVal

	if cVal.IsObject() {
		symSpecies := vm.getWellKnown(wkSymSpecies)
		if symSpecies != arena.NullOffset {
			cVal, err = vm.getPropertyAtom(cVal, symSpecies)
			if err != nil {
				return value.Undefined(), false, err
			}
			if cVal.IsNull() {
				cVal = value.Undefined()
			}
			vm.pinVals[pv+1] = cVal
		}
	}

	if cVal.IsUndefined() {
		arrOff, err := vm.arrayCreateWithLen(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	if !vm.isConstructor(cVal) {
		return value.Undefined(), false, vm.throwNewError("TypeError", "Species is not a constructor")
	}
	if cVal.IsObject() && cVal.RefOffset() == vm.getWellKnown(wkArrayCtor) {
		arrOff, err := vm.arrayCreateWithLen(length)
		if err != nil {
			return value.Undefined(), false, err
		}
		return value.ObjectRef(arrOff), true, nil
	}
	res, err := vm.constructValue(cVal, cVal, []value.Value{value.NumberOrInt32(float64(length))})
	if err != nil {
		return value.Undefined(), false, err
	}
	return res, false, nil
}

// createDataPropOrThrow implements ES262 CreateDataPropertyOrThrow for integer index keys.
func (vm *VM) createDataPropOrThrow(obj value.Value, isPlainArr bool, idx int64, val value.Value) error {
	if isPlainArr && idx >= 0 && idx < math.MaxUint32 && obj.IsObject() && vm.arena.CellKindOf(obj.RefOffset()) == arena.KindArray {
		off := obj.RefOffset()
		fl := vm.arena.CellFlagsOf(off)
		if (fl & (objFlagFrozen | arrFlagNonExtensible | arrFlagLengthNonWritable)) == 0 {
			if idx < sparseDenseIndexLimit && vm.arena.ArrayPropTable(off) == arena.NullOffset {
				return vm.arraySet(off, uint32(idx), val)
			}
			if idx >= sparseDenseIndexLimit && idx > int64(vm.arena.ArrayDenseLen(off))+1024 {
				pv := len(vm.pinVals)
				po := len(vm.pinOffs)
				vm.pinVals = append(vm.pinVals, obj, val)
				defer vm.popPins(pv, po)
				keyAtom, err := vm.internString(strconv.FormatInt(idx, 10))
				obj = vm.pinVals[pv]
				val = vm.pinVals[pv+1]
				if err != nil {
					return err
				}
				vm.pinOffs = append(vm.pinOffs, keyAtom)
				if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, val, arena.PropFlagDefault); err != nil {
					return err
				}
				obj = vm.pinVals[pv]
				if uint32(idx)+1 > vm.arena.ArrayLen(obj.RefOffset()) {
					vm.arena.SetArrayLen(obj.RefOffset(), uint32(idx)+1)
				}
				return nil
			}
		}
	}
	pv := len(vm.pinVals)
	po := len(vm.pinOffs)
	vm.pinVals = append(vm.pinVals, obj, val)
	defer vm.popPins(pv, po)
	descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	obj = vm.pinVals[pv]
	val = vm.pinVals[pv+1]
	if err != nil {
		return err
	}
	vm.pinOffs = append(vm.pinOffs, descOff)
	if err := vm.objectSetName(descOff, "value", val); err != nil {
		return err
	}
	descOff = vm.pinOffs[po]
	if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
		return err
	}
	descOff = vm.pinOffs[po]
	if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
		return err
	}
	descOff = vm.pinOffs[po]
	if err := vm.objectSetName(descOff, "configurable", value.Bool(true)); err != nil {
		return err
	}
	obj = vm.pinVals[pv]
	descOff = vm.pinOffs[po]
	return vm.definePropertyFromDesc(obj, value.NumberOrInt32(float64(idx)), value.ObjectRef(descOff))
}

func (vm *VM) toLengthVal(v value.Value) (int64, error) {
	lf, err := vm.toNumberVal(v)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(lf) || lf <= 0 {
		return 0, nil
	}
	if math.IsInf(lf, 1) || lf >= float64(maxSafeInt) {
		return maxSafeInt, nil
	}
	return int64(math.Trunc(lf)), nil
}

// arrayLikeLen validates a generic array-like receiver per ES262 ToObject + LengthOfArrayLike (ToLength).
// Returns length in [0, 2^53 - 1]. Caller must keep thisVal pinned across the call.
func (vm *VM) arrayLikeLen(thisVal *value.Value, method string) (int64, bool, error) {
	if thisVal.IsNull() || thisVal.IsUndefined() {
		return 0, false, vm.throwNewError("TypeError", "Array.prototype."+method+" called on null or undefined")
	}
	if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindArray {
		return int64(vm.arena.ArrayLen(thisVal.RefOffset())), true, nil
	}
	if !thisVal.IsObject() {
		obj, err := vm.toObject(*thisVal)
		if err != nil {
			return 0, false, err
		}
		*thisVal = obj
	}
	lenVal, err := vm.getPropertyAtom(*thisVal, vm.atoms.length)
	if err != nil {
		return 0, false, err
	}
	n, err := vm.toLengthVal(lenVal)
	if err != nil {
		return 0, false, err
	}
	return n, false, nil
}

// arrayLikeLenPin is equivalent to arrayLikeLen for a receiver stored at
// vm.pinVals[pv]. Updating by slice index instead of passing &vm.pinVals[pv]
// prevents writes to a stale backing array when toObject/getPropertyAtom grows
// vm.pinVals.
func (vm *VM) arrayLikeLenPin(pv int, method string) (int64, bool, error) {
	tv := vm.pinVals[pv]
	if tv.IsNull() || tv.IsUndefined() {
		return 0, false, vm.throwNewError("TypeError", "Array.prototype."+method+" called on null or undefined")
	}
	if tv.IsObject() && vm.arena.CellKindOf(tv.RefOffset()) == arena.KindArray {
		return int64(vm.arena.ArrayLen(tv.RefOffset())), true, nil
	}
	if !tv.IsObject() {
		obj, err := vm.toObject(tv)
		if err != nil {
			return 0, false, err
		}
		vm.pinVals[pv] = obj
		tv = obj
	}
	lenVal, err := vm.getPropertyAtom(tv, vm.atoms.length)
	if err != nil {
		return 0, false, err
	}
	n, err := vm.toLengthVal(lenVal)
	if err != nil {
		return 0, false, err
	}
	return n, false, nil
}

func (vm *VM) primitiveProtoOff(v value.Value) uint32 {
	switch {
	case v.IsString():
		return vm.arena.GetRoot(arena.RootStringProto)
	case v.IsNumber():
		return vm.getWellKnown(wkNumberProto)
	case v.IsBool():
		return vm.getWellKnown(wkBooleanProto)
	case v.IsSymbol():
		return vm.getWellKnown(wkSymbolProto)
	case v.IsBigInt():
		return vm.getWellKnown(wkBigIntProto)
	default:
		return arena.NullOffset
	}
}

func (vm *VM) checkArrayAllocLimit(n, elemBytes uint64) error {
	if elemBytes == 0 {
		elemBytes = 8
	}
	if n > uint64(vm.cfg.MemoryLimitBytes)/elemBytes {
		return libcm.ErrOutOfMemory
	}
	if n > 0 {
		return vm.chargeFuel(n)
	}
	return nil
}

func (vm *VM) arrayElemGet(arrVal value.Value, idx uint32) (value.Value, error) {
	off := arrVal.RefOffset()
	if vm.arena.ArrayPropTable(off) == arena.NullOffset {
		if v, has := vm.arena.ArrayHasDenseElem(off, idx); has {
			return v, nil
		}
	}
	return vm.getElem(arrVal, value.NumberOrInt32(float64(idx)))
}

func (vm *VM) arrayLikeHas(thisVal *value.Value, isArr bool, idx int64) (bool, error) {
	if isArr && idx >= 0 && idx < math.MaxUint32 {
		off := thisVal.RefOffset()
		if vm.arena.ArrayPropTable(off) == arena.NullOffset {
			if _, has := vm.arena.ArrayHasDenseElem(off, uint32(idx)); has {
				return true, nil
			}
		}
		return vm.opIn(value.NumberOrInt32(float64(idx)), *thisVal)
	}
	if thisVal.IsString() {
		if idx >= 0 && idx < int64(utf16Len(vm.arena.ReadString(thisVal.RefOffset()))) {
			return true, nil
		}
		proto := vm.arena.GetRoot(arena.RootStringProto)
		if proto == arena.NullOffset {
			return false, nil
		}
		return vm.opIn(value.NumberOrInt32(float64(idx)), value.ObjectRef(proto))
	}
	if !thisVal.IsObject() {
		proto := vm.primitiveProtoOff(*thisVal)
		if proto == arena.NullOffset {
			return false, nil
		}
		return vm.opIn(value.NumberOrInt32(float64(idx)), value.ObjectRef(proto))
	}
	off := thisVal.RefOffset()
	if (vm.arena.CellFlagsOf(off) & objFlagTypedArray) != 0 {
		if idx >= 0 && idx < int64(vm.typedArrayLen(off)) {
			return true, nil
		}
	}
	return vm.opIn(value.NumberOrInt32(float64(idx)), *thisVal)
}

func (vm *VM) arrayLikeGet(thisVal *value.Value, isArr bool, idx int64) (value.Value, error) {
	if isArr && idx >= 0 && idx < math.MaxUint32 {
		return vm.arrayElemGet(*thisVal, uint32(idx))
	}
	return vm.getElem(*thisVal, value.NumberOrInt32(float64(idx)))
}

func (vm *VM) arrayLikeSet(thisVal *value.Value, isArr bool, idx int64, val value.Value) error {
	if isArr && idx >= 0 && idx < math.MaxUint32 {
		off := thisVal.RefOffset()
		fl := vm.arena.CellFlagsOf(off)
		if vm.arena.ArrayPropTable(off) == arena.NullOffset &&
			(fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
			(idx < sparseDenseIndexLimit || idx <= int64(vm.arena.ArrayDenseLen(off))+1024) {
			if _, has := vm.arena.ArrayHasDenseElem(off, uint32(idx)); has || !vm.arrayProtoChainHasIndexProp(off) {
				return vm.arraySet(off, uint32(idx), val)
			}
		}
	}
	return vm.setElem(*thisVal, value.NumberOrInt32(float64(idx)), val)
}

func (vm *VM) arrayLikeDelete(thisVal *value.Value, idx int64) error {
	if vm.isTypedArray(*thisVal) && idx >= 0 {
		_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		if !oob && uint64(idx) < uint64(elemLen) {
			return vm.throwNewError("TypeError", "Cannot delete property on TypedArray")
		}
		return nil
	}
	ok, err := vm.deleteElem(*thisVal, value.NumberOrInt32(float64(idx)))
	if err != nil {
		return err
	}
	if !ok {
		return vm.throwNewError("TypeError", "Cannot delete property")
	}
	return nil
}

// nextSparseIndex finds the smallest existing canonical array index in [cur, end)
// across thisVal and its prototype chain without invoking JS or allocating.
// Returns (cur, true, false) if any Proxy is encountered (caller must probe linearly).
func (vm *VM) nextSparseIndex(thisVal value.Value, cur, end int64) (int64, bool, bool) {
	if cur >= end {
		return 0, false, true
	}
	best := int64(-1)
	updateBest := func(idx int64) {
		if idx >= cur && idx < end && (best == -1 || idx < best) {
			best = idx
		}
	}

	var startOff uint32
	if !thisVal.IsObject() {
		if thisVal.IsString() {
			slen := int64(utf16Len(vm.arena.ReadString(thisVal.RefOffset())))
			if cur < slen {
				return cur, true, true
			}
		}
		startOff = vm.primitiveProtoOff(thisVal)
	} else {
		startOff = thisVal.RefOffset()
	}

	curOff := startOff
	for steps := 0; curOff != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(curOff)
		if ck == arena.KindProxy {
			return cur, true, false
		}
		switch ck {
		case arena.KindArray:
			denseLen := int64(vm.arena.ArrayDenseLen(curOff))
			if cur < denseLen {
				limit := denseLen
				if end < limit {
					limit = end
				}
				if best != -1 && best < limit {
					limit = best
				}
				for i := uint32(cur); int64(i) < limit; i++ {
					if _, has := vm.arena.ArrayHasDenseElem(curOff, i); has {
						updateBest(int64(i))
						break
					}
				}
			}
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		case arena.KindObject:
			if (vm.arena.CellFlagsOf(curOff) & objFlagTypedArray) != 0 {
				tlen := int64(vm.typedArrayLen(curOff))
				if cur < tlen {
					updateBest(cur)
				}
			}
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		case arena.KindClosure:
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		}
		if best == cur {
			return cur, true, true
		}
		curOff = vm.protoOf(curOff)
	}
	if best == -1 {
		return 0, false, true
	}
	return best, true, true
}

// prevSparseIndex finds the largest existing canonical array index in [minIdx, cur]
// across thisVal and its prototype chain without invoking JS or allocating.
// Returns (cur, true, false) if any Proxy is encountered (caller must probe linearly).
func (vm *VM) prevSparseIndex(thisVal value.Value, cur, minIdx int64) (int64, bool, bool) {
	if cur < minIdx {
		return 0, false, true
	}
	best := int64(-1)
	updateBest := func(idx int64) {
		if idx >= minIdx && idx <= cur && idx > best {
			best = idx
		}
	}

	var startOff uint32
	if !thisVal.IsObject() {
		if thisVal.IsString() {
			slen := int64(utf16Len(vm.arena.ReadString(thisVal.RefOffset())))
			if slen > 0 {
				top := slen - 1
				if cur < top {
					top = cur
				}
				if top >= minIdx {
					updateBest(top)
				}
			}
		}
		startOff = vm.primitiveProtoOff(thisVal)
	} else {
		startOff = thisVal.RefOffset()
	}

	curOff := startOff
	for steps := 0; curOff != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(curOff)
		if ck == arena.KindProxy {
			return cur, true, false
		}
		switch ck {
		case arena.KindArray:
			denseLen := int64(vm.arena.ArrayDenseLen(curOff))
			if denseLen > 0 {
				top := denseLen - 1
				if cur < top {
					top = cur
				}
				lo := minIdx
				if best >= lo {
					lo = best + 1
				}
				for i := top; i >= lo; i-- {
					if _, has := vm.arena.ArrayHasDenseElem(curOff, uint32(i)); has {
						updateBest(i)
						break
					}
				}
			}
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		case arena.KindObject:
			if (vm.arena.CellFlagsOf(curOff) & objFlagTypedArray) != 0 {
				tlen := int64(vm.typedArrayLen(curOff))
				if tlen > 0 {
					top := tlen - 1
					if cur < top {
						top = cur
					}
					if top >= minIdx {
						updateBest(top)
					}
				}
			}
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		case arena.KindClosure:
			vm.arena.ObjectForEachStringKey(curOff, func(keyAtom uint32) {
				if idx, ok := parseCanonicalIndex(vm.arena.ReadString(keyAtom)); ok {
					updateBest(idx)
				}
			})
		}
		if best == cur {
			return cur, true, true
		}
		curOff = vm.protoOf(curOff)
	}
	if best == -1 {
		return 0, false, true
	}
	return best, true, true
}

func (vm *VM) prepareArrayIter(thisVal *value.Value, args []value.Value, method string) (int64, bool, value.Value, value.Value, error) {
	var cb, cbThis value.Value
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	if len(args) > 1 {
		cbThis = args[1]
	} else {
		cbThis = value.Undefined()
	}
	uCb := vm.pinVal(&cb)
	defer uCb()
	uCt := vm.pinVal(&cbThis)
	defer uCt()

	n, isArr, err := vm.arrayLikeLen(thisVal, method)
	if err != nil {
		return 0, false, value.Undefined(), value.Undefined(), err
	}
	if !hasCb || !vm.isCallable(cb) {
		return 0, false, value.Undefined(), value.Undefined(), vm.throwNewError("TypeError", method+" requires a callback")
	}
	return n, isArr, cb, cbThis, nil
}

func (vm *VM) forEachArrayLike(thisVal *value.Value, isArr bool, n int64, skipHoles bool, fn func(idx int64, el *value.Value) (bool, error)) error {
	return vm.forEachArrayLikeFrom(thisVal, isArr, 0, n, skipHoles, fn)
}

func (vm *VM) forEachArrayLikeFrom(thisVal *value.Value, isArr bool, start, n int64, skipHoles bool, fn func(idx int64, el *value.Value) (bool, error)) error {
	for i := start; i < n; i++ {
		if skipHoles && n-i > sparseSkipThreshold {
			nextIdx, found, canSkip := vm.nextSparseIndex(*thisVal, i, n)
			if canSkip {
				if !found {
					return nil
				}
				i = nextIdx
			}
		}
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		if skipHoles {
			ok, err := vm.arrayLikeHas(thisVal, isArr, i)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		el, err := vm.arrayLikeGet(thisVal, isArr, i)
		if err != nil {
			return err
		}
		uEl := vm.pinVal(&el)
		cont, err := fn(i, &el)
		uEl()
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}
	return nil
}

func (vm *VM) arrayMap(thisVal value.Value, args []value.Value) (value.Value, error) {
	var cb value.Value = value.Undefined()
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	var cbThis value.Value = value.Undefined()
	if len(args) > 1 {
		cbThis = args[1]
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, cb, cbThis, value.Undefined())
	defer vm.popPinVals(pv)

	n, isArr, err := vm.arrayLikeLenPin(pv, "map")
	if err != nil {
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	cb = vm.pinVals[pv+1]
	cbThis = vm.pinVals[pv+2]
	if !hasCb || !vm.isCallable(cb) {
		return value.Undefined(), vm.throwNewError("TypeError", "map requires a callback")
	}

	resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, n)
	if err != nil {
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	cb = vm.pinVals[pv+1]
	cbThis = vm.pinVals[pv+2]
	vm.pinVals[pv+3] = resVal
	plan := vm.prepareSimpleCallback(cb, cbThis)

	var start int64
	if isArr && isPlainArr {
		start, _, err = vm.execSimpleCallbackBatch(&plan, batchMap, pv, 0, n)
		if err != nil {
			return value.Undefined(), err
		}
		thisVal, cb, cbThis, resVal = vm.pinVals[pv], vm.pinVals[pv+1], vm.pinVals[pv+2], vm.pinVals[pv+3]
	}
	for i := start; i < n; i++ {
		if n-i > sparseSkipThreshold {
			nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, i, n)
			if canSkip {
				if !found {
					break
				}
				i = nextIdx
			}
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		var el value.Value
		var hasEl bool
		if isArr && i < math.MaxUint32 {
			off := thisVal.RefOffset()
			if vm.arena.ArrayPropTable(off) == arena.NullOffset {
				el, hasEl = vm.arena.ArrayHasDenseElem(off, uint32(i))
			}
		}
		if !hasEl {
			ok, err := vm.arrayLikeHas(&thisVal, isArr, i)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				continue
			}
			el, err = vm.arrayLikeGet(&thisVal, isArr, i)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
			if err != nil {
				return value.Undefined(), err
			}
		}
		var idxVal value.Value
		if i <= math.MaxInt32 {
			idxVal = value.Int32(int32(i))
		} else {
			idxVal = value.NumberOrInt32(float64(i))
		}
		epochBefore := vm.gcEpoch
		var mapped value.Value
		if plan.valid {
			mapped, err = vm.callSimple3(&plan, pv+1, pv+2, el, idxVal, thisVal)
		} else {
			mapped, err = vm.callValue3(cb, cbThis, el, idxVal, thisVal)
		}
		if err != nil {
			return value.Undefined(), err
		}
		if vm.gcEpoch != epochBefore {
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
		}
		if isPlainArr && i < sparseDenseIndexLimit {
			epochSet := vm.gcEpoch
			if err := vm.arraySet(resVal.RefOffset(), uint32(i), mapped); err != nil {
				return value.Undefined(), err
			}
			if vm.gcEpoch != epochSet {
				thisVal = vm.pinVals[pv]
				cb = vm.pinVals[pv+1]
				cbThis = vm.pinVals[pv+2]
				resVal = vm.pinVals[pv+3]
			}
		} else {
			if err := vm.createDataPropOrThrow(resVal, isPlainArr, i, mapped); err != nil {
				return value.Undefined(), err
			}
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
		}
	}
	if isPlainArr && n <= math.MaxUint32 && vm.arena.ArrayLen(resVal.RefOffset()) < uint32(n) {
		vm.arena.SetArrayLen(resVal.RefOffset(), uint32(n))
	}
	return resVal, nil
}

func (vm *VM) arrayFilter(thisVal value.Value, args []value.Value) (value.Value, error) {
	var cb value.Value = value.Undefined()
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	var cbThis value.Value = value.Undefined()
	if len(args) > 1 {
		cbThis = args[1]
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, cb, cbThis, value.Undefined(), value.Undefined())
	defer vm.popPinVals(pv)

	n, isArr, err := vm.arrayLikeLenPin(pv, "filter")
	if err != nil {
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	cb = vm.pinVals[pv+1]
	cbThis = vm.pinVals[pv+2]
	if !hasCb || !vm.isCallable(cb) {
		return value.Undefined(), vm.throwNewError("TypeError", "filter requires a callback")
	}

	var capHint uint32
	if isArr && n > 0 {
		capHint = uint32(min(n, 64))
	}
	resVal, isPlainArr, err := vm.arraySpeciesCreateWithCap(thisVal, 0, capHint)
	if err != nil {
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	cb = vm.pinVals[pv+1]
	cbThis = vm.pinVals[pv+2]
	vm.pinVals[pv+3] = resVal
	plan := vm.prepareSimpleCallback(cb, cbThis)

	var start, outIdx int64
	if isArr && isPlainArr {
		start, outIdx, err = vm.execSimpleCallbackBatch(&plan, batchFilter, pv, 0, n)
		if err != nil {
			return value.Undefined(), err
		}
		thisVal, cb, cbThis, resVal = vm.pinVals[pv], vm.pinVals[pv+1], vm.pinVals[pv+2], vm.pinVals[pv+3]
	}
	for i := start; i < n; i++ {
		if n-i > sparseSkipThreshold {
			nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, i, n)
			if canSkip {
				if !found {
					break
				}
				i = nextIdx
			}
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		var el value.Value
		var hasEl bool
		if isArr && i < math.MaxUint32 {
			off := thisVal.RefOffset()
			if vm.arena.ArrayPropTable(off) == arena.NullOffset {
				el, hasEl = vm.arena.ArrayHasDenseElem(off, uint32(i))
			}
		}
		if !hasEl {
			ok, err := vm.arrayLikeHas(&thisVal, isArr, i)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				continue
			}
			el, err = vm.arrayLikeGet(&thisVal, isArr, i)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
			if err != nil {
				return value.Undefined(), err
			}
		}
		var idxVal value.Value
		if i <= math.MaxInt32 {
			idxVal = value.Int32(int32(i))
		} else {
			idxVal = value.NumberOrInt32(float64(i))
		}
		vm.pinVals[pv+4] = el
		epochBefore := vm.gcEpoch
		var keep value.Value
		if plan.valid {
			keep, err = vm.callSimple3(&plan, pv+1, pv+2, el, idxVal, thisVal)
		} else {
			keep, err = vm.callValue3(cb, cbThis, el, idxVal, thisVal)
		}
		if err != nil {
			return value.Undefined(), err
		}
		if vm.gcEpoch != epochBefore {
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			cbThis = vm.pinVals[pv+2]
			resVal = vm.pinVals[pv+3]
			el = vm.pinVals[pv+4]
		}
		if vm.isTruthy(keep) {
			if isPlainArr && outIdx < sparseDenseIndexLimit {
				epochSet := vm.gcEpoch
				if err := vm.arraySet(resVal.RefOffset(), uint32(outIdx), el); err != nil {
					return value.Undefined(), err
				}
				if vm.gcEpoch != epochSet {
					thisVal = vm.pinVals[pv]
					cb = vm.pinVals[pv+1]
					cbThis = vm.pinVals[pv+2]
					resVal = vm.pinVals[pv+3]
				}
			} else {
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, el); err != nil {
					return value.Undefined(), err
				}
				thisVal = vm.pinVals[pv]
				cb = vm.pinVals[pv+1]
				cbThis = vm.pinVals[pv+2]
				resVal = vm.pinVals[pv+3]
			}
			outIdx++
		}
		vm.pinVals[pv+4] = value.Undefined()
	}
	return resVal, nil
}

func (vm *VM) arrayReduceAdvance(thisVal value.Value, cur, end int64, right bool) (int64, bool) {
	if right {
		if cur >= sparseSkipThreshold {
			prev, found, canSkip := vm.prevSparseIndex(thisVal, cur, 0)
			if canSkip {
				if !found {
					return -1, false
				}
				return prev, true
			}
		}
		return cur, cur >= 0
	}
	if end-cur > sparseSkipThreshold {
		next, found, canSkip := vm.nextSparseIndex(thisVal, cur, end)
		if canSkip {
			if !found {
				return end, false
			}
			return next, true
		}
	}
	return cur, cur < end
}

func (vm *VM) arrayReduce(thisVal value.Value, args []value.Value, right bool) (value.Value, error) {
	method := "reduce"
	if right {
		method = "reduceRight"
	}
	var cb value.Value
	hasCb := len(args) > 0
	if hasCb {
		cb = args[0]
	}
	var acc value.Value
	hasInit := len(args) > 1
	if hasInit {
		acc = args[1]
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, thisVal, cb, acc)
	defer vm.popPinVals(pv)

	n, isArr, err := vm.arrayLikeLenPin(pv, method)
	if err != nil {
		return value.Undefined(), err
	}
	thisVal = vm.pinVals[pv]
	cb = vm.pinVals[pv+1]
	acc = vm.pinVals[pv+2]
	if !hasCb || !vm.isCallable(cb) {
		return value.Undefined(), vm.throwNewError("TypeError", method+" requires a callback")
	}

	idx := int64(0)
	step := int64(1)
	end := n
	if right {
		idx = n - 1
		step = -1
		end = -1
	}

	if !hasInit {
		foundInit := false
		for idx != end {
			var okJump bool
			idx, okJump = vm.arrayReduceAdvance(thisVal, idx, end, right)
			if !okJump {
				break
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			var hasEl bool
			if isArr && idx >= 0 && idx < math.MaxUint32 {
				off := thisVal.RefOffset()
				if vm.arena.ArrayPropTable(off) == arena.NullOffset {
					acc, hasEl = vm.arena.ArrayHasDenseElem(off, uint32(idx))
				}
			}
			if !hasEl {
				ok, err := vm.arrayLikeHas(&thisVal, isArr, idx)
				thisVal = vm.pinVals[pv]
				if err != nil {
					return value.Undefined(), err
				}
				if !ok {
					idx += step
					continue
				}
				acc, err = vm.arrayLikeGet(&thisVal, isArr, idx)
				thisVal = vm.pinVals[pv]
				if err != nil {
					return value.Undefined(), err
				}
			}
			vm.pinVals[pv+2] = acc
			idx += step
			foundInit = true
			break
		}
		if !foundInit {
			return value.Undefined(), vm.throwNewError("TypeError", "Reduce of empty array with no initial value")
		}
		cb = vm.pinVals[pv+1]
	}

	plan := vm.prepareSimpleCallback(cb, value.Undefined())

	if isArr && !right {
		idx, _, err = vm.execSimpleCallbackBatch(&plan, batchReduce, pv, idx, end)
		if err != nil {
			return value.Undefined(), err
		}
		thisVal, cb, acc = vm.pinVals[pv], vm.pinVals[pv+1], vm.pinVals[pv+2]
	}

	for idx != end {
		var okJump bool
		idx, okJump = vm.arrayReduceAdvance(thisVal, idx, end, right)
		if !okJump {
			break
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		var el value.Value
		var hasEl bool
		if isArr && idx >= 0 && idx < math.MaxUint32 {
			off := thisVal.RefOffset()
			if vm.arena.ArrayPropTable(off) == arena.NullOffset {
				el, hasEl = vm.arena.ArrayHasDenseElem(off, uint32(idx))
			}
		}
		if !hasEl {
			ok, err := vm.arrayLikeHas(&thisVal, isArr, idx)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			acc = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
			if !ok {
				idx += step
				continue
			}
			el, err = vm.arrayLikeGet(&thisVal, isArr, idx)
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
			acc = vm.pinVals[pv+2]
			if err != nil {
				return value.Undefined(), err
			}
		}
		var idxVal value.Value
		if idx >= 0 && idx <= math.MaxInt32 {
			idxVal = value.Int32(int32(idx))
		} else {
			idxVal = value.NumberOrInt32(float64(idx))
		}
		epochBefore := vm.gcEpoch
		var next value.Value
		if plan.valid {
			next, err = vm.callSimple4(&plan, pv+1, acc, el, idxVal, thisVal)
		} else {
			next, err = vm.callValue4(cb, value.Undefined(), acc, el, idxVal, thisVal)
		}
		if err != nil {
			return value.Undefined(), err
		}
		if vm.gcEpoch != epochBefore {
			thisVal = vm.pinVals[pv]
			cb = vm.pinVals[pv+1]
		}
		acc = next
		vm.pinVals[pv+2] = acc
		idx += step
	}
	return acc, nil
}

func (vm *VM) compareArrayElements(x, y, cmp value.Value, hasCmp bool) (float64, error) {
	if err := vm.chargeFuel(1); err != nil {
		return 0, err
	}
	if x.IsUndefined() && y.IsUndefined() {
		return 0, nil
	}
	if x.IsUndefined() {
		return 1, nil
	}
	if y.IsUndefined() {
		return -1, nil
	}
	uX := vm.pinVal(&x)
	defer uX()
	uY := vm.pinVal(&y)
	defer uY()
	if hasCmp {
		r, err := vm.callValue(cmp, value.Undefined(), []value.Value{x, y})
		if err != nil {
			return 0, err
		}
		uR := vm.pinVal(&r)
		v, err := vm.toNumberVal(r)
		uR()
		if err != nil {
			return 0, err
		}
		if math.IsNaN(v) {
			return 0, nil
		}
		return v, nil
	}
	xs, err := vm.toStringVal(x)
	if err != nil {
		return 0, err
	}
	ys, err := vm.toStringVal(y)
	if err != nil {
		return 0, err
	}
	c, err := vm.compareStringUTF16Metered(xs, ys)
	if err != nil {
		return 0, err
	}
	return float64(c), nil
}

// sortIndexedProperties implements ES2023 SortIndexedProperties(obj, len, SortCompare, holes).
// Returns an arena array of sorted values; callers pin the offset during writeback.
func (vm *VM) sortIndexedProperties(thisVal *value.Value, isArr bool, n int64, cmp *value.Value, hasCmp bool, skipHoles bool) (uint32, error) {
	initCap := uint32(0)
	if !skipHoles && n > 0 && n <= 4096 {
		initCap = uint32(n)
	} else if isArr {
		dl := vm.arena.ArrayDenseLen(thisVal.RefOffset())
		if dl <= 4096 {
			initCap = dl
		}
	}
	tmpOff, err := vm.allocArray(initCap)
	if err != nil {
		return arena.NullOffset, err
	}
	uTmp := vm.pinOff(&tmpOff)
	defer uTmp()

	for k := int64(0); k < n; k++ {
		if skipHoles && n-k > sparseSkipThreshold {
			nextIdx, found, canSkip := vm.nextSparseIndex(*thisVal, k, n)
			if canSkip {
				if !found {
					break
				}
				k = nextIdx
			}
		}
		if err := vm.chargeFuel(1); err != nil {
			return arena.NullOffset, err
		}
		if skipHoles {
			has, err := vm.arrayLikeHas(thisVal, isArr, k)
			if err != nil {
				return arena.NullOffset, err
			}
			if !has {
				continue
			}
		}
		el, err := vm.arrayLikeGet(thisVal, isArr, k)
		if err != nil {
			return arena.NullOffset, err
		}
		if el.IsHole() {
			el = value.Undefined()
		}
		if _, err := vm.arrayPush(tmpOff, el); err != nil {
			return arena.NullOffset, err
		}
	}

	itemCount := int(vm.arena.ArrayLen(tmpOff))
	if itemCount <= 1 {
		return tmpOff, nil
	}
	bytes, err := vm.reserveHeapScratch(uint64(itemCount), 16)
	if err != nil {
		return arena.NullOffset, err
	}
	defer vm.releaseHeapScratch(bytes)
	if err := vm.chargeFuel(1 + uint64(itemCount)/16); err != nil {
		return arena.NullOffset, err
	}

	order := make([]int, itemCount)
	for i := range order {
		order[i] = i
	}
	tmp := make([]int, itemCount)
	var sortErr error
	var msort func(s []int)
	msort = func(s []int) {
		if len(s) <= 1 || sortErr != nil {
			return
		}
		mid := len(s) / 2
		msort(s[:mid])
		msort(s[mid:])
		if sortErr != nil {
			return
		}
		l, r, k := 0, mid, 0
		for l < mid && r < len(s) {
			v, err := vm.compareArrayElements(vm.arena.ArrayGet(tmpOff, uint32(s[r])), vm.arena.ArrayGet(tmpOff, uint32(s[l])), *cmp, hasCmp)
			if err != nil {
				sortErr = err
				return
			}
			if v < 0 {
				tmp[k] = s[r]
				r++
			} else {
				tmp[k] = s[l]
				l++
			}
			k++
		}
		for l < mid {
			tmp[k] = s[l]
			l++
			k++
		}
		for r < len(s) {
			tmp[k] = s[r]
			r++
			k++
		}
		copy(s, tmp[:len(s)])
	}
	msort(order)
	if sortErr != nil {
		return arena.NullOffset, sortErr
	}
	// Permute items in-place according to order (no JS/GC calls can occur here).
	for i := range tmp {
		tmp[i] = 0
	}
	for i := 0; i < itemCount; i++ {
		if tmp[i] != 0 || order[i] == i {
			continue
		}
		saved := vm.arena.ArrayGet(tmpOff, uint32(i))
		cur := i
		for {
			tmp[cur] = 1
			next := order[cur]
			if next == i {
				if err := vm.arena.ArraySet(tmpOff, uint32(cur), saved); err != nil {
					return arena.NullOffset, err
				}
				break
			}
			if err := vm.arena.ArraySet(tmpOff, uint32(cur), vm.arena.ArrayGet(tmpOff, uint32(next))); err != nil {
				return arena.NullOffset, err
			}
			cur = next
		}
	}
	return tmpOff, nil
}

func (vm *VM) initArrayStdlib() error {
	ap := vm.arena.GetRoot(arena.RootArrayProto)
	uAP := vm.pinOff(&ap)
	defer uAP()

	vm.collectionIDs.arrayPush = int32(vm.nativeCount())
	if err := vm.setMethodLen(ap, "push", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsObject() {
			off := thisVal.RefOffset()
			if vm.arena.CellKindOf(off) == arena.KindArray && vm.arena.ArrayPropTable(off) == arena.NullOffset {
				fl := vm.arena.CellFlagsOf(off)
				n := int64(vm.arena.ArrayLen(off))
				argCount := int64(len(args))
				if n+argCount <= maxSafeInt &&
					(fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
					!vm.arrayProtoChainHasIndexProp(off) &&
					n+argCount <= math.MaxUint32 && n+argCount < sparseDenseIndexLimit {
					if len(args) == 0 {
						return value.Int32(int32(n)), nil
					}
					if len(args) == 1 {
						newLen, err := vm.arrayPush(off, args[0])
						if err != nil {
							return value.Undefined(), err
						}
						return value.Int32(int32(newLen)), nil
					}
					pv := len(vm.pinVals)
					vm.pinVals = append(vm.pinVals, thisVal)
					vm.pinVals = append(vm.pinVals, args...)
					for i := range args {
						if _, err := vm.arrayPush(vm.pinVals[pv].RefOffset(), vm.pinVals[pv+1+i]); err != nil {
							vm.pinVals = vm.pinVals[:pv]
							return value.Undefined(), err
						}
					}
					resLen := vm.arena.ArrayLen(vm.pinVals[pv].RefOffset())
					vm.pinVals = vm.pinVals[:pv]
					return value.Int32(int32(resLen)), nil
				}
			}
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, thisVal)
		if len(args) > 0 {
			vm.pinVals = append(vm.pinVals, args...)
		}
		n, isArr, err := vm.arrayLikeLenPin(pv, "push")
		if err != nil {
			vm.pinVals = vm.pinVals[:pv]
			return value.Undefined(), err
		}
		tv := vm.pinVals[pv]
		argCount := int64(len(args))
		if n+argCount > maxSafeInt {
			vm.pinVals = vm.pinVals[:pv]
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid array length")
		}
		if isArr {
			off := tv.RefOffset()
			fl := vm.arena.CellFlagsOf(off)
			if vm.arena.ArrayPropTable(off) == arena.NullOffset &&
				(fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
				!vm.arrayProtoChainHasIndexProp(off) &&
				n+argCount <= math.MaxUint32 && n+argCount < sparseDenseIndexLimit {
				for i := range args {
					if _, err := vm.arrayPush(vm.pinVals[pv].RefOffset(), vm.pinVals[pv+1+i]); err != nil {
						vm.pinVals = vm.pinVals[:pv]
						return value.Undefined(), err
					}
				}
				resLen := vm.arena.ArrayLen(vm.pinVals[pv].RefOffset())
				vm.pinVals = vm.pinVals[:pv]
				return value.NumberOrInt32(float64(resLen)), nil
			}
		}
		for i := range args {
			tv = vm.pinVals[pv]
			if err := vm.arrayLikeSet(&tv, isArr, n, vm.pinVals[pv+1+i]); err != nil {
				vm.pinVals = vm.pinVals[:pv]
				return value.Undefined(), err
			}
			n++
		}
		tv = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err := vm.setPropertyAtom(tv, vm.atoms.length, value.NumberOrInt32(float64(n))); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(n)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "pop", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "pop")
		if err != nil {
			return value.Undefined(), err
		}
		if n == 0 {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
			return value.Undefined(), nil
		}
		newLen := n - 1
		if isArr {
			off := thisVal.RefOffset()
			fl := vm.arena.CellFlagsOf(off)
			if vm.arena.ArrayPropTable(off) == arena.NullOffset &&
				(fl&(objFlagFrozen|arrFlagLengthNonWritable)) == 0 {
				if v, has := vm.arena.ArrayHasDenseElem(off, uint32(newLen)); has {
					vm.arena.SetArrayLen(off, uint32(newLen))
					return v, nil
				}
			}
		}
		el, err := vm.arrayLikeGet(&thisVal, isArr, newLen)
		if err != nil {
			return value.Undefined(), err
		}
		uEl := vm.pinVal(&el)
		defer uEl()
		if err := vm.arrayLikeDelete(&thisVal, newLen); err != nil {
			return value.Undefined(), err
		}
		if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.NumberOrInt32(float64(newLen))); err != nil {
			return value.Undefined(), err
		}
		return el, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "shift", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "shift")
		if err != nil {
			return value.Undefined(), err
		}
		if n == 0 {
			if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.Int32(0)); err != nil {
				return value.Undefined(), err
			}
			return value.Undefined(), nil
		}
		first, err := vm.arrayLikeGet(&thisVal, isArr, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uFirst := vm.pinVal(&first)
		defer uFirst()
		for k := int64(1); k < n; k++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			fromPresent, err := vm.arrayLikeHas(&thisVal, isArr, k)
			if err != nil {
				return value.Undefined(), err
			}
			if fromPresent {
				v, err := vm.arrayLikeGet(&thisVal, isArr, k)
				if err != nil {
					return value.Undefined(), err
				}
				uV := vm.pinVal(&v)
				err = vm.arrayLikeSet(&thisVal, isArr, k-1, v)
				uV()
				if err != nil {
					return value.Undefined(), err
				}
			} else {
				if err := vm.arrayLikeDelete(&thisVal, k-1); err != nil {
					return value.Undefined(), err
				}
			}
		}
		if err := vm.arrayLikeDelete(&thisVal, n-1); err != nil {
			return value.Undefined(), err
		}
		if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.NumberOrInt32(float64(n-1))); err != nil {
			return value.Undefined(), err
		}
		return first, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "unshift", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "unshift")
		if err != nil {
			return value.Undefined(), err
		}
		argCount := int64(len(args))
		if argCount > 0 {
			if n+argCount > maxSafeInt {
				return value.Undefined(), vm.throwNewError("TypeError", "Invalid array length")
			}
			for k := n; k > 0; k-- {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				from := k - 1
				to := k + argCount - 1
				fromPresent, err := vm.arrayLikeHas(&thisVal, isArr, from)
				if err != nil {
					return value.Undefined(), err
				}
				if fromPresent {
					v, err := vm.arrayLikeGet(&thisVal, isArr, from)
					if err != nil {
						return value.Undefined(), err
					}
					uV := vm.pinVal(&v)
					err = vm.arrayLikeSet(&thisVal, isArr, to, v)
					uV()
					if err != nil {
						return value.Undefined(), err
					}
				} else {
					if err := vm.arrayLikeDelete(&thisVal, to); err != nil {
						return value.Undefined(), err
					}
				}
			}
			for j, a := range args {
				if err := vm.arrayLikeSet(&thisVal, isArr, int64(j), a); err != nil {
					return value.Undefined(), err
				}
			}
		}
		newLen := n + argCount
		if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.NumberOrInt32(float64(newLen))); err != nil {
			return value.Undefined(), err
		}
		return value.NumberOrInt32(float64(newLen)), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "slice")
		if err != nil {
			return value.Undefined(), err
		}
		start := int64(0)
		if len(args) > 0 && !args[0].IsUndefined() {
			rel, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			start = clampRelativeIndex(rel, n)
		}
		end := n
		if len(args) > 1 && !args[1].IsUndefined() {
			rel, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			end = clampRelativeIndex(rel, n)
		}
		var count int64
		if end > start {
			count = end - start
		}
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, count)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		if isArr && isPlainArr && count > 0 && end <= sparseDenseIndexLimit &&
			vm.arena.ArrayPropTable(thisVal.RefOffset()) == arena.NullOffset &&
			!vm.arrayProtoChainHasIndexProp(thisVal.RefOffset()) {
			if err := vm.chargeFuel(1 + uint64(count)/64); err != nil {
				return value.Undefined(), err
			}
			denseLen := int64(vm.arena.ArrayDenseLen(thisVal.RefOffset()))
			copyEnd := end
			if denseLen < copyEnd {
				copyEnd = denseLen
			}
			for i := start; i < copyEnd; i++ {
				if v, has := vm.arena.ArrayHasDenseElem(thisVal.RefOffset(), uint32(i)); has {
					if err := vm.arraySetNoFuel(resVal.RefOffset(), uint32(i-start), v); err != nil {
						return value.Undefined(), err
					}
				}
			}
			if count <= math.MaxUint32 && vm.arena.ArrayLen(resVal.RefOffset()) < uint32(count) {
				vm.arena.SetArrayLen(resVal.RefOffset(), uint32(count))
			}
			return resVal, nil
		}
		for i := start; i < end; i++ {
			if end-i > sparseSkipThreshold {
				nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, i, end)
				if canSkip {
					if !found {
						break
					}
					i = nextIdx
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			has, err := vm.arrayLikeHas(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if has {
				v, err := vm.arrayLikeGet(&thisVal, isArr, i)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, i-start, v); err != nil {
					return value.Undefined(), err
				}
			}
		}
		if isPlainArr {
			if count <= math.MaxUint32 && vm.arena.ArrayLen(resVal.RefOffset()) < uint32(count) {
				vm.arena.SetArrayLen(resVal.RefOffset(), uint32(count))
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(count))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "splice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "splice")
		if err != nil {
			return value.Undefined(), err
		}
		var actualStart int64
		if len(args) > 0 {
			rel, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			actualStart = clampRelativeIndex(rel, n)
		}
		var insertCount, actualDeleteCount int64
		var insert []value.Value
		if len(args) == 0 {
			insertCount = 0
			actualDeleteCount = 0
		} else if len(args) == 1 {
			insertCount = 0
			actualDeleteCount = n - actualStart
		} else {
			insert = args[2:]
			insertCount = int64(len(insert))
			dc, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if dc > 0 {
				maxDel := n - actualStart
				if math.IsInf(dc, 1) || dc >= float64(maxDel) {
					actualDeleteCount = maxDel
				} else {
					actualDeleteCount = int64(dc)
				}
			}
		}
		if n+insertCount-actualDeleteCount > maxSafeInt {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid array length")
		}
		removedVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, actualDeleteCount)
		if err != nil {
			return value.Undefined(), err
		}
		uRem := vm.pinVal(&removedVal)
		defer uRem()
		for k := int64(0); k < actualDeleteCount; k++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			from := actualStart + k
			has, err := vm.arrayLikeHas(&thisVal, isArr, from)
			if err != nil {
				return value.Undefined(), err
			}
			if has {
				v, err := vm.arrayLikeGet(&thisVal, isArr, from)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.createDataPropOrThrow(removedVal, isPlainArr, k, v); err != nil {
					return value.Undefined(), err
				}
			}
		}
		if isPlainArr {
			if actualDeleteCount <= math.MaxUint32 && vm.arena.ArrayLen(removedVal.RefOffset()) < uint32(actualDeleteCount) {
				vm.arena.SetArrayLen(removedVal.RefOffset(), uint32(actualDeleteCount))
			}
		} else {
			if err := vm.setPropertyAtom(removedVal, vm.atoms.length, value.NumberOrInt32(float64(actualDeleteCount))); err != nil {
				return value.Undefined(), err
			}
		}
		if insertCount < actualDeleteCount {
			for k := actualStart; k < n-actualDeleteCount; k++ {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				from := k + actualDeleteCount
				to := k + insertCount
				has, err := vm.arrayLikeHas(&thisVal, isArr, from)
				if err != nil {
					return value.Undefined(), err
				}
				if has {
					v, err := vm.arrayLikeGet(&thisVal, isArr, from)
					if err != nil {
						return value.Undefined(), err
					}
					uV := vm.pinVal(&v)
					err = vm.arrayLikeSet(&thisVal, isArr, to, v)
					uV()
					if err != nil {
						return value.Undefined(), err
					}
				} else {
					if err := vm.arrayLikeDelete(&thisVal, to); err != nil {
						return value.Undefined(), err
					}
				}
			}
			for k := n; k > n-actualDeleteCount+insertCount; k-- {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				if err := vm.arrayLikeDelete(&thisVal, k-1); err != nil {
					return value.Undefined(), err
				}
			}
		} else if insertCount > actualDeleteCount {
			for k := n - actualDeleteCount; k > actualStart; k-- {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				from := k + actualDeleteCount - 1
				to := k + insertCount - 1
				has, err := vm.arrayLikeHas(&thisVal, isArr, from)
				if err != nil {
					return value.Undefined(), err
				}
				if has {
					v, err := vm.arrayLikeGet(&thisVal, isArr, from)
					if err != nil {
						return value.Undefined(), err
					}
					uV := vm.pinVal(&v)
					err = vm.arrayLikeSet(&thisVal, isArr, to, v)
					uV()
					if err != nil {
						return value.Undefined(), err
					}
				} else {
					if err := vm.arrayLikeDelete(&thisVal, to); err != nil {
						return value.Undefined(), err
					}
				}
			}
		}
		for i, ins := range insert {
			if err := vm.arrayLikeSet(&thisVal, isArr, actualStart+int64(i), ins); err != nil {
				return value.Undefined(), err
			}
		}
		newLen := n - actualDeleteCount + insertCount
		if err := vm.setPropertyAtom(thisVal, vm.atoms.length, value.NumberOrInt32(float64(newLen))); err != nil {
			return value.Undefined(), err
		}
		return removedVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "concat", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Array.prototype.concat called on null or undefined")
		}
		var err error
		thisVal, err = vm.toObject(thisVal)
		if err != nil {
			return value.Undefined(), err
		}
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx int64

		appendConcatItem := func(item value.Value) error {
			uItem := vm.pinVal(&item)
			defer uItem()
			spreadable, err := vm.isConcatSpreadable(item)
			if err != nil {
				return err
			}
			if !spreadable {
				if outIdx >= maxSafeInt {
					return vm.throwNewError("TypeError", "Invalid array length")
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, item); err != nil {
					return err
				}
				outIdx++
				return nil
			}
			an, isArrItem, err := vm.arrayLikeLen(&item, "concat")
			if err != nil {
				return err
			}
			if outIdx+an > maxSafeInt {
				return vm.throwNewError("TypeError", "Invalid array length")
			}
			baseOut := outIdx
			if item.IsObject() && vm.arena.CellKindOf(item.RefOffset()) == arena.KindObject &&
				(vm.arena.CellFlagsOf(item.RefOffset())&objFlagTypedArray) != 0 {
				tlen := int64(vm.typedArrayLen(item.RefOffset()))
				denseEnd := an
				if tlen < denseEnd {
					denseEnd = tlen
				}
				if isPlainArr && baseOut+denseEnd <= math.MaxUint32 && baseOut+denseEnd < sparseDenseIndexLimit {
					if denseEnd > 0 {
						if err := vm.chargeFuel(1 + uint64(denseEnd)/64); err != nil {
							return err
						}
					}
					for i := int64(0); i < denseEnd; i++ {
						el, err := vm.typedArrayGetElem(item.RefOffset(), uint32(i))
						if err != nil {
							return err
						}
						if err := vm.arraySetNoFuel(resVal.RefOffset(), uint32(baseOut+i), el); err != nil {
							return err
						}
					}
					for i := denseEnd; i < an; i++ {
						if an-i > 16 {
							nextIdx, found, canSkip := vm.nextSparseIndex(item, i, an)
							if canSkip {
								if !found {
									break
								}
								i = nextIdx
							}
						}
						if err := vm.chargeFuel(1); err != nil {
							return err
						}
						has, err := vm.arrayLikeHas(&item, isArrItem, i)
						if err != nil {
							return err
						}
						if has {
							el, err := vm.arrayLikeGet(&item, isArrItem, i)
							if err != nil {
								return err
							}
							if err := vm.createDataPropOrThrow(resVal, isPlainArr, baseOut+i, el); err != nil {
								return err
							}
						}
					}
					outIdx = baseOut + an
					return nil
				}
			}
			for i := int64(0); i < an; i++ {
				if an-i > sparseSkipThreshold {
					nextIdx, found, canSkip := vm.nextSparseIndex(item, i, an)
					if canSkip {
						if !found {
							break
						}
						i = nextIdx
					}
				}
				if err := vm.chargeFuel(1); err != nil {
					return err
				}
				has, err := vm.arrayLikeHas(&item, isArrItem, i)
				if err != nil {
					return err
				}
				if has {
					el, err := vm.arrayLikeGet(&item, isArrItem, i)
					if err != nil {
						return err
					}
					if err := vm.createDataPropOrThrow(resVal, isPlainArr, baseOut+i, el); err != nil {
						return err
					}
				}
			}
			outIdx = baseOut + an
			return nil
		}

		if err := appendConcatItem(thisVal); err != nil {
			return value.Undefined(), err
		}
		for i := range args {
			if err := appendConcatItem(args[i]); err != nil {
				return value.Undefined(), err
			}
		}
		if isPlainArr {
			if outIdx > math.MaxUint32 {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid array length")
			}
			if vm.arena.ArrayLen(resVal.RefOffset()) < uint32(outIdx) {
				vm.arena.SetArrayLen(resVal.RefOffset(), uint32(outIdx))
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(outIdx))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "join", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "join")
		if err != nil {
			return value.Undefined(), err
		}
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			sep, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return value.Undefined(), err
		}
		maxBytes := vm.maxGoAllocBytes()
		if n > 1 && len(sep) > 0 && uint64(n-1) > uint64(maxBytes)/uint64(len(sep)) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		var b strings.Builder
		for i := int64(0); i < n; i++ {
			if i > 0 {
				if len(sep) > maxBytes-b.Len() {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if len(sep) >= 32 {
					if err := vm.chargeFuel(uint64(len(sep)) / 32); err != nil {
						return value.Undefined(), err
					}
				}
				b.WriteString(sep)
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if !el.IsUndefined() && !el.IsNull() && !el.IsHole() {
				s, err := vm.toStringVal(el)
				if err != nil {
					return value.Undefined(), err
				}
				if len(s) > maxBytes-b.Len() {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				if len(s) >= 32 {
					if err := vm.chargeFuel(uint64(len(s)) / 32); err != nil {
						return value.Undefined(), err
					}
				}
				b.WriteString(s)
			}
		}
		sOff, err := vm.allocString(b.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toLocaleString", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toLocaleString")
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 16); err != nil {
			return value.Undefined(), err
		}
		maxBytes := vm.maxGoAllocBytes()
		if n > 1 && uint64(n-1) > uint64(maxBytes) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		var b strings.Builder
		for i := int64(0); i < n; i++ {
			if i > 0 {
				if 1 > maxBytes-b.Len() {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				b.WriteByte(',')
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsUndefined() || el.IsNull() || el.IsHole() {
				continue
			}
			uEl := vm.pinVal(&el)
			m, err := vm.getProp(el, "toLocaleString")
			if err != nil {
				uEl()
				return value.Undefined(), err
			}
			if !vm.isCallable(m) {
				uEl()
				return value.Undefined(), vm.throwNewError("TypeError", "toLocaleString is not a function")
			}
			res, err := vm.callValue(m, el, nil)
			uEl()
			if err != nil {
				return value.Undefined(), err
			}
			s, err := vm.toStringVal(res)
			if err != nil {
				return value.Undefined(), err
			}
			if len(s) > maxBytes-b.Len() {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if len(s) >= 32 {
				if err := vm.chargeFuel(uint64(len(s)) / 32); err != nil {
					return value.Undefined(), err
				}
			}
			b.WriteString(s)
		}
		sOff, err := vm.allocString(b.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toString", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		array := thisVal
		if !array.IsObject() {
			var err error
			array, err = vm.toObject(thisVal)
			if err != nil {
				return value.Undefined(), err
			}
		}
		uT := vm.pinVal(&array)
		defer uT()
		joinAtom, err := vm.internString("join")
		if err != nil {
			return value.Undefined(), err
		}
		joinFn, err := vm.getPropertyAtom(array, joinAtom)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isCallable(joinFn) {
			return vm.callValue(joinFn, array, nil)
		}
		if objToStrOff := vm.getWellKnown(wkObjToStringFn); objToStrOff != arena.NullOffset {
			return vm.callValue(value.ObjectRef(objToStrOff), array, nil)
		}
		sOff, err := vm.allocString(vm.toStringNoAlloc(array))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "indexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "indexOf")
		if err != nil {
			return value.Undefined(), err
		}
		if n == 0 {
			return value.Int32(-1), nil
		}
		search := value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := int64(0)
		if len(args) > 1 {
			fi, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(fi, 1) || fi >= float64(n) {
				return value.Int32(-1), nil
			}
			if math.IsInf(fi, -1) {
				from = 0
			} else if fi >= 0 {
				from = int64(fi)
			} else {
				from = n + int64(fi)
				if from < 0 {
					from = 0
				}
			}
		}
		for i := from; i < n; i++ {
			if n-i > sparseSkipThreshold {
				nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, i, n)
				if canSkip {
					if !found {
						return value.Int32(-1), nil
					}
					i = nextIdx
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			has, err := vm.arrayLikeHas(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if !has {
				continue
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, search) {
				return value.NumberOrInt32(float64(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "lastIndexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "lastIndexOf")
		if err != nil {
			return value.Undefined(), err
		}
		if n == 0 {
			return value.Int32(-1), nil
		}
		search := value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := n - 1
		if len(args) > 1 {
			fi, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(fi, -1) {
				return value.Int32(-1), nil
			}
			if math.IsInf(fi, 1) || fi >= float64(n-1) {
				from = n - 1
			} else if fi >= 0 {
				from = int64(fi)
			} else {
				from = n + int64(fi)
			}
		}
		for i := from; i >= 0; i-- {
			if i >= sparseSkipThreshold {
				prevIdx, found, canSkip := vm.prevSparseIndex(thisVal, i, 0)
				if canSkip {
					if !found {
						return value.Int32(-1), nil
					}
					i = prevIdx
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			has, err := vm.arrayLikeHas(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if !has {
				continue
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, search) {
				return value.NumberOrInt32(float64(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "includes")
		if err != nil {
			return value.Undefined(), err
		}
		if n == 0 {
			return value.Bool(false), nil
		}
		search := value.Undefined()
		if len(args) > 0 {
			search = args[0]
		}
		from := int64(0)
		if len(args) > 1 {
			fi, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(fi, 1) || fi >= float64(n) {
				return value.Bool(false), nil
			}
			if math.IsInf(fi, -1) {
				from = 0
			} else if fi >= 0 {
				from = int64(fi)
			} else {
				from = n + int64(fi)
				if from < 0 {
					from = 0
				}
			}
		}
		for i := from; i < n; i++ {
			if !search.IsUndefined() && n-i > sparseSkipThreshold {
				nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, i, n)
				if canSkip {
					if !found {
						return value.Bool(false), nil
					}
					i = nextIdx
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if vm.sameValueZero(el, search) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "at")
		if err != nil {
			return value.Undefined(), err
		}
		var rel float64
		if len(args) > 0 {
			rel, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if math.IsInf(rel, 0) {
			return value.Undefined(), nil
		}
		k := int64(rel)
		if k < 0 {
			k += n
		}
		if k < 0 || k >= n {
			return value.Undefined(), nil
		}
		el, err := vm.arrayLikeGet(&thisVal, isArr, k)
		if err != nil {
			return value.Undefined(), err
		}
		if el.IsHole() {
			return value.Undefined(), nil
		}
		return el, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "reverse", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "reverse")
		if err != nil {
			return value.Undefined(), err
		}
		middle := n / 2
		for lower := int64(0); lower < middle; lower++ {
			upper := n - lower - 1
			if middle-lower > sparseSkipThreshold {
				nextLo, hasLo, canSkipLo := vm.nextSparseIndex(thisVal, lower, middle)
				prevHi, hasHi, canSkipHi := vm.prevSparseIndex(thisVal, upper, n-middle)
				if canSkipLo && canSkipHi {
					if !hasLo && !hasHi {
						break
					}
					jump := middle
					if hasLo && nextLo < jump {
						jump = nextLo
					}
					if hasHi && (n-1-prevHi) < jump {
						jump = n - 1 - prevHi
					}
					lower = jump
					upper = n - lower - 1
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			lowerExists, err := vm.arrayLikeHas(&thisVal, isArr, lower)
			if err != nil {
				return value.Undefined(), err
			}
			var lowerVal value.Value
			if lowerExists {
				lowerVal, err = vm.arrayLikeGet(&thisVal, isArr, lower)
				if err != nil {
					return value.Undefined(), err
				}
			}
			uLo := vm.pinVal(&lowerVal)
			upperExists, err := vm.arrayLikeHas(&thisVal, isArr, upper)
			if err != nil {
				uLo()
				return value.Undefined(), err
			}
			var upperVal value.Value
			if upperExists {
				upperVal, err = vm.arrayLikeGet(&thisVal, isArr, upper)
				if err != nil {
					uLo()
					return value.Undefined(), err
				}
			}
			uHi := vm.pinVal(&upperVal)
			if lowerExists && upperExists {
				err = vm.arrayLikeSet(&thisVal, isArr, lower, upperVal)
				if err == nil {
					err = vm.arrayLikeSet(&thisVal, isArr, upper, lowerVal)
				}
			} else if !lowerExists && upperExists {
				err = vm.arrayLikeSet(&thisVal, isArr, lower, upperVal)
				if err == nil {
					err = vm.arrayLikeDelete(&thisVal, upper)
				}
			} else if lowerExists && !upperExists {
				err = vm.arrayLikeDelete(&thisVal, lower)
				if err == nil {
					err = vm.arrayLikeSet(&thisVal, isArr, upper, lowerVal)
				}
			}
			uHi()
			uLo()
			if err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "forEach")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		var start int64
		if isArr {
			plan := vm.prepareSimpleCallback(cb, cbThis)
			if plan.valid {
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, thisVal, cb, cbThis)
				start, _, err = vm.execSimpleCallbackBatch(&plan, batchForEach, pv, 0, n)
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					return value.Undefined(), err
				}
			}
		}
		if err := vm.forEachArrayLikeFrom(&thisVal, isArr, start, n, true, func(i int64, el *value.Value) (bool, error) {
			_, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			return err == nil, err
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "map", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayMap(thisVal, args)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "filter", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayFilter(thisVal, args)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "reduce", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "reduceRight", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayReduce(thisVal, args, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "find", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "find")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		found := value.Undefined()
		uF := vm.pinVal(&found)
		defer uF()
		if err := vm.forEachArrayLike(&thisVal, isArr, n, false, func(i int64, el *value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				found = *el
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return found, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "findIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "findIndex")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		foundIdx := value.Int32(-1)
		if err := vm.forEachArrayLike(&thisVal, isArr, n, false, func(i int64, el *value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				foundIdx = value.NumberOrInt32(float64(i))
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return foundIdx, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "some", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "some")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		matched := false
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i int64, el *value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if vm.isTruthy(ok) {
				matched = true
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(matched), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "every", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "every")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		all := true
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i int64, el *value.Value) (bool, error) {
			ok, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(ok) {
				all = false
				return false, nil
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return value.Bool(all), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "sort", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		var cmp value.Value
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			if !vm.isCallable(args[0]) {
				return value.Undefined(), vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
			}
			cmp = args[0]
		}
		uC := vm.pinVal(&cmp)
		defer uC()

		n, isArr, err := vm.arrayLikeLen(&thisVal, "sort")
		if err != nil {
			return value.Undefined(), err
		}
		itemsOff, err := vm.sortIndexedProperties(&thisVal, isArr, n, &cmp, hasCmp, true)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.pinOff(&itemsOff)()

		itemCount := int64(vm.arena.ArrayLen(itemsOff))
		for j := int64(0); j < itemCount; j++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			if err := vm.arrayLikeSet(&thisVal, isArr, j, vm.arena.ArrayGet(itemsOff, uint32(j))); err != nil {
				return value.Undefined(), err
			}
		}
		for j := itemCount; j < n; j++ {
			if n-j > sparseSkipThreshold {
				nextIdx, found, canSkip := vm.nextSparseIndex(thisVal, j, n)
				if canSkip {
					if !found {
						break
					}
					j = nextIdx
				}
			}
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			if err := vm.arrayLikeDelete(&thisVal, j); err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(ap, "flat", func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "flat")
		if err != nil {
			return value.Undefined(), err
		}
		depth := 1
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 1) {
				depth = 1000
			} else if f <= 0 {
				depth = 0
			} else if f > 1000 {
				depth = 1000
			} else {
				depth = int(f)
			}
		}
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx int64
		if err := vm.flattenInto(&resVal, isPlainArr, &outIdx, thisVal, isArr, n, depth); err != nil {
			return value.Undefined(), err
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "flatMap", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, "flatMap")
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		resVal, isPlainArr, err := vm.arraySpeciesCreate(thisVal, 0)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		var outIdx int64
		if err := vm.forEachArrayLike(&thisVal, isArr, n, true, func(i int64, el *value.Value) (bool, error) {
			mapped, err := vm.callValue(cb, cbThis, []value.Value{*el, value.NumberOrInt32(float64(i)), thisVal})
			if err != nil {
				return false, err
			}
			uM := vm.pinVal(&mapped)
			defer uM()
			isArrMapped, err := vm.isArrayValue(mapped)
			if err != nil {
				return false, err
			}
			if isArrMapped {
				mn, isArrM, err := vm.arrayLikeLen(&mapped, "flatMap")
				if err != nil {
					return false, err
				}
				if err := vm.flattenInto(&resVal, isPlainArr, &outIdx, mapped, isArrM, mn, 0); err != nil {
					return false, err
				}
			} else {
				if outIdx >= maxSafeInt {
					return false, vm.throwNewError("TypeError", "Invalid array length")
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, outIdx, mapped); err != nil {
					return false, err
				}
				outIdx++
			}
			return true, nil
		}); err != nil {
			return value.Undefined(), err
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "keys", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayKeys, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ap, "values", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		kind := iterKindArrayLike
		if thisVal.IsObject() && vm.arena.CellKindOf(thisVal.RefOffset()) == arena.KindArray {
			kind = iterKindArray
		}
		return vm.newIteratorObject(kind, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	vm.arrayIterNativeID = int32(vm.nativeCount() - 1)
	if err := vm.setMethodLen(ap, "entries", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayEntries, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "fill", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "fill")
		if err != nil {
			return value.Undefined(), err
		}
		var fillVal value.Value = value.Undefined()
		if len(args) > 0 {
			fillVal = args[0]
		}
		uFill := vm.pinVal(&fillVal)
		defer uFill()
		start := int64(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			rel, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			start = clampRelativeIndex(rel, n)
		}
		end := n
		if len(args) > 2 && !args[2].IsUndefined() {
			rel, err := vm.toIntegerOrInfinity(args[2])
			if err != nil {
				return value.Undefined(), err
			}
			end = clampRelativeIndex(rel, n)
		}
		if isArr && end > start && end <= sparseDenseIndexLimit {
			off := thisVal.RefOffset()
			fl := vm.arena.CellFlagsOf(off)
			if vm.arena.ArrayPropTable(off) == arena.NullOffset &&
				(fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
				!vm.arrayProtoChainHasIndexProp(off) {
				if err := vm.chargeFuel(1 + uint64(end-start)/64); err != nil {
					return value.Undefined(), err
				}
				for k := end - 1; k >= start; k-- {
					if err := vm.arraySetNoFuel(thisVal.RefOffset(), uint32(k), fillVal); err != nil {
						return value.Undefined(), err
					}
				}
				return thisVal, nil
			}
		}
		for k := start; k < end; k++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			if err := vm.arrayLikeSet(&thisVal, isArr, k, fillVal); err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "copyWithin", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "copyWithin")
		if err != nil {
			return value.Undefined(), err
		}
		var targetF, startF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			targetF, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		to := clampRelativeIndex(targetF, n)
		if len(args) > 1 && !args[1].IsUndefined() {
			startF, err = vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
		}
		from := clampRelativeIndex(startF, n)
		final := n
		if len(args) > 2 && !args[2].IsUndefined() {
			endF, err := vm.toIntegerOrInfinity(args[2])
			if err != nil {
				return value.Undefined(), err
			}
			final = clampRelativeIndex(endF, n)
		}
		count := final - from
		if n-to < count {
			count = n - to
		}
		if count > 0 {
			direction := int64(1)
			if from < to && to < from+count {
				direction = -1
				from = from + count - 1
				to = to + count - 1
			}
			for count > 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				fromPresent, err := vm.arrayLikeHas(&thisVal, isArr, from)
				if err != nil {
					return value.Undefined(), err
				}
				if fromPresent {
					fromVal, err := vm.arrayLikeGet(&thisVal, isArr, from)
					if err != nil {
						return value.Undefined(), err
					}
					uFV := vm.pinVal(&fromVal)
					err = vm.arrayLikeSet(&thisVal, isArr, to, fromVal)
					uFV()
					if err != nil {
						return value.Undefined(), err
					}
				} else {
					if err := vm.arrayLikeDelete(&thisVal, to); err != nil {
						return value.Undefined(), err
					}
				}
				from += direction
				to += direction
				count--
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	arrayFindLastHelper := func(vm *VM, thisVal value.Value, args []value.Value, method string, returnIdx bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, cb, cbThis, err := vm.prepareArrayIter(&thisVal, args, method)
		if err != nil {
			return value.Undefined(), err
		}
		uCb := vm.pinVal(&cb)
		defer uCb()
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		for i := n - 1; i >= 0; i-- {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			uEl := vm.pinVal(&el)
			res, err := vm.callValue(cb, cbThis, []value.Value{el, value.NumberOrInt32(float64(i)), thisVal})
			uEl()
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(res) {
				if returnIdx {
					return value.NumberOrInt32(float64(i)), nil
				}
				return el, nil
			}
		}
		if returnIdx {
			return value.Int32(-1), nil
		}
		return value.Undefined(), nil
	}

	if err := vm.setMethodLen(ap, "findLast", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return arrayFindLastHelper(vm, thisVal, args, "findLast", false)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ap, "findLastIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return arrayFindLastHelper(vm, thisVal, args, "findLastIndex", true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toReversed", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toReversed")
		if err != nil {
			return value.Undefined(), err
		}
		resOff, err := vm.arrayCreateWithLen(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		for i := int64(0); i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, n-1-i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, uint32(i), el); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toSorted", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		var cmp value.Value
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			if !vm.isCallable(args[0]) {
				return value.Undefined(), vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
			}
			cmp = args[0]
		}
		uCmp := vm.pinVal(&cmp)
		defer uCmp()
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toSorted")
		if err != nil {
			return value.Undefined(), err
		}
		resOff, err := vm.arrayCreateWithLen(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		itemsOff, err := vm.sortIndexedProperties(&thisVal, isArr, n, &cmp, hasCmp, false)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.pinOff(&itemsOff)()
		for i, count := uint32(0), vm.arena.ArrayLen(itemsOff); i < count; i++ {
			if err := vm.arraySet(resOff, i, vm.arena.ArrayGet(itemsOff, i)); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "toSpliced", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "toSpliced")
		if err != nil {
			return value.Undefined(), err
		}
		var actualStart int64
		if len(args) > 0 {
			rel, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			actualStart = clampRelativeIndex(rel, n)
		}
		var actualSkip int64
		var insert []value.Value
		if len(args) == 0 {
			actualSkip = 0
		} else if len(args) == 1 {
			actualSkip = n - actualStart
		} else {
			insert = args[2:]
			sc, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if sc > 0 {
				maxSkip := n - actualStart
				if math.IsInf(sc, 1) || sc >= float64(maxSkip) {
					actualSkip = maxSkip
				} else {
					actualSkip = int64(sc)
				}
			}
		}
		newLen := n + int64(len(insert)) - actualSkip
		if newLen > maxSafeInt {
			return value.Undefined(), vm.throwNewError("TypeError", "Invalid array length")
		}
		resOff, err := vm.arrayCreateWithLen(newLen)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.checkArrayAllocLimit(uint64(newLen), 8); err != nil {
			return value.Undefined(), err
		}
		var k uint32
		for i := int64(0); i < actualStart; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, k, el); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		for _, ins := range insert {
			if err := vm.arraySet(resOff, k, ins); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		for i := actualStart + actualSkip; i < n; i++ {
			el, err := vm.arrayLikeGet(&thisVal, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if el.IsHole() {
				el = value.Undefined()
			}
			if err := vm.arraySet(resOff, k, el); err != nil {
				return value.Undefined(), err
			}
			k++
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ap, "with", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n, isArr, err := vm.arrayLikeLen(&thisVal, "with")
		if err != nil {
			return value.Undefined(), err
		}
		var idxF float64
		if len(args) > 0 {
			idxF, err = vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if math.IsInf(idxF, 0) {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid index")
		}
		idx := int64(idxF)
		if idx < 0 {
			idx += n
		}
		if idx < 0 || idx >= n {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid index")
		}
		var val value.Value = value.Undefined()
		if len(args) > 1 {
			val = args[1]
		}
		uV := vm.pinVal(&val)
		defer uV()
		resOff, err := vm.arrayCreateWithLen(n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinOff(&resOff)
		defer uR()
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		for i := int64(0); i < n; i++ {
			if i == idx {
				if err := vm.arraySet(resOff, uint32(i), val); err != nil {
					return value.Undefined(), err
				}
			} else {
				el, err := vm.arrayLikeGet(&thisVal, isArr, i)
				if err != nil {
					return value.Undefined(), err
				}
				if el.IsHole() {
					el = value.Undefined()
				}
				if err := vm.arraySet(resOff, uint32(i), el); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		return err
	}

	// Array.prototype[Symbol.unscopables] (ES262 23.1.3.35)
	if symUnscop := vm.getWellKnown(wkSymUnscopables); symUnscop != arena.NullOffset {
		uSym := vm.pinOff(&symUnscop)
		unscopObj, err := vm.allocObject(arena.NullOffset)
		if err != nil {
			uSym()
			return err
		}
		uUnscop := vm.pinOff(&unscopObj)
		for _, k := range []string{
			"at", "copyWithin", "entries", "fill", "find", "findIndex",
			"findLast", "findLastIndex", "flat", "flatMap", "includes",
			"keys", "toReversed", "toSorted", "toSpliced", "values",
		} {
			if err := vm.defineBuiltinProp(unscopObj, k, value.Bool(true), arena.PropFlagDefault); err != nil {
				uUnscop()
				uSym()
				return err
			}
		}
		err = vm.objectDefineProp(ap, symUnscop, value.ObjectRef(unscopObj), arena.PropFlagConfigurable)
		uUnscop()
		uSym()
		if err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtor("Array", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 1 && args[0].IsNumber() {
			f := args[0].AsFloat64()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f > float64(math.MaxUint32) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid array length")
			}
			arrOff, err := vm.arrayCreateWithLen(int64(f))
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(arrOff), nil
		}
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		arrOff, err := vm.allocArray(uint32(len(args)))
		if err != nil {
			return value.Undefined(), err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		for _, a := range args {
			if _, err := vm.arrayPush(arrOff, a); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(arrOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkArrayCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()
	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.arena.GetRoot(arena.RootArrayProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootArrayProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if symSpecies := vm.getWellKnown(wkSymSpecies); symSpecies != arena.NullOffset {
		if accVal, fl, ok := vm.arena.ObjectGetEntry(ctorOff, symSpecies); ok && (fl&arena.PropFlagAccessor) != 0 && accVal.IsInternal() {
			if getterOff, _ := vm.arena.AccessorHandles(accVal.RefOffset()); getterOff != arena.NullOffset {
				if nidVal, ok := vm.arena.ObjectGet(getterOff, vm.atoms.slotNativeID); ok && nidVal.IsInt32() {
					vm.collectionIDs.arraySpecies = nidVal.AsInt32()
				}
			}
		}
	}
	if err := vm.setMethodLen(ctorOff, "isArray", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		isArr, err := vm.isArrayValue(args[0])
		if err != nil {
			return value.Undefined(), err
		}
		return value.Bool(isArr), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "of", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n := uint32(len(args))
		var resVal value.Value
		isPlainArr := true
		if vm.isConstructor(thisVal) && (!thisVal.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkArrayCtor)) {
			var err error
			resVal, err = vm.constructValue(thisVal, thisVal, []value.Value{value.NumberOrInt32(float64(n))})
			if err != nil {
				return value.Undefined(), err
			}
			isPlainArr = false
		} else {
			arrOff, err := vm.allocArray(n)
			if err != nil {
				return value.Undefined(), err
			}
			resVal = value.ObjectRef(arrOff)
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		for i, a := range args {
			if err := vm.createDataPropOrThrow(resVal, isPlainArr, int64(i), a); err != nil {
				return value.Undefined(), err
			}
		}
		if !isPlainArr {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(n))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "from", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		uT := vm.pinVal(&thisVal)
		defer uT()
		var mapFn value.Value
		hasMap := len(args) > 1 && !args[1].IsUndefined()
		if hasMap {
			mapFn = args[1]
			if !vm.isCallable(mapFn) {
				return value.Undefined(), vm.throwNewError("TypeError", "Array.from: mapfn is not callable")
			}
		}
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		src := args[0]
		thisArg := value.Undefined()
		if len(args) > 2 {
			thisArg = args[2]
		}
		uS := vm.pinVal(&src)
		defer uS()
		uM := vm.pinVal(&mapFn)
		defer uM()
		uArg := vm.pinVal(&thisArg)
		defer uArg()

		allocTarget := func(withLen bool, length int64) (value.Value, bool, error) {
			if vm.isConstructor(thisVal) && (!thisVal.IsObject() || thisVal.RefOffset() != vm.getWellKnown(wkArrayCtor)) {
				var ctorArgs []value.Value
				if withLen {
					ctorArgs = []value.Value{value.NumberOrInt32(float64(length))}
				}
				v, err := vm.constructValue(thisVal, thisVal, ctorArgs)
				return v, false, err
			}
			arrOff, err := vm.arrayCreateWithLen(length)
			if err != nil {
				return value.Undefined(), false, err
			}
			return value.ObjectRef(arrOff), true, nil
		}

		// Fast path: Array.from(typedArray) without mapFn and default iterator into a plain Array.
		if !hasMap && vm.isTypedArray(src) &&
			(!vm.isConstructor(thisVal) || (thisVal.IsObject() && thisVal.RefOffset() == vm.getWellKnown(wkArrayCtor))) {
			if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
				iterMethod, err := vm.getPropertyAtom(src, symIter)
				if err != nil {
					return value.Undefined(), err
				}
				defaultIter, _ := vm.arena.ObjectGet(vm.getWellKnown(wkTypedArrayProto), symIter)
				if iterMethod.IsObject() && defaultIter.IsObject() && iterMethod.RefOffset() == defaultIter.RefOffset() {
					kind, _, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(src.RefOffset())
					if oob {
						return value.Undefined(), vm.throwNewError("TypeError", "Cannot iterate over a detached or out-of-bounds TypedArray")
					}
					if err := vm.chargeFuel(1 + uint64(elemLen)/64); err != nil {
						return value.Undefined(), err
					}
					arrOff, err := vm.arrayCreateWithLen(int64(elemLen))
					if err != nil {
						return value.Undefined(), err
					}
					uArr := vm.pinOff(&arrOff)
					defer uArr()
					spec := taSpecByKind(kind)
					if isBigIntTypedArray(kind) {
						for i := uint32(0); i < elemLen; i++ {
							_, curBuf, _, _ := vm.typedArrayRawInfo(src.RefOffset())
							raw := vm.arrayBufferSlice(curBuf)
							el, err := vm.typedArrayGetElemRaw(kind, raw, byteOff, spec.elemSize, i)
							if err != nil {
								return value.Undefined(), err
							}
							if err := vm.arraySetNoFuel(arrOff, i, el); err != nil {
								return value.Undefined(), err
							}
						}
					} else {
						_, curBuf, _, _ := vm.typedArrayRawInfo(src.RefOffset())
						raw := vm.arrayBufferSlice(curBuf)
						for i := uint32(0); i < elemLen; i++ {
							el, _ := vm.typedArrayGetElemRaw(kind, raw, byteOff, spec.elemSize, i)
							gcBefore := vm.arena.GCCount()
							if err := vm.arraySetNoFuel(arrOff, i, el); err != nil {
								return value.Undefined(), err
							}
							if vm.arena.GCCount() != gcBefore {
								_, curBuf, _, _ := vm.typedArrayRawInfo(src.RefOffset())
								raw = vm.arrayBufferSlice(curBuf)
							}
						}
					}
					return value.ObjectRef(arrOff), nil
				}
			}
		}

		// Fast path: Array.from(plainArray) without mapFn and default iterator into a plain Array.
		if !hasMap && src.IsObject() && vm.arena.CellKindOf(src.RefOffset()) == arena.KindArray &&
			(!vm.isConstructor(thisVal) || (thisVal.IsObject() && thisVal.RefOffset() == vm.getWellKnown(wkArrayCtor))) {
			srcOff := src.RefOffset()
			arrLen := vm.arena.ArrayLen(srcOff)
			if uint64(arrLen) <= uint64(sparseDenseIndexLimit) &&
				vm.arena.ArrayProto(srcOff) == vm.arena.GetRoot(arena.RootArrayProto) {
				symIter := vm.getWellKnown(wkSymIterator)
				if symIter != arena.NullOffset &&
					(vm.arena.ArrayPropTable(srcOff) == arena.NullOffset || !vm.arena.ObjectHas(srcOff, symIter)) {
					arrIterFn, ok1 := vm.arena.ObjectGet(vm.arena.GetRoot(arena.RootArrayProto), symIter)
					aiProto := vm.getWellKnown(wkArrayIteratorProto)
					nextAtom, hasNextAtom := vm.arena.FindInternedString("next")
					var aiNext value.Value
					var ok2 bool
					if hasNextAtom {
						aiNext, ok2 = vm.arena.ObjectGet(aiProto, nextAtom)
					}
					if ok1 && arrIterFn.IsObject() && arrIterFn.RefOffset() == vm.getWellKnown(wkArrayValuesFn) &&
						ok2 && aiNext.IsObject() && aiNext.RefOffset() == vm.getWellKnown(wkArrayIterNextFn) &&
						!vm.arrayProtoChainHasIndexProp(srcOff) {
						if err := vm.chargeFuel(1 + uint64(arrLen)/64); err != nil {
							return value.Undefined(), err
						}
						arrOff, err := vm.arrayCreateWithLen(int64(arrLen))
						if err != nil {
							return value.Undefined(), err
						}
						uArr := vm.pinOff(&arrOff)
						defer uArr()
						srcOff = src.RefOffset()
						for i := uint32(0); i < arrLen; i++ {
							el, has := vm.arena.ArrayHasDenseElem(srcOff, i)
							if !has {
								el = value.Undefined()
							}
							gcBefore := vm.arena.GCCount()
							if err := vm.arraySetNoFuel(arrOff, i, el); err != nil {
								return value.Undefined(), err
							}
							if vm.arena.GCCount() != gcBefore {
								srcOff = src.RefOffset()
							}
						}
						return value.ObjectRef(arrOff), nil
					}
				}
			}
		}

		// Check [Symbol.iterator] per ES262 §23.1.2.1.
		var iterMethod value.Value = value.Undefined()
		if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
			m, err := vm.getPropertyAtom(src, symIter)
			if err != nil {
				return value.Undefined(), err
			}
			if !m.IsUndefined() && !m.IsNull() {
				if !vm.isCallable(m) {
					return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
				}
				iterMethod = m
			}
		}

		if !iterMethod.IsUndefined() {
			uIM := vm.pinVal(&iterMethod)
			defer uIM()
			resVal, isPlainArr, err := allocTarget(false, 0)
			if err != nil {
				return value.Undefined(), err
			}
			uR := vm.pinVal(&resVal)
			defer uR()
			it, err := vm.callValue(iterMethod, src, nil)
			if err != nil {
				return value.Undefined(), err
			}
			if !it.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator must be an object")
			}
			uIt := vm.pinVal(&it)
			defer uIt()
			nextFn, err := vm.getProp(it, "next")
			if err != nil {
				return value.Undefined(), err
			}
			uNext := vm.pinVal(&nextFn)
			defer uNext()
			idx := int64(0)
			for {
				v, done, err := vm.iterStepWithNext(it, nextFn)
				if err != nil {
					return value.Undefined(), err
				}
				if done {
					break
				}
				if hasMap {
					v, err = vm.callValue(mapFn, thisArg, []value.Value{v, value.NumberOrInt32(float64(idx))})
					if err != nil {
						if !isFatalVMError(err) {
							vm.iterCloseBestEffort(it)
						}
						return value.Undefined(), err
					}
				}
				if err := vm.createDataPropOrThrow(resVal, isPlainArr, idx, v); err != nil {
					if !isFatalVMError(err) {
						vm.iterCloseBestEffort(it)
					}
					return value.Undefined(), err
				}
				idx++
			}
			if !isPlainArr {
				if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(idx))); err != nil {
					return value.Undefined(), err
				}
			}
			return resVal, nil
		}

		// Array-like `{ length: N }` fallback.
		n, isArr, err := vm.arrayLikeLen(&src, "from")
		if err != nil {
			return value.Undefined(), err
		}
		resVal, isPlainArr, err := allocTarget(true, n)
		if err != nil {
			return value.Undefined(), err
		}
		uR := vm.pinVal(&resVal)
		defer uR()
		if err := vm.checkArrayAllocLimit(uint64(n), 8); err != nil {
			return value.Undefined(), err
		}
		for i := int64(0); i < n; i++ {
			v, err := vm.arrayLikeGet(&src, isArr, i)
			if err != nil {
				return value.Undefined(), err
			}
			if v.IsHole() {
				v = value.Undefined()
			}
			if hasMap {
				v, err = vm.callValue(mapFn, thisArg, []value.Value{v, value.NumberOrInt32(float64(i))})
				if err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.createDataPropOrThrow(resVal, isPlainArr, i, v); err != nil {
				return value.Undefined(), err
			}
		}
		if isPlainArr {
			if n <= math.MaxUint32 && vm.arena.ArrayLen(resVal.RefOffset()) < uint32(n) {
				vm.arena.SetArrayLen(resVal.RefOffset(), uint32(n))
			}
		} else {
			if err := vm.setPropertyAtom(resVal, vm.atoms.length, value.NumberOrInt32(float64(n))); err != nil {
				return value.Undefined(), err
			}
		}
		return resVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(ctorOff, "fromAsync", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayFromAsync(thisVal, args)
	}); err != nil {
		return err
	}

	// Register shared array-like values iterator used by `arguments[Symbol.iterator]`.
	argsIterFn, err := vm.registerNative("values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if thisVal.IsNull() || thisVal.IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		return vm.newIteratorObject(iterKindArrayLike, thisVal, 0, value.Undefined())
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkArgumentsIterFn, argsIterFn)

	return vm.defineGlobal("Array", value.ObjectRef(ctorOff))
}

func (vm *VM) isConcatSpreadable(v value.Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	uV := vm.pinVal(&v)
	defer uV()
	sym := vm.getWellKnown(wkSymIsConcatSpreadable)
	if sym != arena.NullOffset {
		spreadable, err := vm.getPropertyAtom(v, sym)
		if err != nil {
			return false, err
		}
		if !spreadable.IsUndefined() {
			return vm.isTruthy(spreadable), nil
		}
	}
	return vm.isArrayValue(v)
}

func (vm *VM) flattenInto(resVal *value.Value, isPlainArr bool, outIdx *int64, src value.Value, isArr bool, n int64, depth int) error {
	uS := vm.pinVal(&src)
	defer uS()
	for i := int64(0); i < n; i++ {
		if n-i > sparseSkipThreshold {
			nextIdx, found, canSkip := vm.nextSparseIndex(src, i, n)
			if canSkip {
				if !found {
					return nil
				}
				i = nextIdx
			}
		}
		if err := vm.chargeFuel(1); err != nil {
			return err
		}
		has, err := vm.arrayLikeHas(&src, isArr, i)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		el, err := vm.arrayLikeGet(&src, isArr, i)
		if err != nil {
			return err
		}
		uEl := vm.pinVal(&el)
		if depth > 0 {
			isArrEl, err := vm.isArrayValue(el)
			if err != nil {
				uEl()
				return err
			}
			if isArrEl {
				en, isArrE, err := vm.arrayLikeLen(&el, "flat")
				if err != nil {
					uEl()
					return err
				}
				err = vm.flattenInto(resVal, isPlainArr, outIdx, el, isArrE, en, depth-1)
				uEl()
				if err != nil {
					return err
				}
				continue
			}
		}
		if *outIdx >= maxSafeInt {
			uEl()
			return vm.throwNewError("TypeError", "Invalid array length")
		}
		err = vm.createDataPropOrThrow(*resVal, isPlainArr, *outIdx, el)
		uEl()
		if err != nil {
			return err
		}
		*outIdx++
	}
	return nil
}
