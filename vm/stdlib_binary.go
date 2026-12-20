package vm

import (
	"encoding/binary"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

// TypedArray element kinds stored in slotViewKind.
const (
	taUint8 int32 = iota + 1
	taUint8Clamped
	taInt8
	taInt16
	taUint16
	taInt32
	taUint32
	taFloat16
	taFloat32
	taFloat64
	taBigInt64
	taBigUint64
)

func isBigIntTypedArray(kind int32) bool {
	return kind == taBigInt64 || kind == taBigUint64
}

type typedArraySpec struct {
	kind     int32
	name     string
	elemSize uint32
	wkProto  uint32
}

var typedArraySpecs = []typedArraySpec{
	{taUint8, "Uint8Array", 1, wkUint8ArrayProto},
	{taUint8Clamped, "Uint8ClampedArray", 1, wkUint8ClampedArrayProto},
	{taInt8, "Int8Array", 1, wkInt8ArrayProto},
	{taInt16, "Int16Array", 2, wkInt16ArrayProto},
	{taUint16, "Uint16Array", 2, wkUint16ArrayProto},
	{taInt32, "Int32Array", 4, wkInt32ArrayProto},
	{taUint32, "Uint32Array", 4, wkUint32ArrayProto},
	{taFloat16, "Float16Array", 2, wkFloat16ArrayProto},
	{taFloat32, "Float32Array", 4, wkFloat32ArrayProto},
	{taFloat64, "Float64Array", 8, wkFloat64ArrayProto},
	{taBigInt64, "BigInt64Array", 8, wkBigInt64ArrayProto},
	{taBigUint64, "BigUint64Array", 8, wkBigUint64ArrayProto},
}

func taSpecByKind(kind int32) typedArraySpec {
	if kind >= 1 && int(kind) <= len(typedArraySpecs) {
		return typedArraySpecs[kind-1]
	}
	return typedArraySpecs[0]
}

// setGetter defines a native getter-only accessor property on objOff.
func (vm *VM) setGetter(objOff uint32, name string, fn nativeFn) error {
	return vm.setGetterSetter(objOff, name, fn, nil)
}

// setGetterSetter defines a native getter/setter accessor property on objOff.
func (vm *VM) setGetterSetter(objOff uint32, name string, getFn, setFn nativeFn) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff, arena.NullOffset, arena.NullOffset, arena.NullOffset)

	var getOff, setOff uint32
	var err error
	if getFn != nil {
		getOff, err = vm.registerNative("get "+name, getFn)
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			return err
		}
		vm.pinOffs[po+1] = getOff
	}

	if setFn != nil {
		setOff, err = vm.registerNative("set "+name, setFn)
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			return err
		}
		vm.pinOffs[po+2] = setOff
	}

	getOff = vm.pinOffs[po+1]
	setOff = vm.pinOffs[po+2]
	accOff, err := vm.allocAccessor(getOff, setOff)
	if err != nil {
		vm.pinOffs = vm.pinOffs[:po]
		return err
	}
	vm.pinOffs[po+3] = accOff

	keyAtom, err := vm.internString(name)
	objOff = vm.pinOffs[po]
	accOff = vm.pinOffs[po+3]
	vm.pinOffs = vm.pinOffs[:po]
	if err != nil {
		return err
	}
	return vm.objectDefineProp(objOff, keyAtom, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
}

// allocZeroByteArray allocates a zero-initialized KindByteArray in the arena, triggering GC once on OOM.
func (vm *VM) allocZeroByteArray(byteLen uint32) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(byteLen)/64); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocZeroByteArray(byteLen)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocZeroByteArray(byteLen)
	}
	return off, err
}

// allocByteArray allocates a KindByteArray initialized with b in the arena, triggering GC once on OOM.
func (vm *VM) allocByteArray(b []byte) (uint32, error) {
	if err := vm.chargeFuel(1 + uint64(len(b))/64); err != nil {
		return arena.NullOffset, err
	}
	off, err := vm.arena.AllocByteArray(b)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		if err := vm.collectGC(); err != nil {
			return arena.NullOffset, err
		}
		off, err = vm.arena.AllocByteArray(b)
	}
	return off, err
}

// ---- ArrayBuffer helpers ----

const (
	viewLenAuto     int32  = -1
	maxSafeInteger  uint64 = (1 << 53) - 1
	maxAllocByteLen uint64 = math.MaxUint32 - 32
)

// toIndex implements ES2024 ToIndex(value) (7.1.22).
func (vm *VM) toIndex(v value.Value) (uint64, error) {
	if v.IsUndefined() {
		return 0, nil
	}
	f, err := vm.toIntegerOrInfinity(v)
	if err != nil {
		return 0, err
	}
	if math.IsInf(f, 0) || f < 0 || f > float64(maxSafeInteger) {
		return 0, vm.throwNewError("RangeError", "Invalid index")
	}
	return uint64(f), nil
}

func (vm *VM) isArrayBuffer(v value.Value) bool {
	return v.IsObject() &&
		vm.arena.CellKindOf(v.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(v.RefOffset())&objFlagArrayBuffer) != 0
}

func (vm *VM) isTypedArray(v value.Value) bool {
	return v.IsObject() &&
		vm.arena.CellKindOf(v.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(v.RefOffset())&objFlagTypedArray) != 0
}

func (vm *VM) isDataView(v value.Value) bool {
	return v.IsObject() &&
		vm.arena.CellKindOf(v.RefOffset()) == arena.KindObject &&
		(vm.arena.CellFlagsOf(v.RefOffset())&objFlagDataView) != 0
}

func (vm *VM) isArrayBufferDetached(bufOff uint32) bool {
	v, ok := vm.objectGetName(bufOff, slotBufData)
	return !ok || !v.IsInternal()
}

func (vm *VM) isArrayBufferResizable(bufOff uint32) bool {
	_, ok := vm.objectGetName(bufOff, slotBufMaxLen)
	return ok
}

func (vm *VM) isArrayBufferImmutable(bufOff uint32) bool {
	v, ok := vm.objectGetName(bufOff, slotBufImmutable)
	return ok && v.IsBool() && v.AsBool()
}

func (vm *VM) isTypedArrayImmutable(taOff uint32) bool {
	if v, ok := vm.objectGetName(taOff, slotViewBuf); ok && v.IsObject() {
		return vm.isArrayBufferImmutable(v.RefOffset())
	}
	return false
}

func (vm *VM) protoChainHasImmutableTypedArray(protoOff uint32) bool {
	for depth := 0; protoOff != arena.NullOffset && depth < 128; depth++ {
		if vm.arena.CellKindOf(protoOff) == arena.KindObject &&
			(vm.arena.CellFlagsOf(protoOff)&objFlagTypedArray) != 0 &&
			vm.isTypedArrayImmutable(protoOff) {
			return true
		}
		protoOff = vm.protoOf(protoOff)
	}
	return false
}

// canonicalNumericIndexString implements ES2025 CanonicalNumericIndexString(argument).
// Returns (uint32Index, isValidUint32, isCanonicalNumeric).
func canonicalNumericIndexString(s string) (uint32, bool, bool) {
	if s == "" {
		return 0, false, false
	}
	if idx, ok := parseArrayIndex(s); ok {
		return idx, true, true
	}
	if s == "-0" || s == "NaN" || s == "Infinity" || s == "-Infinity" {
		return 0, false, true
	}
	c0 := s[0]
	if (c0 < '0' || c0 > '9') && c0 != '-' {
		return 0, false, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false, false
	}
	if formatJSNumber(f) == s {
		return 0, false, true
	}
	return 0, false, false
}

func (vm *VM) arrayBufferMaxByteLength(bufOff uint32) uint64 {
	if vm.isArrayBufferDetached(bufOff) {
		return 0
	}
	if v, ok := vm.objectGetName(bufOff, slotBufMaxLen); ok {
		if v.IsInt32() {
			return uint64(v.AsInt32())
		}
		if v.IsNumber() {
			return uint64(v.AsFloat64())
		}
	}
	return uint64(vm.arrayBufferByteLength(bufOff))
}

func (vm *VM) detachArrayBuffer(bufOff uint32) error {
	if vm.isArrayBufferImmutable(bufOff) {
		return vm.throwNewError("TypeError", "Cannot detach an immutable ArrayBuffer")
	}
	return vm.objectSetName(bufOff, slotBufData, value.Null())
}

// DetachArrayBuffer detaches an ArrayBuffer instance, matching ES2024 DetachArrayBuffer.
func (vm *VM) DetachArrayBuffer(v value.Value) error {
	if !vm.isArrayBuffer(v) {
		return vm.throwNewError("TypeError", "Expected an ArrayBuffer")
	}
	return vm.detachArrayBuffer(v.RefOffset())
}

func (vm *VM) newResizableArrayBuffer(byteLen uint32, maxByteLen uint64) (uint32, error) {
	objOff, err := vm.newArrayBuffer(byteLen)
	if err != nil {
		return arena.NullOffset, err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	if err := vm.objectSetName(objOff, slotBufMaxLen, value.NumberOrInt32(float64(maxByteLen))); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) newImmutableArrayBuffer(byteLen uint32) (uint32, error) {
	objOff, err := vm.newArrayBuffer(byteLen)
	if err != nil {
		return arena.NullOffset, err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	immAtom, err := vm.ensureAtom(slotBufImmutable)
	if err != nil {
		return arena.NullOffset, err
	}
	if err := vm.setSlotNoFuel(objOff, immAtom, value.Bool(true)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) newImmutableArrayBufferFromBytes(b []byte) (uint32, error) {
	objOff, err := vm.newArrayBufferFromBytes(b)
	if err != nil {
		return arena.NullOffset, err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	immAtom, err := vm.ensureAtom(slotBufImmutable)
	if err != nil {
		return arena.NullOffset, err
	}
	if err := vm.setSlotNoFuel(objOff, immAtom, value.Bool(true)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) arrayBufferCopyAndDetach(thisVal value.Value, args []value.Value, preserveResizability, makeImmutable bool) (value.Value, error) {
	if !vm.isArrayBuffer(thisVal) {
		return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer transfer called on incompatible receiver")
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()

	var newByteLen uint64
	if len(args) == 0 || args[0].IsUndefined() {
		newByteLen = uint64(vm.arrayBufferByteLength(thisVal.RefOffset()))
	} else {
		var err error
		newByteLen, err = vm.toIndex(args[0])
		if err != nil {
			return value.Undefined(), err
		}
	}
	if vm.isArrayBufferDetached(thisVal.RefOffset()) {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot transfer a detached ArrayBuffer")
	}
	if vm.isArrayBufferImmutable(thisVal.RefOffset()) {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot transfer an immutable ArrayBuffer")
	}

	makeResizable := !makeImmutable && preserveResizability && vm.isArrayBufferResizable(thisVal.RefOffset())
	var newMaxByteLen uint64
	if makeResizable {
		newMaxByteLen = vm.arrayBufferMaxByteLength(thisVal.RefOffset())
		if newByteLen > newMaxByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "New byte length exceeds maxByteLength")
		}
	}
	if newByteLen > maxAllocByteLen {
		return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
	}

	var newBuf uint32
	var err error
	if makeImmutable {
		newBuf, err = vm.newImmutableArrayBuffer(uint32(newByteLen))
	} else if makeResizable {
		newBuf, err = vm.newResizableArrayBuffer(uint32(newByteLen), newMaxByteLen)
	} else {
		newBuf, err = vm.newArrayBuffer(uint32(newByteLen))
	}
	if err != nil {
		return value.Undefined(), err
	}
	uNew := vm.pinOff(&newBuf)
	defer uNew()

	src := vm.arrayBufferSlice(thisVal.RefOffset())
	dst := vm.arrayBufferSlice(newBuf)
	copy(dst, src)

	if err := vm.detachArrayBuffer(thisVal.RefOffset()); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(newBuf), nil
}

func (vm *VM) getPrototypeFromNewTarget(newTarget value.Value, defaultWK uint32) (uint32, error) {
	if !newTarget.IsObject() {
		return vm.getWellKnown(defaultWK), nil
	}
	uNewTarget := vm.pinVal(&newTarget)
	defer uNewTarget()
	pv, err := vm.getPropertyAtom(newTarget, vm.atoms.prototype)
	if err != nil {
		return arena.NullOffset, err
	}
	if pv.IsObject() {
		return pv.RefOffset(), nil
	}
	if err := vm.checkFunctionRealm(newTarget); err != nil {
		return arena.NullOffset, err
	}
	return vm.getWellKnown(defaultWK), nil
}

func (vm *VM) setSlotNoFuel(objOff, keyAtom uint32, val value.Value) error {
	err := vm.arena.ObjectSet(objOff, keyAtom, val)
	if errors.Is(err, libcm.ErrOutOfMemory) {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, objOff, keyAtom)
		vm.pinVals = append(vm.pinVals, val)
		gcErr := vm.collectGC()
		objOff = vm.pinOffs[po]
		keyAtom = vm.pinOffs[po+1]
		val = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if gcErr != nil {
			return gcErr
		}
		err = vm.arena.ObjectSet(objOff, keyAtom, val)
	}
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfMemory) {
			return err
		}
		return vm.throwNewError("TypeError", err.Error())
	}
	return nil
}

func (vm *VM) newArrayBuffer(byteLen uint32) (uint32, error) {
	baOff, err := vm.allocZeroByteArray(byteLen)
	if err != nil {
		return arena.NullOffset, err
	}
	uBA := vm.pinOff(&baOff)
	defer uBA()

	objOff, err := vm.allocObject(vm.getWellKnown(wkArrayBufferProto))
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(objOff, objFlagArrayBuffer)
	uObj := vm.pinOff(&objOff)
	defer uObj()
	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotBufData, value.InternalRef(baOff)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) newArrayBufferFromBytes(b []byte) (uint32, error) {
	baOff, err := vm.allocByteArray(b)
	if err != nil {
		return arena.NullOffset, err
	}
	uBA := vm.pinOff(&baOff)
	defer uBA()

	objOff, err := vm.allocObject(vm.getWellKnown(wkArrayBufferProto))
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(objOff, objFlagArrayBuffer)
	uObj := vm.pinOff(&objOff)
	defer uObj()
	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotBufData, value.InternalRef(baOff)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) arrayBufferDataOff(bufOff uint32) uint32 {
	v, ok := vm.arena.ObjectGet(bufOff, vm.atoms.slotBufData)
	if !ok || !v.IsInternal() {
		return arena.NullOffset
	}
	return v.RefOffset()
}

func (vm *VM) arrayBufferByteLength(bufOff uint32) uint32 {
	baOff := vm.arrayBufferDataOff(bufOff)
	if baOff == arena.NullOffset {
		return 0
	}
	return vm.arena.ByteArrayLen(baOff)
}

func (vm *VM) arrayBufferSlice(bufOff uint32) []byte {
	baOff := vm.arrayBufferDataOff(bufOff)
	if baOff == arena.NullOffset {
		return nil
	}
	return vm.arena.ByteArraySlice(baOff)
}

// ---- TypedArray helpers ----

func (vm *VM) newTypedArrayView(kind int32, bufOff uint32, byteOffset, elemLen uint32) (uint32, error) {
	return vm.newTypedArrayViewRaw(kind, bufOff, byteOffset, int32(elemLen))
}

func (vm *VM) newTypedArrayViewRaw(kind int32, bufOff uint32, byteOffset uint32, rawElemLen int32) (uint32, error) {
	if err := vm.chargeFuel(1); err != nil {
		return arena.NullOffset, err
	}
	uBuf := vm.pinOff(&bufOff)
	defer uBuf()

	spec := taSpecByKind(kind)
	objOff, err := vm.allocObject(vm.getWellKnown(spec.wkProto))
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(objOff, objFlagTypedArray)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotViewBuf, value.ObjectRef(bufOff)); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotViewOff, value.Int32(int32(byteOffset))); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotViewLen, value.Int32(rawElemLen)); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.setSlotNoFuel(objOff, vm.atoms.slotViewKind, value.Int32(kind)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) typedArrayRawInfo(taOff uint32) (kind int32, bufOff uint32, byteOff uint32, rawLen int32) {
	if v, ok := vm.arena.ObjectGet(taOff, vm.atoms.slotViewKind); ok {
		kind = v.AsInt32()
	}
	if v, ok := vm.arena.ObjectGet(taOff, vm.atoms.slotViewBuf); ok && v.IsObject() {
		bufOff = v.RefOffset()
	}
	if v, ok := vm.arena.ObjectGet(taOff, vm.atoms.slotViewOff); ok {
		byteOff = uint32(v.AsInt32())
	}
	if v, ok := vm.arena.ObjectGet(taOff, vm.atoms.slotViewLen); ok {
		rawLen = v.AsInt32()
	}
	return
}

func (vm *VM) typedArrayOutOfBounds(taOff uint32) (kind int32, bufOff uint32, byteOff uint32, elemLen uint32, oob bool) {
	var rawLen int32
	kind, bufOff, byteOff, rawLen = vm.typedArrayRawInfo(taOff)
	if bufOff == arena.NullOffset || vm.isArrayBufferDetached(bufOff) {
		return kind, bufOff, 0, 0, true
	}
	bufByteLen := vm.arrayBufferByteLength(bufOff)
	spec := taSpecByKind(kind)
	if rawLen == viewLenAuto {
		if byteOff > bufByteLen {
			return kind, bufOff, 0, 0, true
		}
		return kind, bufOff, byteOff, (bufByteLen - byteOff) / spec.elemSize, false
	}
	if rawLen < 0 {
		return kind, bufOff, 0, 0, true
	}
	byteEnd := uint64(byteOff) + uint64(uint32(rawLen))*uint64(spec.elemSize)
	if byteEnd > uint64(bufByteLen) {
		return kind, bufOff, 0, 0, true
	}
	return kind, bufOff, byteOff, uint32(rawLen), false
}

func (vm *VM) validateTypedArray(thisVal value.Value, method string) (uint32, error) {
	if !vm.isTypedArray(thisVal) {
		return arena.NullOffset, vm.throwNewError("TypeError", method+" called on incompatible receiver")
	}
	_, _, _, _, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
	if oob {
		return arena.NullOffset, vm.throwNewError("TypeError", method+" called on detached or out-of-bounds TypedArray")
	}
	return thisVal.RefOffset(), nil
}

func (vm *VM) validateTypedArrayForWrite(thisVal value.Value, method string) (uint32, error) {
	if !vm.isTypedArray(thisVal) {
		return arena.NullOffset, vm.throwNewError("TypeError", method+" called on incompatible receiver")
	}
	_, bufOff, _, _, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
	if bufOff != arena.NullOffset && vm.isArrayBufferImmutable(bufOff) {
		return arena.NullOffset, vm.throwNewError("TypeError", method+" called on TypedArray backed by an immutable ArrayBuffer")
	}
	if oob {
		return arena.NullOffset, vm.throwNewError("TypeError", method+" called on detached or out-of-bounds TypedArray")
	}
	return thisVal.RefOffset(), nil
}

func (vm *VM) typedArrayInfo(taOff uint32) (kind int32, bufOff uint32, byteOff uint32, elemLen uint32) {
	kind, bufOff, byteOff, elemLen, _ = vm.typedArrayOutOfBounds(taOff)
	return
}

func (vm *VM) typedArrayLen(taOff uint32) int32 {
	_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
	if oob {
		return 0
	}
	return int32(elemLen)
}

func (vm *VM) typedArrayGetElemRaw(kind int32, raw []byte, byteOff, elemSize, idx uint32) (value.Value, error) {
	pos := uint64(byteOff) + uint64(idx)*uint64(elemSize)
	if pos+uint64(elemSize) > uint64(len(raw)) {
		return value.Undefined(), nil
	}
	b := raw[pos : pos+uint64(elemSize)]
	switch kind {
	case taBigInt64:
		u := binary.LittleEndian.Uint64(b)
		return vm.allocBigInt(new(big.Int).SetInt64(int64(u)))
	case taBigUint64:
		u := binary.LittleEndian.Uint64(b)
		return vm.allocBigInt(new(big.Int).SetUint64(u))
	default:
		return readTypedElem(b, kind), nil
	}
}

func (vm *VM) typedArrayGetElem(taOff uint32, idx uint32) (value.Value, error) {
	kind, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
	if oob || idx >= elemLen || bufOff == arena.NullOffset {
		return value.Undefined(), nil
	}
	spec := taSpecByKind(kind)
	raw := vm.arrayBufferSlice(bufOff)
	return vm.typedArrayGetElemRaw(kind, raw, byteOff, spec.elemSize, idx)
}

func (vm *VM) typedArraySetElem(taOff uint32, idx uint32, val value.Value) error {
	if vm.isTypedArrayImmutable(taOff) {
		return vm.throwNewError("TypeError", "Cannot modify a TypedArray backed by an immutable ArrayBuffer")
	}
	uTA := vm.pinOff(&taOff)
	defer uTA()
	uVal := vm.pinVal(&val)
	defer uVal()

	kind, _, _, _ := vm.typedArrayRawInfo(taOff)
	if isBigIntTypedArray(kind) {
		biVal, err := vm.toBigIntVal(val)
		if err != nil {
			return err
		}
		_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
		if oob || idx >= elemLen || bufOff == arena.NullOffset {
			return nil
		}
		spec := taSpecByKind(kind)
		raw := vm.arrayBufferSlice(bufOff)
		pos := uint64(byteOff) + uint64(idx)*uint64(spec.elemSize)
		if pos+uint64(spec.elemSize) > uint64(len(raw)) {
			return nil
		}
		binary.LittleEndian.PutUint64(raw[pos:pos+8], bigIntToUint64Mod(vm.valueToBigInt(biVal)))
		return nil
	}

	f, err := vm.toNumberVal(val)
	if err != nil {
		return err
	}
	_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
	if oob || idx >= elemLen || bufOff == arena.NullOffset {
		return nil
	}
	spec := taSpecByKind(kind)
	raw := vm.arrayBufferSlice(bufOff)
	pos := uint64(byteOff) + uint64(idx)*uint64(spec.elemSize)
	if pos+uint64(spec.elemSize) > uint64(len(raw)) {
		return nil
	}
	writeTypedElem(raw[pos:pos+uint64(spec.elemSize)], kind, f)
	return nil
}

func readTypedElem(b []byte, kind int32) value.Value {
	switch kind {
	case taUint8, taUint8Clamped:
		return value.Int32(int32(b[0]))
	case taInt8:
		return value.Int32(int32(int8(b[0])))
	case taInt16:
		return value.Int32(int32(int16(binary.LittleEndian.Uint16(b))))
	case taUint16:
		return value.Int32(int32(binary.LittleEndian.Uint16(b)))
	case taInt32:
		return value.Int32(int32(binary.LittleEndian.Uint32(b)))
	case taUint32:
		return value.NumberOrInt32(float64(binary.LittleEndian.Uint32(b)))
	case taFloat16:
		return value.Number(float16BitsToFloat64(binary.LittleEndian.Uint16(b)))
	case taFloat32:
		return value.Number(float64(math.Float32frombits(binary.LittleEndian.Uint32(b))))
	case taFloat64:
		return value.Number(math.Float64frombits(binary.LittleEndian.Uint64(b)))
	default:
		return value.Undefined()
	}
}

// floatLessES implements ES262 CompareTypedArrayElements total order for IEEE 754
// floats: -Inf < negative < -0 < +0 < positive < +Inf < NaN.
func floatLessES(x, y float64) bool {
	if math.IsNaN(x) {
		return false
	}
	if math.IsNaN(y) {
		return true
	}
	if x < y {
		return true
	}
	if x > y {
		return false
	}
	return x == 0 && math.Signbit(x) && !math.Signbit(y)
}

func typedElemLess(a, b []byte, kind int32) bool {
	switch kind {
	case taUint8, taUint8Clamped:
		return a[0] < b[0]
	case taInt8:
		return int8(a[0]) < int8(b[0])
	case taInt16:
		return int16(binary.LittleEndian.Uint16(a)) < int16(binary.LittleEndian.Uint16(b))
	case taUint16:
		return binary.LittleEndian.Uint16(a) < binary.LittleEndian.Uint16(b)
	case taInt32:
		return int32(binary.LittleEndian.Uint32(a)) < int32(binary.LittleEndian.Uint32(b))
	case taUint32:
		return binary.LittleEndian.Uint32(a) < binary.LittleEndian.Uint32(b)
	case taBigInt64:
		return int64(binary.LittleEndian.Uint64(a)) < int64(binary.LittleEndian.Uint64(b))
	case taBigUint64:
		return binary.LittleEndian.Uint64(a) < binary.LittleEndian.Uint64(b)
	case taFloat16:
		return floatLessES(float16BitsToFloat64(binary.LittleEndian.Uint16(a)), float16BitsToFloat64(binary.LittleEndian.Uint16(b)))
	case taFloat32:
		return floatLessES(float64(math.Float32frombits(binary.LittleEndian.Uint32(a))), float64(math.Float32frombits(binary.LittleEndian.Uint32(b))))
	case taFloat64:
		return floatLessES(math.Float64frombits(binary.LittleEndian.Uint64(a)), math.Float64frombits(binary.LittleEndian.Uint64(b)))
	default:
		return false
	}
}

// sortTypedArrayBytesInPlace sorts raw little-endian TypedArray element bytes
// in-place using O(1) extra space (heapsort) with O(n log n) fuel metering.
func sortTypedArrayBytesInPlace(vm *VM, data []byte, kind int32, n uint32) error {
	if n <= 1 {
		return vm.chargeFuel(1)
	}
	es := int(taSpecByKind(kind).elemSize)
	count := int(n)
	var ops uint64
	chargeStep := func() error {
		ops++
		if ops >= 16 {
			ticks := ops >> 4
			ops &= 15
			return vm.chargeFuel(ticks)
		}
		return nil
	}
	var tmp [8]byte
	swapElem := func(i, j int) {
		oi := i * es
		oj := j * es
		copy(tmp[:es], data[oi:oi+es])
		copy(data[oi:oi+es], data[oj:oj+es])
		copy(data[oj:oj+es], tmp[:es])
	}
	lessElem := func(i, j int) bool {
		oi := i * es
		oj := j * es
		return typedElemLess(data[oi:oi+es], data[oj:oj+es], kind)
	}
	siftDown := func(root, end int) error {
		for {
			if err := chargeStep(); err != nil {
				return err
			}
			child := root*2 + 1
			if child >= end {
				return nil
			}
			if child+1 < end && lessElem(child, child+1) {
				child++
			}
			if !lessElem(root, child) {
				return nil
			}
			swapElem(root, child)
			root = child
		}
	}
	for start := count/2 - 1; start >= 0; start-- {
		if err := siftDown(start, count); err != nil {
			return err
		}
	}
	for end := count - 1; end > 0; end-- {
		swapElem(0, end)
		if err := siftDown(0, end); err != nil {
			return err
		}
	}
	if ops > 0 {
		return vm.chargeFuel(1)
	}
	return nil
}

func float64ToFloat16Bits(f float64) uint16 {
	bits := math.Float64bits(f)
	sign := uint16((bits >> 48) & 0x8000)
	exp := int((bits >> 52) & 0x7FF)
	frac := bits & 0x000FFFFFFFFFFFFF

	if exp == 0x7FF {
		if frac == 0 {
			return sign | 0x7C00 // +-Infinity
		}
		return 0x7E00 // quiet NaN
	}
	if exp == 0 {
		return sign // +-0 or float64 subnormal underflows to +-0
	}

	unbiased := exp - 1023
	if unbiased > 15 {
		return sign | 0x7C00 // overflow to +-Infinity
	}
	if unbiased >= -14 {
		hExp := unbiased + 15
		mant10 := uint16(frac >> 42)
		rem := frac & ((uint64(1) << 42) - 1)
		half := uint64(1) << 41
		if rem > half || (rem == half && (mant10&1) != 0) {
			mant10++
			if mant10 == 0x0400 {
				mant10 = 0
				hExp++
			}
		}
		if hExp >= 31 {
			return sign | 0x7C00
		}
		return sign | uint16(hExp<<10) | mant10
	}
	if unbiased >= -25 {
		shift := uint(-14-unbiased) + 42
		mant53 := (uint64(1) << 52) | frac
		mant10 := uint16(mant53 >> shift)
		half := uint64(1) << (shift - 1)
		rem := mant53 & ((uint64(1) << shift) - 1)
		if rem > half || (rem == half && (mant10&1) != 0) {
			mant10++
		}
		return sign | mant10
	}
	return sign
}

func float16BitsToFloat64(h uint16) float64 {
	sign := uint64(h&0x8000) << 48
	exp := uint64((h >> 10) & 0x1F)
	frac := uint64(h & 0x03FF)
	if exp == 0 {
		if frac == 0 {
			return math.Float64frombits(sign)
		}
		e := int64(1023 - 14)
		for (frac & 0x0400) == 0 {
			frac <<= 1
			e--
		}
		frac &= 0x03FF
		return math.Float64frombits(sign | (uint64(e) << 52) | (frac << 42))
	}
	if exp == 0x1F {
		if frac == 0 {
			return math.Float64frombits(sign | 0x7FF0000000000000)
		}
		return math.NaN()
	}
	return math.Float64frombits(sign | ((exp + 1023 - 15) << 52) | (frac << 42))
}

func writeTypedElem(b []byte, kind int32, f float64) {
	switch kind {
	case taUint8:
		b[0] = byte(jsToInt32Float(f))
	case taUint8Clamped:
		if math.IsNaN(f) || f <= 0 {
			b[0] = 0
		} else if f >= 255 {
			b[0] = 255
		} else {
			// ECMAScript round-half-to-even (banker's rounding).
			b[0] = byte(math.RoundToEven(f))
		}
	case taInt8:
		b[0] = byte(int8(jsToInt32Float(f)))
	case taInt16:
		binary.LittleEndian.PutUint16(b, uint16(int16(jsToInt32Float(f))))
	case taUint16:
		binary.LittleEndian.PutUint16(b, uint16(jsToInt32Float(f)))
	case taInt32:
		binary.LittleEndian.PutUint32(b, uint32(jsToInt32Float(f)))
	case taUint32:
		binary.LittleEndian.PutUint32(b, uint32(jsToInt32Float(f)))
	case taFloat16:
		binary.LittleEndian.PutUint16(b, float64ToFloat16Bits(f))
	case taFloat32:
		binary.LittleEndian.PutUint32(b, math.Float32bits(float32(f)))
	case taFloat64:
		binary.LittleEndian.PutUint64(b, math.Float64bits(f))
	}
}

func jsToInt32Float(f float64) int32 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
		return 0
	}
	t := math.Trunc(f)
	r := math.Mod(t, 4294967296.0)
	if r < 0 {
		r += 4294967296.0
	}
	if r >= 2147483648.0 {
		return int32(r - 4294967296.0)
	}
	return int32(r)
}

func (vm *VM) viewBytesCopy(v value.Value) ([]byte, bool) {
	if vm.isArrayBuffer(v) {
		baOff := vm.arrayBufferDataOff(v.RefOffset())
		if baOff == arena.NullOffset {
			return nil, true
		}
		return vm.arena.ReadByteArray(baOff), true
	}
	if vm.isTypedArray(v) {
		kind, bufOff, byteOff, elemLen := vm.typedArrayInfo(v.RefOffset())
		spec := taSpecByKind(kind)
		raw := vm.arrayBufferSlice(bufOff)
		byteLen := uint64(elemLen) * uint64(spec.elemSize)
		if uint64(byteOff)+byteLen > uint64(len(raw)) {
			return nil, true
		}
		out := make([]byte, byteLen)
		copy(out, raw[uint64(byteOff):uint64(byteOff)+byteLen])
		return out, true
	}
	if vm.isDataView(v) {
		bufOff, byteOff, byteLen := vm.dataViewInfo(v.RefOffset())
		raw := vm.arrayBufferSlice(bufOff)
		if uint64(byteOff)+uint64(byteLen) > uint64(len(raw)) {
			return nil, true
		}
		out := make([]byte, byteLen)
		copy(out, raw[uint64(byteOff):uint64(byteOff)+uint64(byteLen)])
		return out, true
	}
	return nil, false
}

// ---- DataView helpers ----

func (vm *VM) newDataView(bufOff uint32, byteOff, byteLen uint32) (uint32, error) {
	return vm.newDataViewRaw(bufOff, byteOff, int32(byteLen))
}

func (vm *VM) newDataViewRaw(bufOff uint32, byteOff uint32, rawByteLen int32) (uint32, error) {
	uBuf := vm.pinOff(&bufOff)
	defer uBuf()

	objOff, err := vm.allocObject(vm.getWellKnown(wkDataViewProto))
	if err != nil {
		return arena.NullOffset, err
	}
	vm.arena.SetCellFlags(objOff, objFlagDataView)
	uObj := vm.pinOff(&objOff)
	defer uObj()

	if err := vm.objectSetName(objOff, slotViewBuf, value.ObjectRef(bufOff)); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(objOff, slotViewOff, value.Int32(int32(byteOff))); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(objOff, slotViewLen, value.Int32(rawByteLen)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) dataViewRecord(dvOff uint32) (bufOff, byteOff, byteLen uint32, oob bool) {
	if v, ok := vm.objectGetName(dvOff, slotViewBuf); ok && v.IsObject() {
		bufOff = v.RefOffset()
	}
	if v, ok := vm.objectGetName(dvOff, slotViewOff); ok {
		byteOff = uint32(v.AsInt32())
	}
	var rawLen int32
	if v, ok := vm.objectGetName(dvOff, slotViewLen); ok {
		rawLen = v.AsInt32()
	}
	if bufOff == arena.NullOffset || vm.isArrayBufferDetached(bufOff) {
		return bufOff, 0, 0, true
	}
	bufByteLen := vm.arrayBufferByteLength(bufOff)
	if rawLen == viewLenAuto {
		if byteOff > bufByteLen {
			return bufOff, 0, 0, true
		}
		return bufOff, byteOff, bufByteLen - byteOff, false
	}
	if rawLen < 0 || uint64(byteOff)+uint64(uint32(rawLen)) > uint64(bufByteLen) {
		return bufOff, 0, 0, true
	}
	return bufOff, byteOff, uint32(rawLen), false
}

func (vm *VM) dataViewInfo(dvOff uint32) (bufOff, byteOff, byteLen uint32) {
	bufOff, byteOff, byteLen, _ = vm.dataViewRecord(dvOff)
	return
}

func (vm *VM) dataViewRange(thisVal value.Value, args []value.Value, size uint32) ([]byte, bool, error) {
	if !vm.isDataView(thisVal) {
		return nil, false, vm.throwNewError("TypeError", "Method called on incompatible receiver (not a DataView)")
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()

	var idxArg value.Value = value.Undefined()
	if len(args) > 0 {
		idxArg = args[0]
	}
	var leArg value.Value = value.Undefined()
	if len(args) > 1 {
		leArg = args[1]
	}
	uLE := vm.pinVal(&leArg)
	defer uLE()

	relOff, err := vm.toIndex(idxArg)
	if err != nil {
		return nil, false, err
	}
	littleEndian := vm.isTruthy(leArg)

	bufOff, baseOff, viewLen, oob := vm.dataViewRecord(thisVal.RefOffset())
	if oob {
		return nil, false, vm.throwNewError("TypeError", "DataView is detached or out-of-bounds")
	}
	if relOff+uint64(size) > uint64(viewLen) {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	raw := vm.arrayBufferSlice(bufOff)
	pos := uint64(baseOff) + relOff
	if pos+uint64(size) > uint64(len(raw)) {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	return raw[pos : pos+uint64(size)], littleEndian, nil
}

func (vm *VM) dataViewSetRange(thisVal value.Value, args []value.Value, size uint32, isBigInt bool) ([]byte, float64, *big.Int, bool, error) {
	if !vm.isDataView(thisVal) {
		return nil, 0, nil, false, vm.throwNewError("TypeError", "Method called on incompatible receiver (not a DataView)")
	}
	if v, ok := vm.objectGetName(thisVal.RefOffset(), slotViewBuf); ok && v.IsObject() && vm.isArrayBufferImmutable(v.RefOffset()) {
		return nil, 0, nil, false, vm.throwNewError("TypeError", "Cannot modify a DataView backed by an immutable ArrayBuffer")
	}
	uThis := vm.pinVal(&thisVal)
	defer uThis()

	var idxArg, valArg, leArg value.Value = value.Undefined(), value.Undefined(), value.Undefined()
	if len(args) > 0 {
		idxArg = args[0]
	}
	if len(args) > 1 {
		valArg = args[1]
	}
	if len(args) > 2 {
		leArg = args[2]
	}
	uVal := vm.pinVal(&valArg)
	defer uVal()
	uLE := vm.pinVal(&leArg)
	defer uLE()

	relOff, err := vm.toIndex(idxArg)
	if err != nil {
		return nil, 0, nil, false, err
	}
	var valF float64
	var bi *big.Int
	if isBigInt {
		biVal, err := vm.toBigIntVal(valArg)
		if err != nil {
			return nil, 0, nil, false, err
		}
		bi = vm.valueToBigInt(biVal)
	} else {
		valF, err = vm.toNumberVal(valArg)
		if err != nil {
			return nil, 0, nil, false, err
		}
	}
	littleEndian := vm.isTruthy(leArg)

	bufOff, baseOff, viewLen, oob := vm.dataViewRecord(thisVal.RefOffset())
	if oob {
		return nil, 0, nil, false, vm.throwNewError("TypeError", "DataView is detached or out-of-bounds")
	}
	if relOff+uint64(size) > uint64(viewLen) {
		return nil, 0, nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	raw := vm.arrayBufferSlice(bufOff)
	pos := uint64(baseOff) + relOff
	if pos+uint64(size) > uint64(len(raw)) {
		return nil, 0, nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	return raw[pos : pos+uint64(size)], valF, bi, littleEndian, nil
}

// ---- Stdlib Bootstrap ----

func (vm *VM) initBinaryStdlib() error {
	if err := vm.initArrayBufferStdlib(); err != nil {
		return err
	}
	if err := vm.initTypedArrayStdlib(); err != nil {
		return err
	}
	if err := vm.initDataViewStdlib(); err != nil {
		return err
	}
	return vm.initTextCodecStdlib()
}

func (vm *VM) initArrayBufferStdlib() error {
	abp := vm.getWellKnown(wkArrayBufferProto)
	uABP := vm.pinOff(&abp)
	defer uABP()

	if err := vm.setGetter(abp, "byteLength", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get ArrayBuffer.prototype.byteLength called on incompatible receiver")
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Int32(0), nil
		}
		return value.NumberOrInt32(float64(vm.arrayBufferByteLength(thisVal.RefOffset()))), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(abp, "maxByteLength", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get ArrayBuffer.prototype.maxByteLength called on incompatible receiver")
		}
		return value.NumberOrInt32(float64(vm.arrayBufferMaxByteLength(thisVal.RefOffset()))), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(abp, "resizable", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get ArrayBuffer.prototype.resizable called on incompatible receiver")
		}
		return value.Bool(vm.isArrayBufferResizable(thisVal.RefOffset())), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(abp, "detached", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get ArrayBuffer.prototype.detached called on incompatible receiver")
		}
		return value.Bool(vm.isArrayBufferDetached(thisVal.RefOffset())), nil
	}); err != nil {
		return err
	}

	if err := vm.setGetter(abp, "immutable", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get ArrayBuffer.prototype.immutable called on incompatible receiver")
		}
		return value.Bool(vm.isArrayBufferImmutable(thisVal.RefOffset())), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "resize", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer.prototype.resize called on incompatible receiver")
		}
		if !vm.isArrayBufferResizable(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot resize a fixed-length ArrayBuffer")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()

		var newLenArg value.Value = value.Undefined()
		if len(args) > 0 {
			newLenArg = args[0]
		}
		newByteLen, err := vm.toIndex(newLenArg)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot resize a detached ArrayBuffer")
		}
		maxByteLen := vm.arrayBufferMaxByteLength(thisVal.RefOffset())
		if newByteLen > maxByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "New byte length exceeds maxByteLength")
		}
		if newByteLen > maxAllocByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
		}

		baOff, err := vm.allocZeroByteArray(uint32(newByteLen))
		if err != nil {
			return value.Undefined(), err
		}
		uBA := vm.pinOff(&baOff)
		defer uBA()

		src := vm.arrayBufferSlice(thisVal.RefOffset())
		dst := vm.arena.ByteArraySlice(baOff)
		copy(dst, src)

		if err := vm.objectSetName(thisVal.RefOffset(), slotBufData, value.InternalRef(baOff)); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "transfer", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayBufferCopyAndDetach(thisVal, args, true, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "transferToFixedLength", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayBufferCopyAndDetach(thisVal, args, false, false)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "transferToImmutable", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.arrayBufferCopyAndDetach(thisVal, args, false, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "sliceToImmutable", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer.prototype.sliceToImmutable called on incompatible receiver")
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot slice a detached ArrayBuffer")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var arg0, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uArg0 := vm.pinVal(&arg0)
		defer uArg0()
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()

		length := int64(vm.arrayBufferByteLength(thisVal.RefOffset()))
		start := int64(0)
		end := length
		if !arg0.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg0)
			if err != nil {
				return value.Undefined(), err
			}
			start = clampSliceIdx(f, length)
		}
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			end = clampSliceIdx(f, length)
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot slice a detached ArrayBuffer")
		}
		currentLen := int64(vm.arrayBufferByteLength(thisVal.RefOffset()))
		if currentLen < end {
			return value.Undefined(), vm.throwNewError("RangeError", "ArrayBuffer shrunk below resolved end")
		}
		newLen := end - start
		if newLen < 0 {
			newLen = 0
		}
		if uint64(newLen) > maxAllocByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
		}
		newBuf, err := vm.newImmutableArrayBuffer(uint32(newLen))
		if err != nil {
			return value.Undefined(), err
		}
		uNew := vm.pinOff(&newBuf)
		defer uNew()

		if newLen > 0 {
			src := vm.arrayBufferSlice(thisVal.RefOffset())
			dst := vm.arrayBufferSlice(newBuf)
			copy(dst[:newLen], src[start:start+newLen])
		}
		return value.ObjectRef(newBuf), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer.prototype.slice called on incompatible receiver")
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot slice a detached ArrayBuffer")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var arg0, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uArg0 := vm.pinVal(&arg0)
		defer uArg0()
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()

		length := int64(vm.arrayBufferByteLength(thisVal.RefOffset()))
		start := int64(0)
		end := length
		if !arg0.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg0)
			if err != nil {
				return value.Undefined(), err
			}
			start = clampSliceIdx(f, length)
		}
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			end = clampSliceIdx(f, length)
		}
		newLen := end - start
		if newLen < 0 {
			newLen = 0
		}

		defaultCtor := value.ObjectRef(vm.getWellKnown(wkArrayBufferCtor))
		ctorVal, isDefault, err := vm.speciesConstructor(thisVal, defaultCtor)
		if err != nil {
			return value.Undefined(), err
		}
		uCtor := vm.pinVal(&ctorVal)
		defer uCtor()

		var newVal value.Value
		if isDefault {
			if uint64(newLen) > maxAllocByteLen {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
			}
			newBuf, err := vm.newArrayBuffer(uint32(newLen))
			if err != nil {
				return value.Undefined(), err
			}
			newVal = value.ObjectRef(newBuf)
		} else {
			newVal, err = vm.constructValue(ctorVal, ctorVal, []value.Value{value.NumberOrInt32(float64(newLen))})
			if err != nil {
				return value.Undefined(), err
			}
		}
		uNew := vm.pinVal(&newVal)
		defer uNew()

		if !vm.isArrayBuffer(newVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer species constructor did not return an ArrayBuffer")
		}
		if vm.isArrayBufferDetached(newVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer species constructor returned a detached ArrayBuffer")
		}
		if vm.isArrayBufferImmutable(newVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer species constructor returned an immutable ArrayBuffer")
		}
		if newVal.RefOffset() == thisVal.RefOffset() {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer species constructor returned the same ArrayBuffer")
		}
		if int64(vm.arrayBufferByteLength(newVal.RefOffset())) < newLen {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer species constructor returned a buffer that is too small")
		}
		if vm.isArrayBufferDetached(thisVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot slice a detached ArrayBuffer")
		}
		src := vm.arrayBufferSlice(thisVal.RefOffset())
		dst := vm.arrayBufferSlice(newVal.RefOffset())
		currentLen := int64(len(src))
		if start < currentLen && newLen > 0 {
			copyLen := newLen
			if currentLen-start < copyLen {
				copyLen = currentLen - start
			}
			copy(dst[:copyLen], src[start:start+copyLen])
		}
		return newVal, nil
	}); err != nil {
		return err
	}

	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("ArrayBuffer")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(abp, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtorWithNewTarget("ArrayBuffer", 1, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor ArrayBuffer requires 'new'")
		}
		uNT := vm.pinVal(&newTarget)
		defer uNT()
		var lenArg value.Value = value.Undefined()
		if len(args) > 0 {
			lenArg = args[0]
		}
		var optArg value.Value = value.Undefined()
		if len(args) > 1 {
			optArg = args[1]
		}
		uOpt := vm.pinVal(&optArg)
		defer uOpt()

		byteLen, err := vm.toIndex(lenArg)
		if err != nil {
			return value.Undefined(), err
		}

		hasMax := false
		var maxByteLen uint64
		if optArg.IsObject() {
			maxAtom, err := vm.internString("maxByteLength")
			if err != nil {
				return value.Undefined(), err
			}
			maxVal, err := vm.getPropertyAtom(optArg, maxAtom)
			if err != nil {
				return value.Undefined(), err
			}
			if !maxVal.IsUndefined() {
				maxByteLen, err = vm.toIndex(maxVal)
				if err != nil {
					return value.Undefined(), err
				}
				hasMax = true
			}
		}

		if hasMax && byteLen > maxByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "ArrayBuffer maxByteLength is invalid")
		}

		protoOff, err := vm.getPrototypeFromNewTarget(newTarget, wkArrayBufferProto)
		if err != nil {
			return value.Undefined(), err
		}
		uProto := vm.pinOff(&protoOff)
		defer uProto()

		if hasMax && maxByteLen > maxAllocByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "ArrayBuffer maxByteLength is invalid")
		}
		if byteLen > maxAllocByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
		}
		var bufOff uint32
		if hasMax {
			bufOff, err = vm.newResizableArrayBuffer(uint32(byteLen), maxByteLen)
		} else {
			bufOff, err = vm.newArrayBuffer(uint32(byteLen))
		}
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetObjectProto(bufOff, protoOff)
		return value.ObjectRef(bufOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkArrayBufferCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkArrayBufferProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkArrayBufferProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(ctorOff); err != nil {
		return err
	}
	if err := vm.setMethodLen(ctorOff, "isView", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 {
			return value.Bool(false), nil
		}
		return value.Bool(vm.isTypedArray(args[0]) || vm.isDataView(args[0])), nil
	}); err != nil {
		return err
	}

	return vm.defineGlobal("ArrayBuffer", value.ObjectRef(ctorOff))
}

func clampSliceIdx(f float64, length int64) int64 {
	if math.IsNaN(f) {
		return 0
	}
	if math.IsInf(f, -1) {
		return 0
	}
	if math.IsInf(f, 1) {
		return length
	}
	t := math.Trunc(f)
	if t > float64(length) {
		return length
	}
	if t < -float64(length) {
		return 0
	}
	n := int64(t)
	if n < 0 {
		n = length + n
		if n < 0 {
			return 0
		}
		return n
	}
	if n > length {
		return length
	}
	return n
}

func (vm *VM) initTypedArrayStdlib() error {
	tap := vm.getWellKnown(wkTypedArrayProto)
	uTAP := vm.pinOff(&tap)
	defer uTAP()

	if err := vm.setGetter(tap, "buffer", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get %TypedArray%.prototype.buffer called on incompatible receiver")
		}
		_, bufOff, _, _ := vm.typedArrayInfo(thisVal.RefOffset())
		return value.ObjectRef(bufOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(tap, "byteLength", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get %TypedArray%.prototype.byteLength called on incompatible receiver")
		}
		kind, _, _, elemLen := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		return value.NumberOrInt32(float64(elemLen * spec.elemSize)), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(tap, "byteOffset", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get %TypedArray%.prototype.byteOffset called on incompatible receiver")
		}
		_, _, byteOff, _ := vm.typedArrayInfo(thisVal.RefOffset())
		return value.NumberOrInt32(float64(byteOff)), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(tap, "length", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get %TypedArray%.prototype.length called on incompatible receiver")
		}
		return value.Int32(vm.typedArrayLen(thisVal.RefOffset())), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "subarray", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.subarray called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var arg0, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uArg0 := vm.pinVal(&arg0)
		defer uArg0()
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()

		kind, _, rawByteOff, rawLen := vm.typedArrayRawInfo(thisVal.RefOffset())
		_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		srcLen := int64(elemLen)
		if oob {
			srcLen = 0
		}
		start := int64(0)
		if !arg0.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg0)
			if err != nil {
				return value.Undefined(), err
			}
			start = clampSliceIdx(f, srcLen)
		}
		newOff64 := uint64(rawByteOff) + uint64(start)*uint64(spec.elemSize)
		var speciesArgs []value.Value
		if rawLen == viewLenAuto && arg1.IsUndefined() {
			_, bufOff, _, _ := vm.typedArrayRawInfo(thisVal.RefOffset())
			speciesArgs = []value.Value{
				value.ObjectRef(bufOff),
				value.NumberOrInt32(float64(newOff64)),
			}
		} else {
			end := srcLen
			if !arg1.IsUndefined() {
				f, err := vm.toIntegerOrInfinity(arg1)
				if err != nil {
					return value.Undefined(), err
				}
				end = clampSliceIdx(f, srcLen)
			}
			newLen := end - start
			if newLen < 0 {
				newLen = 0
			}
			_, bufOff, _, _ := vm.typedArrayRawInfo(thisVal.RefOffset())
			speciesArgs = []value.Value{
				value.ObjectRef(bufOff),
				value.NumberOrInt32(float64(newOff64)),
				value.NumberOrInt32(float64(newLen)),
			}
		}
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, speciesArgs)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.slice"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var arg0, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uArg0 := vm.pinVal(&arg0)
		defer uArg0()
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()

		kind, _, _, elemLen := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		start := int64(0)
		end := int64(elemLen)
		if !arg0.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg0)
			if err != nil {
				return value.Undefined(), err
			}
			start = clampSliceIdx(f, int64(elemLen))
		}
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			end = clampSliceIdx(f, int64(elemLen))
		}
		count := end - start
		if count < 0 {
			count = 0
		}
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, []value.Value{value.NumberOrInt32(float64(count))})
		if err != nil {
			return value.Undefined(), err
		}
		if count > 0 {
			uOut := vm.pinOff(&outOff)
			defer uOut()
			_, curBufOff, curByteOff, curLen, curOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
			if curOOB {
				return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.slice called on detached or out-of-bounds TypedArray")
			}
			if int64(curLen)-start < count {
				count = int64(curLen) - start
			}
			if count <= 0 {
				return value.ObjectRef(outOff), nil
			}
			outKind, outBuf, outByteOff, _, outOOB := vm.typedArrayOutOfBounds(outOff)
			if outOOB {
				return value.Undefined(), vm.throwNewError("TypeError", "TypedArray species result is detached or out of bounds")
			}
			if outBuf != arena.NullOffset && vm.isArrayBufferImmutable(outBuf) {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot modify a TypedArray backed by an immutable ArrayBuffer")
			}
			if outKind == kind {
				byteCount := uint64(count) * uint64(spec.elemSize)
				src := vm.arrayBufferSlice(curBufOff)
				dst := vm.arrayBufferSlice(outBuf)
				srcOff := uint64(curByteOff) + uint64(start)*uint64(spec.elemSize)
				dstOff := uint64(outByteOff)
				if srcOff+byteCount <= uint64(len(src)) && dstOff+byteCount <= uint64(len(dst)) {
					if outBuf == curBufOff {
						// ES262 %TypedArray%.prototype.slice copies byte-by-byte forward when
						// species returns a view onto the same underlying buffer.
						for b := uint64(0); b < byteCount; b++ {
							dst[dstOff+b] = src[srcOff+b]
						}
					} else {
						copy(dst[dstOff:dstOff+byteCount], src[srcOff:srcOff+byteCount])
					}
				}
				return value.ObjectRef(outOff), nil
			}
			if isBigIntTypedArray(kind) != isBigIntTypedArray(outKind) {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types")
			}
			for i := uint32(0); i < uint32(count); i++ {
				v, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(start)+i)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.typedArraySetElem(outOff, i, v); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "set", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArrayForWrite(thisVal, "%TypedArray%.prototype.set"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		srcVal := args[0]
		uSrc := vm.pinVal(&srcVal)
		defer uSrc()

		dstKind, dstBufOff, dstByteOff, dstLen, dstOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		targetOffset := uint32(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 0) || f < 0 || f > float64(dstLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
			}
			targetOffset = uint32(f)
		}
		// Re-check destination in case offset coercion detached/resized it.
		dstKind, dstBufOff, dstByteOff, dstLen, dstOOB = vm.typedArrayOutOfBounds(thisVal.RefOffset())
		if dstOOB {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.set called on detached or out-of-bounds TypedArray")
		}
		if uint64(targetOffset) > uint64(dstLen) {
			return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
		}
		if vm.isTypedArray(srcVal) {
			srcKind, srcBufOff, srcByteOff, srcLen, srcOOB := vm.typedArrayOutOfBounds(srcVal.RefOffset())
			if srcOOB {
				return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.set source TypedArray is detached or out-of-bounds")
			}
			if uint64(targetOffset)+uint64(srcLen) > uint64(dstLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
			}
			if err := vm.chargeFuel(1 + uint64(srcLen)/16); err != nil {
				return value.Undefined(), err
			}
			if dstKind == srcKind {
				spec := taSpecByKind(dstKind)
				nBytes := uint64(srcLen) * uint64(spec.elemSize)
				srcRaw := vm.arrayBufferSlice(srcBufOff)
				dstRaw := vm.arrayBufferSlice(dstBufOff)
				dstOff := uint64(dstByteOff) + uint64(targetOffset)*uint64(spec.elemSize)
				srcOff := uint64(srcByteOff)
				if dstOff+nBytes > uint64(len(dstRaw)) || srcOff+nBytes > uint64(len(srcRaw)) {
					return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
				}
				copy(dstRaw[dstOff:dstOff+nBytes], srcRaw[srcOff:srcOff+nBytes])
				return value.Undefined(), nil
			}
			// Different TypedArray kinds: snapshot values first in case they share the same buffer.
			if isBigIntTypedArray(dstKind) != isBigIntTypedArray(srcKind) {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types")
			}
			vals := make([]value.Value, srcLen)
			savedPins := len(vm.pinnedVals)
			for i := uint32(0); i < srcLen; i++ {
				v, err := vm.typedArrayGetElem(srcVal.RefOffset(), i)
				if err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
				vals[i] = v
				vm.pinnedVals = append(vm.pinnedVals, &vals[i])
			}
			defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
			for i := uint32(0); i < srcLen; i++ {
				if err := vm.typedArraySetElem(thisVal.RefOffset(), targetOffset+i, vals[i]); err != nil {
					return value.Undefined(), err
				}
			}
			return value.Undefined(), nil
		}
		// Array / array-like source.
		srcObj, err := vm.toObject(srcVal)
		if err != nil {
			return value.Undefined(), err
		}
		uSrcObj := vm.pinVal(&srcObj)
		defer uSrcObj()
		lenVal, err := vm.getPropertyAtom(srcObj, vm.atoms.length)
		if err != nil {
			return value.Undefined(), err
		}
		srcLen64, err := vm.toLengthVal(lenVal)
		if err != nil {
			return value.Undefined(), err
		}
		if uint64(targetOffset)+uint64(srcLen64) > uint64(dstLen) {
			return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
		}
		srcLen := uint32(srcLen64)
		for i := uint32(0); i < srcLen; i++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, err := vm.getElem(srcObj, value.NumberOrInt32(float64(i)))
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.typedArraySetElem(thisVal.RefOffset(), targetOffset+i, el); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "fill", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArrayForWrite(thisVal, "%TypedArray%.prototype.fill"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var fillVal, arg1, arg2 value.Value = value.Undefined(), value.Undefined(), value.Undefined()
		if len(args) > 0 {
			fillVal = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		if len(args) > 2 {
			arg2 = args[2]
		}
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()
		uArg2 := vm.pinVal(&arg2)
		defer uArg2()

		kind, _, _, elemLenU := vm.typedArrayInfo(thisVal.RefOffset())
		elemLen := int64(elemLenU)
		if isBigIntTypedArray(kind) {
			var err error
			fillVal, err = vm.toBigIntVal(fillVal)
			if err != nil {
				return value.Undefined(), err
			}
		} else {
			f, err := vm.toNumberVal(fillVal)
			if err != nil {
				return value.Undefined(), err
			}
			fillVal = value.Number(f)
		}
		uFill := vm.pinVal(&fillVal)
		defer uFill()
		start := int64(0)
		end := elemLen
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			start = clampSliceIdx(f, elemLen)
		}
		if !arg2.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg2)
			if err != nil {
				return value.Undefined(), err
			}
			end = clampSliceIdx(f, elemLen)
		}
		_, _, _, curLenU, curOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		if curOOB {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.fill called on detached or out-of-bounds TypedArray")
		}
		if int64(curLenU) < end {
			end = int64(curLenU)
		}
		if end > start {
			if err := vm.chargeFuel(1 + uint64(end-start)/16); err != nil {
				return value.Undefined(), err
			}
			for i := start; i < end; i++ {
				if err := vm.typedArraySetElem(thisVal.RefOffset(), uint32(i), fillVal); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "forEach", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.forEach"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		var cbThis value.Value = value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCbThis := vm.pinVal(&cbThis)
		defer uCbThis()

		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			if _, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal}); err != nil {
				return value.Undefined(), err
			}
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "map", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.map"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		var cbThis value.Value = value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCbThis := vm.pinVal(&cbThis)
		defer uCbThis()

		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, []value.Value{value.NumberOrInt32(float64(n))})
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()

		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			mapped, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.typedArraySetElem(outOff, i, mapped); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "filter", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.filter"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		var cbThis value.Value = value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCbThis := vm.pinVal(&cbThis)
		defer uCbThis()

		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		keptOff, err := vm.allocArray(0)
		if err != nil {
			return value.Undefined(), err
		}
		uKept := vm.pinOff(&keptOff)
		defer uKept()
		var keptCount uint32
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			uEl := vm.pinVal(&el)
			keep, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				uEl()
				return value.Undefined(), err
			}
			if vm.isTruthy(keep) {
				if err := vm.arraySet(keptOff, keptCount, el); err != nil {
					uEl()
					return value.Undefined(), err
				}
				keptCount++
			}
			uEl()
		}
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, []value.Value{value.NumberOrInt32(float64(keptCount))})
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i := uint32(0); i < keptCount; i++ {
			v := vm.arena.ArrayGet(keptOff, i)
			if err := vm.typedArraySetElem(outOff, i, v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "reduce", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.reduce"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()

		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		var acc value.Value
		start := uint32(0)
		if len(args) >= 2 {
			acc = args[1]
		} else {
			if n == 0 {
				return value.Undefined(), vm.throwNewError("TypeError", "Reduce of empty typed array with no initial value")
			}
			var err error
			acc, err = vm.typedArrayGetElem(thisVal.RefOffset(), 0)
			if err != nil {
				return value.Undefined(), err
			}
			start = 1
		}
		uAcc := vm.pinVal(&acc)
		defer uAcc()

		for i := start; i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			acc, err = vm.callValue(cb, value.Undefined(), []value.Value{acc, el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
		}
		return acc, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "indexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.indexOf"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 {
			return value.Int32(-1), nil
		}
		var searchEl, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			searchEl = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uSearch := vm.pinVal(&searchEl)
		defer uSearch()
		from := int64(0)
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 1) {
				return value.Int32(-1), nil
			}
			if math.IsInf(f, -1) {
				from = 0
			} else if f >= 0 {
				if f >= float64(n) {
					return value.Int32(-1), nil
				}
				from = int64(f)
			} else {
				if f < -float64(n) {
					from = 0
				} else {
					from = n + int64(f)
					if from < 0 {
						from = 0
					}
				}
			}
		}
		for i := from; i < n; i++ {
			_, _, _, curLen, curOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
			if curOOB || i >= int64(curLen) {
				continue
			}
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, searchEl) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.includes"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 {
			return value.Bool(false), nil
		}
		var searchEl, arg1 value.Value = value.Undefined(), value.Undefined()
		if len(args) > 0 {
			searchEl = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		uSearch := vm.pinVal(&searchEl)
		defer uSearch()
		from := int64(0)
		if !arg1.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 1) {
				return value.Bool(false), nil
			}
			if math.IsInf(f, -1) {
				from = 0
			} else if f >= 0 {
				if f >= float64(n) {
					return value.Bool(false), nil
				}
				from = int64(f)
			} else {
				if f < -float64(n) {
					from = 0
				} else {
					from = n + int64(f)
					if from < 0 {
						from = 0
					}
				}
			}
		}
		for i := from; i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.sameValueZero(el, searchEl) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "join", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.join"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			var err error
			sep, err = vm.toStringVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		maxBytes := vm.maxGoAllocBytes()
		if n > 1 && len(sep) > 0 && uint64(n-1) > uint64(maxBytes)/uint64(len(sep)) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		var b strings.Builder
		_, _, _, curLen, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		for i := uint32(0); i < n; i++ {
			if i&15 == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			if i > 0 {
				if len(sep) > maxBytes-b.Len() {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				b.WriteString(sep)
			}
			if oob || i >= curLen {
				continue
			}
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			s := vm.toStringNoAlloc(el)
			if len(s) > maxBytes-b.Len() {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			b.WriteString(s)
		}
		off, err := vm.allocString(b.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if arrToStr, ok := vm.objectGetName(vm.arena.GetRoot(arena.RootArrayProto), "toString"); ok {
		toStrAtom, err := vm.internString("toString")
		if err != nil {
			return err
		}
		if err := vm.objectDefineProp(tap, toStrAtom, arrToStr, arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return err
		}
	}

	if err := vm.setMethodLen(tap, "toLocaleString", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.toLocaleString"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		maxBytes := vm.maxGoAllocBytes()
		if n > 1 && uint64(n-1) > uint64(maxBytes) {
			return value.Undefined(), libcm.ErrOutOfMemory
		}
		var b strings.Builder
		for i := uint32(0); i < n; i++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			if i > 0 {
				if 1 > maxBytes-b.Len() {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				b.WriteByte(',')
			}
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			// Resizing or detaching during an earlier callback can make a
			// later element undefined; the captured iteration length remains.
			if el.IsUndefined() || el.IsNull() {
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
			res, err := vm.callValue(m, el, args)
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
			b.WriteString(s)
		}
		off, err := vm.allocString(b.String())
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.at"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		var idx int64
		if len(args) > 0 && !args[0].IsUndefined() {
			f, err := vm.toIntegerOrInfinity(args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, 1) || f >= float64(n) {
				return value.Undefined(), nil
			}
			if math.IsInf(f, -1) || f < -float64(n) {
				return value.Undefined(), nil
			}
			idx = int64(f)
		}
		if idx < 0 {
			idx += n
		}
		if idx < 0 || idx >= n {
			return value.Undefined(), nil
		}
		return vm.typedArrayGetElem(thisVal.RefOffset(), uint32(idx))
	}); err != nil {
		return err
	}

	taFindHelper := func(vm *VM, thisVal value.Value, args []value.Value, name string, reverse, returnIdx bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype."+name); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCt := vm.pinVal(&cbThis)
		defer uCt()

		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		for step := int64(0); step < n; step++ {
			i := step
			if reverse {
				i = n - 1 - step
			}
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			uEl := vm.pinVal(&el)
			res, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				uEl()
				return value.Undefined(), err
			}
			if vm.isTruthy(res) {
				uEl()
				if returnIdx {
					return value.Int32(int32(i)), nil
				}
				return el, nil
			}
			uEl()
		}
		if returnIdx {
			return value.Int32(-1), nil
		}
		return value.Undefined(), nil
	}

	if err := vm.setMethodLen(tap, "find", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return taFindHelper(vm, thisVal, args, "find", false, false)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(tap, "findIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return taFindHelper(vm, thisVal, args, "findIndex", false, true)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(tap, "findLast", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return taFindHelper(vm, thisVal, args, "findLast", true, false)
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(tap, "findLastIndex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		return taFindHelper(vm, thisVal, args, "findLastIndex", true, true)
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "some", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.some"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			res, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(res) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "every", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.every"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()
		cbThis := value.Undefined()
		if len(args) > 1 {
			cbThis = args[1]
		}
		uCt := vm.pinVal(&cbThis)
		defer uCt()
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			res, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
			if !vm.isTruthy(res) {
				return value.Bool(false), nil
			}
		}
		return value.Bool(true), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "reduceRight", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.reduceRight"); err != nil {
			return value.Undefined(), err
		}
		if len(args) == 0 || !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "callback is not a function")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		cb := args[0]
		uCb := vm.pinVal(&cb)
		defer uCb()

		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		var acc value.Value
		start := n - 1
		if len(args) >= 2 {
			acc = args[1]
		} else {
			if n == 0 {
				return value.Undefined(), vm.throwNewError("TypeError", "Reduce of empty typed array with no initial value")
			}
			var err error
			acc, err = vm.typedArrayGetElem(thisVal.RefOffset(), uint32(n-1))
			if err != nil {
				return value.Undefined(), err
			}
			start = n - 2
		}
		uAcc := vm.pinVal(&acc)
		defer uAcc()

		for i := start; i >= 0; i-- {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			acc, err = vm.callValue(cb, value.Undefined(), []value.Value{acc, el, value.Int32(int32(i)), thisVal})
			if err != nil {
				return value.Undefined(), err
			}
		}
		return acc, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "lastIndexOf", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.lastIndexOf"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 {
			return value.Int32(-1), nil
		}
		var searchEl value.Value = value.Undefined()
		if len(args) > 0 {
			searchEl = args[0]
		}
		uSearch := vm.pinVal(&searchEl)
		defer uSearch()
		from := n - 1
		if len(args) > 1 {
			f, err := vm.toIntegerOrInfinity(args[1])
			if err != nil {
				return value.Undefined(), err
			}
			if math.IsInf(f, -1) {
				return value.Int32(-1), nil
			}
			if !math.IsInf(f, 1) {
				if f >= 0 {
					if f < float64(n-1) {
						from = int64(f)
					}
				} else {
					if f < -float64(n) {
						return value.Int32(-1), nil
					}
					from = n + int64(f)
				}
			}
		}
		for i := from; i >= 0; i-- {
			_, _, _, curLen, curOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
			if curOOB || i >= int64(curLen) {
				continue
			}
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, searchEl) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "reverse", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArrayForWrite(thisVal, "%TypedArray%.prototype.reverse"); err != nil {
			return value.Undefined(), err
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		for i := uint32(0); i < n/2; i++ {
			j := n - 1 - i
			a, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			uA := vm.pinVal(&a)
			b, err := vm.typedArrayGetElem(thisVal.RefOffset(), j)
			if err != nil {
				uA()
				return value.Undefined(), err
			}
			uB := vm.pinVal(&b)
			err = vm.typedArraySetElem(thisVal.RefOffset(), i, b)
			if err == nil {
				err = vm.typedArraySetElem(thisVal.RefOffset(), j, a)
			}
			uB()
			uA()
			if err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "toReversed", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.toReversed"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		newBuf, err := vm.newArrayBuffer(n * spec.elemSize)
		if err != nil {
			return value.Undefined(), err
		}
		outOff, err := vm.newTypedArrayView(kind, newBuf, 0, n)
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i := uint32(0); i < n; i++ {
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), n-1-i)
			if err != nil {
				return value.Undefined(), err
			}
			if err := vm.typedArraySetElem(outOff, i, v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	sortTypedArrayCustom := func(vm *VM, vals []value.Value, cmp value.Value) ([]int, error) {
		uCmp := vm.pinVal(&cmp)
		defer uCmp()
		n := len(vals)
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		if n <= 1 {
			return order, vm.chargeFuel(1)
		}
		var sortErr error
		less := func(idxA, idxB int) bool {
			if sortErr != nil {
				return false
			}
			if err := vm.chargeFuel(1); err != nil {
				sortErr = err
				return false
			}
			r, err := vm.callValue(cmp, value.Undefined(), []value.Value{vals[idxA], vals[idxB]})
			if err != nil {
				sortErr = err
				return false
			}
			uR := vm.pinVal(&r)
			f, err := vm.toNumberVal(r)
			uR()
			if err != nil {
				sortErr = err
				return false
			}
			if math.IsNaN(f) {
				return false
			}
			return f < 0
		}
		// Index-based stable merge sort: vals stays pinned in-place while indices move in tmp.
		tmp := make([]int, n)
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
				if less(s[r], s[l]) {
					tmp[k] = s[r]
					r++
				} else {
					tmp[k] = s[l]
					l++
				}
				k++
				if sortErr != nil {
					return
				}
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
		return order, sortErr
	}

	if err := vm.setMethodLen(tap, "sort", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) > 0 && !args[0].IsUndefined() && !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
		}
		if _, err := vm.validateTypedArrayForWrite(thisVal, "%TypedArray%.prototype.sort"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var cmp value.Value = value.Undefined()
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			cmp = args[0]
		}
		kind, bufOff, byteOff, n := vm.typedArrayInfo(thisVal.RefOffset())
		if !hasCmp {
			spec := taSpecByKind(kind)
			byteLen := uint64(n) * uint64(spec.elemSize)
			raw := vm.arrayBufferSlice(bufOff)[byteOff : uint64(byteOff)+byteLen]
			if err := sortTypedArrayBytesInPlace(vm, raw, kind, n); err != nil {
				return value.Undefined(), err
			}
			return thisVal, nil
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 32); err != nil {
			return value.Undefined(), err
		}
		vals := make([]value.Value, n)
		savedPins := len(vm.pinnedVals)
		for i := uint32(0); i < n; i++ {
			if (i & 31) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
			}
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			vals[i] = v
			vm.pinnedVals = append(vm.pinnedVals, &vals[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		order, err := sortTypedArrayCustom(vm, vals, cmp)
		if err != nil {
			return value.Undefined(), err
		}
		for i, srcIdx := range order {
			if (i & 31) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.typedArraySetElem(thisVal.RefOffset(), uint32(i), vals[srcIdx]); err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "toSorted", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) > 0 && !args[0].IsUndefined() && !vm.isCallable(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
		}
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.toSorted"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var cmp value.Value = value.Undefined()
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			cmp = args[0]
		}
		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		if !hasCmp {
			newBuf, err := vm.newArrayBuffer(n * spec.elemSize)
			if err != nil {
				return value.Undefined(), err
			}
			uNewBuf := vm.pinOff(&newBuf)
			outOff, err := vm.newTypedArrayView(kind, newBuf, 0, n)
			uNewBuf()
			if err != nil {
				return value.Undefined(), err
			}
			_, srcBuf, srcByteOff, srcN := vm.typedArrayInfo(thisVal.RefOffset())
			_, dstBuf, dstByteOff, _ := vm.typedArrayInfo(outOff)
			byteLen := uint64(srcN) * uint64(spec.elemSize)
			if err := vm.chargeFuel(1 + byteLen/32); err != nil {
				return value.Undefined(), err
			}
			srcRaw := vm.arrayBufferSlice(srcBuf)[srcByteOff : uint64(srcByteOff)+byteLen]
			dstRaw := vm.arrayBufferSlice(dstBuf)[dstByteOff : uint64(dstByteOff)+byteLen]
			copy(dstRaw, srcRaw)
			if err := sortTypedArrayBytesInPlace(vm, dstRaw, kind, srcN); err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(outOff), nil
		}
		if err := vm.checkArrayAllocLimit(uint64(n), 32); err != nil {
			return value.Undefined(), err
		}
		vals := make([]value.Value, n)
		savedPins := len(vm.pinnedVals)
		for i := uint32(0); i < n; i++ {
			if (i & 31) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
			}
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			vals[i] = v
			vm.pinnedVals = append(vm.pinnedVals, &vals[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		order, err := sortTypedArrayCustom(vm, vals, cmp)
		if err != nil {
			return value.Undefined(), err
		}
		newBuf, err := vm.newArrayBuffer(n * spec.elemSize)
		if err != nil {
			return value.Undefined(), err
		}
		uNewBuf := vm.pinOff(&newBuf)
		outOff, err := vm.newTypedArrayView(kind, newBuf, 0, n)
		uNewBuf()
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i, srcIdx := range order {
			if (i & 31) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.typedArraySetElem(outOff, uint32(i), vals[srcIdx]); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "with", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.with"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		argVal := value.Undefined()
		if len(args) > 1 {
			argVal = args[1]
		}
		uArg := vm.pinVal(&argVal)
		defer uArg()
		idxF := float64(0)
		if len(args) > 0 {
			var err error
			idxF, err = vm.toNumberVal(args[0])
			if err != nil {
				return value.Undefined(), err
			}
		}
		if math.IsNaN(idxF) {
			idxF = 0
		} else {
			idxF = math.Trunc(idxF)
		}
		if idxF < 0 {
			idxF += float64(n)
		}
		var replaceVal value.Value
		if isBigIntTypedArray(kind) {
			var err error
			replaceVal, err = vm.toBigIntVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
		} else {
			f, err := vm.toNumberVal(argVal)
			if err != nil {
				return value.Undefined(), err
			}
			replaceVal = value.Number(f)
		}
		uReplace := vm.pinVal(&replaceVal)
		defer uReplace()
		_, _, _, currentLen, oob := vm.typedArrayOutOfBounds(thisVal.RefOffset())
		if oob || idxF < 0 || idxF >= float64(currentLen) {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid index")
		}
		idx := uint32(idxF)
		spec := taSpecByKind(kind)
		newBuf, err := vm.newArrayBuffer(n * spec.elemSize)
		if err != nil {
			return value.Undefined(), err
		}
		uNewBuf := vm.pinOff(&newBuf)
		outOff, err := vm.newTypedArrayView(kind, newBuf, 0, n)
		uNewBuf()
		if err != nil {
			return value.Undefined(), err
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i := uint32(0); i < n; i++ {
			if (i & 31) == 0 {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
			}
			if i == idx {
				if err := vm.typedArraySetElem(outOff, i, replaceVal); err != nil {
					return value.Undefined(), err
				}
			} else {
				v, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
				if err != nil {
					return value.Undefined(), err
				}
				if err := vm.typedArraySetElem(outOff, i, v); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "copyWithin", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArrayForWrite(thisVal, "%TypedArray%.prototype.copyWithin"); err != nil {
			return value.Undefined(), err
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var arg0, arg1, arg2 value.Value = value.Undefined(), value.Undefined(), value.Undefined()
		if len(args) > 0 {
			arg0 = args[0]
		}
		if len(args) > 1 {
			arg1 = args[1]
		}
		if len(args) > 2 {
			arg2 = args[2]
		}
		uArg0 := vm.pinVal(&arg0)
		defer uArg0()
		uArg1 := vm.pinVal(&arg1)
		defer uArg1()
		uArg2 := vm.pinVal(&arg2)
		defer uArg2()

		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		var targetF, startF float64
		if !arg0.IsUndefined() {
			var err error
			targetF, err = vm.toIntegerOrInfinity(arg0)
			if err != nil {
				return value.Undefined(), err
			}
		}
		if !arg1.IsUndefined() {
			var err error
			startF, err = vm.toIntegerOrInfinity(arg1)
			if err != nil {
				return value.Undefined(), err
			}
		}
		to := clampSliceIdx(targetF, n)
		from := clampSliceIdx(startF, n)
		final := n
		if !arg2.IsUndefined() {
			f, err := vm.toIntegerOrInfinity(arg2)
			if err != nil {
				return value.Undefined(), err
			}
			final = clampSliceIdx(f, n)
		}
		count := final - from
		if n-to < count {
			count = n - to
		}
		if count > 0 {
			kind, bufOff, byteOff, curLen, curOOB := vm.typedArrayOutOfBounds(thisVal.RefOffset())
			if curOOB {
				return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.copyWithin called on detached or out-of-bounds TypedArray")
			}
			if int64(curLen)-from < count {
				count = int64(curLen) - from
			}
			if int64(curLen)-to < count {
				count = int64(curLen) - to
			}
			if count > 0 {
				spec := taSpecByKind(kind)
				raw := vm.arrayBufferSlice(bufOff)
				elemSize := uint64(spec.elemSize)
				byteCount := uint64(count) * elemSize
				srcOff := uint64(byteOff) + uint64(from)*elemSize
				dstOff := uint64(byteOff) + uint64(to)*elemSize
				if srcOff+byteCount <= uint64(len(raw)) && dstOff+byteCount <= uint64(len(raw)) {
					copy(raw[dstOff:dstOff+byteCount], raw[srcOff:srcOff+byteCount])
				}
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "keys", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.keys"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindTypedArrayKeys, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(tap, "entries", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.entries"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindTypedArrayEntries, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}

	// values & [Symbol.iterator] on %TypedArray%.prototype
	valuesFnOff, err := vm.registerNative("values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if _, err := vm.validateTypedArray(thisVal, "%TypedArray%.prototype.values"); err != nil {
			return value.Undefined(), err
		}
		return vm.newIteratorObject(iterKindTypedArray, thisVal, 0, value.Undefined())
	})
	if err != nil {
		return err
	}
	uValsFn := vm.pinOff(&valuesFnOff)
	valuesAtom, err := vm.internString("values")
	if err != nil {
		uValsFn()
		return err
	}
	if err := vm.objectDefineProp(tap, valuesAtom, value.ObjectRef(valuesFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		uValsFn()
		return err
	}
	iterSym := vm.getWellKnown(wkSymIterator)
	if iterSym != arena.NullOffset {
		uIterSym := vm.pinOff(&iterSym)
		err = vm.objectDefineProp(tap, iterSym, value.ObjectRef(valuesFnOff), arena.PropFlagWritable|arena.PropFlagConfigurable)
		uIterSym()
		if err != nil {
			uValsFn()
			return err
		}
	}
	uValsFn()

	// [Symbol.toStringTag] getter on %TypedArray%.prototype
	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		uTagSym := vm.pinOff(&tagSym)
		getOff, err := vm.registerNative("get [Symbol.toStringTag]", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
			if !vm.isTypedArray(thisVal) {
				return value.Undefined(), nil
			}
			kind, _, _, _ := vm.typedArrayInfo(thisVal.RefOffset())
			sOff, err := vm.allocString(taSpecByKind(kind).name)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(sOff), nil
		})
		if err != nil {
			uTagSym()
			return err
		}
		uGet := vm.pinOff(&getOff)
		accOff, err := vm.allocAccessor(getOff, arena.NullOffset)
		uGet()
		if err != nil {
			uTagSym()
			return err
		}
		err = vm.objectDefineProp(tap, tagSym, value.InternalRef(accOff), arena.PropFlagAccessor|arena.PropFlagConfigurable)
		uTagSym()
		if err != nil {
			return err
		}
	}

	// Shared %TypedArray% intrinsic constructor (ES262 23.2.1).
	taCtorOff, err := vm.registerNativeCtor("TypedArray", 0, func(vm *VM, thisVal value.Value, _ []value.Value, isNew bool) (value.Value, error) {
		return value.Undefined(), vm.throwNewError("TypeError", "Abstract class TypedArray not directly constructable")
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkTypedArrayCtor, taCtorOff)
	uTACtor := vm.pinOff(&taCtorOff)
	defer uTACtor()
	if err := vm.objectDefineProp(taCtorOff, vm.atoms.prototype, value.ObjectRef(tap), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(tap, vm.atoms.constructor, value.ObjectRef(taCtorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	if err := vm.defineSpeciesGetter(taCtorOff); err != nil {
		return err
	}
	if err := vm.setMethodLen(taCtorOff, "from", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isConstructor(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.from requires a constructor 'this'")
		}
		if len(args) == 0 || args[0].IsNull() || args[0].IsUndefined() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		src := args[0]
		uSrc := vm.pinVal(&src)
		defer uSrc()
		var mapFn, thisArg value.Value = value.Undefined(), value.Undefined()
		hasMap := len(args) > 1 && !args[1].IsUndefined()
		if hasMap {
			if !vm.isCallable(args[1]) {
				return value.Undefined(), vm.throwNewError("TypeError", "mapFn is not a function")
			}
			mapFn = args[1]
		}
		if len(args) > 2 {
			thisArg = args[2]
		}
		uMap := vm.pinVal(&mapFn)
		defer uMap()
		uArg := vm.pinVal(&thisArg)
		defer uArg()

		var elemsArr uint32
		var nElems uint32
		var isIter bool
		var srcObj value.Value
		var err error

		var iterMethod value.Value = value.Undefined()
		if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
			iterMethod, err = vm.getPropertyAtom(src, symIter)
			if err != nil {
				return value.Undefined(), err
			}
		}
		if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
			isIter = true
			if !vm.isCallable(iterMethod) {
				return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
			}
			uIM := vm.pinVal(&iterMethod)
			defer uIM()
			elemsArr, err = vm.allocArray(4)
			if err != nil {
				return value.Undefined(), err
			}
			uEA := vm.pinOff(&elemsArr)
			defer uEA()
			iterObj, err := vm.callValue(iterMethod, src, nil)
			if err != nil {
				return value.Undefined(), err
			}
			if !iterObj.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
			}
			uIt := vm.pinVal(&iterObj)
			nextFn, err := vm.getIteratorDirect(iterObj)
			if err != nil {
				uIt()
				return value.Undefined(), err
			}
			uNF := vm.pinVal(&nextFn)
			for {
				if err := vm.chargeFuel(1); err != nil {
					uNF()
					uIt()
					return value.Undefined(), err
				}
				v, done, err := vm.iterStepWithNext(iterObj, nextFn)
				if err != nil {
					uNF()
					uIt()
					return value.Undefined(), err
				}
				if done {
					break
				}
				if _, err := vm.arrayPush(elemsArr, v); err != nil {
					uNF()
					uIt()
					return value.Undefined(), err
				}
			}
			uNF()
			uIt()
			nElems = vm.arena.ArrayLen(elemsArr)
		} else {
			srcObj, err = vm.toObject(src)
			if err != nil {
				return value.Undefined(), err
			}
			uSrcObj := vm.pinVal(&srcObj)
			defer uSrcObj()
			lenVal, err := vm.getPropertyAtom(srcObj, vm.atoms.length)
			if err != nil {
				return value.Undefined(), err
			}
			lf, err := vm.toLengthVal(lenVal)
			if err != nil {
				return value.Undefined(), err
			}
			if lf > int64(math.MaxInt32) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
			}
			nElems = uint32(lf)
		}

		outObj, err := vm.constructValue(thisVal, thisVal, []value.Value{value.NumberOrInt32(float64(nElems))})
		if err != nil {
			return value.Undefined(), err
		}
		outOff, err := vm.validateTypedArrayForWrite(outObj, "%TypedArray%.from")
		if err != nil {
			return value.Undefined(), err
		}
		_, _, _, outLen, _ := vm.typedArrayOutOfBounds(outOff)
		if outLen < nElems {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.from constructor returned too small TypedArray")
		}
		uOut := vm.pinVal(&outObj)
		defer uOut()
		for i := uint32(0); i < nElems; i++ {
			var val value.Value
			if isIter {
				val = vm.arena.ArrayGet(elemsArr, i)
			} else {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), err
				}
				val, err = vm.getElem(srcObj, value.NumberOrInt32(float64(i)))
				if err != nil {
					return value.Undefined(), err
				}
			}
			if hasMap {
				val, err = vm.callValue(mapFn, thisArg, []value.Value{val, value.Int32(int32(i))})
				if err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.typedArraySetElem(outObj.RefOffset(), i, val); err != nil {
				return value.Undefined(), err
			}
		}
		return outObj, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(taCtorOff, "of", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isConstructor(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.of requires a constructor 'this'")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		savedPins := len(vm.pinnedVals)
		for i := range args {
			vm.pinnedVals = append(vm.pinnedVals, &args[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		outObj, err := vm.constructValue(thisVal, thisVal, []value.Value{value.Int32(int32(len(args)))})
		if err != nil {
			return value.Undefined(), err
		}
		outOff, err := vm.validateTypedArrayForWrite(outObj, "%TypedArray%.of")
		if err != nil {
			return value.Undefined(), err
		}
		_, _, _, outLen, _ := vm.typedArrayOutOfBounds(outOff)
		if outLen < uint32(len(args)) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.of constructor returned too small TypedArray")
		}
		uOut := vm.pinVal(&outObj)
		defer uOut()
		for i, a := range args {
			if err := vm.typedArraySetElem(outObj.RefOffset(), uint32(i), a); err != nil {
				return value.Undefined(), err
			}
		}
		return outObj, nil
	}); err != nil {
		return err
	}

	// Register each concrete TypedArray constructor.
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	uG := vm.pinOff(&g)
	defer uG()
	bpeAtom, err := vm.internString("BYTES_PER_ELEMENT")
	if err != nil {
		return err
	}
	uBPE := vm.pinOff(&bpeAtom)
	defer uBPE()
	for _, spec := range typedArraySpecs {
		spec := spec
		protoOff := vm.getWellKnown(spec.wkProto)
		if err := vm.objectDefineProp(protoOff, bpeAtom, value.Int32(int32(spec.elemSize)), arena.PropFlagLive); err != nil {
			return err
		}
		ctorOff, err := vm.registerNativeCtor(spec.name, 3, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
			if !isNew {
				return value.Undefined(), vm.throwNewError("TypeError", "Constructor "+spec.name+" requires 'new'")
			}
			return vm.constructTypedArray(spec, args)
		})
		if err != nil {
			return err
		}
		vm.arena.SetObjectProto(ctorOff, taCtorOff)
		uCtor := vm.pinOff(&ctorOff)
		if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(spec.wkProto)), arena.PropFlagLive); err != nil {
			uCtor()
			return err
		}
		if err := vm.objectDefineProp(vm.getWellKnown(spec.wkProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			uCtor()
			return err
		}
		if err := vm.objectDefineProp(ctorOff, bpeAtom, value.Int32(int32(spec.elemSize)), arena.PropFlagLive); err != nil {
			uCtor()
			return err
		}
		if err := vm.defineGlobal(spec.name, value.ObjectRef(ctorOff)); err != nil {
			uCtor()
			return err
		}
		if spec.kind == taUint8 {
			if err := vm.initUint8ArrayBase64Hex(ctorOff, vm.getWellKnown(spec.wkProto)); err != nil {
				uCtor()
				return err
			}
		}
		uCtor()
	}
	return nil
}

const (
	b64StdAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	b64URLAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	hexDigits      = "0123456789abcdef"
)

func isBase64ASCIIWS(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

func decodeBase64Char(c byte, url bool) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case !url && c == '+':
		return 62
	case !url && c == '/':
		return 63
	case url && c == '-':
		return 62
	case url && c == '_':
		return 63
	default:
		return -1
	}
}

func decodeHexChar(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}

// decodeBase64JS implements TC39 FromBase64(string, alphabet, lastChunkHandling [, maxLength]).
// When maxLen < 0, there is no output cap.
func decodeBase64JS(s string, url bool, lastChunkMode string, maxLen int) (int, []byte, string) {
	if maxLen == 0 {
		return 0, nil, ""
	}
	n := len(s)
	capHint := (n * 3) / 4
	if maxLen >= 0 && capHint > maxLen {
		capHint = maxLen
	}
	out := make([]byte, 0, capHint)
	var chunk [4]byte
	chunkLen := 0
	read := 0
	i := 0
	for i < n {
		for i < n && isBase64ASCIIWS(s[i]) {
			i++
		}
		if i >= n {
			break
		}
		c := s[i]
		i++
		if c == '=' {
			if chunkLen < 2 {
				return read, out, "Invalid base64 padding"
			}
			for i < n && isBase64ASCIIWS(s[i]) {
				i++
			}
			if chunkLen == 2 {
				if i >= n {
					if lastChunkMode == "stop-before-partial" {
						return read, out, ""
					}
					return read, out, "Incomplete base64 padding"
				}
				if s[i] != '=' {
					return read, out, "Invalid base64 padding"
				}
				i++
				for i < n && isBase64ASCIIWS(s[i]) {
					i++
				}
			}
			if i < n {
				return read, out, "Extra characters after base64 padding"
			}
			needed := 1
			if chunkLen == 3 {
				needed = 2
			}
			if lastChunkMode == "strict" {
				if chunkLen == 2 && (chunk[1]&0x0F) != 0 {
					return read, out, "Non-zero base64 padding bits"
				}
				if chunkLen == 3 && (chunk[2]&0x03) != 0 {
					return read, out, "Non-zero base64 padding bits"
				}
			}
			if maxLen >= 0 && len(out)+needed > maxLen {
				return read, out, ""
			}
			out = append(out, (chunk[0]<<2)|(chunk[1]>>4))
			if chunkLen == 3 {
				out = append(out, (chunk[1]<<4)|(chunk[2]>>2))
			}
			return n, out, ""
		}
		v := decodeBase64Char(c, url)
		if v < 0 {
			return read, out, "Invalid character in base64 string"
		}
		chunk[chunkLen] = byte(v)
		chunkLen++
		if chunkLen == 4 {
			if maxLen >= 0 && len(out)+3 > maxLen {
				return read, out, ""
			}
			out = append(out,
				(chunk[0]<<2)|(chunk[1]>>4),
				(chunk[1]<<4)|(chunk[2]>>2),
				(chunk[2]<<6)|chunk[3],
			)
			chunkLen = 0
			read = i
			if maxLen >= 0 && len(out) == maxLen {
				return read, out, ""
			}
		}
	}
	if chunkLen == 0 {
		return n, out, ""
	}
	if lastChunkMode == "stop-before-partial" {
		return read, out, ""
	}
	if chunkLen == 1 {
		return read, out, "Incomplete base64 chunk"
	}
	if lastChunkMode == "strict" {
		return read, out, "Missing base64 padding"
	}
	needed := 1
	if chunkLen == 3 {
		needed = 2
	}
	if maxLen >= 0 && len(out)+needed > maxLen {
		return read, out, ""
	}
	out = append(out, (chunk[0]<<2)|(chunk[1]>>4))
	if chunkLen == 3 {
		out = append(out, (chunk[1]<<4)|(chunk[2]>>2))
	}
	return n, out, ""
}

func decodeHexJS(s string, maxLen int) (int, []byte, string) {
	n := len(s)
	if n%2 != 0 {
		return 0, nil, "Hex string must have even length"
	}
	if maxLen == 0 {
		return 0, nil, ""
	}
	capHint := n / 2
	if maxLen >= 0 && capHint > maxLen {
		capHint = maxLen
	}
	out := make([]byte, 0, capHint)
	read := 0
	for i := 0; i < n; i += 2 {
		if maxLen >= 0 && len(out) >= maxLen {
			return read, out, ""
		}
		hi := decodeHexChar(s[i])
		lo := decodeHexChar(s[i+1])
		if hi < 0 || lo < 0 {
			return read, out, "Invalid character in hex string"
		}
		out = append(out, byte((hi<<4)|lo))
		read = i + 2
	}
	return read, out, ""
}

func encodeBase64JS(b []byte, url bool, omitPadding bool) string {
	alpha := b64StdAlphabet
	if url {
		alpha = b64URLAlphabet
	}
	n := len(b)
	if n == 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(((n + 2) / 3) * 4)
	i := 0
	for i+2 < n {
		v := (uint32(b[i]) << 16) | (uint32(b[i+1]) << 8) | uint32(b[i+2])
		sb.WriteByte(alpha[(v>>18)&0x3F])
		sb.WriteByte(alpha[(v>>12)&0x3F])
		sb.WriteByte(alpha[(v>>6)&0x3F])
		sb.WriteByte(alpha[v&0x3F])
		i += 3
	}
	rem := n - i
	if rem == 1 {
		v := uint32(b[i])
		sb.WriteByte(alpha[(v>>2)&0x3F])
		sb.WriteByte(alpha[(v<<4)&0x3F])
		if !omitPadding {
			sb.WriteString("==")
		}
	} else if rem == 2 {
		v := (uint32(b[i]) << 8) | uint32(b[i+1])
		sb.WriteByte(alpha[(v>>10)&0x3F])
		sb.WriteByte(alpha[(v>>4)&0x3F])
		sb.WriteByte(alpha[(v<<2)&0x3F])
		if !omitPadding {
			sb.WriteByte('=')
		}
	}
	return sb.String()
}

func encodeHexJS(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	buf := make([]byte, len(b)*2)
	for i, c := range b {
		buf[i*2] = hexDigits[c>>4]
		buf[i*2+1] = hexDigits[c&0x0F]
	}
	return string(buf)
}

func (vm *VM) parseBase64Options(args []value.Value, argIdx int, withOmitPadding bool) (url bool, lastChunkMode string, omitPadding bool, err error) {
	lastChunkMode = "loose"
	if len(args) <= argIdx || args[argIdx].IsUndefined() {
		return false, lastChunkMode, false, nil
	}
	opts := args[argIdx]
	if !opts.IsObject() {
		return false, lastChunkMode, false, vm.throwNewError("TypeError", "Options must be an object")
	}
	uOpts := vm.pinVal(&opts)
	defer uOpts()

	alphaVal, err := vm.getProp(opts, "alphabet")
	if err != nil {
		return false, lastChunkMode, false, err
	}
	if !alphaVal.IsUndefined() {
		if !alphaVal.IsString() {
			return false, lastChunkMode, false, vm.throwNewError("TypeError", "Invalid base64 alphabet")
		}
		switch vm.arena.ReadString(alphaVal.RefOffset()) {
		case "base64":
			url = false
		case "base64url":
			url = true
		default:
			return false, lastChunkMode, false, vm.throwNewError("TypeError", "Invalid base64 alphabet")
		}
	}

	if withOmitPadding {
		omitVal, err := vm.getProp(opts, "omitPadding")
		if err != nil {
			return false, lastChunkMode, false, err
		}
		omitPadding = vm.isTruthy(omitVal)
		return url, lastChunkMode, omitPadding, nil
	}

	lchVal, err := vm.getProp(opts, "lastChunkHandling")
	if err != nil {
		return false, lastChunkMode, false, err
	}
	if !lchVal.IsUndefined() {
		if !lchVal.IsString() {
			return false, lastChunkMode, false, vm.throwNewError("TypeError", "Invalid lastChunkHandling")
		}
		switch vm.arena.ReadString(lchVal.RefOffset()) {
		case "loose":
			lastChunkMode = "loose"
		case "strict":
			lastChunkMode = "strict"
		case "stop-before-partial":
			lastChunkMode = "stop-before-partial"
		default:
			return false, lastChunkMode, false, vm.throwNewError("TypeError", "Invalid lastChunkHandling")
		}
	}
	return url, lastChunkMode, false, nil
}

func (vm *VM) validateUint8ArrayOnly(thisVal value.Value, method string) (uint32, uint32, error) {
	if !vm.isTypedArray(thisVal) {
		return arena.NullOffset, arena.NullOffset, vm.throwNewError("TypeError", method+" called on incompatible receiver")
	}
	taOff := thisVal.RefOffset()
	kind, bufOff, _, _ := vm.typedArrayRawInfo(taOff)
	if kind != taUint8 {
		return arena.NullOffset, arena.NullOffset, vm.throwNewError("TypeError", method+" called on incompatible receiver")
	}
	return taOff, bufOff, nil
}

func (vm *VM) makeReadWrittenObj(read, written int) (value.Value, error) {
	objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uObj := vm.pinOff(&objOff)
	defer uObj()
	readAtom, err := vm.internString("read")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(objOff, readAtom, value.NumberOrInt32(float64(read)), arena.PropFlagDefault); err != nil {
		return value.Undefined(), err
	}
	writtenAtom, err := vm.internString("written")
	if err != nil {
		return value.Undefined(), err
	}
	if err := vm.objectDefineProp(objOff, writtenAtom, value.NumberOrInt32(float64(written)), arena.PropFlagDefault); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) initUint8ArrayBase64Hex(ctorOff, protoOff uint32) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, ctorOff, protoOff)
	defer func() { vm.pinOffs = vm.pinOffs[:po] }()

	// Uint8Array.fromBase64(string [, options])
	if err := vm.setMethodLen(vm.pinOffs[po], "fromBase64", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.fromBase64 requires a string argument")
		}
		str := vm.arena.ReadString(args[0].RefOffset())
		url, lch, _, err := vm.parseBase64Options(args, 1, false)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1 + uint64(len(str))/64); err != nil {
			return value.Undefined(), err
		}
		_, decoded, errMsg := decodeBase64JS(str, url, lch, -1)
		if errMsg != "" {
			return value.Undefined(), vm.throwNewError("SyntaxError", errMsg)
		}
		bufOff, err := vm.newArrayBufferFromBytes(decoded)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(taUint8, bufOff, 0, uint32(len(decoded)))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}); err != nil {
		return err
	}

	// Uint8Array.fromHex(string)
	if err := vm.setMethodLen(vm.pinOffs[po], "fromHex", 1, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.fromHex requires a string argument")
		}
		str := vm.arena.ReadString(args[0].RefOffset())
		if err := vm.chargeFuel(1 + uint64(len(str))/64); err != nil {
			return value.Undefined(), err
		}
		_, decoded, errMsg := decodeHexJS(str, -1)
		if errMsg != "" {
			return value.Undefined(), vm.throwNewError("SyntaxError", errMsg)
		}
		bufOff, err := vm.newArrayBufferFromBytes(decoded)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(taUint8, bufOff, 0, uint32(len(decoded)))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}); err != nil {
		return err
	}

	// Uint8Array.prototype.toBase64([options])
	if err := vm.setMethodLen(vm.pinOffs[po+1], "toBase64", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		taOff, _, err := vm.validateUint8ArrayOnly(thisVal, "Uint8Array.prototype.toBase64")
		if err != nil {
			return value.Undefined(), err
		}
		uTA := vm.pinOff(&taOff)
		defer uTA()
		url, _, omitPadding, err := vm.parseBase64Options(args, 0, true)
		if err != nil {
			return value.Undefined(), err
		}
		_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
		if oob {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.toBase64 called on detached or out-of-bounds Uint8Array")
		}
		if err := vm.chargeFuel(1 + uint64(elemLen)/64); err != nil {
			return value.Undefined(), err
		}
		src := vm.arrayBufferSlice(bufOff)
		if uint64(byteOff)+uint64(elemLen) > uint64(len(src)) {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.toBase64 called on detached or out-of-bounds Uint8Array")
		}
		encoded := encodeBase64JS(src[byteOff:byteOff+elemLen], url, omitPadding)
		sOff, err := vm.allocString(encoded)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	// Uint8Array.prototype.toHex()
	if err := vm.setMethodLen(vm.pinOffs[po+1], "toHex", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		taOff, _, err := vm.validateUint8ArrayOnly(thisVal, "Uint8Array.prototype.toHex")
		if err != nil {
			return value.Undefined(), err
		}
		_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
		if oob {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.toHex called on detached or out-of-bounds Uint8Array")
		}
		if err := vm.chargeFuel(1 + uint64(elemLen)/64); err != nil {
			return value.Undefined(), err
		}
		src := vm.arrayBufferSlice(bufOff)
		if uint64(byteOff)+uint64(elemLen) > uint64(len(src)) {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.toHex called on detached or out-of-bounds Uint8Array")
		}
		encoded := encodeHexJS(src[byteOff : byteOff+elemLen])
		sOff, err := vm.allocString(encoded)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		return err
	}

	// Uint8Array.prototype.setFromBase64(string [, options])
	if err := vm.setMethodLen(vm.pinOffs[po+1], "setFromBase64", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		taOff, initBuf, err := vm.validateUint8ArrayOnly(thisVal, "Uint8Array.prototype.setFromBase64")
		if err != nil {
			return value.Undefined(), err
		}
		if initBuf != arena.NullOffset && vm.isArrayBufferImmutable(initBuf) {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromBase64 called on immutable ArrayBuffer")
		}
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromBase64 requires a string argument")
		}
		uTA := vm.pinOff(&taOff)
		defer uTA()
		strVal := args[0]
		uStr := vm.pinVal(&strVal)
		defer uStr()
		url, lch, _, err := vm.parseBase64Options(args, 1, false)
		if err != nil {
			return value.Undefined(), err
		}
		_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
		if bufOff != arena.NullOffset && vm.isArrayBufferImmutable(bufOff) {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromBase64 called on immutable ArrayBuffer")
		}
		if oob {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromBase64 called on detached or out-of-bounds Uint8Array")
		}
		str := vm.arena.ReadString(strVal.RefOffset())
		if err := vm.chargeFuel(1 + uint64(len(str))/64); err != nil {
			return value.Undefined(), err
		}
		read, decoded, errMsg := decodeBase64JS(str, url, lch, int(elemLen))
		if len(decoded) > 0 {
			dst := vm.arrayBufferSlice(bufOff)
			if uint64(byteOff)+uint64(len(decoded)) <= uint64(len(dst)) {
				copy(dst[byteOff:byteOff+uint32(len(decoded))], decoded)
			}
		}
		if errMsg != "" {
			return value.Undefined(), vm.throwNewError("SyntaxError", errMsg)
		}
		return vm.makeReadWrittenObj(read, len(decoded))
	}); err != nil {
		return err
	}

	// Uint8Array.prototype.setFromHex(string)
	if err := vm.setMethodLen(vm.pinOffs[po+1], "setFromHex", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		taOff, initBuf, err := vm.validateUint8ArrayOnly(thisVal, "Uint8Array.prototype.setFromHex")
		if err != nil {
			return value.Undefined(), err
		}
		if initBuf != arena.NullOffset && vm.isArrayBufferImmutable(initBuf) {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromHex called on immutable ArrayBuffer")
		}
		if len(args) == 0 || !args[0].IsString() {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromHex requires a string argument")
		}
		_, bufOff, byteOff, elemLen, oob := vm.typedArrayOutOfBounds(taOff)
		if oob {
			return value.Undefined(), vm.throwNewError("TypeError", "Uint8Array.prototype.setFromHex called on detached or out-of-bounds Uint8Array")
		}
		str := vm.arena.ReadString(args[0].RefOffset())
		if err := vm.chargeFuel(1 + uint64(len(str))/64); err != nil {
			return value.Undefined(), err
		}
		read, decoded, errMsg := decodeHexJS(str, int(elemLen))
		if len(decoded) > 0 {
			dst := vm.arrayBufferSlice(bufOff)
			if uint64(byteOff)+uint64(len(decoded)) <= uint64(len(dst)) {
				copy(dst[byteOff:byteOff+uint32(len(decoded))], decoded)
			}
		}
		if errMsg != "" {
			return value.Undefined(), vm.throwNewError("SyntaxError", errMsg)
		}
		return vm.makeReadWrittenObj(read, len(decoded))
	}); err != nil {
		return err
	}

	return nil
}

// speciesConstructor implements ES262 SpeciesConstructor(O, defaultConstructor).
// Returns (ctorVal, isDefault, err).
func (vm *VM) speciesConstructor(objVal, defaultCtorVal value.Value) (value.Value, bool, error) {
	uObj := vm.pinVal(&objVal)
	defer uObj()
	uDef := vm.pinVal(&defaultCtorVal)
	defer uDef()

	cVal, err := vm.getPropertyAtom(objVal, vm.atoms.constructor)
	if err != nil {
		return value.Undefined(), false, err
	}
	if cVal.IsUndefined() {
		return defaultCtorVal, true, nil
	}
	if !cVal.IsObject() {
		return value.Undefined(), false, vm.throwNewError("TypeError", "Species constructor property is not an object")
	}
	uC := vm.pinVal(&cVal)
	defer uC()

	symSpecies := vm.getWellKnown(wkSymSpecies)
	if symSpecies == arena.NullOffset {
		return defaultCtorVal, true, nil
	}
	sVal, err := vm.getPropertyAtom(cVal, symSpecies)
	if err != nil {
		return value.Undefined(), false, err
	}
	if sVal.IsUndefined() || sVal.IsNull() {
		return defaultCtorVal, true, nil
	}
	if !vm.isConstructor(sVal) {
		return value.Undefined(), false, vm.throwNewError("TypeError", "Species is not a constructor")
	}
	isDefault := sVal.IsObject() && defaultCtorVal.IsObject() && sVal.RefOffset() == defaultCtorVal.RefOffset()
	return sVal, isDefault, nil
}

// typedArraySpeciesCreate implements ES262 TypedArraySpeciesCreate(exemplar, argumentList).
// Returns (outOff, usedCustomCtor, err).
func (vm *VM) typedArraySpeciesCreate(exemplar value.Value, defaultKind int32, args []value.Value) (uint32, bool, error) {
	uEx := vm.pinVal(&exemplar)
	defer uEx()
	savedPins := len(vm.pinnedVals)
	for i := range args {
		vm.pinnedVals = append(vm.pinnedVals, &args[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

	spec := taSpecByKind(defaultKind)
	defaultProto := vm.getWellKnown(spec.wkProto)
	defaultCtorVal, _ := vm.arena.ObjectGet(defaultProto, vm.atoms.constructor)

	ctorVal, isDefault, err := vm.speciesConstructor(exemplar, defaultCtorVal)
	if err != nil {
		return arena.NullOffset, false, err
	}
	uCtor := vm.pinVal(&ctorVal)
	defer uCtor()

	var outVal value.Value
	if isDefault {
		outVal, err = vm.constructTypedArray(spec, args)
		if err != nil {
			return arena.NullOffset, false, err
		}
	} else {
		outVal, err = vm.constructValue(ctorVal, ctorVal, args)
		if err != nil {
			return arena.NullOffset, false, err
		}
	}
	if !vm.isTypedArray(outVal) {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species constructor did not return a TypedArray")
	}
	_, outBufOff, _, outLen, outOOB := vm.typedArrayOutOfBounds(outVal.RefOffset())
	if outOOB {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species result is detached or out of bounds")
	}
	if len(args) == 1 && outBufOff != arena.NullOffset && vm.isArrayBufferImmutable(outBufOff) {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species result is backed by an immutable ArrayBuffer")
	}
	if len(args) == 1 && args[0].IsNumber() {
		reqLen := uint64(vm.toNumber(args[0]))
		if uint64(outLen) < reqLen {
			return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species result is too short")
		}
	}
	return outVal.RefOffset(), !isDefault, nil
}

func (vm *VM) constructTypedArray(spec typedArraySpec, args []value.Value) (value.Value, error) {
	if len(args) == 0 || args[0].IsUndefined() {
		bufOff, err := vm.newArrayBuffer(0)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(spec.kind, bufOff, 0, 0)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}

	first := args[0]
	uFirst := vm.pinVal(&first)
	defer uFirst()

	// Case 1: ArrayBuffer (+ optional byteOffset, length)
	if vm.isArrayBuffer(first) {
		var offArg, lenArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 1 {
			offArg = args[1]
		}
		if len(args) > 2 {
			lenArg = args[2]
		}
		uLenArg := vm.pinVal(&lenArg)
		defer uLenArg()

		offset, err := vm.toIndex(offArg)
		if err != nil {
			return value.Undefined(), err
		}
		if offset%uint64(spec.elemSize) != 0 {
			return value.Undefined(), vm.throwNewError("RangeError", "Start offset must be a multiple of BYTES_PER_ELEMENT")
		}

		hasLen := !lenArg.IsUndefined()
		var newLen uint64
		if hasLen {
			newLen, err = vm.toIndex(lenArg)
			if err != nil {
				return value.Undefined(), err
			}
		}

		bufOff := first.RefOffset()
		if vm.isArrayBufferDetached(bufOff) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot construct TypedArray from a detached ArrayBuffer")
		}
		bufByteLen := uint64(vm.arrayBufferByteLength(bufOff))
		isResizable := vm.isArrayBufferResizable(bufOff)

		if !hasLen {
			if !isResizable {
				if bufByteLen%uint64(spec.elemSize) != 0 {
					return value.Undefined(), vm.throwNewError("RangeError", "Byte length of buffer must be a multiple of BYTES_PER_ELEMENT")
				}
				if offset > bufByteLen {
					return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
				}
				elemLen := uint32((bufByteLen - offset) / uint64(spec.elemSize))
				taOff, err := vm.newTypedArrayView(spec.kind, bufOff, uint32(offset), elemLen)
				if err != nil {
					return value.Undefined(), err
				}
				return value.ObjectRef(taOff), nil
			}
			// Resizable ArrayBuffer without explicit length => length-tracking TypedArray.
			if offset > bufByteLen {
				return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
			}
			taOff, err := vm.newTypedArrayViewRaw(spec.kind, bufOff, uint32(offset), viewLenAuto)
			if err != nil {
				return value.Undefined(), err
			}
			return value.ObjectRef(taOff), nil
		}

		if newLen > maxAllocByteLen/uint64(spec.elemSize) || offset+newLen*uint64(spec.elemSize) > bufByteLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
		}
		taOff, err := vm.newTypedArrayView(spec.kind, bufOff, uint32(offset), uint32(newLen))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}

	// Case 2: Another TypedArray
	if vm.isTypedArray(first) {
		srcKind, _, _, srcLen, srcOOB := vm.typedArrayOutOfBounds(first.RefOffset())
		if srcOOB {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot construct TypedArray from a detached or out-of-bounds TypedArray")
		}
		if isBigIntTypedArray(spec.kind) != isBigIntTypedArray(srcKind) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types")
		}
		vals := make([]value.Value, srcLen)
		savedPins := len(vm.pinnedVals)
		for i := uint32(0); i < srcLen; i++ {
			v, err := vm.typedArrayGetElem(first.RefOffset(), i)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			vals[i] = v
			vm.pinnedVals = append(vm.pinnedVals, &vals[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		bufOff, err := vm.newArrayBuffer(srcLen * spec.elemSize)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(spec.kind, bufOff, 0, srcLen)
		if err != nil {
			return value.Undefined(), err
		}
		uTA := vm.pinOff(&taOff)
		defer uTA()
		for i, v := range vals {
			if err := vm.typedArraySetElem(taOff, uint32(i), v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(taOff), nil
	}

	// Case 3: Object / Array / Iterable / Array-like
	if first.IsObject() {
		var elems []value.Value
		symIter := vm.getWellKnown(wkSymIterator)
		useArrayFast := false
		if vm.arena.CellKindOf(first.RefOffset()) == arena.KindArray && symIter != arena.NullOffset {
			arrOff := first.RefOffset()
			if vm.arena.ArrayProto(arrOff) == vm.arena.GetRoot(arena.RootArrayProto) &&
				(vm.arena.ArrayPropTable(arrOff) == arena.NullOffset || !vm.arena.ObjectHas(arrOff, symIter)) {
				arrIterFn, ok1 := vm.arena.ObjectGet(vm.arena.GetRoot(arena.RootArrayProto), symIter)
				aiProto := vm.getWellKnown(wkArrayIteratorProto)
				nextAtom, hasNextAtom := vm.arena.FindInternedString("next")
				var aiNext value.Value
				var ok2 bool
				if hasNextAtom {
					aiNext, ok2 = vm.arena.ObjectGet(aiProto, nextAtom)
				}
				if ok1 && arrIterFn.IsObject() && arrIterFn.RefOffset() == vm.getWellKnown(wkArrayValuesFn) &&
					ok2 && aiNext.IsObject() && aiNext.RefOffset() == vm.getWellKnown(wkArrayIterNextFn) {
					n := vm.arena.ArrayLen(arrOff)
					dense := true
					allNum := !isBigIntTypedArray(spec.kind)
					for i := uint32(0); i < n; i++ {
						v, has := vm.arena.ArrayHasDenseElem(arrOff, i)
						if !has {
							dense = false
							break
						}
						if allNum && !v.IsNumber() {
							allNum = false
						}
					}
					if dense && allNum {
						if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
							return value.Undefined(), err
						}
						bufOff, err := vm.newArrayBuffer(n * spec.elemSize)
						if err != nil {
							return value.Undefined(), err
						}
						taOff, err := vm.newTypedArrayView(spec.kind, bufOff, 0, n)
						if err != nil {
							return value.Undefined(), err
						}
						srcOff := first.RefOffset()
						_, curBuf, _, _ := vm.typedArrayRawInfo(taOff)
						raw := vm.arrayBufferSlice(curBuf)
						for i := uint32(0); i < n; i++ {
							v := vm.arena.ArrayGet(srcOff, i)
							var f float64
							if v.IsInt32() {
								f = float64(v.AsInt32())
							} else {
								f = v.AsFloat64()
							}
							pos := i * spec.elemSize
							if uint64(pos)+uint64(spec.elemSize) <= uint64(len(raw)) {
								writeTypedElem(raw[pos:pos+spec.elemSize], spec.kind, f)
							}
						}
						return value.ObjectRef(taOff), nil
					}
					if dense {
						useArrayFast = true
						elems = make([]value.Value, n)
						for i := uint32(0); i < n; i++ {
							elems[i] = vm.arena.ArrayGet(arrOff, i)
						}
					}
				}
			}
		}
		if !useArrayFast {
			var iterMethod value.Value = value.Undefined()
			if symIter != arena.NullOffset {
				var err error
				iterMethod, err = vm.getPropertyAtom(first, symIter)
				if err != nil {
					return value.Undefined(), err
				}
			}
			if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
				if !vm.isCallable(iterMethod) {
					return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
				}
				itObj, err := vm.callValue(iterMethod, first, nil)
				if err != nil {
					return value.Undefined(), err
				}
				if !itObj.IsObject() {
					return value.Undefined(), vm.throwNewError("TypeError", "Iterator result is not an object")
				}
				uIt := vm.pinVal(&itObj)
				nextFn, err := vm.getIteratorDirect(itObj)
				if err != nil {
					uIt()
					return value.Undefined(), err
				}
				uNF := vm.pinVal(&nextFn)
				memLim := uint64(vm.maxGoAllocBytes())
				for {
					v, done, err := vm.iterStepWithNext(itObj, nextFn)
					if err != nil {
						uNF()
						uIt()
						return value.Undefined(), err
					}
					if done {
						break
					}
					nextLen := uint64(len(elems) + 1)
					if nextLen*uint64(spec.elemSize) > memLim || nextLen > memLim/8 {
						uNF()
						uIt()
						return value.Undefined(), libcm.ErrOutOfMemory
					}
					if err := vm.chargeFuel(1); err != nil {
						uNF()
						uIt()
						return value.Undefined(), err
					}
					elems = append(elems, v)
				}
				uNF()
				uIt()
			} else {
				lenVal, err := vm.getPropertyAtom(first, vm.atoms.length)
				if err != nil {
					return value.Undefined(), err
				}
				lf, err := vm.toNumberVal(lenVal)
				if err != nil {
					return value.Undefined(), err
				}
				var n uint32
				if !math.IsNaN(lf) && lf > 0 {
					if math.IsInf(lf, 1) || lf*float64(spec.elemSize) > float64(math.MaxUint32-32) {
						return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
					}
					n = uint32(math.Trunc(lf))
				}
				memLim := uint64(vm.maxGoAllocBytes())
				if uint64(n)*uint64(spec.elemSize) > memLim || uint64(n) > memLim/8 {
					return value.Undefined(), libcm.ErrOutOfMemory
				}
				elems = make([]value.Value, n)
				for i := uint32(0); i < n; i++ {
					if err := vm.chargeFuel(1); err != nil {
						return value.Undefined(), err
					}
					el, err := vm.getElem(first, value.NumberOrInt32(float64(i)))
					if err != nil {
						return value.Undefined(), err
					}
					elems[i] = el
				}
			}
		}
		savedPins := len(vm.pinnedVals)
		for i := range elems {
			vm.pinnedVals = append(vm.pinnedVals, &elems[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		n := uint32(len(elems))
		converted := make([]value.Value, n)
		for i, el := range elems {
			if isBigIntTypedArray(spec.kind) {
				biVal, err := vm.toBigIntVal(el)
				if err != nil {
					return value.Undefined(), err
				}
				converted[i] = biVal
			} else {
				f, err := vm.toNumberVal(el)
				if err != nil {
					return value.Undefined(), err
				}
				converted[i] = value.Number(f)
			}
			vm.pinnedVals = append(vm.pinnedVals, &converted[i])
		}
		bufOff, err := vm.newArrayBuffer(n * spec.elemSize)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(spec.kind, bufOff, 0, n)
		if err != nil {
			return value.Undefined(), err
		}
		uTA := vm.pinOff(&taOff)
		defer uTA()
		if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
			return value.Undefined(), err
		}
		_, curBuf, _, _ := vm.typedArrayRawInfo(taOff)
		raw := vm.arrayBufferSlice(curBuf)
		if isBigIntTypedArray(spec.kind) {
			for i, v := range converted {
				pos := uint32(i) * spec.elemSize
				if uint64(pos)+8 <= uint64(len(raw)) {
					binary.LittleEndian.PutUint64(raw[pos:pos+8], bigIntToUint64Mod(vm.valueToBigInt(v)))
				}
			}
		} else {
			for i, v := range converted {
				pos := uint32(i) * spec.elemSize
				if uint64(pos)+uint64(spec.elemSize) <= uint64(len(raw)) {
					var f float64
					if v.IsInt32() {
						f = float64(v.AsInt32())
					} else {
						f = v.AsFloat64()
					}
					writeTypedElem(raw[pos:pos+spec.elemSize], spec.kind, f)
				}
			}
		}
		return value.ObjectRef(taOff), nil
	}

	// Case 4: Numeric length
	elemLen64, err := vm.toIndex(first)
	if err != nil {
		return value.Undefined(), err
	}
	if elemLen64 > maxAllocByteLen/uint64(spec.elemSize) {
		return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
	}
	elemLen := uint32(elemLen64)
	bufOff, err := vm.newArrayBuffer(elemLen * spec.elemSize)
	if err != nil {
		return value.Undefined(), err
	}
	taOff, err := vm.newTypedArrayView(spec.kind, bufOff, 0, elemLen)
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(taOff), nil
}

func (vm *VM) initDataViewStdlib() error {
	dvp := vm.getWellKnown(wkDataViewProto)
	uDVP := vm.pinOff(&dvp)
	defer uDVP()

	if err := vm.setGetter(dvp, "buffer", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isDataView(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get DataView.prototype.buffer called on incompatible receiver")
		}
		bufOff, _, _ := vm.dataViewInfo(thisVal.RefOffset())
		return value.ObjectRef(bufOff), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(dvp, "byteLength", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isDataView(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get DataView.prototype.byteLength called on incompatible receiver")
		}
		_, _, byteLen, oob := vm.dataViewRecord(thisVal.RefOffset())
		if oob {
			return value.Int32(0), nil
		}
		return value.NumberOrInt32(float64(byteLen)), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(dvp, "byteOffset", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isDataView(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get DataView.prototype.byteOffset called on incompatible receiver")
		}
		_, byteOff, _, oob := vm.dataViewRecord(thisVal.RefOffset())
		if oob {
			return value.Int32(0), nil
		}
		return value.NumberOrInt32(float64(byteOff)), nil
	}); err != nil {
		return err
	}

	// Getters
	if err := vm.setMethodLen(dvp, "getUint8", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, _, err := vm.dataViewRange(thisVal, args, 1)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(int32(b[0])), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getInt8", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, _, err := vm.dataViewRange(thisVal, args, 1)
		if err != nil {
			return value.Undefined(), err
		}
		return value.Int32(int32(int8(b[0]))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getInt16", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 2)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Int32(int32(int16(binary.LittleEndian.Uint16(b)))), nil
		}
		return value.Int32(int32(int16(binary.BigEndian.Uint16(b)))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getUint16", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 2)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Int32(int32(binary.LittleEndian.Uint16(b))), nil
		}
		return value.Int32(int32(binary.BigEndian.Uint16(b))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getInt32", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 4)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Int32(int32(binary.LittleEndian.Uint32(b))), nil
		}
		return value.Int32(int32(binary.BigEndian.Uint32(b))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getUint32", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 4)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.NumberOrInt32(float64(binary.LittleEndian.Uint32(b))), nil
		}
		return value.NumberOrInt32(float64(binary.BigEndian.Uint32(b))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getFloat16", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 2)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Number(float16BitsToFloat64(binary.LittleEndian.Uint16(b))), nil
		}
		return value.Number(float16BitsToFloat64(binary.BigEndian.Uint16(b))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getFloat32", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 4)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Number(float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))), nil
		}
		return value.Number(float64(math.Float32frombits(binary.BigEndian.Uint32(b)))), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getFloat64", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 8)
		if err != nil {
			return value.Undefined(), err
		}
		if le {
			return value.Number(math.Float64frombits(binary.LittleEndian.Uint64(b))), nil
		}
		return value.Number(math.Float64frombits(binary.BigEndian.Uint64(b))), nil
	}); err != nil {
		return err
	}

	// Setters (args: byteOffset, value, littleEndian?)
	if err := vm.setMethodLen(dvp, "setUint8", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, _, err := vm.dataViewSetRange(thisVal, args, 1, false)
		if err != nil {
			return value.Undefined(), err
		}
		b[0] = byte(jsToInt32Float(valF))
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setInt8", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, _, err := vm.dataViewSetRange(thisVal, args, 1, false)
		if err != nil {
			return value.Undefined(), err
		}
		b[0] = byte(int8(jsToInt32Float(valF)))
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setInt16", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 2, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := uint16(int16(jsToInt32Float(valF)))
		if le {
			binary.LittleEndian.PutUint16(b, u)
		} else {
			binary.BigEndian.PutUint16(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setUint16", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 2, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := uint16(jsToInt32Float(valF))
		if le {
			binary.LittleEndian.PutUint16(b, u)
		} else {
			binary.BigEndian.PutUint16(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setInt32", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 4, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := uint32(jsToInt32Float(valF))
		if le {
			binary.LittleEndian.PutUint32(b, u)
		} else {
			binary.BigEndian.PutUint32(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setUint32", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 4, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := uint32(jsToInt32Float(valF))
		if le {
			binary.LittleEndian.PutUint32(b, u)
		} else {
			binary.BigEndian.PutUint32(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setFloat16", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 2, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := float64ToFloat16Bits(valF)
		if le {
			binary.LittleEndian.PutUint16(b, u)
		} else {
			binary.BigEndian.PutUint16(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setFloat32", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 4, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := math.Float32bits(float32(valF))
		if le {
			binary.LittleEndian.PutUint32(b, u)
		} else {
			binary.BigEndian.PutUint32(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setFloat64", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, valF, _, le, err := vm.dataViewSetRange(thisVal, args, 8, false)
		if err != nil {
			return value.Undefined(), err
		}
		u := math.Float64bits(valF)
		if le {
			binary.LittleEndian.PutUint64(b, u)
		} else {
			binary.BigEndian.PutUint64(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getBigInt64", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 8)
		if err != nil {
			return value.Undefined(), err
		}
		var u uint64
		if le {
			u = binary.LittleEndian.Uint64(b)
		} else {
			u = binary.BigEndian.Uint64(b)
		}
		return vm.allocBigInt(new(big.Int).SetInt64(int64(u)))
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "getBigUint64", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, le, err := vm.dataViewRange(thisVal, args, 8)
		if err != nil {
			return value.Undefined(), err
		}
		var u uint64
		if le {
			u = binary.LittleEndian.Uint64(b)
		} else {
			u = binary.BigEndian.Uint64(b)
		}
		return vm.allocBigInt(new(big.Int).SetUint64(u))
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setBigInt64", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, _, bi, le, err := vm.dataViewSetRange(thisVal, args, 8, true)
		if err != nil {
			return value.Undefined(), err
		}
		u := bigIntToUint64Mod(bi)
		if le {
			binary.LittleEndian.PutUint64(b, u)
		} else {
			binary.BigEndian.PutUint64(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setBigUint64", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		b, _, bi, le, err := vm.dataViewSetRange(thisVal, args, 8, true)
		if err != nil {
			return value.Undefined(), err
		}
		u := bigIntToUint64Mod(bi)
		if le {
			binary.LittleEndian.PutUint64(b, u)
		} else {
			binary.BigEndian.PutUint64(b, u)
		}
		return value.Undefined(), nil
	}); err != nil {
		return err
	}

	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.internString("DataView")
		if err != nil {
			uTag()
			return err
		}
		err = vm.objectDefineProp(dvp, tagSym, value.StringRef(sOff), arena.PropFlagConfigurable)
		uTag()
		if err != nil {
			return err
		}
	}

	ctorOff, err := vm.registerNativeCtorWithNewTarget("DataView", 1, func(vm *VM, newTarget value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor DataView requires 'new'")
		}
		if len(args) == 0 || !vm.isArrayBuffer(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "First argument to DataView constructor must be an ArrayBuffer")
		}
		uNT := vm.pinVal(&newTarget)
		defer uNT()
		bufVal := args[0]
		uBuf := vm.pinVal(&bufVal)
		defer uBuf()
		var offArg, lenArg value.Value = value.Undefined(), value.Undefined()
		if len(args) > 1 {
			offArg = args[1]
		}
		if len(args) > 2 {
			lenArg = args[2]
		}
		uLenArg := vm.pinVal(&lenArg)
		defer uLenArg()

		offset, err := vm.toIndex(offArg)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isArrayBufferDetached(bufVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot construct DataView from a detached ArrayBuffer")
		}
		bufLen := uint64(vm.arrayBufferByteLength(bufVal.RefOffset()))
		if offset > bufLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
		}

		hasLen := !lenArg.IsUndefined()
		var viewByteLen uint64
		if hasLen {
			viewByteLen, err = vm.toIndex(lenArg)
			if err != nil {
				return value.Undefined(), err
			}
			if offset > bufLen || viewByteLen > bufLen-offset {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid DataView length")
			}
		}

		// ES2025 25.3.2.1 step 10: OrdinaryCreateFromConstructor(NewTarget, "%DataView.prototype%").
		protoOff, err := vm.getPrototypeFromNewTarget(newTarget, wkDataViewProto)
		if err != nil {
			return value.Undefined(), err
		}
		uProto := vm.pinOff(&protoOff)
		defer uProto()

		// Steps 11-14: Re-validate detachment and bounds after custom prototype access.
		if vm.isArrayBufferDetached(bufVal.RefOffset()) {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot construct DataView from a detached ArrayBuffer")
		}
		bufLen = uint64(vm.arrayBufferByteLength(bufVal.RefOffset()))
		if offset > bufLen {
			return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
		}

		var dvOff uint32
		if !hasLen {
			if vm.isArrayBufferResizable(bufVal.RefOffset()) {
				dvOff, err = vm.newDataViewRaw(bufVal.RefOffset(), uint32(offset), viewLenAuto)
			} else {
				dvOff, err = vm.newDataView(bufVal.RefOffset(), uint32(offset), uint32(bufLen-offset))
			}
		} else {
			if viewByteLen > bufLen-offset {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid DataView length")
			}
			dvOff, err = vm.newDataView(bufVal.RefOffset(), uint32(offset), uint32(viewByteLen))
		}
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.SetObjectProto(dvOff, protoOff)
		return value.ObjectRef(dvOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkDataViewCtor, ctorOff)
	uCtor := vm.pinOff(&ctorOff)
	defer uCtor()

	if err := vm.objectDefineProp(ctorOff, vm.atoms.prototype, value.ObjectRef(vm.getWellKnown(wkDataViewProto)), arena.PropFlagLive); err != nil {
		return err
	}
	if err := vm.objectDefineProp(vm.getWellKnown(wkDataViewProto), vm.atoms.constructor, value.ObjectRef(ctorOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return err
	}
	return vm.defineGlobal("DataView", value.ObjectRef(ctorOff))
}

func (vm *VM) initTextCodecStdlib() error {
	// TextEncoder
	tep := vm.getWellKnown(wkTextEncoderProto)
	uTEP := vm.pinOff(&tep)
	utf8Str, err := vm.internString("utf-8")
	if err != nil {
		uTEP()
		return err
	}
	if err := vm.objectSetName(tep, "encoding", value.StringRef(utf8Str)); err != nil {
		uTEP()
		return err
	}
	if err := vm.setMethod(tep, "encode", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		s := ""
		if len(args) > 0 && !args[0].IsUndefined() {
			s = vm.toStringNoAlloc(args[0])
		}
		b := []byte(s)
		bufOff, err := vm.newArrayBufferFromBytes(b)
		if err != nil {
			return value.Undefined(), err
		}
		taOff, err := vm.newTypedArrayView(taUint8, bufOff, 0, uint32(len(b)))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}); err != nil {
		uTEP()
		return err
	}
	if err := vm.setMethodLen(tep, "encodeInto", 2, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) < 2 || !vm.isTypedArray(args[1]) {
			return value.Undefined(), vm.throwNewError("TypeError", "TextEncoder.prototype.encodeInto requires a Uint8Array destination")
		}
		kind, bufOff, byteOff, elemLen := vm.typedArrayInfo(args[1].RefOffset())
		if kind != taUint8 {
			return value.Undefined(), vm.throwNewError("TypeError", "TextEncoder.prototype.encodeInto requires a Uint8Array destination")
		}
		s := ""
		if !args[0].IsUndefined() {
			s = vm.toStringNoAlloc(args[0])
		}
		if bufOff != arena.NullOffset && vm.isArrayBufferImmutable(bufOff) {
			return value.Undefined(), vm.throwNewError("TypeError", "TextEncoder.prototype.encodeInto called on immutable ArrayBuffer")
		}
		raw := vm.arrayBufferSlice(bufOff)
		if uint64(byteOff)+uint64(elemLen) > uint64(len(raw)) {
			return value.Undefined(), vm.throwNewError("RangeError", "Uint8Array is out of bounds")
		}
		dst := raw[uint64(byteOff) : uint64(byteOff)+uint64(elemLen)]
		var readUnits, written int32
		var tmp [4]byte
		for _, r := range s {
			n := utf8.EncodeRune(tmp[:], r)
			if int(written)+n > len(dst) {
				break
			}
			copy(dst[written:], tmp[:n])
			written += int32(n)
			if r > 0xFFFF {
				readUnits += 2
			} else {
				readUnits++
			}
		}
		resOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return value.Undefined(), err
		}
		uRes := vm.pinOff(&resOff)
		defer uRes()
		if err := vm.objectSetName(resOff, "read", value.Int32(readUnits)); err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectSetName(resOff, "written", value.Int32(written)); err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(resOff), nil
	}); err != nil {
		uTEP()
		return err
	}
	uTEP()

	teCtor, err := vm.registerNativeCtor("TextEncoder", 0, func(vm *VM, _ value.Value, _ []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor TextEncoder requires 'new'")
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkTextEncoderProto))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkTextEncoderCtor, teCtor)
	uTE := vm.pinOff(&teCtor)
	if err := vm.objectSetName(teCtor, "prototype", value.ObjectRef(vm.getWellKnown(wkTextEncoderProto))); err != nil {
		uTE()
		return err
	}
	g := vm.arena.GetRoot(arena.RootGlobalObject)
	err = vm.objectSetName(g, "TextEncoder", value.ObjectRef(teCtor))
	uTE()
	if err != nil {
		return err
	}

	// TextDecoder
	tdp := vm.getWellKnown(wkTextDecoderProto)
	uTDP := vm.pinOff(&tdp)
	utf8Str2, err := vm.internString("utf-8")
	if err != nil {
		uTDP()
		return err
	}
	if err := vm.objectSetName(tdp, "encoding", value.StringRef(utf8Str2)); err != nil {
		uTDP()
		return err
	}
	if err := vm.setMethod(tdp, "decode", func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		if len(args) == 0 || args[0].IsUndefined() {
			return value.StringRef(vm.atoms.empty), nil
		}
		raw, ok := vm.viewBytesCopy(args[0])
		if !ok {
			return value.Undefined(), vm.throwNewError("TypeError", "TextDecoder.prototype.decode requires an ArrayBuffer or ArrayBufferView")
		}
		if err := vm.chargeFuel(1 + uint64(len(raw))/32); err != nil {
			return value.Undefined(), err
		}
		// Replace invalid UTF-8 sequences with U+FFFD per WHATWG Encoding Standard.
		decoded := strings.ToValidUTF8(string(raw), "\uFFFD")
		sOff, err := vm.allocString(decoded)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(sOff), nil
	}); err != nil {
		uTDP()
		return err
	}
	uTDP()

	tdCtor, err := vm.registerNativeCtor("TextDecoder", 0, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor TextDecoder requires 'new'")
		}
		if len(args) > 0 && !args[0].IsUndefined() {
			label := strings.ToLower(strings.TrimSpace(vm.toStringNoAlloc(args[0])))
			if label != "utf-8" && label != "utf8" && label != "unicode-1-1-utf-8" {
				return value.Undefined(), vm.throwNewError("RangeError", "The encoding label provided ('"+label+"') is invalid")
			}
		}
		objOff, err := vm.allocObject(vm.getWellKnown(wkTextDecoderProto))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkTextDecoderCtor, tdCtor)
	uTD := vm.pinOff(&tdCtor)
	defer uTD()
	if err := vm.objectSetName(tdCtor, "prototype", value.ObjectRef(vm.getWellKnown(wkTextDecoderProto))); err != nil {
		return err
	}
	g = vm.arena.GetRoot(arena.RootGlobalObject)
	return vm.objectSetName(g, "TextDecoder", value.ObjectRef(tdCtor))
}
