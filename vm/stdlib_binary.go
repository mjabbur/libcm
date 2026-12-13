package vm

import (
	"encoding/binary"
	"errors"
	"math"
	"math/big"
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
	uObj := vm.pinOff(&objOff)
	defer uObj()

	var getOff, setOff uint32
	var err error
	if getFn != nil {
		getOff, err = vm.registerNative("get "+name, getFn)
		if err != nil {
			return err
		}
	}
	uGet := vm.pinOff(&getOff)
	defer uGet()

	if setFn != nil {
		setOff, err = vm.registerNative("set "+name, setFn)
		if err != nil {
			return err
		}
	}
	uSet := vm.pinOff(&setOff)
	defer uSet()

	accOff, err := vm.allocAccessor(getOff, setOff)
	if err != nil {
		return err
	}
	uAcc := vm.pinOff(&accOff)
	defer uAcc()

	keyAtom, err := vm.internString(name)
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
		vm.collectGC()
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
		vm.collectGC()
		off, err = vm.arena.AllocByteArray(b)
	}
	return off, err
}

// ---- ArrayBuffer helpers ----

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

	if err := vm.objectSetName(objOff, slotBufData, value.InternalRef(baOff)); err != nil {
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

	if err := vm.objectSetName(objOff, slotBufData, value.InternalRef(baOff)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) arrayBufferDataOff(bufOff uint32) uint32 {
	v, ok := vm.objectGetName(bufOff, slotBufData)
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

	if err := vm.objectSetName(objOff, slotViewBuf, value.ObjectRef(bufOff)); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(objOff, slotViewOff, value.Int32(int32(byteOffset))); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(objOff, slotViewLen, value.Int32(int32(elemLen))); err != nil {
		return arena.NullOffset, err
	}
	if err := vm.objectSetName(objOff, slotViewKind, value.Int32(kind)); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) typedArrayInfo(taOff uint32) (kind int32, bufOff uint32, byteOff uint32, elemLen uint32) {
	if v, ok := vm.objectGetName(taOff, slotViewKind); ok {
		kind = v.AsInt32()
	}
	if v, ok := vm.objectGetName(taOff, slotViewBuf); ok && v.IsObject() {
		bufOff = v.RefOffset()
	}
	if v, ok := vm.objectGetName(taOff, slotViewOff); ok {
		byteOff = uint32(v.AsInt32())
	}
	if v, ok := vm.objectGetName(taOff, slotViewLen); ok {
		elemLen = uint32(v.AsInt32())
	}
	return
}

func (vm *VM) typedArrayLen(taOff uint32) int32 {
	if v, ok := vm.objectGetName(taOff, slotViewLen); ok {
		return v.AsInt32()
	}
	return 0
}

func (vm *VM) typedArrayGetElem(taOff uint32, idx uint32) (value.Value, error) {
	kind, bufOff, byteOff, elemLen := vm.typedArrayInfo(taOff)
	if idx >= elemLen || bufOff == arena.NullOffset {
		return value.Undefined(), nil
	}
	spec := taSpecByKind(kind)
	raw := vm.arrayBufferSlice(bufOff)
	pos := uint64(byteOff) + uint64(idx)*uint64(spec.elemSize)
	if pos+uint64(spec.elemSize) > uint64(len(raw)) {
		return value.Undefined(), nil
	}
	b := raw[pos : pos+uint64(spec.elemSize)]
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

func (vm *VM) typedArraySetElem(taOff uint32, idx uint32, val value.Value) error {
	uTA := vm.pinOff(&taOff)
	defer uTA()
	uVal := vm.pinVal(&val)
	defer uVal()

	kind, _, _, _ := vm.typedArrayInfo(taOff)
	if isBigIntTypedArray(kind) {
		biVal, err := vm.toBigIntVal(val)
		if err != nil {
			return err
		}
		_, bufOff, byteOff, elemLen := vm.typedArrayInfo(taOff)
		if idx >= elemLen || bufOff == arena.NullOffset {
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
	_, bufOff, byteOff, elemLen := vm.typedArrayInfo(taOff)
	if idx >= elemLen || bufOff == arena.NullOffset {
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
	if err := vm.objectSetName(objOff, slotViewLen, value.Int32(int32(byteLen))); err != nil {
		return arena.NullOffset, err
	}
	return objOff, nil
}

func (vm *VM) dataViewInfo(dvOff uint32) (bufOff, byteOff, byteLen uint32) {
	if v, ok := vm.objectGetName(dvOff, slotViewBuf); ok && v.IsObject() {
		bufOff = v.RefOffset()
	}
	if v, ok := vm.objectGetName(dvOff, slotViewOff); ok {
		byteOff = uint32(v.AsInt32())
	}
	if v, ok := vm.objectGetName(dvOff, slotViewLen); ok {
		byteLen = uint32(v.AsInt32())
	}
	return
}

func (vm *VM) dataViewRange(thisVal value.Value, args []value.Value, size uint32) ([]byte, bool, error) {
	if !vm.isDataView(thisVal) {
		return nil, false, vm.throwNewError("TypeError", "Method called on incompatible receiver (not a DataView)")
	}
	if len(args) == 0 {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	offF := vm.toNumber(args[0])
	if math.IsNaN(offF) {
		offF = 0
	}
	if math.IsInf(offF, 0) || offF < 0 || math.Trunc(offF) > float64(math.MaxInt32) {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	relOff := uint32(math.Trunc(offF))
	bufOff, baseOff, viewLen := vm.dataViewInfo(thisVal.RefOffset())
	if uint64(relOff)+uint64(size) > uint64(viewLen) {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	raw := vm.arrayBufferSlice(bufOff)
	pos := uint64(baseOff) + uint64(relOff)
	if pos+uint64(size) > uint64(len(raw)) {
		return nil, false, vm.throwNewError("RangeError", "Offset is outside the bounds of the DataView")
	}
	littleEndian := false
	if len(args) > 1 {
		littleEndian = vm.isTruthy(args[1])
	}
	return raw[pos : pos+uint64(size)], littleEndian, nil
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
		return value.NumberOrInt32(float64(vm.arrayBufferByteLength(thisVal.RefOffset()))), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(abp, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isArrayBuffer(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "ArrayBuffer.prototype.slice called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()

		length := int64(vm.arrayBufferByteLength(thisVal.RefOffset()))
		start := int64(0)
		end := length
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[0]), length)
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[1]), length)
		}
		newLen := end - start
		if newLen < 0 {
			newLen = 0
		}
		// Copy slice bytes before allocating new ArrayBuffer (allocation may GC/move).
		src := vm.arrayBufferSlice(thisVal.RefOffset())
		tmp := make([]byte, newLen)
		if newLen > 0 {
			copy(tmp, src[start:start+newLen])
		}
		newBuf, err := vm.newArrayBufferFromBytes(tmp)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(newBuf), nil
	}); err != nil {
		return err
	}

	tagSym := vm.getWellKnown(wkSymToStringTag)
	if tagSym != arena.NullOffset {
		uTag := vm.pinOff(&tagSym)
		sOff, err := vm.allocString("ArrayBuffer")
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

	ctorOff, err := vm.registerNativeCtor("ArrayBuffer", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor ArrayBuffer requires 'new'")
		}
		var byteLen uint32
		if len(args) > 0 && !args[0].IsUndefined() {
			f := vm.toNumber(args[0])
			if math.IsNaN(f) {
				f = 0
			}
			if math.IsInf(f, 0) || f < 0 || math.Trunc(f) > float64(math.MaxUint32-32) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid array buffer length")
			}
			byteLen = uint32(math.Trunc(f))
		}
		bufOff, err := vm.newArrayBuffer(byteLen)
		if err != nil {
			return value.Undefined(), err
		}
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

		kind, bufOff, byteOff, elemLen := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		start := int64(0)
		end := int64(elemLen)
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[0]), int64(elemLen))
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[1]), int64(elemLen))
		}
		newLen := end - start
		if newLen < 0 {
			newLen = 0
		}
		newOff := byteOff + uint32(start)*spec.elemSize
		taOff, err := vm.newTypedArrayView(kind, bufOff, newOff, uint32(newLen))
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "slice", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.slice called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()

		kind, bufOff, byteOff, elemLen := vm.typedArrayInfo(thisVal.RefOffset())
		spec := taSpecByKind(kind)
		start := int64(0)
		end := int64(elemLen)
		if len(args) > 0 && !args[0].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[0]), int64(elemLen))
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[1]), int64(elemLen))
		}
		newLen := end - start
		if newLen < 0 {
			newLen = 0
		}
		byteCount := uint64(newLen) * uint64(spec.elemSize)
		tmp := make([]byte, byteCount)
		if byteCount > 0 {
			src := vm.arrayBufferSlice(bufOff)
			srcOff := uint64(byteOff) + uint64(start)*uint64(spec.elemSize)
			if srcOff+byteCount > uint64(len(src)) {
				return value.Undefined(), vm.throwNewError("RangeError", "TypedArray slice is out of bounds")
			}
			copy(tmp, src[srcOff:srcOff+byteCount])
		}
		outOff, custom, err := vm.typedArraySpeciesCreate(thisVal, kind, uint32(newLen))
		if err != nil {
			return value.Undefined(), err
		}
		if !custom {
			outKind, outBuf, outByteOff, _ := vm.typedArrayInfo(outOff)
			if outKind == kind && byteCount > 0 {
				copy(vm.arrayBufferSlice(outBuf)[outByteOff:], tmp)
				return value.ObjectRef(outOff), nil
			}
		}
		uOut := vm.pinOff(&outOff)
		defer uOut()
		for i := uint32(0); i < uint32(newLen); i++ {
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(start)+i)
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

	if err := vm.setMethodLen(tap, "set", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.set called on incompatible receiver")
		}
		if len(args) == 0 {
			return value.Undefined(), nil
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		srcVal := args[0]
		uSrc := vm.pinVal(&srcVal)
		defer uSrc()

		dstKind, dstBufOff, dstByteOff, dstLen := vm.typedArrayInfo(thisVal.RefOffset())
		targetOffset := uint32(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			f := vm.toNumber(args[1])
			if math.IsNaN(f) {
				f = 0
			}
			f = math.Trunc(f)
			if math.IsInf(f, 0) || f < 0 || f > float64(dstLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
			}
			targetOffset = uint32(f)
		}
		if vm.isTypedArray(srcVal) {
			srcKind, srcBufOff, srcByteOff, srcLen := vm.typedArrayInfo(srcVal.RefOffset())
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
		lenVal, err := vm.getPropertyAtom(srcVal, vm.atoms.length)
		if err != nil {
			return value.Undefined(), err
		}
		srcLen := vm.toUint32(lenVal)
		if uint64(targetOffset)+uint64(srcLen) > uint64(dstLen) {
			return value.Undefined(), vm.throwNewError("RangeError", "offset is out of bounds")
		}
		for i := uint32(0); i < srcLen; i++ {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), err
			}
			el, err := vm.getElem(srcVal, value.NumberOrInt32(float64(i)))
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.fill called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		kind, _, _, elemLenU := vm.typedArrayInfo(thisVal.RefOffset())
		elemLen := int64(elemLenU)
		var fillVal value.Value = value.Undefined()
		if len(args) > 0 {
			fillVal = args[0]
		}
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
		if len(args) > 1 && !args[1].IsUndefined() {
			start = clampSliceIdx(vm.toNumber(args[1]), elemLen)
		}
		if len(args) > 2 && !args[2].IsUndefined() {
			end = clampSliceIdx(vm.toNumber(args[2]), elemLen)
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.forEach called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.map called on incompatible receiver")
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
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, n)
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.filter called on incompatible receiver")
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
		kept := make([]value.Value, 0)
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			uEl := vm.pinVal(&el)
			keep, err := vm.callValue(cb, cbThis, []value.Value{el, value.Int32(int32(i)), thisVal})
			uEl()
			if err != nil {
				return value.Undefined(), err
			}
			if vm.isTruthy(keep) {
				kept = append(kept, el)
			}
		}
		savedPins := len(vm.pinnedVals)
		for i := range kept {
			vm.pinnedVals = append(vm.pinnedVals, &kept[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		outOff, _, err := vm.typedArraySpeciesCreate(thisVal, kind, uint32(len(kept)))
		if err != nil {
			return value.Undefined(), err
		}
		for i, v := range kept {
			if err := vm.typedArraySetElem(outOff, uint32(i), v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "reduce", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.reduce called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.indexOf called on incompatible receiver")
		}
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 || len(args) == 0 {
			return value.Int32(-1), nil
		}
		from := int64(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			from = clampSliceIdx(vm.toNumber(args[1]), n)
		}
		for i := from; i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, args[0]) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "includes", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.includes called on incompatible receiver")
		}
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 || len(args) == 0 {
			return value.Bool(false), nil
		}
		from := int64(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			from = clampSliceIdx(vm.toNumber(args[1]), n)
		}
		for i := from; i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.sameValueZero(el, args[0]) {
				return value.Bool(true), nil
			}
		}
		return value.Bool(false), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "join", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.join called on incompatible receiver")
		}
		sep := ","
		if len(args) > 0 && !args[0].IsUndefined() {
			sep = vm.toStringNoAlloc(args[0])
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			parts[i] = vm.toStringNoAlloc(el)
		}
		off, err := vm.allocString(strings.Join(parts, sep))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethod(tap, "toString", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.toString called on incompatible receiver")
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
			}
			parts[i] = vm.toStringNoAlloc(el)
		}
		off, err := vm.allocString(strings.Join(parts, ","))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "toLocaleString", 0, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.toLocaleString called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		for i := range args {
			uA := vm.pinVal(&args[i])
			defer uA()
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		parts := make([]string, n)
		for i := uint32(0); i < n; i++ {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				return value.Undefined(), err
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
			parts[i] = s
		}
		off, err := vm.allocString(strings.Join(parts, ","))
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "at", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.at called on incompatible receiver")
		}
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		var idx int64
		if len(args) > 0 && !args[0].IsUndefined() {
			f := vm.toNumber(args[0])
			if !math.IsNaN(f) {
				if math.IsInf(f, 1) {
					idx = n
				} else if math.IsInf(f, -1) {
					idx = -1
				} else {
					idx = int64(math.Trunc(f))
				}
			}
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype."+name+" called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.some called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.every called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.reduceRight called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.lastIndexOf called on incompatible receiver")
		}
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		if n == 0 || len(args) == 0 {
			return value.Int32(-1), nil
		}
		from := n - 1
		if len(args) > 1 {
			f := vm.toNumber(args[1])
			if math.IsNaN(f) {
				from = 0
			} else if math.IsInf(f, -1) {
				return value.Int32(-1), nil
			} else if !math.IsInf(f, 1) {
				t := int64(math.Trunc(f))
				if t >= 0 {
					if t < n {
						from = t
					}
				} else {
					from = n + t
				}
			}
		}
		for i := from; i >= 0; i-- {
			el, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(i))
			if err != nil {
				return value.Undefined(), err
			}
			if vm.strictEqual(el, args[0]) {
				return value.Int32(int32(i)), nil
			}
		}
		return value.Int32(-1), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "reverse", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.reverse called on incompatible receiver")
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.toReversed called on incompatible receiver")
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

	sortTypedArrayVals := func(vm *VM, vals []value.Value, cmp value.Value, hasCmp bool) error {
		if hasCmp && !vm.isCallable(cmp) {
			return vm.throwNewError("TypeError", "The comparison function must be either a function or undefined")
		}
		uCmp := vm.pinVal(&cmp)
		defer uCmp()
		// Insertion/merge-friendly stable sort using JS numeric order by default.
		var sortErr error
		n := len(vals)
		less := func(a, b value.Value) bool {
			if sortErr != nil {
				return false
			}
			if hasCmp {
				r, err := vm.callValue(cmp, value.Undefined(), []value.Value{a, b})
				if err != nil {
					sortErr = err
					return false
				}
				f, err := vm.toNumberVal(r)
				if err != nil {
					sortErr = err
					return false
				}
				if math.IsNaN(f) {
					return false
				}
				return f < 0
			}
			if a.IsBigInt() && b.IsBigInt() {
				return vm.valueToBigInt(a).Cmp(vm.valueToBigInt(b)) < 0
			}
			x := a.AsFloat64()
			y := b.AsFloat64()
			if math.IsNaN(x) && math.IsNaN(y) {
				return false
			}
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
			if x == 0 {
				return math.Signbit(x) && !math.Signbit(y)
			}
			return false
		}
		// Simple stable merge sort so callbacks run deterministically and errors short-circuit cleanly.
		var msort func(s []value.Value)
		buf := make([]value.Value, n)
		msort = func(s []value.Value) {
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
					buf[k] = s[r]
					r++
				} else {
					buf[k] = s[l]
					l++
				}
				k++
				if sortErr != nil {
					return
				}
			}
			for l < mid {
				buf[k] = s[l]
				l++
				k++
			}
			for r < len(s) {
				buf[k] = s[r]
				r++
				k++
			}
			copy(s, buf[:len(s)])
		}
		msort(vals)
		return sortErr
	}

	if err := vm.setMethodLen(tap, "sort", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.sort called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var cmp value.Value = value.Undefined()
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			cmp = args[0]
		}
		n := uint32(vm.typedArrayLen(thisVal.RefOffset()))
		vals := make([]value.Value, n)
		savedPins := len(vm.pinnedVals)
		for i := uint32(0); i < n; i++ {
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			vals[i] = v
			vm.pinnedVals = append(vm.pinnedVals, &vals[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if err := sortTypedArrayVals(vm, vals, cmp, hasCmp); err != nil {
			return value.Undefined(), err
		}
		for i, v := range vals {
			if err := vm.typedArraySetElem(thisVal.RefOffset(), uint32(i), v); err != nil {
				return value.Undefined(), err
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "toSorted", 1, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.toSorted called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var cmp value.Value = value.Undefined()
		hasCmp := len(args) > 0 && !args[0].IsUndefined()
		if hasCmp {
			cmp = args[0]
		}
		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		vals := make([]value.Value, n)
		savedPins := len(vm.pinnedVals)
		for i := uint32(0); i < n; i++ {
			v, err := vm.typedArrayGetElem(thisVal.RefOffset(), i)
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			vals[i] = v
			vm.pinnedVals = append(vm.pinnedVals, &vals[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
		if err := sortTypedArrayVals(vm, vals, cmp, hasCmp); err != nil {
			return value.Undefined(), err
		}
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
		for i, v := range vals {
			if err := vm.typedArraySetElem(outOff, uint32(i), v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(outOff), nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "with", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.with called on incompatible receiver")
		}
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		kind, _, _, n := vm.typedArrayInfo(thisVal.RefOffset())
		var idxF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			idxF = vm.toNumber(args[0])
		}
		var idx int64
		if math.IsInf(idxF, 1) {
			idx = int64(n)
		} else if math.IsInf(idxF, -1) {
			idx = -1
		} else if !math.IsNaN(idxF) {
			idx = int64(math.Trunc(idxF))
		}
		if idx < 0 {
			idx += int64(n)
		}
		var replaceVal value.Value
		var argVal value.Value = value.Undefined()
		if len(args) > 1 {
			argVal = args[1]
		}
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
		if idx < 0 || idx >= int64(n) {
			return value.Undefined(), vm.throwNewError("RangeError", "Invalid index")
		}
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
			if int64(i) == idx {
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
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.copyWithin called on incompatible receiver")
		}
		n := int64(vm.typedArrayLen(thisVal.RefOffset()))
		var targetF, startF float64
		if len(args) > 0 && !args[0].IsUndefined() {
			targetF = vm.toNumber(args[0])
		}
		if len(args) > 1 && !args[1].IsUndefined() {
			startF = vm.toNumber(args[1])
		}
		to := clampSliceIdx(targetF, n)
		from := clampSliceIdx(startF, n)
		final := n
		if len(args) > 2 && !args[2].IsUndefined() {
			final = clampSliceIdx(vm.toNumber(args[2]), n)
		}
		count := final - from
		if n-to < count {
			count = n - to
		}
		if count > 0 {
			tmp := make([]value.Value, count)
			savedPins := len(vm.pinnedVals)
			for i := int64(0); i < count; i++ {
				v, err := vm.typedArrayGetElem(thisVal.RefOffset(), uint32(from+i))
				if err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return value.Undefined(), err
				}
				tmp[i] = v
				vm.pinnedVals = append(vm.pinnedVals, &tmp[i])
			}
			defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()
			for i := int64(0); i < count; i++ {
				if err := vm.typedArraySetElem(thisVal.RefOffset(), uint32(to+i), tmp[i]); err != nil {
					return value.Undefined(), err
				}
			}
		}
		return thisVal, nil
	}); err != nil {
		return err
	}

	if err := vm.setMethodLen(tap, "keys", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.keys called on incompatible receiver")
		}
		return vm.newIteratorObject(iterKindTypedArrayKeys, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(tap, "entries", 0, func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.entries called on incompatible receiver")
		}
		return vm.newIteratorObject(iterKindTypedArrayEntries, thisVal, 0, value.Undefined())
	}); err != nil {
		return err
	}

	// values & [Symbol.iterator] on %TypedArray%.prototype
	valuesFnOff, err := vm.registerNative("values", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isTypedArray(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "%TypedArray%.prototype.values called on incompatible receiver")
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

		var elems []value.Value
		if it, err := vm.createIterator(src); err == nil {
			uIt := vm.pinVal(&it)
			for {
				v, done, err := vm.iterNext(it)
				if err != nil {
					uIt()
					return value.Undefined(), err
				}
				if done {
					break
				}
				elems = append(elems, v)
			}
			uIt()
		} else {
			if isFatalVMError(err) {
				return value.Undefined(), err
			}
			lenVal, err := vm.getPropertyAtom(src, vm.atoms.length)
			if err != nil {
				return value.Undefined(), err
			}
			lf, err := vm.toNumberVal(lenVal)
			if err != nil {
				return value.Undefined(), err
			}
			var n uint32
			if !math.IsNaN(lf) && lf > 0 {
				if math.IsInf(lf, 1) || lf > float64(math.MaxInt32) {
					return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
				}
				n = uint32(math.Trunc(lf))
			}
			elems = make([]value.Value, n)
			for i := uint32(0); i < n; i++ {
				el, err := vm.getElem(src, value.Int32(int32(i)))
				if err != nil {
					return value.Undefined(), err
				}
				elems[i] = el
			}
		}

		savedPins := len(vm.pinnedVals)
		for i := range elems {
			vm.pinnedVals = append(vm.pinnedVals, &elems[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedPins] }()

		outObj, err := vm.constructValue(thisVal, thisVal, []value.Value{value.NumberOrInt32(float64(len(elems)))})
		if err != nil {
			return value.Undefined(), err
		}
		if !vm.isTypedArray(outObj) {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor did not return a TypedArray")
		}
		uOut := vm.pinVal(&outObj)
		defer uOut()
		for i, el := range elems {
			val := el
			if hasMap {
				val, err = vm.callValue(mapFn, thisArg, []value.Value{el, value.Int32(int32(i))})
				if err != nil {
					return value.Undefined(), err
				}
			}
			if err := vm.typedArraySetElem(outObj.RefOffset(), uint32(i), val); err != nil {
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
		if !vm.isTypedArray(outObj) {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor did not return a TypedArray")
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
		uCtor()
	}
	return nil
}

// typedArraySpeciesCreate allocates a TypedArray of length using ES262 TypedArraySpeciesCreate.
// Returns (outOff, usedCustomCtor, err).
func (vm *VM) typedArraySpeciesCreate(exemplar value.Value, defaultKind int32, length uint32) (uint32, bool, error) {
	uEx := vm.pinVal(&exemplar)
	defer uEx()
	spec := taSpecByKind(defaultKind)
	defaultProto := vm.getWellKnown(spec.wkProto)
	defaultCtorVal, _ := vm.arena.ObjectGet(defaultProto, vm.atoms.constructor)

	cVal, err := vm.getPropertyAtom(exemplar, vm.atoms.constructor)
	if err != nil {
		return arena.NullOffset, false, err
	}
	uC := vm.pinVal(&cVal)
	defer uC()

	if cVal.IsObject() {
		symSpecies := vm.getWellKnown(wkSymSpecies)
		if symSpecies != arena.NullOffset {
			cVal, err = vm.getPropertyAtom(cVal, symSpecies)
			if err != nil {
				return arena.NullOffset, false, err
			}
			if cVal.IsNull() {
				cVal = value.Undefined()
			}
		}
	}

	if cVal.IsUndefined() || (cVal.IsObject() && defaultCtorVal.IsObject() && cVal.RefOffset() == defaultCtorVal.RefOffset()) {
		newBuf, err := vm.newArrayBuffer(length * spec.elemSize)
		if err != nil {
			return arena.NullOffset, false, err
		}
		outOff, err := vm.newTypedArrayView(defaultKind, newBuf, 0, length)
		return outOff, false, err
	}
	if !vm.isConstructor(cVal) {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "Species is not a constructor")
	}
	outVal, err := vm.constructValue(cVal, cVal, []value.Value{value.NumberOrInt32(float64(length))})
	if err != nil {
		return arena.NullOffset, false, err
	}
	if !vm.isTypedArray(outVal) {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species constructor did not return a TypedArray")
	}
	if uint32(vm.typedArrayLen(outVal.RefOffset())) < length {
		return arena.NullOffset, false, vm.throwNewError("TypeError", "TypedArray species result is too short")
	}
	return outVal.RefOffset(), true, nil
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
		bufOff := first.RefOffset()
		bufByteLen := vm.arrayBufferByteLength(bufOff)
		byteOff := uint32(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			f := vm.toNumber(args[1])
			if math.IsNaN(f) {
				f = 0
			}
			if math.IsInf(f, 0) || f < 0 || math.Trunc(f) > float64(bufByteLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
			}
			byteOff = uint32(math.Trunc(f))
			if byteOff%spec.elemSize != 0 {
				return value.Undefined(), vm.throwNewError("RangeError", "Start offset must be a multiple of BYTES_PER_ELEMENT")
			}
		}
		var elemLen uint32
		if len(args) > 2 && !args[2].IsUndefined() {
			f := vm.toNumber(args[2])
			if math.IsNaN(f) {
				f = 0
			}
			if math.IsInf(f, 0) || f < 0 || math.Trunc(f) > float64(math.MaxUint32) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
			}
			elemLen = uint32(math.Trunc(f))
			if uint64(byteOff)+uint64(elemLen)*uint64(spec.elemSize) > uint64(bufByteLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
			}
		} else {
			rem := bufByteLen - byteOff
			if rem%spec.elemSize != 0 {
				return value.Undefined(), vm.throwNewError("RangeError", "Byte length of buffer must be a multiple of BYTES_PER_ELEMENT")
			}
			elemLen = rem / spec.elemSize
		}
		taOff, err := vm.newTypedArrayView(spec.kind, bufOff, byteOff, elemLen)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(taOff), nil
	}

	// Case 2: Another TypedArray
	if vm.isTypedArray(first) {
		srcKind, _, _, srcLen := vm.typedArrayInfo(first.RefOffset())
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
		if vm.arena.CellKindOf(first.RefOffset()) == arena.KindArray {
			n := vm.arena.ArrayLen(first.RefOffset())
			elems = make([]value.Value, n)
			for i := uint32(0); i < n; i++ {
				elems[i] = vm.arena.ArrayGet(first.RefOffset(), i)
			}
		} else {
			symIter := vm.getWellKnown(wkSymIterator)
			var iterMethod value.Value = value.Undefined()
			if symIter != arena.NullOffset {
				var err error
				iterMethod, err = vm.getPropertyAtom(first, symIter)
				if err != nil {
					return value.Undefined(), err
				}
			}
			if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
				itVal, err := vm.createIterator(first)
				if err != nil {
					return value.Undefined(), err
				}
				uIt := vm.pinVal(&itVal)
				for {
					v, done, err := vm.iterNext(itVal)
					if err != nil {
						uIt()
						return value.Undefined(), err
					}
					if done {
						break
					}
					elems = append(elems, v)
				}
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
				elems = make([]value.Value, n)
				for i := uint32(0); i < n; i++ {
					el, err := vm.getElem(first, value.Int32(int32(i)))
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
		for i, v := range converted {
			if err := vm.typedArraySetElem(taOff, uint32(i), v); err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(taOff), nil
	}

	// Case 4: Numeric length
	f, err := vm.toNumberVal(first)
	if err != nil {
		return value.Undefined(), err
	}
	if math.IsNaN(f) {
		f = 0
	}
	if math.IsInf(f, 0) || f < 0 || math.Trunc(f)*float64(spec.elemSize) > float64(math.MaxUint32-32) {
		return value.Undefined(), vm.throwNewError("RangeError", "Invalid typed array length")
	}
	elemLen := uint32(math.Trunc(f))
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
		_, _, byteLen := vm.dataViewInfo(thisVal.RefOffset())
		return value.NumberOrInt32(float64(byteLen)), nil
	}); err != nil {
		return err
	}
	if err := vm.setGetter(dvp, "byteOffset", func(vm *VM, thisVal value.Value, _ []value.Value, _ bool) (value.Value, error) {
		if !vm.isDataView(thisVal) {
			return value.Undefined(), vm.throwNewError("TypeError", "get DataView.prototype.byteOffset called on incompatible receiver")
		}
		_, byteOff, _ := vm.dataViewInfo(thisVal.RefOffset())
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
	dvSetArgs := func(vm *VM, args []value.Value) ([]value.Value, float64) {
		var valF float64
		if len(args) > 1 {
			valF = vm.toNumber(args[1])
		}
		rangeArgs := []value.Value{}
		if len(args) > 0 {
			rangeArgs = append(rangeArgs, args[0])
		}
		if len(args) > 2 {
			rangeArgs = append(rangeArgs, args[2])
		}
		return rangeArgs, valF
	}

	if err := vm.setMethodLen(dvp, "setUint8", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		ra, valF := dvSetArgs(vm, args)
		b, _, err := vm.dataViewRange(thisVal, ra, 1)
		if err != nil {
			return value.Undefined(), err
		}
		b[0] = byte(jsToInt32Float(valF))
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setInt8", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		ra, valF := dvSetArgs(vm, args)
		b, _, err := vm.dataViewRange(thisVal, ra, 1)
		if err != nil {
			return value.Undefined(), err
		}
		b[0] = byte(int8(jsToInt32Float(valF)))
		return value.Undefined(), nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(dvp, "setInt16", 2, func(vm *VM, thisVal value.Value, args []value.Value, _ bool) (value.Value, error) {
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 2)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 2)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 4)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 4)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 2)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 4)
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
		ra, valF := dvSetArgs(vm, args)
		b, le, err := vm.dataViewRange(thisVal, ra, 8)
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
		var valArg value.Value = value.Undefined()
		if len(args) > 1 {
			valArg = args[1]
		}
		if !valArg.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert argument to a BigInt")
		}
		bi := vm.valueToBigInt(valArg)
		var ra []value.Value
		if len(args) > 0 {
			ra = append(ra, args[0])
		}
		if len(args) > 2 {
			ra = append(ra, args[2])
		}
		b, le, err := vm.dataViewRange(thisVal, ra, 8)
		if err != nil {
			return value.Undefined(), err
		}
		u := uint64(bi.Int64())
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
		var valArg value.Value = value.Undefined()
		if len(args) > 1 {
			valArg = args[1]
		}
		if !valArg.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert argument to a BigInt")
		}
		bi := vm.valueToBigInt(valArg)
		var ra []value.Value
		if len(args) > 0 {
			ra = append(ra, args[0])
		}
		if len(args) > 2 {
			ra = append(ra, args[2])
		}
		b, le, err := vm.dataViewRange(thisVal, ra, 8)
		if err != nil {
			return value.Undefined(), err
		}
		u := bi.Uint64()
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
		sOff, err := vm.allocString("DataView")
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

	ctorOff, err := vm.registerNativeCtor("DataView", 1, func(vm *VM, _ value.Value, args []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor DataView requires 'new'")
		}
		if len(args) == 0 || !vm.isArrayBuffer(args[0]) {
			return value.Undefined(), vm.throwNewError("TypeError", "First argument to DataView constructor must be an ArrayBuffer")
		}
		bufVal := args[0]
		uBuf := vm.pinVal(&bufVal)
		defer uBuf()

		bufLen := vm.arrayBufferByteLength(bufVal.RefOffset())
		byteOff := uint32(0)
		if len(args) > 1 && !args[1].IsUndefined() {
			f := vm.toNumber(args[1])
			if math.IsNaN(f) {
				f = 0
			}
			f = math.Trunc(f)
			if math.IsInf(f, 0) || f < 0 || f > float64(bufLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "Start offset is outside the bounds of the buffer")
			}
			byteOff = uint32(f)
		}
		byteLen := bufLen - byteOff
		if len(args) > 2 && !args[2].IsUndefined() {
			f := vm.toNumber(args[2])
			if math.IsNaN(f) {
				f = 0
			}
			f = math.Trunc(f)
			if math.IsInf(f, 0) || f < 0 || f > float64(bufLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid DataView length")
			}
			bl := uint32(f)
			if uint64(byteOff)+uint64(bl) > uint64(bufLen) {
				return value.Undefined(), vm.throwNewError("RangeError", "Invalid DataView length")
			}
			byteLen = bl
		}
		dvOff, err := vm.newDataView(bufVal.RefOffset(), byteOff, byteLen)
		if err != nil {
			return value.Undefined(), err
		}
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
	utf8Str, err := vm.allocString("utf-8")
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
	utf8Str2, err := vm.allocString("utf-8")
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
