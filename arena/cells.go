package arena

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

// Cell field offsets (relative to the start of each cell).
// Callable flags shared by arena snapshot validation and the VM.
const (
	ObjectFlagNativeFn uint16 = 1 << 1
	ProxyFlagCallable  uint16 = 1 << 1
)

const (
	// Exported cell field offsets for VM inline hot paths (layout invariant).
	StrLenOff  uint32 = strLenOff
	StrDataOff uint32 = strDataOff

	VaLenOff  uint32 = vaLenOff
	VaCapOff  uint32 = vaCapOff
	VaDataOff uint32 = vaDataOff

	PtCountOff     uint32 = ptCountOff
	PtCapOff       uint32 = ptCapOff
	PtNextOrderOff uint32 = ptNextOrderOff
	PtEntriesOff   uint32 = ptEntriesOff
	PtEntrySize    uint32 = ptEntrySize

	ObjProtoOff     uint32 = objProtoOff
	ObjPropTableOff uint32 = objPropTableOff
	ObjCellSize     uint32 = objCellSize

	ArrProtoOff     uint32 = arrProtoOff
	ArrElemsOff     uint32 = arrElemsOff
	ArrLenOff       uint32 = arrLenOff
	ArrPropTableOff uint32 = arrPropTableOff
)

const (
	// KindString: [header 8B][byteLen u32][hash u32][bytes...]
	strLenOff   uint32 = 8
	strHashOff  uint32 = 12
	strDataOff  uint32 = 16
	strBaseSize uint32 = 16

	// KindValueArray: [header 8B][len u32][cap u32][Value * cap]
	vaLenOff   uint32 = 8
	vaCapOff   uint32 = 12
	vaDataOff  uint32 = 16
	vaBaseSize uint32 = 16

	// KindByteArray: [header 8B][byteLen u32][reserved u32][bytes...]
	baLenOff      uint32 = 8
	baReservedOff uint32 = 12
	baDataOff     uint32 = 16
	baBaseSize    uint32 = 16

	// KindBigInt: [header 8B][byteLen u32][sign u32][big-endian magnitude bytes...]
	// sign: 0 = non-negative, 1 = negative. Zero is canonicalized as byteLen=0, sign=0.
	biLenOff       uint32 = 8
	biSignOff      uint32 = 12
	biDataOff      uint32 = 16
	biBaseSize     uint32 = 16
	MaxBigIntBytes uint32 = 1 << 20 // 1 MiB cap to prevent BigInt memory DoS

	// KindPropTable: [header 8B][count u32][cap u32][nextOrder u32][reserved u32][entries...]
	// Entry (16B): [keyAtom u32][flags u32][val Value]
	// Entry flags: low 8 bits = property flags, upper 24 bits = 1-based insertion order.
	ptCountOff     uint32 = 8
	ptCapOff       uint32 = 12
	ptNextOrderOff uint32 = 16
	ptEntriesOff   uint32 = 24
	ptEntrySize    uint32 = 16
	ptEntryKeyOff  uint32 = 0
	ptEntryFlgOff  uint32 = 4
	ptEntryValOff  uint32 = 8
	ptBaseSize     uint32 = 24

	propFlagLive   uint32 = 1 << 0
	propOrderShift        = 8
	maxPropOrder   uint32 = (1 << 24) - 1

	// Exported property attribute flags stored in the low 8 bits of PropTable entry flags.
	PropFlagLive         uint32 = 1 << 0
	PropFlagWritable     uint32 = 1 << 1
	PropFlagEnumerable   uint32 = 1 << 2
	PropFlagConfigurable uint32 = 1 << 3
	PropFlagAccessor     uint32 = 1 << 4 // entry value is InternalRef(KindAccessor)
	PropFlagDefault             = PropFlagLive | PropFlagWritable | PropFlagEnumerable | PropFlagConfigurable

	// KindString header flags (stored in CellHeader flags uint16).
	StrFlagInterned uint16 = 1 << 0

	// KindSymbol header flags (stored in CellHeader flags uint16).
	SymFlagHasDesc    uint16 = 1 << 0
	SymFlagRegistered uint16 = 1 << 1
	SymFlagPrivate    uint16 = 1 << 2

	// KindSymbol: [header 8B][id u32][descAtom u32]
	symIDOff    uint32 = 8
	symDescOff  uint32 = 12
	symCellSize uint32 = 16

	// KindAccessor: [header 8B][getter u32][setter u32]
	accGetterOff uint32 = 8
	accSetterOff uint32 = 12
	accCellSize  uint32 = 16

	// KindObject: [header 8B][proto u32][propTable u32]
	objProtoOff     uint32 = 8
	objPropTableOff uint32 = 12
	objCellSize     uint32 = 16

	// KindArray: [header 8B][proto u32][elements u32][length u32][propTable u32]
	arrProtoOff     uint32 = 8
	arrElemsOff     uint32 = 12
	arrLenOff       uint32 = 16
	arrPropTableOff uint32 = 20
	arrCellSize     uint32 = 24

	// KindBoxCell: [header 8B][val Value]
	boxValOff   uint32 = 8
	boxCellSize uint32 = 16

	// KindFuncTemplate: [header 8B][nameAtom u32][bytecode u32][constants u32][lineTable u32][params u16][locals u16][upvalues u16][funcFlags u16]
	ftNameOff     uint32 = 8
	ftBytecodeOff uint32 = 12
	ftConstsOff   uint32 = 16
	ftLinesOff    uint32 = 20
	ftParamsOff   uint32 = 24
	ftLocalsOff   uint32 = 26
	ftUpvalsOff   uint32 = 28
	ftFlagsOff    uint32 = 30
	ftCellSize    uint32 = 32

	// KindClosure: [header 8B][template u32][upvalues u32][proto u32][propTable u32]
	clTemplateOff  uint32 = 8
	clUpvaluesOff  uint32 = 12
	clProtoOff     uint32 = 16
	clPropTableOff uint32 = 20
	clCellSize     uint32 = 24

	// KindFrameSlice: [header 8B][count u32][reserved u32][Value * count]
	fsCountOff uint32 = 8
	fsDataOff  uint32 = 16
	fsBaseSize uint32 = 16

	// KindHostCall: [header 8B][callID u32][nameAtom u32][args u32][promise u32][state u32][reserved u32]
	hcCallIDOff  uint32 = 8
	hcNameOff    uint32 = 12
	hcArgsOff    uint32 = 16
	hcPromiseOff uint32 = 20
	hcStateOff   uint32 = 24
	hcCellSize   uint32 = 32

	initialAtomTableCap uint32 = 32
	initialPropTableCap uint32 = 4
	maxValueArrayCap    uint32 = (math.MaxUint32 - vaBaseSize - 7) / 8
)

// fnv1aString computes a deterministic 32-bit FNV-1a hash of s.
// Because the hash depends only on the UTF-8 content, it is invariant across
// GC compaction and allows open-addressed tables keyed by string atoms to avoid
// rehashing during GC.
func fnv1aString(s string) uint32 {
	var h uint32 = 2166136261
	const prime uint32 = 16777619
	for len(s) >= 4 {
		h = (h ^ uint32(s[0])) * prime
		h = (h ^ uint32(s[1])) * prime
		h = (h ^ uint32(s[2])) * prime
		h = (h ^ uint32(s[3])) * prime
		s = s[4:]
	}
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * prime
	}
	return h
}

// fnv1aStringContinue continues a 32-bit FNV-1a hash from state h over b.
// Bit-identical to fnv1aString(a+string(b)) when h == fnv1aString(a).
func fnv1aStringContinue(h uint32, b []byte) uint32 {
	const prime uint32 = 16777619
	for len(b) >= 4 {
		h = (h ^ uint32(b[0])) * prime
		h = (h ^ uint32(b[1])) * prime
		h = (h ^ uint32(b[2])) * prime
		h = (h ^ uint32(b[3])) * prime
		b = b[4:]
	}
	for i := 0; i < len(b); i++ {
		h = (h ^ uint32(b[i])) * prime
	}
	return h
}

// hasWTF8SurrogateBoundary reports whether concatenating a and b forms a
// UTF-16 surrogate pair across the boundary (a ends with high surrogate
// 0xED 0xA0..0xAF 0x80..0xBF and b starts with low surrogate
// 0xED 0xB0..0xBF 0x80..0xBF).
func hasWTF8SurrogateBoundary(a, b []byte) bool {
	return len(a) >= 3 && len(b) >= 3 &&
		a[len(a)-3] == 0xED && b[0] == 0xED &&
		a[len(a)-2] >= 0xA0 && a[len(a)-2] <= 0xAF && a[len(a)-1] >= 0x80 && a[len(a)-1] <= 0xBF &&
		b[1] >= 0xB0 && b[1] <= 0xBF && b[2] >= 0x80 && b[2] <= 0xBF
}

func encodeWTF8MergedSurrogate(a, b []byte) [4]byte {
	a1, a2 := a[len(a)-2], a[len(a)-1]
	b1, b2 := b[1], b[2]
	hi := uint32(0xD000 | (uint32(a1&0x3F) << 6) | uint32(a2&0x3F))
	lo := uint32(0xD000 | (uint32(b1&0x3F) << 6) | uint32(b2&0x3F))
	cp := uint32(0x10000) + ((hi - 0xD800) << 10) + (lo - 0xDC00)
	return [4]byte{
		byte(0xF0 | (cp >> 18)),
		byte(0x80 | ((cp >> 12) & 0x3F)),
		byte(0x80 | ((cp >> 6) & 0x3F)),
		byte(0x80 | (cp & 0x3F)),
	}
}

// ---- Strings & Interned Atom Table ----

// AllocString allocates a KindString cell storing the UTF-8 bytes of s.
func (a *Arena) AllocString(s string) (uint32, error) {
	return a.allocStringWithHash(s, fnv1aString(s))
}

func (a *Arena) allocStringWithHash(s string, h uint32) (uint32, error) {
	if uint64(len(s)) > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	byteLen := uint32(len(s))
	off, err := a.allocRaw(KindString, strBaseSize+byteLen)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], byteLen)
	binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
	copy(buf[off+strDataOff:off+strDataOff+byteLen], s)
	return off, nil
}

// AllocStringConcat allocates a KindString cell storing the WTF-8 concatenation
// of two existing KindString cells directly arena-to-arena without Go heap
// string allocations.
func (a *Arena) AllocStringConcat(aOff, bOff uint32) (uint32, error) {
	aLen := a.getU32(aOff + strLenOff)
	bLen := a.getU32(bOff + strLenOff)
	if aLen == 0 {
		return bOff, nil
	}
	if bLen == 0 {
		return aOff, nil
	}
	aData := a.buf[aOff+strDataOff : aOff+strDataOff+aLen]
	bData := a.buf[bOff+strDataOff : bOff+strDataOff+bLen]
	if hasWTF8SurrogateBoundary(aData, bData) {
		merged := encodeWTF8MergedSurrogate(aData, bData)
		totalLen64 := uint64(aLen-3) + 4 + uint64(bLen-3)
		if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		totalLen := uint32(totalLen64)
		off, err := a.allocRaw(KindString, strBaseSize+totalLen)
		if err != nil {
			return NullOffset, err
		}
		// Re-read a.buf after allocRaw since buffer growth may reallocate it.
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+totalLen]
		prefixLen := aLen - 3
		copy(dst[:prefixLen], buf[aOff+strDataOff:aOff+strDataOff+prefixLen])
		copy(dst[prefixLen:prefixLen+4], merged[:])
		copy(dst[prefixLen+4:], buf[bOff+strDataOff+3:bOff+strDataOff+bLen])
		h := fnv1aStringContinue(2166136261, dst)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}

	totalLen64 := uint64(aLen) + uint64(bLen)
	if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	totalLen := uint32(totalLen64)
	aHash := a.getU32(aOff + strHashOff)
	off, err := a.allocRaw(KindString, strBaseSize+totalLen)
	if err != nil {
		return NullOffset, err
	}
	// Re-read a.buf after allocRaw since buffer growth may reallocate it.
	buf := a.buf
	dst := buf[off+strDataOff : off+strDataOff+totalLen]
	copy(dst[:aLen], buf[aOff+strDataOff:aOff+strDataOff+aLen])
	copy(dst[aLen:], buf[bOff+strDataOff:bOff+strDataOff+bLen])
	h := fnv1aStringContinue(aHash, dst[aLen:])
	binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
	binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
	return off, nil
}

// AllocStringConcatASCII allocates a KindString cell storing the concatenation
// of an existing KindString cell and pure-ASCII extra bytes (such as decimal
// digits and '-'), which cannot form a WTF-8 surrogate pair boundary.
func (a *Arena) AllocStringConcatASCII(strOff uint32, extra []byte, strFirst bool) (uint32, error) {
	if len(extra) == 0 {
		return strOff, nil
	}
	sLen := a.getU32(strOff + strLenOff)
	if sLen == 0 {
		if uint64(len(extra)) > uint64(math.MaxUint32-strBaseSize-7) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		byteLen := uint32(len(extra))
		off, err := a.allocRaw(KindString, strBaseSize+byteLen)
		if err != nil {
			return NullOffset, err
		}
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+byteLen]
		copy(dst, extra)
		h := fnv1aStringContinue(2166136261, dst)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], byteLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}
	totalLen64 := uint64(sLen) + uint64(len(extra))
	if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	totalLen := uint32(totalLen64)
	if strFirst {
		sHash := a.getU32(strOff + strHashOff)
		off, err := a.allocRaw(KindString, strBaseSize+totalLen)
		if err != nil {
			return NullOffset, err
		}
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+totalLen]
		copy(dst[:sLen], buf[strOff+strDataOff:strOff+strDataOff+sLen])
		copy(dst[sLen:], extra)
		h := fnv1aStringContinue(sHash, extra)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}
	off, err := a.allocRaw(KindString, strBaseSize+totalLen)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	dst := buf[off+strDataOff : off+strDataOff+totalLen]
	copy(dst[:len(extra)], extra)
	copy(dst[len(extra):], buf[strOff+strDataOff:strOff+strDataOff+sLen])
	h := fnv1aStringContinue(2166136261, dst)
	binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
	binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
	return off, nil
}

// HasBumpHeadroom reports whether extra bytes can be bump-allocated without
// growing the backing buffer, with the 1 KiB safety margin used by Try helpers.
func (a *Arena) HasBumpHeadroom(extra uint32) bool {
	if extra == 0 {
		return true
	}
	end := uint64(a.top) + uint64(extra) + 1024
	return end <= uint64(len(a.buf)) && end <= uint64(a.heapLimit())
}

// TryAllocStringConcatASCII allocates the concatenation of strOff and pure-ASCII
// extra bytes in a single bounds-checked bump without GC or buffer growth.
func (a *Arena) TryAllocStringConcatASCII(strOff uint32, extra []byte) (uint32, bool) {
	if a.gcZeal != 0 || len(extra) == 0 || strOff == NullOffset || uint64(strOff)+uint64(strDataOff) > uint64(len(a.buf)) {
		return NullOffset, false
	}
	buf := a.buf
	sLen := binary.LittleEndian.Uint32(buf[strOff+strLenOff : strOff+strLenOff+4])
	if uint64(strOff)+uint64(strDataOff)+uint64(sLen) > uint64(len(buf)) {
		return NullOffset, false
	}
	totalLen64 := uint64(sLen) + uint64(len(extra))
	if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, false
	}
	totalLen := uint32(totalLen64)
	size := Align8(strBaseSize + totalLen)
	top := a.top
	needed := uint64(top) + uint64(size)
	if needed+1024 > uint64(len(buf)) || needed+1024 > uint64(a.heapLimit()) {
		return NullOffset, false
	}
	a.writeHeader(top, KindString, 0, size)
	dst := buf[top+strDataOff : top+strDataOff+totalLen]
	copy(dst[:sLen], buf[strOff+strDataOff:strOff+strDataOff+sLen])
	copy(dst[sLen:], extra)
	sHash := binary.LittleEndian.Uint32(buf[strOff+strHashOff : strOff+strHashOff+4])
	h := fnv1aStringContinue(sHash, extra)
	binary.LittleEndian.PutUint32(buf[top+strLenOff:top+strLenOff+4], totalLen)
	binary.LittleEndian.PutUint32(buf[top+strHashOff:top+strHashOff+4], h)
	a.top = uint32(needed)
	if a.top >= a.gcThreshold {
		a.gcPending = true
	}
	return top, true
}

// AllocStringConcatBytes allocates a KindString cell storing the WTF-8
// concatenation of an existing KindString cell and extra bytes (in order
// str+extra when strFirst is true, or extra+str when false) without Go heap
// string allocations.
func (a *Arena) AllocStringConcatBytes(strOff uint32, extra []byte, strFirst bool) (uint32, error) {
	if len(extra) == 0 {
		return strOff, nil
	}
	sLen := a.getU32(strOff + strLenOff)
	if sLen == 0 {
		if uint64(len(extra)) > uint64(math.MaxUint32-strBaseSize-7) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		byteLen := uint32(len(extra))
		off, err := a.allocRaw(KindString, strBaseSize+byteLen)
		if err != nil {
			return NullOffset, err
		}
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+byteLen]
		copy(dst, extra)
		h := fnv1aStringContinue(2166136261, dst)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], byteLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}

	sData := a.buf[strOff+strDataOff : strOff+strDataOff+sLen]
	if strFirst {
		if hasWTF8SurrogateBoundary(sData, extra) {
			merged := encodeWTF8MergedSurrogate(sData, extra)
			totalLen64 := uint64(sLen-3) + 4 + uint64(len(extra)-3)
			if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
				return NullOffset, libcm.ErrOutOfMemory
			}
			totalLen := uint32(totalLen64)
			off, err := a.allocRaw(KindString, strBaseSize+totalLen)
			if err != nil {
				return NullOffset, err
			}
			buf := a.buf
			dst := buf[off+strDataOff : off+strDataOff+totalLen]
			prefixLen := sLen - 3
			copy(dst[:prefixLen], buf[strOff+strDataOff:strOff+strDataOff+prefixLen])
			copy(dst[prefixLen:prefixLen+4], merged[:])
			copy(dst[prefixLen+4:], extra[3:])
			h := fnv1aStringContinue(2166136261, dst)
			binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
			binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
			return off, nil
		}
		totalLen64 := uint64(sLen) + uint64(len(extra))
		if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		totalLen := uint32(totalLen64)
		sHash := a.getU32(strOff + strHashOff)
		off, err := a.allocRaw(KindString, strBaseSize+totalLen)
		if err != nil {
			return NullOffset, err
		}
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+totalLen]
		copy(dst[:sLen], buf[strOff+strDataOff:strOff+strDataOff+sLen])
		copy(dst[sLen:], extra)
		h := fnv1aStringContinue(sHash, extra)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}

	if hasWTF8SurrogateBoundary(extra, sData) {
		merged := encodeWTF8MergedSurrogate(extra, sData)
		totalLen64 := uint64(len(extra)-3) + 4 + uint64(sLen-3)
		if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		totalLen := uint32(totalLen64)
		off, err := a.allocRaw(KindString, strBaseSize+totalLen)
		if err != nil {
			return NullOffset, err
		}
		buf := a.buf
		dst := buf[off+strDataOff : off+strDataOff+totalLen]
		prefixLen := len(extra) - 3
		copy(dst[:prefixLen], extra[:prefixLen])
		copy(dst[prefixLen:prefixLen+4], merged[:])
		copy(dst[prefixLen+4:], buf[strOff+strDataOff+3:strOff+strDataOff+sLen])
		h := fnv1aStringContinue(2166136261, dst)
		binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
		binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
		return off, nil
	}
	totalLen64 := uint64(len(extra)) + uint64(sLen)
	if totalLen64 > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	totalLen := uint32(totalLen64)
	off, err := a.allocRaw(KindString, strBaseSize+totalLen)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	dst := buf[off+strDataOff : off+strDataOff+totalLen]
	copy(dst[:len(extra)], extra)
	copy(dst[len(extra):], buf[strOff+strDataOff:strOff+strDataOff+sLen])
	h := fnv1aStringContinue(2166136261, dst)
	binary.LittleEndian.PutUint32(buf[off+strLenOff:off+strLenOff+4], totalLen)
	binary.LittleEndian.PutUint32(buf[off+strHashOff:off+strHashOff+4], h)
	return off, nil
}

// ReadString returns the Go string content of a KindString cell at off.
func (a *Arena) ReadString(off uint32) string {
	n := a.getU32(off + strLenOff)
	return string(a.buf[off+strDataOff : off+strDataOff+n])
}

// StringLen returns the UTF-8 byte length of a KindString cell at off.
func (a *Arena) StringLen(off uint32) uint32 {
	return a.getU32(off + strLenOff)
}

// StringASCIILen returns the byte length of a KindString cell and true if all bytes
// are ASCII (< 0x80), in which case UTF-16 code unit length equals byte length.
func (a *Arena) StringASCIILen(off uint32) (uint32, bool) {
	buf := a.buf
	n := binary.LittleEndian.Uint32(buf[off+strLenOff : off+strLenOff+4])
	data := buf[off+strDataOff : off+strDataOff+n]
	i := uint32(0)
	for ; i+8 <= n; i += 8 {
		if (binary.LittleEndian.Uint64(data[i:i+8]) & 0x8080808080808080) != 0 {
			return 0, false
		}
	}
	for ; i < n; i++ {
		if data[i] >= 0x80 {
			return 0, false
		}
	}
	return n, true
}

// StringFirstByte returns the first UTF-8 byte of a KindString cell without allocating.
func (a *Arena) StringFirstByte(off uint32) (byte, bool) {
	if a.getU32(off+strLenOff) == 0 {
		return 0, false
	}
	return a.buf[off+strDataOff], true
}

// StringParseArrayIndex parses a KindString cell as a canonical ECMAScript array
// index (0 <= idx < 2^32-1) directly from arena bytes without allocating a Go string.
func (a *Arena) StringParseArrayIndex(off uint32) (uint32, bool) {
	n := a.getU32(off + strLenOff)
	if n == 0 || n > 10 {
		return 0, false
	}
	data := a.buf[off+strDataOff : off+strDataOff+n]
	if n > 1 && data[0] == '0' {
		return 0, false
	}
	var acc uint64
	for i := uint32(0); i < n; i++ {
		c := data[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		acc = acc*10 + uint64(c-'0')
	}
	if acc >= math.MaxUint32 {
		return 0, false
	}
	return uint32(acc), true
}

// StringHash returns the cached FNV-1a content hash of a KindString cell at off.
func (a *Arena) StringHash(off uint32) uint32 {
	return a.getU32(off + strHashOff)
}

// StringsEqual reports whether two KindString cells contain identical UTF-8 bytes.
func (a *Arena) StringsEqual(offA, offB uint32) bool {
	if offA == offB {
		return true
	}
	if a.getU32(offA+strHashOff) != a.getU32(offB+strHashOff) {
		return false
	}
	lenA := a.getU32(offA + strLenOff)
	lenB := a.getU32(offB + strLenOff)
	if lenA != lenB {
		return false
	}
	return bytes.Equal(
		a.buf[offA+strDataOff:offA+strDataOff+lenA],
		a.buf[offB+strDataOff:offB+strDataOff+lenB],
	)
}

func (a *Arena) stringEqualsGo(off uint32, s string) bool {
	buf := a.buf
	n := binary.LittleEndian.Uint32(buf[off+strLenOff : off+strLenOff+4])
	if int(n) != len(s) {
		return false
	}
	return string(buf[off+strDataOff:off+strDataOff+n]) == s
}

// FindInternedString looks up an already-interned string without allocating.
func (a *Arena) FindInternedString(s string) (uint32, bool) {
	h := fnv1aString(s)
	tableOff := a.GetRoot(RootAtomTable)
	if tableOff == NullOffset || a.CellKindOf(tableOff) != KindValueArray {
		return NullOffset, false
	}
	capVal := a.ValueArrayLen(tableOff)
	if capVal == 0 || (capVal&(capVal-1)) != 0 {
		return NullOffset, false
	}
	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		slot := a.ValueArrayGet(tableOff, (h+i)&mask)
		if !slot.IsString() {
			break
		}
		strOff := slot.RefOffset()
		if a.StringHash(strOff) == h && a.stringEqualsGo(strOff, s) {
			return strOff, true
		}
	}
	return NullOffset, false
}

// FindInternedCell looks up an already-interned string matching the KindString cell
// at strOff using its cached FNV-1a hash without allocating or rehashing.
func (a *Arena) FindInternedCell(strOff uint32) (uint32, bool) {
	if strOff == NullOffset || a.CellKindOf(strOff) != KindString {
		return NullOffset, false
	}
	tableOff := a.GetRoot(RootAtomTable)
	if tableOff == NullOffset || a.CellKindOf(tableOff) != KindValueArray {
		return NullOffset, false
	}
	buf := a.buf
	capVal := binary.LittleEndian.Uint32(buf[tableOff+vaLenOff : tableOff+vaLenOff+4])
	if capVal == 0 || (capVal&(capVal-1)) != 0 {
		return NullOffset, false
	}
	h := binary.LittleEndian.Uint32(buf[strOff+strHashOff : strOff+strHashOff+4])
	n := binary.LittleEndian.Uint32(buf[strOff+strLenOff : strOff+strLenOff+4])
	data := buf[strOff+strDataOff : strOff+strDataOff+n]
	mask := capVal - 1
	tableBase := tableOff + vaDataOff
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		slotOff := tableBase + idx*8
		slot := value.Value(binary.LittleEndian.Uint64(buf[slotOff : slotOff+8]))
		if !slot.IsString() {
			break
		}
		candOff := slot.RefOffset()
		if candOff == strOff {
			return candOff, true
		}
		if binary.LittleEndian.Uint32(buf[candOff+strHashOff:candOff+strHashOff+4]) == h &&
			binary.LittleEndian.Uint32(buf[candOff+strLenOff:candOff+strLenOff+4]) == n &&
			bytes.Equal(buf[candOff+strDataOff:candOff+strDataOff+n], data) {
			return candOff, true
		}
	}
	return NullOffset, false
}

// InternStringCell interns an existing KindString cell at strOff without copying or
// rehashing its bytes, returning the canonical interned KindString offset.
func (a *Arena) InternStringCell(strOff uint32) (uint32, error) {
	if strOff == NullOffset || a.CellKindOf(strOff) != KindString {
		return NullOffset, libcm.ErrUnsupportedSyntax
	}
	if (a.CellFlagsOf(strOff) & StrFlagInterned) != 0 {
		return strOff, nil
	}
	buf := a.buf
	h := binary.LittleEndian.Uint32(buf[strOff+strHashOff : strOff+strHashOff+4])
	n := binary.LittleEndian.Uint32(buf[strOff+strLenOff : strOff+strLenOff+4])
	data := buf[strOff+strDataOff : strOff+strDataOff+n]
	tableOff := a.GetRoot(RootAtomTable)
	var capVal uint32
	var insertIdx uint32
	hasInsertSlot := false
	if tableOff != NullOffset {
		capVal = binary.LittleEndian.Uint32(buf[tableOff+vaLenOff : tableOff+vaLenOff+4])
		mask := capVal - 1
		tableBase := tableOff + vaDataOff
		for i := uint32(0); i < capVal; i++ {
			idx := (h + i) & mask
			slotOff := tableBase + idx*8
			slot := value.Value(binary.LittleEndian.Uint64(buf[slotOff : slotOff+8]))
			if !slot.IsString() {
				insertIdx = idx
				hasInsertSlot = true
				break
			}
			candOff := slot.RefOffset()
			if candOff == strOff {
				return candOff, nil
			}
			if binary.LittleEndian.Uint32(buf[candOff+strHashOff:candOff+strHashOff+4]) == h &&
				binary.LittleEndian.Uint32(buf[candOff+strLenOff:candOff+strLenOff+4]) == n &&
				bytes.Equal(buf[candOff+strDataOff:candOff+strDataOff+n], data) {
				return candOff, nil
			}
		}
	}

	atomCount := a.getU32(rootsAtomCountOff)
	if tableOff == NullOffset || (atomCount+1)*4 > capVal*3 {
		newCap := initialAtomTableCap
		if capVal > 0 {
			if capVal > math.MaxUint32/2 {
				return NullOffset, libcm.ErrOutOfMemory
			}
			newCap = capVal * 2
		}
		newTable, err := a.AllocValueArray(newCap)
		if err != nil {
			return NullOffset, err
		}
		if tableOff != NullOffset {
			newMask := newCap - 1
			for i := uint32(0); i < capVal; i++ {
				slot := a.ValueArrayGet(tableOff, i)
				if !slot.IsString() {
					continue
				}
				oldStr := slot.RefOffset()
				oh := a.StringHash(oldStr)
				for probe := uint32(0); probe < newCap; probe++ {
					idx := (oh + probe) & newMask
					if !a.ValueArrayGet(newTable, idx).IsString() {
						a.ValueArraySet(newTable, idx, slot)
						break
					}
				}
			}
		}
		a.SetRoot(RootAtomTable, newTable)
		tableOff = newTable
		capVal = newCap
		hasInsertSlot = false
	}

	if hasInsertSlot {
		a.ValueArraySet(tableOff, insertIdx, value.StringRef(strOff))
		a.putU32(rootsAtomCountOff, atomCount+1)
		if strOff >= a.baseEnd {
			a.SetCellFlags(strOff, a.CellFlagsOf(strOff)|StrFlagInterned)
		}
		return strOff, nil
	}

	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		if !a.ValueArrayGet(tableOff, idx).IsString() {
			a.ValueArraySet(tableOff, idx, value.StringRef(strOff))
			a.putU32(rootsAtomCountOff, atomCount+1)
			if strOff >= a.baseEnd {
				a.SetCellFlags(strOff, a.CellFlagsOf(strOff)|StrFlagInterned)
			}
			return strOff, nil
		}
	}
	return NullOffset, libcm.ErrOutOfMemory
}

// InternString returns the deduplicated KindString arena offset for s, inserting
// it into the arena-resident atom table (rooted at RootAtomTable) if absent.
func (a *Arena) InternString(s string) (uint32, error) {
	h := fnv1aString(s)
	tableOff := a.GetRoot(RootAtomTable)
	var capVal uint32
	var insertIdx uint32
	hasInsertSlot := false
	if tableOff != NullOffset {
		buf := a.buf
		capVal = binary.LittleEndian.Uint32(buf[tableOff+vaLenOff : tableOff+vaLenOff+4])
		mask := capVal - 1
		tableBase := tableOff + vaDataOff
		for i := uint32(0); i < capVal; i++ {
			idx := (h + i) & mask
			slotOff := tableBase + idx*8
			slot := value.Value(binary.LittleEndian.Uint64(buf[slotOff : slotOff+8]))
			if !slot.IsString() {
				insertIdx = idx
				hasInsertSlot = true
				break
			}
			strOff := slot.RefOffset()
			if binary.LittleEndian.Uint32(buf[strOff+strHashOff:strOff+strHashOff+4]) == h {
				n := binary.LittleEndian.Uint32(buf[strOff+strLenOff : strOff+strLenOff+4])
				if int(n) == len(s) && string(buf[strOff+strDataOff:strOff+strDataOff+n]) == s {
					return strOff, nil
				}
			}
		}
	}

	// Allocate the string first so OOM never leaves a mutated atom table.
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	strOff, err := a.allocStringWithHash(s, h)
	if err != nil {
		return NullOffset, err
	}

	atomCount := a.getU32(rootsAtomCountOff)
	if tableOff == NullOffset || (atomCount+1)*4 > capVal*3 {
		newCap := initialAtomTableCap
		if capVal > 0 {
			if capVal > math.MaxUint32/2 {
				return NullOffset, libcm.ErrOutOfMemory
			}
			newCap = capVal * 2
		}
		if zealRetry {
			a.gcZealSkip = 1
		}
		newTable, err := a.AllocValueArray(newCap)
		if err != nil {
			return NullOffset, err
		}
		// Rehash existing atoms into newTable.
		if tableOff != NullOffset {
			newMask := newCap - 1
			for i := uint32(0); i < capVal; i++ {
				slot := a.ValueArrayGet(tableOff, i)
				if !slot.IsString() {
					continue
				}
				oldStr := slot.RefOffset()
				oh := a.StringHash(oldStr)
				for probe := uint32(0); probe < newCap; probe++ {
					idx := (oh + probe) & newMask
					if !a.ValueArrayGet(newTable, idx).IsString() {
						a.ValueArraySet(newTable, idx, slot)
						break
					}
				}
			}
		}
		a.SetRoot(RootAtomTable, newTable)
		tableOff = newTable
		capVal = newCap
		hasInsertSlot = false
	}

	if hasInsertSlot {
		a.ValueArraySet(tableOff, insertIdx, value.StringRef(strOff))
		a.putU32(rootsAtomCountOff, atomCount+1)
		if strOff >= a.baseEnd {
			a.SetCellFlags(strOff, a.CellFlagsOf(strOff)|StrFlagInterned)
		}
		return strOff, nil
	}

	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		if !a.ValueArrayGet(tableOff, idx).IsString() {
			a.ValueArraySet(tableOff, idx, value.StringRef(strOff))
			a.putU32(rootsAtomCountOff, atomCount+1)
			if strOff >= a.baseEnd {
				a.SetCellFlags(strOff, a.CellFlagsOf(strOff)|StrFlagInterned)
			}
			return strOff, nil
		}
	}
	return NullOffset, libcm.ErrOutOfMemory
}

// AtomCount returns the number of interned strings currently in the atom table.
func (a *Arena) AtomCount() uint32 {
	return a.getU32(rootsAtomCountOff)
}

// ---- ValueArray ----

// AllocValueArray allocates a KindValueArray cell with both length and capacity
// initialized to length (all slots zeroed to Value(0) == +0.0).
func (a *Arena) AllocValueArray(length uint32) (uint32, error) {
	return a.AllocValueArrayCap(length, length)
}

// AllocValueArrayCap allocates a KindValueArray cell with initial length and capacity.
func (a *Arena) AllocValueArrayCap(length, capacity uint32) (uint32, error) {
	if length > capacity {
		capacity = length
	}
	if capacity > maxValueArrayCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindValueArray, vaBaseSize+capacity*8)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if length != 0 {
		binary.LittleEndian.PutUint32(buf[off+vaLenOff:off+vaLenOff+4], length)
	}
	binary.LittleEndian.PutUint32(buf[off+vaCapOff:off+vaCapOff+4], capacity)
	return off, nil
}

// ValueArrayLen returns the logical length of a KindValueArray cell.
func (a *Arena) ValueArrayLen(off uint32) uint32 {
	return a.getU32(off + vaLenOff)
}

// ValueArrayCap returns the allocated capacity of a KindValueArray cell.
func (a *Arena) ValueArrayCap(off uint32) uint32 {
	return a.getU32(off + vaCapOff)
}

// SetValueArrayLen updates the logical length of a KindValueArray cell (clamped to cap).
// Any slots removed by shrinking are zeroed so dead refs are not retained.
func (a *Arena) SetValueArrayLen(off, newLen uint32) {
	capVal := a.getU32(off + vaCapOff)
	if newLen > capVal {
		newLen = capVal
	}
	oldLen := a.getU32(off + vaLenOff)
	if newLen < oldLen {
		clear(a.buf[off+vaDataOff+newLen*8 : off+vaDataOff+oldLen*8])
	}
	a.putU32(off+vaLenOff, newLen)
}

// ValueArrayGetRef reads the uint32 arena offset payload from slot idx of a trusted KindValueArray.
func (a *Arena) ValueArrayGetRef(off, idx uint32) uint32 {
	return uint32(LEU64(a.buf[off+vaDataOff+idx*8:]))
}

// ValueArrayGet reads element idx from a KindValueArray cell.
// Returns value.Undefined() if off is invalid or idx is out of bounds.
func (a *Arena) ValueArrayGet(off, idx uint32) value.Value {
	buf := a.buf
	elemOff := uint64(off) + uint64(vaDataOff) + uint64(idx)*8
	if off == NullOffset || elemOff+8 > uint64(len(buf)) || idx >= LEU32(buf[uint64(off)+uint64(vaCapOff):]) {
		return value.Undefined()
	}
	return value.Value(LEU64(buf[elemOff:]))
}

// ValueArraySet writes element idx in a KindValueArray cell.
// Out-of-bounds indices are ignored rather than panicking.
func (a *Arena) ValueArraySet(off, idx uint32, v value.Value) {
	buf := a.buf
	elemOff := uint64(off) + uint64(vaDataOff) + uint64(idx)*8
	if off == NullOffset || elemOff+8 > uint64(len(buf)) || idx >= LEU32(buf[off+vaCapOff:]) {
		return
	}
	LEPutU64(buf[elemOff:], uint64(v))
	if off < a.baseEnd {
		if wi := elemOff >> (baseCardShift + 6); int(wi) < len(a.dirtyBase) {
			a.dirtyBase[wi] |= 1 << ((elemOff >> baseCardShift) & 63)
		}
	}
}

// ---- ByteArray ----

// AllocByteArray allocates a KindByteArray cell and copies b into it.
func (a *Arena) AllocByteArray(b []byte) (uint32, error) {
	if uint64(len(b)) > uint64(math.MaxUint32-baBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	byteLen := uint32(len(b))
	off, err := a.allocRaw(KindByteArray, baBaseSize+byteLen)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+baLenOff, byteLen)
	copy(a.buf[off+baDataOff:off+baDataOff+byteLen], b)
	return off, nil
}

// ReadByteArray returns a fresh copy of the bytes stored in a KindByteArray cell.
func (a *Arena) ReadByteArray(off uint32) []byte {
	n := a.getU32(off + baLenOff)
	out := make([]byte, n)
	copy(out, a.buf[off+baDataOff:off+baDataOff+n])
	return out
}

// ByteArrayLen returns the byte length of a KindByteArray cell.
func (a *Arena) ByteArrayLen(off uint32) uint32 {
	return a.getU32(off + baLenOff)
}

// AllocZeroByteArray allocates a zero-initialized KindByteArray cell of byteLen bytes.
func (a *Arena) AllocZeroByteArray(byteLen uint32) (uint32, error) {
	if uint64(byteLen) > uint64(math.MaxUint32-baBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindByteArray, baBaseSize+byteLen)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+baLenOff, byteLen)
	return off, nil
}

// ByteArraySlice returns a direct slice view into the KindByteArray payload in a.buf.
// Callers MUST NOT retain this slice across arena allocations or GC cycles.
func (a *Arena) ByteArraySlice(off uint32) []byte {
	n := a.getU32(off + baLenOff)
	return a.buf[off+baDataOff : off+baDataOff+n]
}

// ---- BigInt ----

// AllocBigInt allocates a canonical KindBigInt cell from a sign flag and big-endian magnitude bytes.
func (a *Arena) AllocBigInt(neg bool, mag []byte) (uint32, error) {
	// Strip leading zero bytes for canonical representation.
	i := 0
	for i < len(mag) && mag[i] == 0 {
		i++
	}
	mag = mag[i:]
	if len(mag) == 0 {
		neg = false
	}
	if uint64(len(mag)) > uint64(MaxBigIntBytes) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	byteLen := uint32(len(mag))
	off, err := a.allocRaw(KindBigInt, biBaseSize+byteLen)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+biLenOff, byteLen)
	if neg {
		a.putU32(off+biSignOff, 1)
	} else {
		a.putU32(off+biSignOff, 0)
	}
	copy(a.buf[off+biDataOff:off+biDataOff+byteLen], mag)
	return off, nil
}

// BigIntSign reports whether the KindBigInt cell at off is negative.
func (a *Arena) BigIntSign(off uint32) bool {
	return a.getU32(off+biSignOff) != 0
}

// BigIntBytes returns a direct slice view of the big-endian magnitude bytes of a KindBigInt cell.
// Callers MUST NOT mutate the returned slice or retain it across arena allocations/GC.
func (a *Arena) BigIntBytes(off uint32) []byte {
	n := a.getU32(off + biLenOff)
	return a.buf[off+biDataOff : off+biDataOff+n]
}

// ---- Dense JS Array ----

// AllocArray allocates a KindArray cell with an optional initial backing capacity.
// When initialCap > 0, combined headroom for both the KindValueArray backing
// store and KindArray header is verified upfront so an OOM failure never leaves
// an orphaned backing allocation consuming arena space.
func (a *Arena) AllocArray(initialCap uint32) (uint32, error) {
	var elems uint32
	if initialCap > 0 {
		if initialCap > maxValueArrayCap || uint64(Align8(vaBaseSize+initialCap*8))+uint64(Align8(arrCellSize)) > uint64(a.RemainingBytes()) {
			return NullOffset, libcm.ErrOutOfMemory
		}
		var err error
		elems, err = a.AllocValueArrayCap(0, initialCap)
		if err != nil {
			return NullOffset, err
		}
		if a.gcZeal != 0 {
			a.gcZealSkip = 1
		}
	}
	off, err := a.allocRaw(KindArray, arrCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if proto := a.GetRoot(RootArrayProto); proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+arrProtoOff:off+arrProtoOff+4], proto)
	}
	if elems != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+arrElemsOff:off+arrElemsOff+4], elems)
	}
	return off, nil
}

// TryAllocPairArray allocates a fresh 2-element dense KindArray initialized with [a0, a1]
// in a single bounds-checked bump without triggering GC, buffer growth, or GCZeal faults.
func (a *Arena) TryAllocPairArray(a0, a1 value.Value) (uint32, bool) {
	if a.gcZeal != 0 {
		return NullOffset, false
	}
	const vaSize = vaBaseSize + 16     // 32B (8-byte aligned)
	const total = vaSize + arrCellSize // 56B (8-byte aligned)
	top := a.top
	buf := a.buf
	if uint64(top)+uint64(total) > uint64(len(buf)) || uint64(top)+uint64(total) > uint64(a.heapLimit()) {
		return NullOffset, false
	}
	needed := top + total
	off := top + vaSize
	a.top = needed
	s := buf[top:needed]
	LEPutU64(s[0:8], uint64(KindValueArray)|(uint64(vaSize)<<32))
	LEPutU64(s[vaLenOff:vaLenOff+8], 2|(uint64(2)<<32))
	LEPutU64(s[vaDataOff:vaDataOff+8], uint64(a0))
	LEPutU64(s[vaDataOff+8:vaDataOff+16], uint64(a1))
	arr := s[vaSize:]
	LEPutU64(arr[0:8], uint64(KindArray)|(uint64(arrCellSize)<<32))
	if proto := a.GetRoot(RootArrayProto); proto != NullOffset {
		LEPutU32(arr[arrProtoOff:arrProtoOff+4], proto)
	}
	LEPutU64(arr[arrElemsOff:arrElemsOff+8], uint64(top)|(uint64(2)<<32))
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return off, true
}

// AllocPairArray allocates a fresh 2-element dense KindArray initialized with [a0, a1].
func (a *Arena) AllocPairArray(a0, a1 value.Value) (uint32, error) {
	if off, ok := a.TryAllocPairArray(a0, a1); ok {
		return off, nil
	}
	const totalBytes = uint64(vaBaseSize+16) + uint64(arrCellSize)
	if totalBytes > uint64(a.RemainingBytes()) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	elems, err := a.AllocValueArrayCap(2, 2)
	if err != nil {
		return NullOffset, err
	}
	if zealRetry {
		a.gcZealSkip = 1
	}
	off, err := a.allocRaw(KindArray, arrCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if proto := a.GetRoot(RootArrayProto); proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+arrProtoOff:off+arrProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+arrElemsOff:off+arrElemsOff+4], elems)
	binary.LittleEndian.PutUint32(buf[off+arrLenOff:off+arrLenOff+4], 2)
	data := buf[elems+vaDataOff : elems+vaDataOff+16]
	binary.LittleEndian.PutUint64(data[0:8], uint64(a0))
	binary.LittleEndian.PutUint64(data[8:16], uint64(a1))
	return off, nil
}

// AllocDenseArray allocates a fresh KindArray cell of logical length n with
// n backing slots pre-initialized to value.Undefined() (GC-safe before filling).
func (a *Arena) AllocDenseArray(n uint32) (uint32, error) {
	if n == 0 {
		return a.AllocArray(0)
	}
	if n > maxValueArrayCap {
		return NullOffset, libcm.ErrOutOfMemory
	}
	totalBytes := uint64(Align8(vaBaseSize+n*8)) + uint64(Align8(arrCellSize))
	if totalBytes > uint64(a.RemainingBytes()) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	elems, err := a.AllocValueArrayCap(n, n)
	if err != nil {
		return NullOffset, err
	}
	if zealRetry {
		a.gcZealSkip = 1
	}
	off, err := a.allocRaw(KindArray, arrCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if proto := a.GetRoot(RootArrayProto); proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+arrProtoOff:off+arrProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+arrElemsOff:off+arrElemsOff+4], elems)
	binary.LittleEndian.PutUint32(buf[off+arrLenOff:off+arrLenOff+4], n)
	undef := uint64(value.Undefined())
	data := buf[elems+vaDataOff : elems+vaDataOff+n*8]
	for i := uint32(0); i < n; i++ {
		binary.LittleEndian.PutUint64(data[i*8:i*8+8], undef)
	}
	return off, nil
}

// ArraySetDense overwrites an already-allocated dense slot idx < ArrayDenseLen(arrOff).
// Caller must guarantee arrOff is a KindArray >= baseEnd (or call ArraySet otherwise)
// and idx < dense backing length.
func (a *Arena) ArraySetDense(arrOff, idx uint32, val value.Value) {
	elems := a.getU32(arrOff + arrElemsOff)
	a.ValueArraySet(elems, idx, val)
}

// SetArrayThreeProps attaches a fresh cap-4 KindPropTable with three PropFlagDefault
// properties to a freshly allocated KindArray (arrOff >= baseEnd, no existing propTable)
// in one pass. Returns (false, nil) if arrOff already has a propTable or is in base image.
func (a *Arena) SetArrayThreeProps(
	arrOff uint32,
	k1 uint32, v1 value.Value,
	k2 uint32, v2 value.Value,
	k3 uint32, v3 value.Value,
) (bool, error) {
	if arrOff < a.baseEnd || a.getU32(arrOff+arrPropTableOff) != NullOffset {
		return false, nil
	}
	const propCap uint32 = 4
	ptOff, err := a.allocPropTable(propCap)
	if err != nil {
		return false, err
	}
	buf := a.buf
	binary.LittleEndian.PutUint32(buf[arrOff+arrPropTableOff:arrOff+arrPropTableOff+4], ptOff)

	const mask = propCap - 1
	s1 := a.propKeyHash(k1) & mask
	s2 := a.propKeyHash(k2) & mask
	if s2 == s1 {
		s2 = (s2 + 1) & mask
	}
	s3 := a.propKeyHash(k3) & mask
	for s3 == s1 || s3 == s2 {
		s3 = (s3 + 1) & mask
	}

	const baseFlags = (PropFlagDefault & 0xFF) | propFlagLive
	base := ptOff + ptEntriesOff
	entries := buf[base : base+propCap*ptEntrySize]

	o1 := s1 * ptEntrySize
	e1 := entries[o1 : o1+ptEntrySize]
	binary.LittleEndian.PutUint32(e1[ptEntryKeyOff:ptEntryKeyOff+4], k1)
	binary.LittleEndian.PutUint32(e1[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(1<<propOrderShift))
	binary.LittleEndian.PutUint64(e1[ptEntryValOff:ptEntryValOff+8], uint64(v1))

	o2 := s2 * ptEntrySize
	e2 := entries[o2 : o2+ptEntrySize]
	binary.LittleEndian.PutUint32(e2[ptEntryKeyOff:ptEntryKeyOff+4], k2)
	binary.LittleEndian.PutUint32(e2[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(2<<propOrderShift))
	binary.LittleEndian.PutUint64(e2[ptEntryValOff:ptEntryValOff+8], uint64(v2))

	o3 := s3 * ptEntrySize
	e3 := entries[o3 : o3+ptEntrySize]
	binary.LittleEndian.PutUint32(e3[ptEntryKeyOff:ptEntryKeyOff+4], k3)
	binary.LittleEndian.PutUint32(e3[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(3<<propOrderShift))
	binary.LittleEndian.PutUint64(e3[ptEntryValOff:ptEntryValOff+8], uint64(v3))

	hdr := buf[ptOff : ptOff+ptEntriesOff]
	binary.LittleEndian.PutUint32(hdr[ptCountOff:ptCountOff+4], 3)
	binary.LittleEndian.PutUint32(hdr[ptNextOrderOff:ptNextOrderOff+4], 3)
	return true, nil
}

// ArrayProto returns the prototype offset of a KindArray cell.
func (a *Arena) ArrayProto(arrOff uint32) uint32 {
	return a.getU32(arrOff + arrProtoOff)
}

// SetArrayProto sets the prototype offset of a KindArray cell.
func (a *Arena) SetArrayProto(arrOff, protoOff uint32) {
	a.notePrototypeMutation(arrOff)
	a.putU32(arrOff+arrProtoOff, protoOff)
}

// ArrayLen returns the logical length of a KindArray cell.
func (a *Arena) ArrayLen(arrOff uint32) uint32 {
	return a.getU32(arrOff + arrLenOff)
}

// SetArrayLen shrinks or updates the logical length of a KindArray cell.
// When shrinking, removed backing slots are cleared so dead references are not retained.
func (a *Arena) SetArrayLen(arrOff, newLen uint32) {
	a.notePrototypeMutation(arrOff)
	a.putU32(arrOff+arrLenOff, newLen)
	elems := a.getU32(arrOff + arrElemsOff)
	if elems != NullOffset && newLen < a.ValueArrayLen(elems) {
		a.SetValueArrayLen(elems, newLen)
	}
}

// ArrayPropTable returns the optional KindPropTable offset of a KindArray cell (NullOffset if none).
func (a *Arena) ArrayPropTable(arrOff uint32) uint32 {
	return a.getU32(arrOff + arrPropTableOff)
}

// ArrayDenseLen returns the number of backing slots currently materialized in a KindArray (<= ArrayLen).
func (a *Arena) ArrayDenseLen(arrOff uint32) uint32 {
	n := a.getU32(arrOff + arrLenOff)
	elems := a.getU32(arrOff + arrElemsOff)
	if elems == NullOffset {
		return 0
	}
	vl := a.ValueArrayLen(elems)
	if vl < n {
		return vl
	}
	return n
}

// ArrayHasDenseElem reports whether idx holds a non-hole element in the dense backing array.
func (a *Arena) ArrayHasDenseElem(arrOff, idx uint32) (value.Value, bool) {
	buf := a.buf
	el := LEU64(buf[arrOff+arrElemsOff:])
	elems, arrLen := uint32(el), uint32(el>>32)
	if elems != NullOffset && idx < arrLen && idx < LEU32(buf[elems+vaLenOff:]) {
		v := value.Value(LEU64(buf[elems+vaDataOff+idx*8:]))
		if v != value.Hole() {
			return v, true
		}
	}
	return value.Undefined(), false
}

// ArrayClearDenseElem writes value.Hole() into the dense backing slot at idx if present.
func (a *Arena) ArrayClearDenseElem(arrOff, idx uint32) {
	a.notePrototypeMutation(arrOff)
	elems := a.getU32(arrOff + arrElemsOff)
	if elems != NullOffset && idx < a.ValueArrayLen(elems) {
		a.ValueArraySet(elems, idx, value.Hole())
	}
}

// ArrayGet returns the element at idx in a KindArray cell, or value.Undefined()
// if idx is out of bounds or holds a sparse hole.
func (a *Arena) ArrayGet(arrOff, idx uint32) value.Value {
	if idx >= a.getU32(arrOff+arrLenOff) {
		return value.Undefined()
	}
	elems := a.getU32(arrOff + arrElemsOff)
	if elems == NullOffset || idx >= a.ValueArrayLen(elems) {
		return value.Undefined()
	}
	v := a.ValueArrayGet(elems, idx)
	if v.IsHole() {
		return value.Undefined()
	}
	return v
}

// ArraySet writes val at idx in a KindArray cell, automatically growing the
// backing KindValueArray within the arena if necessary. Any intermediate gap
// slots are filled with value.Hole().
func (a *Arena) ArraySet(arrOff, idx uint32, val value.Value) error {
	a.notePrototypeMutation(arrOff)
	if idx == math.MaxUint32 {
		return libcm.ErrOutOfMemory
	}
	needed := idx + 1
	elems := a.getU32(arrOff + arrElemsOff)
	var oldCap, oldLen uint32
	if elems != NullOffset {
		oldCap = a.ValueArrayCap(elems)
		oldLen = a.ValueArrayLen(elems)
	}

	if needed > maxValueArrayCap {
		return libcm.ErrOutOfMemory
	}
	if needed > oldCap {
		var newCap uint32
		if oldCap > maxValueArrayCap/2 {
			newCap = maxValueArrayCap
		} else {
			newCap = oldCap * 2
		}
		if newCap < 4 {
			newCap = 4
		}
		if newCap < needed {
			newCap = needed
		}
		newElems, err := a.AllocValueArrayCap(oldLen, newCap)
		if err != nil {
			return err
		}
		if elems != NullOffset && oldLen > 0 {
			copy(
				a.buf[newElems+vaDataOff:newElems+vaDataOff+oldLen*8],
				a.buf[elems+vaDataOff:elems+vaDataOff+oldLen*8],
			)
		}
		a.putU32(arrOff+arrElemsOff, newElems)
		elems = newElems
	}

	if idx > oldLen {
		hole := value.Hole()
		for i := oldLen; i < idx; i++ {
			a.ValueArraySet(elems, i, hole)
		}
	}
	a.ValueArraySet(elems, idx, val)
	if needed > oldLen {
		a.putU32(elems+vaLenOff, needed)
	}
	if needed > a.getU32(arrOff+arrLenOff) {
		a.putU32(arrOff+arrLenOff, needed)
	}
	return nil
}

// ArrayPush appends val to the end of a KindArray cell and returns its new length.
func (a *Arena) ArrayPush(arrOff uint32, val value.Value) (uint32, error) {
	idx := a.getU32(arrOff + arrLenOff)
	if err := a.ArraySet(arrOff, idx, val); err != nil {
		return 0, err
	}
	return idx + 1, nil
}

// ---- JS Object & Open-Addressed PropTable ----

// AllocObject allocates a KindObject cell with the given prototype offset (or NullOffset).
func (a *Arena) AllocObject(proto uint32) (uint32, error) {
	off, err := a.allocRaw(KindObject, objCellSize)
	if err != nil {
		return NullOffset, err
	}
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(a.buf[off+objProtoOff:off+objProtoOff+4], proto)
	}
	return off, nil
}

// PropTableCapForCount returns the smallest power-of-two property table capacity
// (>= 2) that holds count properties without exceeding the 75% load factor.
// Returns 0 when count == 0.
func PropTableCapForCount(count uint32) uint32 {
	if count == 0 {
		return 0
	}
	const maxPreallocCap uint32 = 1 << 20
	minCap64 := (uint64(count)*4 + 2) / 3
	if minCap64 >= uint64(maxPreallocCap) {
		return maxPreallocCap
	}
	minCap := uint32(minCap64)
	if minCap <= 2 {
		return 2
	}
	return uint32(1) << bits.Len32(minCap-1)
}

// PropTableByteSize returns the arena byte size of a KindPropTable with propCap entries.
// Returns math.MaxUint32 if propCap would overflow uint32 allocation bounds.
func PropTableByteSize(propCap uint32) uint32 {
	if uint64(propCap) > uint64(math.MaxUint32-ptBaseSize-7)/uint64(ptEntrySize) {
		return math.MaxUint32
	}
	return ptBaseSize + propCap*ptEntrySize
}

// AllocObjectWithPropCap allocates a KindObject cell with a pre-sized KindPropTable
// (e.g. capacity 2 for single-slot native function objects).
func (a *Arena) AllocObjectWithPropCap(proto, propCap uint32) (uint32, error) {
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	ptOff, err := a.allocPropTable(propCap)
	if err != nil {
		return NullOffset, err
	}
	if zealRetry {
		a.gcZealSkip = 1
	}
	off, err := a.allocRaw(KindObject, objCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+objProtoOff:off+objProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+objPropTableOff:off+objPropTableOff+4], ptOff)
	return off, nil
}

// TryAllocLiteralObject allocates a fresh KindObject with a pre-sized KindPropTable
// in one bounds-checked fast path without triggering GC or buffer growth.
// Returns (NullOffset, false) if GC zeal is active, headroom is insufficient, or buf would grow.
func (a *Arena) TryAllocLiteralObject(proto, propCap uint32) (uint32, bool) {
	off, _, ok := a.TryAllocLiteralObjectWithPT(proto, propCap)
	return off, ok
}

// TryAllocLiteralObjectWithPT allocates a fresh KindObject and its pre-sized KindPropTable
// in one bounds-checked fast path, returning both (objOff, ptOff, true) on hit.
func (a *Arena) TryAllocLiteralObjectWithPT(proto, propCap uint32) (uint32, uint32, bool) {
	if a.gcZeal != 0 || propCap == 0 || (propCap&(propCap-1)) != 0 || uint64(propCap) > 268435454 {
		return NullOffset, NullOffset, false
	}
	ptSize := ptBaseSize + propCap*ptEntrySize // 24 + 16*cap (already 8-byte aligned)
	total := ptSize + objCellSize              // 16 is already 8-byte aligned
	top := a.top
	off := top + ptSize
	limit := a.heapLimit()
	buf := a.buf
	if top < a.baseEnd || off <= a.maxWatchedPrototype ||
		uint64(top)+uint64(ptSize)+1024 > uint64(limit) || uint64(top)+uint64(total) > uint64(len(buf)) {
		return NullOffset, NullOffset, false
	}
	needed := top + total
	a.top = needed
	// Invariant: buf[top:needed] is already zeroed.
	s := buf[top:needed]
	LEPutU64(s[0:8], uint64(KindPropTable)|(uint64(ptSize)<<32))
	LEPutU32(s[ptCapOff:ptCapOff+4], propCap)
	obj := s[ptSize : ptSize+objCellSize]
	LEPutU64(obj[0:8], uint64(KindObject)|(uint64(objCellSize)<<32))
	if proto != NullOffset {
		LEPutU32(obj[objProtoOff:objProtoOff+4], proto)
	}
	LEPutU32(obj[objPropTableOff:objPropTableOff+4], top)
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return off, top, true
}

// TryAllocObjectWithSingleProp allocates a fresh KindObject (with header objFlags)
// and a pre-sized KindPropTable (power-of-two propCap >= 2) containing a single
// initial property in one bounds-checked fast path without triggering GC or buffer growth.
// Returns (NullOffset, false) if GC zeal is active, headroom is insufficient, or buf would grow.
func (a *Arena) TryAllocObjectWithSingleProp(
	proto, propCap, keyAtom uint32,
	val value.Value,
	propFlags uint32,
	objFlags uint16,
) (uint32, bool) {
	if a.gcZeal != 0 || propCap < 2 || (propCap&(propCap-1)) != 0 {
		return NullOffset, false
	}
	ptBytes := PropTableByteSize(propCap)
	if ptBytes >= math.MaxUint32-1024 || a.RemainingBytes() < ptBytes+1024 {
		return NullOffset, false
	}
	ptSize := Align8(ptBytes)
	objSize := Align8(objCellSize)
	needed := a.top + ptSize + objSize
	buf := a.buf
	if needed > uint32(len(buf)) {
		return NullOffset, false
	}
	ptOff := a.top
	off := ptOff + ptSize
	a.top = needed
	// Invariant: buf[ptOff:needed] is already zeroed.
	a.writeHeader(ptOff, KindPropTable, 0, ptSize)
	binary.LittleEndian.PutUint32(buf[ptOff+ptCapOff:ptOff+ptCapOff+4], propCap)
	a.writeHeader(off, KindObject, objFlags, objSize)
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+objProtoOff:off+objProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+objPropTableOff:off+objPropTableOff+4], ptOff)
	h := a.propKeyHash(keyAtom)
	eOff := ptOff + ptEntriesOff + (h&(propCap-1))*ptEntrySize
	binary.LittleEndian.PutUint32(buf[ptOff+ptNextOrderOff:ptOff+ptNextOrderOff+4], 1)
	binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], keyAtom)
	binary.LittleEndian.PutUint32(buf[eOff+ptEntryFlgOff:eOff+ptEntryFlgOff+4], (propFlags&0xFF)|propFlagLive|(1<<propOrderShift))
	binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:eOff+ptEntryValOff+8], uint64(val))
	binary.LittleEndian.PutUint32(buf[ptOff+ptCountOff:ptOff+ptCountOff+4], 1)
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return off, true
}

// AllocObjectWithSinglePropFlags allocates a KindObject cell (with header objFlags)
// and a pre-sized KindPropTable (power-of-two propCap >= 2) containing its initial property.
func (a *Arena) AllocObjectWithSinglePropFlags(
	proto, propCap, keyAtom uint32,
	val value.Value,
	propFlags uint32,
	objFlags uint16,
) (uint32, error) {
	if off, ok := a.TryAllocObjectWithSingleProp(proto, propCap, keyAtom, val, propFlags, objFlags); ok {
		return off, nil
	}
	off, err := a.AllocObjectWithSingleProp(proto, propCap, keyAtom, val, propFlags)
	if err != nil {
		return NullOffset, err
	}
	if objFlags != 0 {
		binary.LittleEndian.PutUint16(a.buf[off+2:off+4], objFlags)
	}
	return off, nil
}

// AllocObjectWithSingleProp allocates a KindObject cell with a pre-sized KindPropTable
// (power-of-two propCap >= 2) and inserts its initial property in one pass.
func (a *Arena) AllocObjectWithSingleProp(proto, propCap, keyAtom uint32, val value.Value, flags uint32) (uint32, error) {
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	ptOff, err := a.allocPropTable(propCap)
	if err != nil {
		return NullOffset, err
	}
	if zealRetry {
		a.gcZealSkip = 1
	}
	off, err := a.allocRaw(KindObject, objCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+objProtoOff:off+objProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+objPropTableOff:off+objPropTableOff+4], ptOff)
	h := a.propKeyHash(keyAtom)
	eOff := ptOff + ptEntriesOff + (h&(propCap-1))*ptEntrySize
	binary.LittleEndian.PutUint32(buf[ptOff+ptNextOrderOff:ptOff+ptNextOrderOff+4], 1)
	binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], keyAtom)
	binary.LittleEndian.PutUint32(buf[eOff+ptEntryFlgOff:eOff+ptEntryFlgOff+4], (flags&0xFF)|propFlagLive|(1<<propOrderShift))
	binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:eOff+ptEntryValOff+8], uint64(val))
	binary.LittleEndian.PutUint32(buf[ptOff+ptCountOff:ptOff+ptCountOff+4], 1)
	return off, nil
}

// AllocIterObject allocates a KindObject cell with header flags objFlags and a
// pre-sized KindPropTable (power-of-two propCap >= 4) initialized with the three
// internal iterator slots (kind, target, index) in canonical probe positions.
// TryAllocIterObject4 allocates a KindObject iterator cell and a 4-slot KindPropTable
// initialized with (kind, target, index) in a single bump without GC, growth, or GCZeal.
func (a *Arena) TryAllocIterObject4(
	proto, kindAtom, targetAtom, idxAtom uint32,
	kindVal, targetVal, idxVal value.Value,
	objFlags uint16,
) (uint32, bool) {
	if a.gcZeal != 0 {
		return NullOffset, false
	}
	const ptSize = ptBaseSize + 4*ptEntrySize // 88B (8-byte aligned)
	const total = ptSize + objCellSize        // 104B (8-byte aligned)
	top := a.top
	buf := a.buf
	bufLen := uint64(len(buf))
	if uint64(top)+uint64(total) > bufLen || uint64(top)+uint64(total) > uint64(a.heapLimit()) ||
		uint64(kindAtom)+uint64(strDataOff) > bufLen ||
		uint64(targetAtom)+uint64(strDataOff) > bufLen ||
		uint64(idxAtom)+uint64(strDataOff) > bufLen ||
		buf[kindAtom] != byte(KindString) || buf[targetAtom] != byte(KindString) || buf[idxAtom] != byte(KindString) {
		return NullOffset, false
	}
	needed := top + total
	off := top + ptSize
	a.top = needed
	s := buf[top:needed]
	LEPutU64(s[0:8], uint64(KindPropTable)|(uint64(ptSize)<<32))
	LEPutU64(s[ptCountOff:ptCountOff+8], 3|(uint64(4)<<32))
	LEPutU32(s[ptNextOrderOff:ptNextOrderOff+4], 3)

	s1 := LEU32(buf[kindAtom+strHashOff:]) & 3
	s2 := LEU32(buf[targetAtom+strHashOff:]) & 3
	if s2 == s1 {
		s2 = (s2 + 1) & 3
	}
	s3 := LEU32(buf[idxAtom+strHashOff:]) & 3
	for s3 == s1 || s3 == s2 {
		s3 = (s3 + 1) & 3
	}
	const baseFlags = uint64((PropFlagDefault & 0xFF) | propFlagLive)
	entries := s[ptEntriesOff : ptEntriesOff+4*ptEntrySize]
	o1 := s1 * ptEntrySize
	LEPutU64(entries[o1:o1+8], uint64(kindAtom)|((baseFlags|(1<<propOrderShift))<<32))
	LEPutU64(entries[o1+8:o1+16], uint64(kindVal))
	o2 := s2 * ptEntrySize
	LEPutU64(entries[o2:o2+8], uint64(targetAtom)|((baseFlags|(2<<propOrderShift))<<32))
	LEPutU64(entries[o2+8:o2+16], uint64(targetVal))
	o3 := s3 * ptEntrySize
	LEPutU64(entries[o3:o3+8], uint64(idxAtom)|((baseFlags|(3<<propOrderShift))<<32))
	LEPutU64(entries[o3+8:o3+16], uint64(idxVal))

	obj := s[ptSize:]
	LEPutU64(obj[0:8], uint64(KindObject)|(uint64(objFlags)<<16)|(uint64(objCellSize)<<32))
	if proto != NullOffset {
		LEPutU32(obj[objProtoOff:objProtoOff+4], proto)
	}
	LEPutU32(obj[objPropTableOff:objPropTableOff+4], top)
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return off, true
}

func (a *Arena) AllocIterObject(
	proto, propCap, kindAtom, targetAtom, idxAtom uint32,
	kindVal, targetVal, idxVal value.Value,
	objFlags uint16,
) (uint32, error) {
	if propCap <= 4 {
		propCap = 4
		if off, ok := a.TryAllocIterObject4(proto, kindAtom, targetAtom, idxAtom, kindVal, targetVal, idxVal, objFlags); ok {
			return off, nil
		}
	}
	zealRetry := a.gcZeal != 0 && a.gcZealSkip > 0
	ptOff, err := a.allocPropTable(propCap)
	if err != nil {
		return NullOffset, err
	}
	if zealRetry {
		a.gcZealSkip = 1
	}
	off, err := a.allocRaw(KindObject, objCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	if objFlags != 0 {
		binary.LittleEndian.PutUint16(buf[off+2:off+4], objFlags)
	}
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+objProtoOff:off+objProtoOff+4], proto)
	}
	binary.LittleEndian.PutUint32(buf[off+objPropTableOff:off+objPropTableOff+4], ptOff)

	mask := propCap - 1
	h1 := a.propKeyHash(kindAtom)
	h2 := a.propKeyHash(targetAtom)
	h3 := a.propKeyHash(idxAtom)
	s1 := h1 & mask
	s2 := h2 & mask
	if s2 == s1 {
		s2 = (s2 + 1) & mask
	}
	s3 := h3 & mask
	for s3 == s1 || s3 == s2 {
		s3 = (s3 + 1) & mask
	}

	const baseFlags = (PropFlagDefault & 0xFF) | propFlagLive
	base := ptOff + ptEntriesOff
	entries := buf[base : base+propCap*ptEntrySize]

	o1 := s1 * ptEntrySize
	e1 := entries[o1 : o1+ptEntrySize]
	binary.LittleEndian.PutUint32(e1[ptEntryKeyOff:ptEntryKeyOff+4], kindAtom)
	binary.LittleEndian.PutUint32(e1[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(1<<propOrderShift))
	binary.LittleEndian.PutUint64(e1[ptEntryValOff:ptEntryValOff+8], uint64(kindVal))

	o2 := s2 * ptEntrySize
	e2 := entries[o2 : o2+ptEntrySize]
	binary.LittleEndian.PutUint32(e2[ptEntryKeyOff:ptEntryKeyOff+4], targetAtom)
	binary.LittleEndian.PutUint32(e2[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(2<<propOrderShift))
	binary.LittleEndian.PutUint64(e2[ptEntryValOff:ptEntryValOff+8], uint64(targetVal))

	o3 := s3 * ptEntrySize
	e3 := entries[o3 : o3+ptEntrySize]
	binary.LittleEndian.PutUint32(e3[ptEntryKeyOff:ptEntryKeyOff+4], idxAtom)
	binary.LittleEndian.PutUint32(e3[ptEntryFlgOff:ptEntryFlgOff+4], baseFlags|(3<<propOrderShift))
	binary.LittleEndian.PutUint64(e3[ptEntryValOff:ptEntryValOff+8], uint64(idxVal))

	hdr := buf[ptOff : ptOff+ptEntriesOff]
	binary.LittleEndian.PutUint32(hdr[ptCountOff:ptCountOff+4], 3)
	binary.LittleEndian.PutUint32(hdr[ptNextOrderOff:ptNextOrderOff+4], 3)
	return off, nil
}

// WatchPrototypes sets the arena-local mutation watch for up to 5 prototypes.
// Offsets must be refreshed after moving GC. No watches are serialized.
func (a *Arena) WatchPrototypes(offsets [5]uint32) {
	var all [10]uint32
	copy(all[:], offsets[:])
	a.WatchPrototypeSet(all)
}

// WatchPrototypeSet sets the arena-local mutation watch for up to 10 prototypes
// used by the VM's method IC and prototype-pristine caches.
// Offsets must be refreshed after moving GC. No watches are serialized.
func (a *Arena) WatchPrototypeSet(offsets [10]uint32) {
	a.watchedPrototypes = offsets
	a.maxWatchedPrototype = 0
	for _, off := range offsets {
		a.maxWatchedPrototype = max(a.maxWatchedPrototype, off)
	}
	a.prototypeEpoch++
}

func (a *Arena) PrototypeEpoch() uint64 { return a.prototypeEpoch }

func (a *Arena) notePrototypeMutation(off uint32) {
	if off == NullOffset || off > a.maxWatchedPrototype {
		return
	}
	w := &a.watchedPrototypes
	if off == w[0] || off == w[1] || off == w[2] || off == w[3] || off == w[4] ||
		off == w[5] || off == w[6] || off == w[7] || off == w[8] || off == w[9] {
		a.prototypeEpoch++
	}
}

// ObjectProto returns the prototype offset of a KindObject cell.
func (a *Arena) ObjectProto(objOff uint32) uint32 {
	return a.getU32(objOff + objProtoOff)
}

// SetObjectProto sets the prototype offset of a KindObject cell.
func (a *Arena) SetObjectProto(objOff, proto uint32) {
	a.notePrototypeMutation(objOff)
	a.putU32(objOff+objProtoOff, proto)
}

func (a *Arena) allocPropTable(capacity uint32) (uint32, error) {
	// Lookups probe with a power-of-two mask and snapshot validation enforces
	// the same invariant, so reject broken capacities before publishing a table.
	if capacity == 0 || (capacity&(capacity-1)) != 0 ||
		uint64(capacity) > uint64(math.MaxUint32-ptBaseSize-7)/uint64(ptEntrySize) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindPropTable, ptBaseSize+capacity*ptEntrySize)
	if err != nil {
		return NullOffset, err
	}
	binary.LittleEndian.PutUint32(a.buf[off+ptCapOff:off+ptCapOff+4], capacity)
	return off, nil
}

func (a *Arena) propTableFieldOff(objOff uint32) uint32 {
	if objOff == NullOffset {
		return NullOffset
	}
	switch a.CellKindOf(objOff) {
	case KindObject:
		return objOff + objPropTableOff
	case KindArray:
		return objOff + arrPropTableOff
	case KindClosure:
		return objOff + clPropTableOff
	default:
		return NullOffset
	}
}

// propTableOff returns the property-table offset for a cell that has one.
// Cell layouts are unioned in the same arena, so callers must only read the
// property-table field from kinds that actually contain it.
func (a *Arena) propTableOff(objOff uint32) uint32 {
	fieldOff := a.propTableFieldOff(objOff)
	if fieldOff == NullOffset {
		return NullOffset
	}
	ptOff := a.getU32(fieldOff)
	if ptOff == NullOffset || a.CellKindOf(ptOff) != KindPropTable {
		return NullOffset
	}
	return ptOff
}

func (a *Arena) propKeyHash(keyOff uint32) uint32 {
	if a.CellKindOf(keyOff) == KindSymbol {
		return a.SymbolHash(keyOff)
	}
	return a.StringHash(keyOff)
}

func (a *Arena) propKeysEqual(keyA, keyB uint32) bool {
	if keyA == keyB {
		return true
	}
	kA := a.CellKindOf(keyA)
	if kA != a.CellKindOf(keyB) {
		return false
	}
	if kA == KindSymbol {
		return a.getU32(keyA+symIDOff) == a.getU32(keyB+symIDOff)
	}
	return a.StringsEqual(keyA, keyB)
}

func (a *Arena) propTableFind(tableOff, keyAtom uint32) (slot uint32, found bool) {
	buf := a.buf
	if uint64(tableOff) >= uint64(len(buf)) {
		return 0, false
	}
	pt := buf[tableOff:]
	if len(pt) < int(ptEntriesOff) {
		return 0, false
	}
	capVal := binary.LittleEndian.Uint32(pt[ptCapOff : ptCapOff+4])
	if capVal == 0 || (capVal&(capVal-1)) != 0 {
		return 0, false
	}
	entriesBytes := uint64(capVal) * uint64(ptEntrySize)
	entries := pt[ptEntriesOff:]
	if entriesBytes > uint64(len(entries)) {
		return 0, false
	}
	entries = entries[:entriesBytes]
	if uint64(keyAtom) >= uint64(len(buf)) {
		return 0, false
	}
	keyHdr := buf[keyAtom:]
	if len(keyHdr) < int(strDataOff) {
		return 0, false
	}
	isSym := CellKind(keyHdr[0]) == KindSymbol
	var h uint32
	if isSym {
		h = binary.LittleEndian.Uint32(keyHdr[symIDOff:symIDOff+4]) * 2654435761
	} else {
		h = binary.LittleEndian.Uint32(keyHdr[strHashOff : strHashOff+4])
	}
	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		o := uint64(idx) * uint64(ptEntrySize)
		if o+4 > uint64(len(entries)) {
			return 0, false
		}
		k := binary.LittleEndian.Uint32(entries[o : o+4])
		if k == NullOffset {
			return idx, false
		}
		if k == keyAtom {
			return idx, true
		}
		if !isSym && uint64(k) < uint64(len(buf)) {
			kHdr := buf[k:]
			if len(kHdr) >= int(strDataOff) && CellKind(kHdr[0]) == KindString {
				if binary.LittleEndian.Uint32(kHdr[strHashOff:strHashOff+4]) != h {
					continue
				}
				lenA := binary.LittleEndian.Uint32(kHdr[strLenOff : strLenOff+4])
				lenB := binary.LittleEndian.Uint32(keyHdr[strLenOff : strLenOff+4])
				if lenA == lenB {
					dataA := kHdr[strDataOff:]
					dataB := keyHdr[strDataOff:]
					if uint64(lenA) <= uint64(len(dataA)) && uint64(lenB) <= uint64(len(dataB)) && bytes.Equal(dataA[:lenA], dataB[:lenB]) {
						return idx, true
					}
				}
				continue
			}
		}
		if a.propKeysEqual(k, keyAtom) {
			return idx, true
		}
	}
	return 0, false
}

func (a *Arena) compactPropOrders(tableOff uint32) uint32 {
	type orderSlot struct {
		order uint32
		eOff  uint32
	}
	capVal := a.getU32(tableOff + ptCapOff)
	count := a.getU32(tableOff + ptCountOff)
	items := make([]orderSlot, 0, count)
	for i := uint32(0); i < capVal; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		if a.getU32(eOff+ptEntryKeyOff) == NullOffset {
			continue
		}
		fl := a.getU32(eOff + ptEntryFlgOff)
		items = append(items, orderSlot{order: fl >> propOrderShift, eOff: eOff})
	}
	slices.SortFunc(items, func(a, b orderSlot) int { return cmp.Compare(a.order, b.order) })
	for i, it := range items {
		newOrd := uint32(i + 1)
		fl := (a.getU32(it.eOff+ptEntryFlgOff) & 0xFF) | (newOrd << propOrderShift)
		a.putU32(it.eOff+ptEntryFlgOff, fl)
	}
	next := uint32(len(items))
	a.putU32(tableOff+ptNextOrderOff, next)
	return next
}

func (a *Arena) nextPropOrder(tableOff uint32) (uint32, error) {
	cur := a.getU32(tableOff + ptNextOrderOff)
	if cur >= maxPropOrder {
		cur = a.compactPropOrders(tableOff)
		if cur >= maxPropOrder {
			return 0, libcm.ErrOutOfMemory
		}
	}
	next := cur + 1
	a.putU32(tableOff+ptNextOrderOff, next)
	return next, nil
}

// ObjectCount returns the number of own properties stored on a KindObject or KindClosure cell.
func (a *Arena) ObjectCount(objOff uint32) uint32 {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return 0
	}
	return a.getU32(tableOff + ptCountOff)
}

// ObjectOnlyInternalSlot checks whether a KindObject cell has either no own
// properties or exactly one own property whose key atom is slotKey (at its
// primary hash slot). When true, no user-visible own property exists on objOff,
// and val is the slot's stored value (or value.Undefined() if empty).
func (a *Arena) ObjectOnlyInternalSlot(objOff, slotKey uint32) (value.Value, bool) {
	buf := a.buf
	bufLen := uint64(len(buf))
	if uint64(objOff)+uint64(objCellSize) > bufLen || buf[objOff] != byte(KindObject) {
		return value.Undefined(), false
	}
	tableOff := LEU32(buf[objOff+objPropTableOff:])
	if tableOff == NullOffset {
		return value.Undefined(), true
	}
	if uint64(tableOff)+uint64(ptEntriesOff) > bufLen || buf[tableOff] != byte(KindPropTable) {
		return value.Undefined(), false
	}
	cc := LEU64(buf[tableOff+ptCountOff:])
	count := uint32(cc)
	if count == 0 {
		return value.Undefined(), true
	}
	if count != 1 {
		return value.Undefined(), false
	}
	capVal := uint32(cc >> 32)
	if capVal == 0 || (capVal&(capVal-1)) != 0 || uint64(slotKey)+uint64(strDataOff) > bufLen {
		return value.Undefined(), false
	}
	h := LEU32(buf[slotKey+strHashOff:])
	eOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(h&(capVal-1))*uint64(ptEntrySize)
	if eOff+uint64(ptEntrySize) > bufLen {
		return value.Undefined(), false
	}
	e := buf[eOff:]
	const mask = 0xFFFF_FFFF | (uint64(PropFlagLive|PropFlagAccessor) << 32)
	if (LEU64(e[:8]) & mask) != (uint64(slotKey) | (uint64(PropFlagLive) << 32)) {
		return value.Undefined(), false
	}
	return value.Value(LEU64(e[ptEntryValOff:])), true
}

// ObjectGet looks up own property keyAtom (KindString or KindSymbol) on objOff.
// Returns (val, true) if present, or (value.Undefined(), false) if absent.
func (a *Arena) ObjectGet(objOff, keyAtom uint32) (value.Value, bool) {
	v, _, ok := a.ObjectGetEntry(objOff, keyAtom)
	return v, ok
}

// ObjectGetEntry looks up own property keyAtom on objOff and returns its value,
// low-8-bit property descriptor flags, and whether it was found.
func (a *Arena) ObjectGetEntry(objOff, keyAtom uint32) (value.Value, uint32, bool) {
	if objOff == NullOffset {
		return value.Undefined(), 0, false
	}
	buf := a.buf
	if uint64(objOff) >= uint64(len(buf)) {
		return value.Undefined(), 0, false
	}
	obj := buf[objOff:]
	var tableOff uint32
	switch CellKind(obj[0]) {
	case KindObject:
		if len(obj) < int(objCellSize) {
			return value.Undefined(), 0, false
		}
		tableOff = binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	case KindArray:
		if len(obj) < int(arrCellSize) {
			return value.Undefined(), 0, false
		}
		tableOff = binary.LittleEndian.Uint32(obj[arrPropTableOff : arrPropTableOff+4])
	case KindClosure:
		if len(obj) < int(clCellSize) {
			return value.Undefined(), 0, false
		}
		tableOff = binary.LittleEndian.Uint32(obj[clPropTableOff : clPropTableOff+4])
	default:
		return value.Undefined(), 0, false
	}
	if tableOff == NullOffset || uint64(tableOff) >= uint64(len(buf)) || CellKind(buf[tableOff]) != KindPropTable {
		return value.Undefined(), 0, false
	}
	slot, found := a.propTableFind(tableOff, keyAtom)
	if !found {
		return value.Undefined(), 0, false
	}
	eOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	if eOff > uint64(len(buf)) {
		return value.Undefined(), 0, false
	}
	e := buf[eOff:]
	if len(e) < int(ptEntrySize) {
		return value.Undefined(), 0, false
	}
	return value.Value(binary.LittleEndian.Uint64(e[ptEntryValOff : ptEntryValOff+8])),
		binary.LittleEndian.Uint32(e[ptEntryFlgOff:ptEntryFlgOff+4]) & 0xFF, true
}

// ObjectGetEntryWithSlot looks up own property keyAtom on a KindObject cell and
// returns its value, low-8-bit descriptor flags, PropTable slot index, and whether found.
func (a *Arena) ObjectGetEntryWithSlot(objOff, keyAtom uint32) (value.Value, uint32, uint32, bool) {
	if objOff == NullOffset {
		return value.Undefined(), 0, 0, false
	}
	buf := a.buf
	if uint64(objOff)+uint64(objCellSize) > uint64(len(buf)) {
		return value.Undefined(), 0, 0, false
	}
	obj := buf[objOff : objOff+objCellSize]
	if CellKind(obj[0]) != KindObject {
		return value.Undefined(), 0, 0, false
	}
	tableOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	if tableOff == NullOffset || uint64(tableOff) >= uint64(len(buf)) || CellKind(buf[tableOff]) != KindPropTable {
		return value.Undefined(), 0, 0, false
	}
	slot, found := a.propTableFind(tableOff, keyAtom)
	if !found {
		return value.Undefined(), 0, 0, false
	}
	eOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	if eOff+uint64(ptEntrySize) > uint64(len(buf)) {
		return value.Undefined(), 0, 0, false
	}
	e := buf[eOff : eOff+uint64(ptEntrySize)]
	return value.Value(binary.LittleEndian.Uint64(e[ptEntryValOff : ptEntryValOff+8])),
		binary.LittleEndian.Uint32(e[ptEntryFlgOff:ptEntryFlgOff+4]) & 0xFF, slot, true
}

// ObjectGetOwnSlot reads an own non-accessor data property on a KindObject cell at a
// predicted PropTable slot, verifying cell kind, table bounds, key atom identity, and
// live/non-accessor flags. Returns (Undefined, false) on any mismatch.
func (a *Arena) ObjectGetOwnSlot(objOff, slot, keyAtom uint32) (value.Value, bool) {
	if objOff == NullOffset {
		return value.Undefined(), false
	}
	buf := a.buf
	objEnd := uint64(objOff) + uint64(objCellSize)
	if objEnd > uint64(len(buf)) {
		return value.Undefined(), false
	}
	obj := buf[objOff:objEnd]
	if CellKind(obj[0]) != KindObject {
		return value.Undefined(), false
	}
	tableOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	if tableOff == NullOffset {
		return value.Undefined(), false
	}
	entryOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	entryEnd := entryOff + uint64(ptEntrySize)
	if entryEnd > uint64(len(buf)) {
		return value.Undefined(), false
	}
	pt := buf[tableOff:entryEnd]
	if CellKind(pt[0]) != KindPropTable || slot >= binary.LittleEndian.Uint32(pt[ptCapOff:ptCapOff+4]) {
		return value.Undefined(), false
	}
	e := pt[entryOff-uint64(tableOff):]
	const mask = 0xFFFF_FFFF | (uint64(PropFlagLive|PropFlagAccessor) << 32)
	if (binary.LittleEndian.Uint64(e[:8]) & mask) != (uint64(keyAtom) | (uint64(PropFlagLive) << 32)) {
		return value.Undefined(), false
	}
	return value.Value(binary.LittleEndian.Uint64(e[ptEntryValOff : ptEntryValOff+8])), true
}

// ObjectGetOwnSlotWritable reads an own writable, non-accessor data property on a
// KindObject cell at a predicted PropTable slot, verifying cell kind, table bounds,
// key atom identity, and live/writable/non-accessor flags.
func (a *Arena) ObjectGetOwnSlotWritable(objOff, slot, keyAtom uint32) (value.Value, bool) {
	if objOff == NullOffset {
		return value.Undefined(), false
	}
	buf := a.buf
	objEnd := uint64(objOff) + uint64(objCellSize)
	if objEnd > uint64(len(buf)) {
		return value.Undefined(), false
	}
	obj := buf[objOff:objEnd]
	if CellKind(obj[0]) != KindObject {
		return value.Undefined(), false
	}
	tableOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	if tableOff == NullOffset {
		return value.Undefined(), false
	}
	entryOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	entryEnd := entryOff + uint64(ptEntrySize)
	if entryEnd > uint64(len(buf)) {
		return value.Undefined(), false
	}
	pt := buf[tableOff:entryEnd]
	if CellKind(pt[0]) != KindPropTable || slot >= binary.LittleEndian.Uint32(pt[ptCapOff:ptCapOff+4]) {
		return value.Undefined(), false
	}
	e := pt[entryOff-uint64(tableOff):]
	if binary.LittleEndian.Uint32(e[ptEntryKeyOff:ptEntryKeyOff+4]) != keyAtom {
		return value.Undefined(), false
	}
	const want = PropFlagLive | PropFlagWritable
	if (binary.LittleEndian.Uint32(e[ptEntryFlgOff:ptEntryFlgOff+4]) & (want | PropFlagAccessor)) != want {
		return value.Undefined(), false
	}
	return value.Value(binary.LittleEndian.Uint64(e[ptEntryValOff : ptEntryValOff+8])), true
}

// ObjectSetOwnSlotWritable updates an own writable non-accessor data property on a
// KindObject cell at a predicted PropTable slot, verifying cell kind, table bounds,
// key atom identity, and writable/live/non-accessor flags, while preserving base-image
// card-table write barriers. Returns false without mutating on any mismatch.
func (a *Arena) ObjectSetOwnSlotWritable(objOff, slot, keyAtom uint32, val value.Value) bool {
	if objOff == NullOffset {
		return false
	}
	buf := a.buf
	objEnd := uint64(objOff) + uint64(objCellSize)
	if objEnd > uint64(len(buf)) {
		return false
	}
	obj := buf[objOff:objEnd]
	if CellKind(obj[0]) != KindObject {
		return false
	}
	tableOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	if tableOff == NullOffset {
		return false
	}
	entryOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	entryEnd := entryOff + uint64(ptEntrySize)
	if entryEnd > uint64(len(buf)) {
		return false
	}
	pt := buf[tableOff:entryEnd]
	if CellKind(pt[0]) != KindPropTable || slot >= binary.LittleEndian.Uint32(pt[ptCapOff:ptCapOff+4]) {
		return false
	}
	e := pt[entryOff-uint64(tableOff):]
	const want = PropFlagLive | PropFlagWritable
	const mask = 0xFFFF_FFFF | (uint64(want|PropFlagAccessor) << 32)
	if (binary.LittleEndian.Uint64(e[:8]) & mask) != (uint64(keyAtom) | (uint64(want) << 32)) {
		return false
	}
	if objOff <= a.maxWatchedPrototype {
		a.notePrototypeMutation(objOff)
	}
	binary.LittleEndian.PutUint64(e[ptEntryValOff:ptEntryValOff+8], uint64(val))
	if tableOff < a.baseEnd && val.IsRef() && uint32(val) >= a.baseEnd {
		a.markBaseDirty(uint32(entryOff) + ptEntryValOff)
	}
	return true
}

// TryDefineLiteralData inserts a new enumerable/writable/configurable own data
// property on a dynamic KindObject cell whose PropTable already has free capacity
// (no rehash, no base-image card dirtying, no duplicate key).
// Returns false without mutating the arena if any precondition does not hold.
func (a *Arena) TryDefineLiteralData(objOff, keyAtom uint32, val value.Value) bool {
	a.notePrototypeMutation(objOff)
	return a.tryInsertProp(objOff, keyAtom, val, false)
}

// TryInsertFreshProp inserts a default data property into an already sized,
// unpublished object. It never allocates or modifies a base-image cell.
func (a *Arena) TryInsertFreshProp(objOff, keyAtom uint32, val value.Value) bool {
	return objOff > a.maxWatchedPrototype && a.tryInsertProp(objOff, keyAtom, val, true)
}

func (a *Arena) tryInsertProp(objOff, keyAtom uint32, val value.Value, fresh bool) bool {
	if objOff == NullOffset || objOff < a.baseEnd || keyAtom == NullOffset {
		return false
	}
	buf := a.buf
	if uint64(objOff) >= uint64(len(buf)) || uint64(keyAtom) >= uint64(len(buf)) {
		return false
	}
	obj := buf[objOff:]
	if len(obj) < int(objCellSize) || CellKind(obj[0]) != KindObject {
		return false
	}
	ptOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	if ptOff == NullOffset || ptOff < a.baseEnd || uint64(ptOff) >= uint64(len(buf)) {
		return false
	}
	pt := buf[ptOff:]
	if len(pt) < int(ptEntriesOff) || CellKind(pt[0]) != KindPropTable {
		return false
	}
	_ = pt[ptEntriesOff-1]
	count := binary.LittleEndian.Uint32(pt[ptCountOff : ptCountOff+4])
	capVal := binary.LittleEndian.Uint32(pt[ptCapOff : ptCapOff+4])
	if capVal == 0 || (capVal&(capVal-1)) != 0 || uint64(count+1)*4 > uint64(capVal)*3 {
		return false
	}
	nextOrder := binary.LittleEndian.Uint32(pt[ptNextOrderOff : ptNextOrderOff+4])
	if nextOrder >= maxPropOrder {
		return false
	}
	entriesBytes := uint64(capVal) * uint64(ptEntrySize)
	entries := pt[ptEntriesOff:]
	if entriesBytes > uint64(len(entries)) {
		return false
	}
	entries = entries[:entriesBytes]
	keyHdr := buf[keyAtom:]
	if len(keyHdr) < int(strDataOff) || CellKind(keyHdr[0]) != KindString {
		return false
	}
	h := binary.LittleEndian.Uint32(keyHdr[strHashOff : strHashOff+4])
	canonical := fresh && binary.LittleEndian.Uint16(keyHdr[2:4])&StrFlagInterned != 0
	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		o := uint64(idx) * uint64(ptEntrySize)
		if o+uint64(ptEntrySize) > uint64(len(entries)) {
			return false
		}
		e := entries[o : o+uint64(ptEntrySize)]
		_ = e[ptEntrySize-1]
		k := binary.LittleEndian.Uint32(e[ptEntryKeyOff : ptEntryKeyOff+4])
		if k == NullOffset {
			order := nextOrder + 1
			binary.LittleEndian.PutUint32(e[ptEntryKeyOff:ptEntryKeyOff+4], keyAtom)
			binary.LittleEndian.PutUint32(e[ptEntryFlgOff:ptEntryFlgOff+4], PropFlagDefault|(order<<propOrderShift))
			binary.LittleEndian.PutUint64(e[ptEntryValOff:ptEntryValOff+8], uint64(val))
			binary.LittleEndian.PutUint32(pt[ptCountOff:ptCountOff+4], count+1)
			binary.LittleEndian.PutUint32(pt[ptNextOrderOff:ptNextOrderOff+4], order)
			return true
		}
		if k == keyAtom {
			return false
		}
		if uint64(k)+uint64(strDataOff) <= uint64(len(buf)) {
			kHdr := buf[k:]
			if CellKind(kHdr[0]) == KindString &&
				(!canonical || binary.LittleEndian.Uint16(kHdr[2:4])&StrFlagInterned == 0) &&
				binary.LittleEndian.Uint32(kHdr[strHashOff:strHashOff+4]) == h {
				return false
			}
		} else if fresh {
			return false
		}
	}
	return false
}

// IterStateGet reads the three internal iterator slots (kind, target, index) from a
// KindObject cell in one pass. When the index slot is a writable, non-accessor data
// property, idxEntryOff returns its byte offset in the arena for direct in-place updates
// via SetPropEntryValue (valid only until the next allocation/GC); otherwise NullOffset.
func (a *Arena) IterStateGet(objOff, kindAtom, targetAtom, idxAtom uint32) (kindVal, targetVal, idxVal value.Value, idxEntryOff uint32, ok bool) {
	buf := a.buf
	bufLen := uint64(len(buf))
	if objOff == NullOffset || uint64(objOff)+uint64(objCellSize) > bufLen || buf[objOff] != byte(KindObject) {
		return value.Undefined(), value.Undefined(), value.Undefined(), NullOffset, false
	}
	tableOff := LEU32(buf[objOff+objPropTableOff:])
	if tableOff == NullOffset || uint64(tableOff)+uint64(ptEntriesOff) > bufLen || buf[tableOff] != byte(KindPropTable) {
		return value.Undefined(), value.Undefined(), value.Undefined(), NullOffset, false
	}
	capVal := LEU32(buf[tableOff+ptCapOff:])
	if capVal == 0 || (capVal&(capVal-1)) != 0 {
		return value.Undefined(), value.Undefined(), value.Undefined(), NullOffset, false
	}
	hdrEnd := uint64(tableOff) + uint64(ptEntriesOff)
	entriesBytes := uint64(capVal) * uint64(ptEntrySize)
	if hdrEnd+entriesBytes > bufLen {
		return value.Undefined(), value.Undefined(), value.Undefined(), NullOffset, false
	}
	entries := buf[hdrEnd : hdrEnd+entriesBytes]
	mask := capVal - 1

	// Canonical direct-slot fast path (matches AllocIterObject layout).
	if uint64(kindAtom)+uint64(strDataOff) <= bufLen &&
		uint64(targetAtom)+uint64(strDataOff) <= bufLen &&
		uint64(idxAtom)+uint64(strDataOff) <= bufLen &&
		buf[kindAtom] == byte(KindString) && buf[targetAtom] == byte(KindString) && buf[idxAtom] == byte(KindString) {
		s1 := LEU32(buf[kindAtom+strHashOff:]) & mask
		s2 := LEU32(buf[targetAtom+strHashOff:]) & mask
		if s2 == s1 {
			s2 = (s2 + 1) & mask
		}
		s3 := LEU32(buf[idxAtom+strHashOff:]) & mask
		for s3 == s1 || s3 == s2 {
			s3 = (s3 + 1) & mask
		}
		o1 := uint64(s1) * uint64(ptEntrySize)
		o2 := uint64(s2) * uint64(ptEntrySize)
		o3 := uint64(s3) * uint64(ptEntrySize)
		e1 := entries[o1:]
		e2 := entries[o2:]
		e3 := entries[o3:]
		if LEU32(e1) == kindAtom && LEU32(e2) == targetAtom && LEU32(e3) == idxAtom {
			kindVal = value.Value(LEU64(e1[ptEntryValOff:]))
			targetVal = value.Value(LEU64(e2[ptEntryValOff:]))
			idxVal = value.Value(LEU64(e3[ptEntryValOff:]))
			fl3 := LEU32(e3[ptEntryFlgOff:])
			if (fl3 & (PropFlagWritable | PropFlagAccessor)) == PropFlagWritable {
				idxEntryOff = uint32(hdrEnd + o3)
			} else {
				idxEntryOff = NullOffset
			}
			return kindVal, targetVal, idxVal, idxEntryOff, true
		}
	}

	// Fallback: full open-addressed lookup for reordered/rehashed/mutated iterators.
	kindVal = value.Undefined()
	targetVal = value.Undefined()
	idxVal = value.Undefined()
	idxEntryOff = NullOffset
	if slot, found := a.propTableFind(tableOff, kindAtom); found {
		o := uint64(slot) * uint64(ptEntrySize)
		if o+uint64(ptEntrySize) <= uint64(len(entries)) {
			kindVal = value.Value(LEU64(entries[o+uint64(ptEntryValOff):]))
		}
	}
	if slot, found := a.propTableFind(tableOff, targetAtom); found {
		o := uint64(slot) * uint64(ptEntrySize)
		if o+uint64(ptEntrySize) <= uint64(len(entries)) {
			targetVal = value.Value(LEU64(entries[o+uint64(ptEntryValOff):]))
		}
	}
	if slot, found := a.propTableFind(tableOff, idxAtom); found {
		o := uint64(slot) * uint64(ptEntrySize)
		if o+uint64(ptEntrySize) <= uint64(len(entries)) {
			e := entries[o:]
			idxVal = value.Value(LEU64(e[ptEntryValOff:]))
			fl := LEU32(e[ptEntryFlgOff:])
			if (fl & (PropFlagWritable | PropFlagAccessor)) == PropFlagWritable {
				idxEntryOff = uint32(hdrEnd + o)
			}
		}
	}
	return kindVal, targetVal, idxVal, idxEntryOff, true
}

// SetPropEntryValue overwrites the value stored in a verified writable, non-accessor
// property entry at byte offset eOff (returned by IterStateGet) with write-barrier safety.
func (a *Arena) SetPropEntryValue(eOff uint32, val value.Value) {
	a.putVal(eOff+ptEntryValOff, val)
}

// ObjectHas reports whether objOff has an own property matching keyAtom.
func (a *Arena) ObjectHas(objOff, keyAtom uint32) bool {
	if objOff == NullOffset {
		return false
	}
	buf := a.buf
	var ptField uint32
	switch CellKind(buf[objOff]) {
	case KindObject:
		ptField = objOff + objPropTableOff
	case KindArray:
		ptField = objOff + arrPropTableOff
	case KindClosure:
		ptField = objOff + clPropTableOff
	default:
		return false
	}
	tableOff := binary.LittleEndian.Uint32(buf[ptField : ptField+4])
	if tableOff == NullOffset || CellKind(buf[tableOff]) != KindPropTable {
		return false
	}
	_, found := a.propTableFind(tableOff, keyAtom)
	return found
}

// ObjectSet sets own property keyAtom to val on objOff, growing and rehashing
// the underlying KindPropTable when needed while preserving insertion order.
// Existing property flags are preserved when updating an existing key; newly
// inserted keys receive PropFlagDefault.
func (a *Arena) ObjectSet(objOff, keyAtom uint32, val value.Value) error {
	_, err := a.objectSetInternal(objOff, keyAtom, val, PropFlagDefault, false, false)
	return err
}

// ObjectDefineProp defines or updates own property keyAtom on objOff with explicit
// low-8-bit descriptor flags (PropFlagLive is always ensured).
func (a *Arena) ObjectDefineProp(objOff, keyAtom uint32, val value.Value, flags uint32) error {
	_, err := a.objectSetInternal(objOff, keyAtom, val, (flags&0xFF)|PropFlagLive, true, false)
	return err
}

// ObjectDefinePropIfConfigurable defines or updates own property keyAtom on objOff
// in a single probe when the caller has already verified extensibility. If keyAtom
// already exists and is non-configurable, it leaves objOff unchanged and returns (false, nil).
func (a *Arena) ObjectDefinePropIfConfigurable(objOff, keyAtom uint32, val value.Value, flags uint32) (bool, error) {
	return a.objectSetInternal(objOff, keyAtom, val, (flags&0xFF)|PropFlagLive, true, true)
}

// ObjectUpdateWritable updates an existing writable, non-accessor own property keyAtom
// on a KindObject cell in a single probe without allocating. Returns true if updated.
func (a *Arena) ObjectUpdateWritable(objOff, keyAtom uint32, val value.Value) bool {
	_, ok := a.ObjectUpdateWritableWithSlot(objOff, keyAtom, val)
	return ok
}

// ObjectUpdateWritableWithSlot updates an existing writable, non-accessor own property
// keyAtom on a KindObject cell in a single probe without allocating, returning its
// PropTable slot index and whether updated.
func (a *Arena) ObjectUpdateWritableWithSlot(objOff, keyAtom uint32, val value.Value) (uint32, bool) {
	a.notePrototypeMutation(objOff)
	if objOff == NullOffset {
		return 0, false
	}
	buf := a.buf
	if uint64(objOff)+uint64(objCellSize) > uint64(len(buf)) {
		return 0, false
	}
	objHdr := buf[objOff : objOff+objCellSize]
	if CellKind(objHdr[0]) != KindObject {
		return 0, false
	}
	tableOff := binary.LittleEndian.Uint32(objHdr[objPropTableOff : objPropTableOff+4])
	if tableOff == NullOffset || uint64(tableOff) >= uint64(len(buf)) || CellKind(buf[tableOff]) != KindPropTable {
		return 0, false
	}
	slot, found := a.propTableFind(tableOff, keyAtom)
	if !found {
		return 0, false
	}
	eOff := uint64(tableOff) + uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	if eOff+uint64(ptEntrySize) > uint64(len(buf)) {
		return 0, false
	}
	e := buf[eOff : eOff+uint64(ptEntrySize)]
	fl := binary.LittleEndian.Uint32(e[ptEntryFlgOff : ptEntryFlgOff+4])
	if (fl & (PropFlagWritable | PropFlagAccessor)) != PropFlagWritable {
		return 0, false
	}
	a.putVal(uint32(eOff)+ptEntryValOff, val)
	return slot, true
}

func (a *Arena) objectSetInternal(objOff, keyAtom uint32, val value.Value, flags uint32, updateFlags, checkConfigurable bool) (bool, error) {
	a.notePrototypeMutation(objOff)
	ptField := a.propTableFieldOff(objOff)
	if ptField == NullOffset {
		return false, libcm.ErrUnsupportedSyntax
	}
	tableOff := a.getU32(ptField)
	if tableOff == NullOffset {
		var err error
		tableOff, err = a.allocPropTable(initialPropTableCap)
		if err != nil {
			return false, err
		}
		a.putU32(ptField, tableOff)
		buf := a.buf
		h := a.propKeyHash(keyAtom)
		eOff := tableOff + ptEntriesOff + (h&(initialPropTableCap-1))*ptEntrySize
		binary.LittleEndian.PutUint32(buf[tableOff+ptNextOrderOff:tableOff+ptNextOrderOff+4], 1)
		binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], keyAtom)
		binary.LittleEndian.PutUint32(buf[eOff+ptEntryFlgOff:eOff+ptEntryFlgOff+4], (flags&0xFF)|propFlagLive|(1<<propOrderShift))
		binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:eOff+ptEntryValOff+8], uint64(val))
		binary.LittleEndian.PutUint32(buf[tableOff+ptCountOff:tableOff+ptCountOff+4], 1)
		return true, nil
	}

	slot, found := a.propTableFind(tableOff, keyAtom)
	if found {
		eOff := tableOff + ptEntriesOff + slot*ptEntrySize
		if checkConfigurable && (a.getU32(eOff+ptEntryFlgOff)&PropFlagConfigurable) == 0 {
			return false, nil
		}
		a.putVal(eOff+ptEntryValOff, val)
		if updateFlags {
			oldFlg := a.getU32(eOff + ptEntryFlgOff)
			a.putU32(eOff+ptEntryFlgOff, (oldFlg&^0xFF)|(flags&0xFF))
		}
		return true, nil
	}

	buf := a.buf
	count := binary.LittleEndian.Uint32(buf[tableOff+ptCountOff : tableOff+ptCountOff+4])
	capVal := binary.LittleEndian.Uint32(buf[tableOff+ptCapOff : tableOff+ptCapOff+4])
	if (count+1)*4 <= capVal*3 {
		eOff := tableOff + ptEntriesOff + slot*ptEntrySize
		if binary.LittleEndian.Uint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4]) == NullOffset {
			order, err := a.nextPropOrder(tableOff)
			if err != nil {
				return false, err
			}
			binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], keyAtom)
			binary.LittleEndian.PutUint32(buf[eOff+ptEntryFlgOff:eOff+ptEntryFlgOff+4], (flags&0xFF)|propFlagLive|(order<<propOrderShift))
			binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:eOff+ptEntryValOff+8], uint64(val))
			binary.LittleEndian.PutUint32(buf[tableOff+ptCountOff:tableOff+ptCountOff+4], count+1)
			if tableOff < a.baseEnd {
				if keyAtom >= a.baseEnd {
					a.markBaseDirty(eOff + ptEntryKeyOff)
				}
				if val.IsRef() && val.RefOffset() >= a.baseEnd {
					a.markBaseDirty(eOff + ptEntryValOff)
				}
			}
			return true, nil
		}
	}
	if (count+1)*4 > capVal*3 {
		if capVal > math.MaxUint32/2 {
			return false, libcm.ErrOutOfMemory
		}
		newCap := capVal * 2
		newTable, err := a.allocPropTable(newCap)
		if err != nil {
			return false, err
		}
		a.putU32(newTable+ptNextOrderOff, a.getU32(tableOff+ptNextOrderOff))
		newMask := newCap - 1
		for i := uint32(0); i < capVal; i++ {
			oldE := tableOff + ptEntriesOff + i*ptEntrySize
			k := a.getU32(oldE + ptEntryKeyOff)
			if k == NullOffset {
				continue
			}
			fl := a.getU32(oldE + ptEntryFlgOff)
			v := a.getVal(oldE + ptEntryValOff)
			h := a.propKeyHash(k)
			for probe := uint32(0); probe < newCap; probe++ {
				idx := (h + probe) & newMask
				newE := newTable + ptEntriesOff + idx*ptEntrySize
				if a.getU32(newE+ptEntryKeyOff) == NullOffset {
					a.putU32(newE+ptEntryKeyOff, k)
					a.putU32(newE+ptEntryFlgOff, fl)
					a.putVal(newE+ptEntryValOff, v)
					break
				}
			}
		}
		a.putU32(newTable+ptCountOff, count)
		a.putU32(ptField, newTable)
		tableOff = newTable
		capVal = newCap
	}

	mask := capVal - 1
	h := a.propKeyHash(keyAtom)
	for probe := uint32(0); probe < capVal; probe++ {
		idx := (h + probe) & mask
		eOff := tableOff + ptEntriesOff + idx*ptEntrySize
		if a.getU32(eOff+ptEntryKeyOff) == NullOffset {
			order, err := a.nextPropOrder(tableOff)
			if err != nil {
				return false, err
			}
			a.putU32(eOff+ptEntryKeyOff, keyAtom)
			a.putU32(eOff+ptEntryFlgOff, (flags&0xFF)|propFlagLive|(order<<propOrderShift))
			a.putVal(eOff+ptEntryValOff, val)
			a.putU32(tableOff+ptCountOff, count+1)
			return true, nil
		}
	}
	return false, libcm.ErrOutOfMemory
}

// ObjectDelete removes own property keyAtom from objOff using backward-shift
// linear-probe deletion (zero tombstones). Returns true if the property existed.
func (a *Arena) ObjectDelete(objOff, keyAtom uint32) bool {
	a.notePrototypeMutation(objOff)
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return false
	}
	i, found := a.propTableFind(tableOff, keyAtom)
	if !found {
		return false
	}

	capVal := a.getU32(tableOff + ptCapOff)
	mask := capVal - 1
	for j := (i + 1) & mask; ; j = (j + 1) & mask {
		jOff := tableOff + ptEntriesOff + j*ptEntrySize
		jKey := a.getU32(jOff + ptEntryKeyOff)
		if jKey == NullOffset {
			break
		}
		natural := a.propKeyHash(jKey) & mask
		if ((j - natural) & mask) >= ((j - i) & mask) {
			iOff := tableOff + ptEntriesOff + i*ptEntrySize
			copy(a.buf[iOff:iOff+ptEntrySize], a.buf[jOff:jOff+ptEntrySize])
			if iOff < a.baseEnd {
				a.markBaseDirty(iOff)
				a.markBaseDirty(iOff + ptEntrySize - 1)
			}
			i = j
		}
	}

	iOff := tableOff + ptEntriesOff + i*ptEntrySize
	clear(a.buf[iOff : iOff+ptEntrySize])
	count := a.getU32(tableOff + ptCountOff)
	a.putU32(tableOff+ptCountOff, count-1)
	return true
}

type orderedPropKey struct {
	order uint32
	key   uint32
}

func limitedMaxKeys(limit int) int {
	if limit < 0 {
		return 0
	}
	if limit == math.MaxInt {
		return math.MaxInt
	}
	return limit + 1
}

// pushBoundedOrderedKey keeps at most maxKeys entries with the smallest order
// using a max-heap rooted at entries[0].
func pushBoundedOrderedKey(entries []orderedPropKey, item orderedPropKey, maxKeys int) []orderedPropKey {
	if len(entries) < maxKeys {
		entries = append(entries, item)
		idx := len(entries) - 1
		for idx > 0 {
			parent := (idx - 1) / 2
			if entries[parent].order >= entries[idx].order {
				break
			}
			entries[parent], entries[idx] = entries[idx], entries[parent]
			idx = parent
		}
		return entries
	}
	if item.order >= entries[0].order {
		return entries
	}
	entries[0] = item
	idx := 0
	n := len(entries)
	for {
		left := 2*idx + 1
		if left >= n {
			break
		}
		largest := left
		if right := left + 1; right < n && entries[right].order > entries[left].order {
			largest = right
		}
		if entries[idx].order >= entries[largest].order {
			break
		}
		entries[idx], entries[largest] = entries[largest], entries[idx]
		idx = largest
	}
	return entries
}

func (a *Arena) objectKeysFiltered(objOff uint32, wantKind CellKind, onlyEnum bool, skipPrivate bool, skipInternal bool, maxKeys int, dst []uint32) []uint32 {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		if dst != nil {
			return dst[:0]
		}
		return nil
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		if dst != nil {
			return dst[:0]
		}
		return nil
	}
	capHint := int(count)
	if maxKeys > 0 && (capHint < 0 || capHint > maxKeys) {
		capHint = maxKeys
	}
	capVal := a.getU32(tableOff + ptCapOff)
	var stackEntries [16]orderedPropKey
	var entries []orderedPropKey
	if capHint <= len(stackEntries) {
		entries = stackEntries[:0]
	} else {
		entries = make([]orderedPropKey, 0, capHint)
	}
	for i := uint32(0); i < capVal; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			continue
		}
		kk := a.CellKindOf(k)
		if wantKind != KindInvalid && kk != wantKind {
			continue
		}
		if skipPrivate && kk == KindSymbol && (a.CellFlagsOf(k)&SymFlagPrivate) != 0 {
			continue
		}
		if skipInternal && kk == KindString {
			if b, ok := a.StringFirstByte(k); ok && b == 0 {
				continue
			}
		}
		flg := a.getU32(eOff + ptEntryFlgOff)
		if onlyEnum && (flg&PropFlagEnumerable) == 0 {
			continue
		}
		item := orderedPropKey{order: flg >> propOrderShift, key: k}
		if maxKeys > 0 {
			entries = pushBoundedOrderedKey(entries, item, maxKeys)
		} else {
			entries = append(entries, item)
		}
	}
	n := len(entries)
	if n <= 1 {
	} else if n <= 16 {
		for i := 1; i < n; i++ {
			cur := entries[i]
			j := i - 1
			for j >= 0 && entries[j].order > cur.order {
				entries[j+1] = entries[j]
				j--
			}
			entries[j+1] = cur
		}
	} else {
		slices.SortFunc(entries, func(a, b orderedPropKey) int { return cmp.Compare(a.order, b.order) })
	}
	var keys []uint32
	if cap(dst) >= n {
		keys = dst[:n]
	} else {
		keys = make([]uint32, n)
	}
	for i, e := range entries {
		keys[i] = e.key
	}
	return keys
}

// ObjectKeys returns the own string property keyAtom offsets of objOff in insertion order.
func (a *Arena) ObjectKeys(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, false, true, false, 0, nil)
}

// ObjectKeysLimited returns up to limit+1 own string property keyAtom offsets of
// objOff in insertion order (or all when limit < 0). When skipInternal is true,
// keys starting with NUL (0x00) are excluded before applying the limit.
func (a *Arena) ObjectKeysLimited(objOff uint32, limit int, skipInternal bool) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, false, true, skipInternal, limitedMaxKeys(limit), nil)
}

// ObjectVisitProperties visits the raw own property entries of an Object,
// Closure, or Array until visit returns false. The callback must not mutate
// the arena. Unlike ObjectGetEntry, this does not perform hash lookups.
func (a *Arena) ObjectVisitProperties(objOff uint32, visit func(key uint32, v value.Value, flags uint32) bool) bool {
	table := a.propTableOff(objOff)
	if table == NullOffset {
		return true
	}
	capacity := a.getU32(table + ptCapOff)
	for i := uint32(0); i < capacity; i++ {
		e := table + ptEntriesOff + i*ptEntrySize
		if key := a.getU32(e + ptEntryKeyOff); key != NullOffset &&
			!visit(key, value.Value(a.getU64(e+ptEntryValOff)), a.getU32(e+ptEntryFlgOff)) {
			return false
		}
	}
	return true
}

// ObjectForEachStringKey invokes fn for every own string keyAtom stored in objOff's property table
// (works for KindObject, KindClosure, and KindArray) with zero heap allocations.
func (a *Arena) ObjectForEachStringKey(objOff uint32, fn func(keyAtom uint32)) {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return
	}
	if a.getU32(tableOff+ptCountOff) == 0 {
		return
	}
	capVal := a.getU32(tableOff + ptCapOff)
	for i := uint32(0); i < capVal; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset || a.CellKindOf(k) != KindString {
			continue
		}
		fn(k)
	}
}

// ObjectKeysEnumerable returns the own enumerable string property keyAtom offsets of objOff in insertion order.
func (a *Arena) ObjectKeysEnumerable(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, true, true, false, 0, nil)
}

// ObjectKeysEnumerableInto appends the own enumerable string property keyAtom offsets of objOff
// in insertion order into dst[:0], reusing dst's backing capacity when sufficient.
func (a *Arena) ObjectKeysEnumerableInto(objOff uint32, dst []uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, true, true, false, 0, dst)
}

// ObjectKeysEnumerableLimited returns up to limit+1 own enumerable string property
// keyAtom offsets of objOff in insertion order (or all when limit < 0). When
// skipInternal is true, keys starting with NUL (0x00) are excluded before applying the limit.
func (a *Arena) ObjectKeysEnumerableLimited(objOff uint32, limit int, skipInternal bool) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, true, true, skipInternal, limitedMaxKeys(limit), nil)
}

// ObjectSymbolKeys returns the own non-private KindSymbol property key offsets of objOff in insertion order.
func (a *Arena) ObjectSymbolKeys(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindSymbol, false, true, false, 0, nil)
}

// ObjectSymbolKeysEnumerable returns the own enumerable non-private KindSymbol property key offsets of objOff in insertion order.
func (a *Arena) ObjectSymbolKeysEnumerable(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindSymbol, true, true, false, 0, nil)
}

// ---- BoxCell (Captured Closure Upvalue) ----

// AllocBoxCell allocates a KindBoxCell holding val.
func (a *Arena) AllocBoxCell(val value.Value) (uint32, error) {
	off, err := a.allocRaw(KindBoxCell, boxCellSize)
	if err != nil {
		return NullOffset, err
	}
	binary.LittleEndian.PutUint64(a.buf[off+boxValOff:off+boxValOff+8], uint64(val))
	return off, nil
}

// TryAllocBoxCell bump-allocates a KindBoxCell without triggering GC or buffer growth.
// Returns (NullOffset, false) when headroom is insufficient or GCZeal is active.
func (a *Arena) TryAllocBoxCell(val value.Value) (uint32, bool) {
	if a.gcZeal != 0 {
		return NullOffset, false
	}
	top := a.top
	needed := top + boxCellSize
	if needed < top || needed > uint32(len(a.buf)) || needed > a.heapLimit() {
		return NullOffset, false
	}
	a.top = needed
	buf := a.buf
	binary.LittleEndian.PutUint64(buf[top:top+8], uint64(KindBoxCell)|(uint64(boxCellSize)<<32))
	binary.LittleEndian.PutUint64(buf[top+boxValOff:top+boxValOff+8], uint64(val))
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return top, true
}

// IsBoxCell is the constant-time runtime guard for a trusted cell handle.
// Snapshot validation additionally checks the exact cell-start bitmap.
func (a *Arena) IsBoxCell(off uint32) bool {
	return off != NullOffset && off&7 == 0 && uint64(off)+uint64(boxCellSize) <= uint64(a.top) &&
		binary.LittleEndian.Uint64(a.buf[off:off+8])&^0xFF00 == uint64(KindBoxCell)|(uint64(boxCellSize)<<32)
}

// BoxGet reads the Value stored in a KindBoxCell.
func (a *Arena) BoxGet(off uint32) value.Value {
	if off != NullOffset && off&7 == 0 && a.top >= boxCellSize && off <= a.top-boxCellSize && a.buf[off] == byte(KindBoxCell) {
		return value.Value(binary.LittleEndian.Uint64(a.buf[off+boxValOff:]))
	}
	return value.Undefined()
}

// UpvalueBoxGet reads the Value inside the KindBoxCell referenced by slot idx of
// upvalue KindValueArray uvOff in a single fused arena lookup.
func (a *Arena) UpvalueBoxGet(uvOff, idx uint32) value.Value {
	buf := a.buf
	boxOff := uint32(binary.LittleEndian.Uint64(buf[uvOff+vaDataOff+idx*8:]))
	if boxOff != NullOffset && boxOff&7 == 0 && a.top >= boxCellSize && boxOff <= a.top-boxCellSize && buf[boxOff] == byte(KindBoxCell) {
		return value.Value(binary.LittleEndian.Uint64(buf[boxOff+boxValOff:]))
	}
	return value.Undefined()
}

// BoxSet updates the Value stored in a KindBoxCell.
func (a *Arena) BoxSet(off uint32, val value.Value) {
	if off != NullOffset && off&7 == 0 && uint64(off)+uint64(boxCellSize) <= uint64(a.top) &&
		binary.LittleEndian.Uint64(a.buf[off:off+8])&^0xFF00 == uint64(KindBoxCell)|(uint64(boxCellSize)<<32) {
		a.putVal(off+boxValOff, val)
	}
}

// ---- VM Heap Cells (FuncTemplate, Closure, FrameSlice, HostCall) ----

// AllocFuncTemplate allocates a KindFuncTemplate cell.
func (a *Arena) AllocFuncTemplate(
	nameAtom, bytecode, constants, lineTable uint32,
	paramCount, localCount, upvalueCount, funcFlags uint16,
) (uint32, error) {
	off, err := a.allocRaw(KindFuncTemplate, ftCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	binary.LittleEndian.PutUint32(buf[off+ftNameOff:off+ftNameOff+4], nameAtom)
	binary.LittleEndian.PutUint32(buf[off+ftBytecodeOff:off+ftBytecodeOff+4], bytecode)
	binary.LittleEndian.PutUint32(buf[off+ftConstsOff:off+ftConstsOff+4], constants)
	binary.LittleEndian.PutUint32(buf[off+ftLinesOff:off+ftLinesOff+4], lineTable)
	binary.LittleEndian.PutUint16(buf[off+ftParamsOff:off+ftParamsOff+2], paramCount)
	binary.LittleEndian.PutUint16(buf[off+ftLocalsOff:off+ftLocalsOff+2], localCount)
	binary.LittleEndian.PutUint16(buf[off+ftUpvalsOff:off+ftUpvalsOff+2], upvalueCount)
	binary.LittleEndian.PutUint16(buf[off+ftFlagsOff:off+ftFlagsOff+2], funcFlags)
	return off, nil
}

// FuncTemplateHandles returns (nameAtom, bytecode, constants, lineTable) for a KindFuncTemplate.
func (a *Arena) FuncTemplateHandles(off uint32) (nameAtom, bytecode, constants, lineTable uint32) {
	return a.getU32(off + ftNameOff),
		a.getU32(off + ftBytecodeOff),
		a.getU32(off + ftConstsOff),
		a.getU32(off + ftLinesOff)
}

// AllocClosure allocates a KindClosure cell referencing template, upvalues, and proto.
func (a *Arena) AllocClosure(template, upvalues, proto uint32) (uint32, error) {
	off, err := a.allocRaw(KindClosure, clCellSize)
	if err != nil {
		return NullOffset, err
	}
	buf := a.buf
	binary.LittleEndian.PutUint32(buf[off+clTemplateOff:off+clTemplateOff+4], template)
	if upvalues != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+clUpvaluesOff:off+clUpvaluesOff+4], upvalues)
	}
	if proto != NullOffset {
		binary.LittleEndian.PutUint32(buf[off+clProtoOff:off+clProtoOff+4], proto)
	}
	return off, nil
}

// TryAllocClosure1 bump-allocates a 1-slot upvalue KindValueArray and its owning
// KindClosure in one contiguous 48-byte arena advance without GC or buffer growth.
// Returns (NullOffset, false) when headroom is insufficient or GCZeal is active.
func (a *Arena) TryAllocClosure1(template, proto uint32, uv0 value.Value) (uint32, bool) {
	if a.gcZeal != 0 {
		return NullOffset, false
	}
	const va1Size = vaBaseSize + 8         // 24 bytes
	const totalSize = va1Size + clCellSize // 48 bytes
	top := a.top
	needed := top + totalSize
	if needed < top || needed > uint32(len(a.buf)) || needed > a.heapLimit() {
		return NullOffset, false
	}
	a.top = needed
	s := a.buf[top:needed]
	// KindValueArray(len=1, cap=1, slot[0]=uv0) at [0:24].
	binary.LittleEndian.PutUint64(s[0:8], uint64(KindValueArray)|(uint64(va1Size)<<32))
	binary.LittleEndian.PutUint64(s[8:16], uint64(1)|(uint64(1)<<32))
	binary.LittleEndian.PutUint64(s[16:24], uint64(uv0))
	// KindClosure(template, uvOff=top, proto, propTable=0) at [24:48].
	binary.LittleEndian.PutUint64(s[24:32], uint64(KindClosure)|(uint64(clCellSize)<<32))
	binary.LittleEndian.PutUint64(s[32:40], uint64(template)|(uint64(top)<<32))
	binary.LittleEndian.PutUint64(s[40:48], uint64(proto))
	if needed >= a.gcThreshold {
		a.gcPending = true
	}
	return top + va1Size, true
}

// ClosureTemplateAndUpvals returns (template, upvalues) for a KindClosure in one load.
func (a *Arena) ClosureTemplateAndUpvals(off uint32) (template, upvalues uint32) {
	u := binary.LittleEndian.Uint64(a.buf[off+clTemplateOff : off+clTemplateOff+8])
	return uint32(u), uint32(u >> 32)
}

// ClosureHandles returns (template, upvalues, proto) for a KindClosure.
func (a *Arena) ClosureHandles(off uint32) (template, upvalues, proto uint32) {
	return a.getU32(off + clTemplateOff),
		a.getU32(off + clUpvaluesOff),
		a.getU32(off + clProtoOff)
}

// SetClosureProto updates the prototype offset of a KindClosure cell.
func (a *Arena) SetClosureProto(clOff, protoOff uint32) {
	a.notePrototypeMutation(clOff)
	a.putU32(clOff+clProtoOff, protoOff)
}

// AllocFrameSlice allocates a KindFrameSlice cell with count Value slots.
func (a *Arena) AllocFrameSlice(count uint32) (uint32, error) {
	if uint64(count) > uint64(math.MaxUint32-fsBaseSize-7)/8 {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindFrameSlice, fsBaseSize+count*8)
	if err != nil {
		return NullOffset, err
	}
	if count != 0 {
		binary.LittleEndian.PutUint32(a.buf[off+fsCountOff:off+fsCountOff+4], count)
	}
	return off, nil
}

// FrameSliceLen returns the number of Value slots in a KindFrameSlice cell.
func (a *Arena) FrameSliceLen(off uint32) uint32 {
	return a.getU32(off + fsCountOff)
}

// FrameSliceGet reads slot idx from a KindFrameSlice cell.
func (a *Arena) FrameSliceGet(off, idx uint32) value.Value {
	return a.getVal(off + fsDataOff + idx*8)
}

// FrameSliceSet writes slot idx in a KindFrameSlice cell.
func (a *Arena) FrameSliceSet(off, idx uint32, v value.Value) {
	a.putVal(off+fsDataOff+idx*8, v)
}

// AllocHostCall allocates a KindHostCall cell.
func (a *Arena) AllocHostCall(callID, nameAtom, args, promise, state uint32) (uint32, error) {
	off, err := a.allocRaw(KindHostCall, hcCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+hcCallIDOff, callID)
	a.putU32(off+hcNameOff, nameAtom)
	a.putU32(off+hcArgsOff, args)
	a.putU32(off+hcPromiseOff, promise)
	a.putU32(off+hcStateOff, state)
	return off, nil
}

// HostCallHandles returns (nameAtom, args, promise) for a KindHostCall cell.
func (a *Arena) HostCallHandles(off uint32) (nameAtom, args, promise uint32) {
	return a.getU32(off + hcNameOff),
		a.getU32(off + hcArgsOff),
		a.getU32(off + hcPromiseOff)
}

// ---- Symbol & Accessor Cells ----

// AllocSymbol allocates a unique KindSymbol cell with an optional KindString
// description offset (NullOffset when absent) and header flags (SymFlag*).
func (a *Arena) AllocSymbol(descAtom uint32, flags uint16) (uint32, error) {
	if a.getU32(rootsSymbolCounterOff) == math.MaxUint32 {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindSymbol, symCellSize)
	if err != nil {
		return NullOffset, err
	}
	id := a.getU32(rootsSymbolCounterOff) + 1
	a.putU32(rootsSymbolCounterOff, id)
	a.SetCellFlags(off, flags)
	a.putU32(off+symIDOff, id)
	a.putU32(off+symDescOff, descAtom)
	return off, nil
}

// SymbolID returns the unique monotonic ID of a KindSymbol cell.
func (a *Arena) SymbolID(off uint32) uint32 {
	return a.getU32(off + symIDOff)
}

// SymbolDesc returns the KindString description offset of a KindSymbol cell (or NullOffset).
func (a *Arena) SymbolDesc(off uint32) uint32 {
	return a.getU32(off + symDescOff)
}

// SymbolHash returns a deterministic, GC-invariant 32-bit hash for a KindSymbol cell.
func (a *Arena) SymbolHash(off uint32) uint32 {
	return a.getU32(off+symIDOff) * 2654435761
}

// AllocAccessor allocates a KindAccessor cell storing getter and setter callable
// cell offsets (either may be NullOffset to represent undefined).
func (a *Arena) AllocAccessor(getter, setter uint32) (uint32, error) {
	off, err := a.allocRaw(KindAccessor, accCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+accGetterOff, getter)
	a.putU32(off+accSetterOff, setter)
	return off, nil
}

func (a *Arena) isAccessorCell(off uint32) bool {
	return off != NullOffset && off&7 == 0 && off < a.top && a.top-off >= accCellSize &&
		CellKind(a.buf[off]) == KindAccessor && a.CellSizeOf(off) == accCellSize
}

// AccessorHandles returns (getter, setter) offsets for a KindAccessor cell.
func (a *Arena) AccessorHandles(off uint32) (getter, setter uint32) {
	if !a.isAccessorCell(off) {
		return NullOffset, NullOffset
	}
	return a.getU32(off + accGetterOff), a.getU32(off + accSetterOff)
}

// SetAccessorGetter updates the getter handle of a KindAccessor cell.
func (a *Arena) SetAccessorGetter(off, getter uint32) {
	if a.isAccessorCell(off) {
		a.putU32(off+accGetterOff, getter)
	}
}

// SetAccessorSetter updates the setter handle of a KindAccessor cell.
func (a *Arena) SetAccessorSetter(off, setter uint32) {
	if a.isAccessorCell(off) {
		a.putU32(off+accSetterOff, setter)
	}
}

// TryInsertLiteralSlot installs the next entry in a fresh literal's learned
// probe layout. The caller must have matched the entire prefix of interned
// keys, in order and in the same GC epoch. No unexecuted property is installed.
func (a *Arena) TryInsertLiteralSlot(objOff, keyAtom, slot, step, capacity uint32, val value.Value) bool {
	return a.TryInsertLiteralSlotChecked(objOff, keyAtom, slot, step, capacity, 0, val)
}

// TryInsertLiteralSlotChecked is like TryInsertLiteralSlot, additionally rejecting
// objects that have any bit in disallowFlags set in their cell header flags.
func (a *Arena) TryInsertLiteralSlotChecked(objOff, keyAtom, slot, step, capacity uint32, disallowFlags uint16, val value.Value) bool {
	buf := a.buf
	objEnd := uint64(objOff) + uint64(objCellSize)
	if objOff <= a.maxWatchedPrototype || objOff < a.baseEnd || objEnd > uint64(len(buf)) || slot >= capacity {
		return false
	}
	obj := buf[objOff:objEnd]
	if CellKind(obj[0]) != KindObject || binary.LittleEndian.Uint16(obj[2:4])&disallowFlags != 0 {
		return false
	}
	ptOff := binary.LittleEndian.Uint32(obj[objPropTableOff : objPropTableOff+4])
	end := uint64(ptOff) + uint64(ptEntriesOff) + uint64(capacity)*uint64(ptEntrySize)
	if ptOff < a.baseEnd || end > uint64(len(buf)) {
		return false
	}
	pt := buf[ptOff:end]
	if CellKind(pt[0]) != KindPropTable || binary.LittleEndian.Uint32(pt[ptCapOff:ptCapOff+4]) != capacity ||
		binary.LittleEndian.Uint32(pt[ptCountOff:ptCountOff+4]) != step || binary.LittleEndian.Uint32(pt[ptNextOrderOff:ptNextOrderOff+4]) != step {
		return false
	}
	start := uint64(ptEntriesOff) + uint64(slot)*uint64(ptEntrySize)
	e := pt[start : start+uint64(ptEntrySize)]
	if binary.LittleEndian.Uint32(e[ptEntryKeyOff:ptEntryKeyOff+4]) != NullOffset {
		return false
	}
	order := step + 1
	binary.LittleEndian.PutUint32(e[ptEntryKeyOff:ptEntryKeyOff+4], keyAtom)
	binary.LittleEndian.PutUint32(e[ptEntryFlgOff:ptEntryFlgOff+4], PropFlagDefault|(order<<propOrderShift))
	binary.LittleEndian.PutUint64(e[ptEntryValOff:ptEntryValOff+8], uint64(val))
	binary.LittleEndian.PutUint32(pt[ptCountOff:ptCountOff+4], order)
	binary.LittleEndian.PutUint32(pt[ptNextOrderOff:ptNextOrderOff+4], order)
	return true
}

// ObjectHasOwnAtom reports whether KindObject objOff has an own string property matching
// keyAtom (whose precomputed FNV-1a hash is keyHash).
func (a *Arena) ObjectHasOwnAtom(objOff, keyAtom, keyHash uint32) bool {
	buf := a.buf
	tableOff := binary.LittleEndian.Uint32(buf[objOff+objPropTableOff:])
	if tableOff == NullOffset {
		return false
	}
	capVal := binary.LittleEndian.Uint32(buf[tableOff+ptCapOff:])
	mask := capVal - 1
	entriesBase := tableOff + ptEntriesOff
	for i := uint32(0); i < capVal; i++ {
		idx := (keyHash + i) & mask
		k := binary.LittleEndian.Uint32(buf[entriesBase+idx*ptEntrySize:])
		if k == NullOffset {
			return false
		}
		if k == keyAtom {
			return true
		}
		if CellKind(buf[k]) == KindString && binary.LittleEndian.Uint32(buf[k+strHashOff:]) == keyHash && a.StringsEqual(k, keyAtom) {
			return true
		}
	}
	return false
}

// ObjectTrySetFresh inserts or overwrites a default-flag own property on a private
// newly-allocated KindObject whose KindPropTable is already allocated in the dynamic
// region and has load-factor headroom. Returns false on any slow path (rehash, base
// object, watched prototype, accessor, hash collision with distinct string cell).
func (a *Arena) ObjectTrySetFresh(objOff, keyAtom uint32, val value.Value) bool {
	if objOff <= a.maxWatchedPrototype || objOff < a.baseEnd {
		return false
	}
	buf := a.buf
	tableOff := binary.LittleEndian.Uint32(buf[objOff+objPropTableOff:])
	if tableOff == NullOffset || tableOff < a.baseEnd {
		return false
	}
	countCap := binary.LittleEndian.Uint64(buf[tableOff+ptCountOff:])
	count, capVal := uint32(countCap), uint32(countCap>>32)
	h := binary.LittleEndian.Uint32(buf[keyAtom+strHashOff:])
	mask := capVal - 1
	entriesBase := tableOff + ptEntriesOff
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		eOff := entriesBase + idx*ptEntrySize
		k := binary.LittleEndian.Uint32(buf[eOff+ptEntryKeyOff:])
		if k == NullOffset {
			if (count+1)*4 > capVal*3 {
				return false
			}
			order := binary.LittleEndian.Uint32(buf[tableOff+ptNextOrderOff:]) + 1
			if order > maxPropOrder {
				return false
			}
			binary.LittleEndian.PutUint32(buf[tableOff+ptNextOrderOff:], order)
			binary.LittleEndian.PutUint32(buf[eOff+ptEntryKeyOff:], keyAtom)
			binary.LittleEndian.PutUint32(buf[eOff+ptEntryFlgOff:], PropFlagDefault|(order<<propOrderShift))
			binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:], uint64(val))
			binary.LittleEndian.PutUint32(buf[tableOff+ptCountOff:], count+1)
			return true
		}
		if k == keyAtom {
			if (binary.LittleEndian.Uint32(buf[eOff+ptEntryFlgOff:]) & PropFlagAccessor) != 0 {
				return false
			}
			binary.LittleEndian.PutUint64(buf[eOff+ptEntryValOff:], uint64(val))
			return true
		}
		if CellKind(buf[k]) != KindString || binary.LittleEndian.Uint32(buf[k+strHashOff:]) == h {
			return false
		}
	}
	return false
}

// TryPushDenseArray validates arrOff as a private, extensible, dense KindArray with
// prototype expectedProto and capacity headroom, appends val in place, and returns
// (newLen, true). It never allocates or dirties a base image.
func (a *Arena) TryPushDenseArray(arrOff, expectedProto uint32, forbiddenFlags uint16, maxNewLen uint32, val value.Value) (uint32, bool) {
	if arrOff <= a.maxWatchedPrototype || arrOff < a.baseEnd {
		return 0, false
	}
	buf := a.buf
	hdr := LEU64(buf[arrOff : arrOff+8])
	if CellKind(hdr) != KindArray || uint16(hdr>>16)&forbiddenFlags != 0 {
		return 0, false
	}
	pe := LEU64(buf[arrOff+arrProtoOff:])
	proto, elems := uint32(pe), uint32(pe>>32)
	if proto != expectedProto || elems == NullOffset || elems < a.baseEnd {
		return 0, false
	}
	lp := LEU64(buf[arrOff+arrLenOff:])
	arrLen, pt := uint32(lp), uint32(lp>>32)
	if pt != NullOffset || arrLen >= maxNewLen {
		return 0, false
	}
	lc := LEU64(buf[elems+vaLenOff:])
	vaLen, vaCap := uint32(lc), uint32(lc>>32)
	if vaLen != arrLen || vaLen >= vaCap {
		return 0, false
	}
	nextLen := vaLen + 1
	LEPutU64(buf[elems+vaDataOff+vaLen*8:], uint64(val))
	LEPutU32(buf[elems+vaLenOff:], nextLen)
	LEPutU32(buf[arrOff+arrLenOff:], nextLen)
	return nextLen, true
}

// TryAppendDense adds one consecutive element to a private, pre-sized array.
// It leaves length (including any existing trailing holes) unchanged unless the
// new dense element extends it. It does not allocate or dirty a base image.
func (a *Arena) TryAppendDense(arrOff, idx uint32, val value.Value) bool {
	if arrOff <= a.maxWatchedPrototype || arrOff < a.baseEnd {
		return false
	}
	buf := a.buf
	if LEU32(buf[arrOff+arrPropTableOff:]) != NullOffset {
		return false
	}
	elems := LEU32(buf[arrOff+arrElemsOff:])
	if elems == NullOffset || elems < a.baseEnd {
		return false
	}
	lc := LEU64(buf[elems+vaLenOff:])
	vaLen, vaCap := uint32(lc), uint32(lc>>32)
	if idx != vaLen || idx >= vaCap {
		return false
	}
	LEPutU64(buf[elems+vaDataOff+idx*8:], uint64(val))
	LEPutU32(buf[elems+vaLenOff:], idx+1)
	if idx >= LEU32(buf[arrOff+arrLenOff:]) {
		LEPutU32(buf[arrOff+arrLenOff:], idx+1)
	}
	return true
}
