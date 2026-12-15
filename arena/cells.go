package arena

import (
	"bytes"
	"math"
	"math/bits"
	"sort"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

// Cell field offsets (relative to the start of each cell).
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
	baLenOff   uint32 = 8
	baDataOff  uint32 = 16
	baBaseSize uint32 = 16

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
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	var h uint32 = offset32
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

// ---- Strings & Interned Atom Table ----

// AllocString allocates a KindString cell storing the UTF-8 bytes of s.
func (a *Arena) AllocString(s string) (uint32, error) {
	if uint64(len(s)) > uint64(math.MaxUint32-strBaseSize-7) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	byteLen := uint32(len(s))
	off, err := a.allocRaw(KindString, strBaseSize+byteLen)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+strLenOff, byteLen)
	a.putU32(off+strHashOff, fnv1aString(s))
	copy(a.buf[off+strDataOff:off+strDataOff+byteLen], s)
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
	n := a.getU32(off + strLenOff)
	if int(n) != len(s) {
		return false
	}
	b := a.buf[off+strDataOff : off+strDataOff+n]
	for i := 0; i < len(s); i++ {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

// FindInternedString looks up an already-interned string without allocating.
func (a *Arena) FindInternedString(s string) (uint32, bool) {
	h := fnv1aString(s)
	tableOff := a.GetRoot(RootAtomTable)
	if tableOff == NullOffset {
		return NullOffset, false
	}
	capVal := a.ValueArrayLen(tableOff)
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

// InternString returns the deduplicated KindString arena offset for s, inserting
// it into the arena-resident atom table (rooted at RootAtomTable) if absent.
func (a *Arena) InternString(s string) (uint32, error) {
	if strOff, ok := a.FindInternedString(s); ok {
		return strOff, nil
	}
	h := fnv1aString(s)
	tableOff := a.GetRoot(RootAtomTable)

	// Allocate the string first so OOM never leaves a mutated atom table.
	strOff, err := a.AllocString(s)
	if err != nil {
		return NullOffset, err
	}

	atomCount := a.getU32(rootsAtomCountOff)
	var capVal uint32
	if tableOff != NullOffset {
		capVal = a.ValueArrayLen(tableOff)
	}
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
	}

	mask := capVal - 1
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		if !a.ValueArrayGet(tableOff, idx).IsString() {
			a.ValueArraySet(tableOff, idx, value.StringRef(strOff))
			a.putU32(rootsAtomCountOff, atomCount+1)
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
	a.putU32(off+vaLenOff, length)
	a.putU32(off+vaCapOff, capacity)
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

// ValueArrayGet reads element idx from a KindValueArray cell.
func (a *Arena) ValueArrayGet(off, idx uint32) value.Value {
	return a.getVal(off + vaDataOff + idx*8)
}

// ValueArraySet writes element idx in a KindValueArray cell.
func (a *Arena) ValueArraySet(off, idx uint32, v value.Value) {
	a.putVal(off+vaDataOff+idx*8, v)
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
func (a *Arena) AllocArray(initialCap uint32) (uint32, error) {
	var elems uint32
	if initialCap > 0 {
		var err error
		elems, err = a.AllocValueArrayCap(0, initialCap)
		if err != nil {
			return NullOffset, err
		}
	}
	off, err := a.allocRaw(KindArray, arrCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+arrProtoOff, a.GetRoot(RootArrayProto))
	a.putU32(off+arrElemsOff, elems)
	a.putU32(off+arrLenOff, 0)
	return off, nil
}

// ArrayProto returns the prototype offset of a KindArray cell.
func (a *Arena) ArrayProto(arrOff uint32) uint32 {
	return a.getU32(arrOff + arrProtoOff)
}

// SetArrayProto sets the prototype offset of a KindArray cell.
func (a *Arena) SetArrayProto(arrOff, protoOff uint32) {
	a.putU32(arrOff+arrProtoOff, protoOff)
}

// ArrayLen returns the logical length of a KindArray cell.
func (a *Arena) ArrayLen(arrOff uint32) uint32 {
	return a.getU32(arrOff + arrLenOff)
}

// SetArrayLen shrinks or updates the logical length of a KindArray cell.
// When shrinking, removed backing slots are cleared so dead references are not retained.
func (a *Arena) SetArrayLen(arrOff, newLen uint32) {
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
	if idx >= a.getU32(arrOff+arrLenOff) {
		return value.Undefined(), false
	}
	elems := a.getU32(arrOff + arrElemsOff)
	if elems == NullOffset || idx >= a.ValueArrayLen(elems) {
		return value.Undefined(), false
	}
	v := a.ValueArrayGet(elems, idx)
	if v.IsHole() {
		return value.Undefined(), false
	}
	return v, true
}

// ArrayClearDenseElem writes value.Hole() into the dense backing slot at idx if present.
func (a *Arena) ArrayClearDenseElem(arrOff, idx uint32) {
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
	a.putU32(off+objProtoOff, proto)
	a.putU32(off+objPropTableOff, NullOffset)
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

// AllocObjectWithPropCap allocates a KindObject cell with a pre-sized KindPropTable
// (e.g. capacity 2 for single-slot native function objects).
func (a *Arena) AllocObjectWithPropCap(proto, propCap uint32) (uint32, error) {
	ptOff, err := a.allocPropTable(propCap)
	if err != nil {
		return NullOffset, err
	}
	off, err := a.allocRaw(KindObject, objCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+objProtoOff, proto)
	a.putU32(off+objPropTableOff, ptOff)
	return off, nil
}

// ObjectProto returns the prototype offset of a KindObject cell.
func (a *Arena) ObjectProto(objOff uint32) uint32 {
	return a.getU32(objOff + objProtoOff)
}

// SetObjectProto sets the prototype offset of a KindObject cell.
func (a *Arena) SetObjectProto(objOff, proto uint32) {
	a.putU32(objOff+objProtoOff, proto)
}

func (a *Arena) allocPropTable(capacity uint32) (uint32, error) {
	if uint64(capacity) > uint64(math.MaxUint32-ptBaseSize-7)/uint64(ptEntrySize) {
		return NullOffset, libcm.ErrOutOfMemory
	}
	off, err := a.allocRaw(KindPropTable, ptBaseSize+capacity*ptEntrySize)
	if err != nil {
		return NullOffset, err
	}
	a.putU32(off+ptCountOff, 0)
	a.putU32(off+ptCapOff, capacity)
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
	capVal := a.getU32(tableOff + ptCapOff)
	mask := capVal - 1
	h := a.propKeyHash(keyAtom)
	for i := uint32(0); i < capVal; i++ {
		idx := (h + i) & mask
		eOff := tableOff + ptEntriesOff + idx*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			return idx, false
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
	sort.Slice(items, func(i, j int) bool { return items[i].order < items[j].order })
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

// ObjectGet looks up own property keyAtom (KindString or KindSymbol) on objOff.
// Returns (val, true) if present, or (value.Undefined(), false) if absent.
func (a *Arena) ObjectGet(objOff, keyAtom uint32) (value.Value, bool) {
	v, _, ok := a.ObjectGetEntry(objOff, keyAtom)
	return v, ok
}

// ObjectGetEntry looks up own property keyAtom on objOff and returns its value,
// low-8-bit property descriptor flags, and whether it was found.
func (a *Arena) ObjectGetEntry(objOff, keyAtom uint32) (value.Value, uint32, bool) {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return value.Undefined(), 0, false
	}
	slot, found := a.propTableFind(tableOff, keyAtom)
	if !found {
		return value.Undefined(), 0, false
	}
	eOff := tableOff + ptEntriesOff + slot*ptEntrySize
	return a.getVal(eOff + ptEntryValOff), a.getU32(eOff+ptEntryFlgOff) & 0xFF, true
}

// ObjectHas reports whether objOff has an own property matching keyAtom.
func (a *Arena) ObjectHas(objOff, keyAtom uint32) bool {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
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
	return a.objectSetInternal(objOff, keyAtom, val, PropFlagDefault, false)
}

// ObjectDefineProp defines or updates own property keyAtom on objOff with explicit
// low-8-bit descriptor flags (PropFlagLive is always ensured).
func (a *Arena) ObjectDefineProp(objOff, keyAtom uint32, val value.Value, flags uint32) error {
	return a.objectSetInternal(objOff, keyAtom, val, (flags&0xFF)|PropFlagLive, true)
}

func (a *Arena) objectSetInternal(objOff, keyAtom uint32, val value.Value, flags uint32, updateFlags bool) error {
	ptField := a.propTableFieldOff(objOff)
	if ptField == NullOffset {
		return libcm.ErrUnsupportedSyntax
	}
	tableOff := a.getU32(ptField)
	if tableOff == NullOffset {
		var err error
		tableOff, err = a.allocPropTable(initialPropTableCap)
		if err != nil {
			return err
		}
		a.putU32(ptField, tableOff)
	}

	if slot, found := a.propTableFind(tableOff, keyAtom); found {
		eOff := tableOff + ptEntriesOff + slot*ptEntrySize
		a.putVal(eOff+ptEntryValOff, val)
		if updateFlags {
			oldFlg := a.getU32(eOff + ptEntryFlgOff)
			a.putU32(eOff+ptEntryFlgOff, (oldFlg&^0xFF)|(flags&0xFF))
		}
		return nil
	}

	count := a.getU32(tableOff + ptCountOff)
	capVal := a.getU32(tableOff + ptCapOff)
	if (count+1)*4 > capVal*3 {
		if capVal > math.MaxUint32/2 {
			return libcm.ErrOutOfMemory
		}
		newCap := capVal * 2
		newTable, err := a.allocPropTable(newCap)
		if err != nil {
			return err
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
				return err
			}
			a.putU32(eOff+ptEntryKeyOff, keyAtom)
			a.putU32(eOff+ptEntryFlgOff, (flags&0xFF)|propFlagLive|(order<<propOrderShift))
			a.putVal(eOff+ptEntryValOff, val)
			a.putU32(tableOff+ptCountOff, count+1)
			return nil
		}
	}
	return libcm.ErrOutOfMemory
}

// ObjectDelete removes own property keyAtom from objOff using backward-shift
// linear-probe deletion (zero tombstones). Returns true if the property existed.
func (a *Arena) ObjectDelete(objOff, keyAtom uint32) bool {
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

func (a *Arena) objectKeysFiltered(objOff uint32, wantKind CellKind, onlyEnum bool, skipPrivate bool, skipInternal bool, maxKeys int) []uint32 {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return nil
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		return nil
	}
	capHint := int(count)
	if maxKeys > 0 && (capHint < 0 || capHint > maxKeys) {
		capHint = maxKeys
	}
	capVal := a.getU32(tableOff + ptCapOff)
	entries := make([]orderedPropKey, 0, capHint)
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
	sort.Slice(entries, func(i, j int) bool { return entries[i].order < entries[j].order })
	keys := make([]uint32, len(entries))
	for i, e := range entries {
		keys[i] = e.key
	}
	return keys
}

// ObjectKeys returns the own string property keyAtom offsets of objOff in insertion order.
func (a *Arena) ObjectKeys(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, false, true, false, 0)
}

// ObjectKeysLimited returns up to limit+1 own string property keyAtom offsets of
// objOff in insertion order (or all when limit < 0). When skipInternal is true,
// keys starting with NUL (0x00) are excluded before applying the limit.
func (a *Arena) ObjectKeysLimited(objOff uint32, limit int, skipInternal bool) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, false, true, skipInternal, limitedMaxKeys(limit))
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
	return a.objectKeysFiltered(objOff, KindString, true, true, false, 0)
}

// ObjectKeysEnumerableLimited returns up to limit+1 own enumerable string property
// keyAtom offsets of objOff in insertion order (or all when limit < 0). When
// skipInternal is true, keys starting with NUL (0x00) are excluded before applying the limit.
func (a *Arena) ObjectKeysEnumerableLimited(objOff uint32, limit int, skipInternal bool) []uint32 {
	return a.objectKeysFiltered(objOff, KindString, true, true, skipInternal, limitedMaxKeys(limit))
}

// ObjectSymbolKeys returns the own non-private KindSymbol property key offsets of objOff in insertion order.
func (a *Arena) ObjectSymbolKeys(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindSymbol, false, true, false, 0)
}

// ObjectSymbolKeysEnumerable returns the own enumerable non-private KindSymbol property key offsets of objOff in insertion order.
func (a *Arena) ObjectSymbolKeysEnumerable(objOff uint32) []uint32 {
	return a.objectKeysFiltered(objOff, KindSymbol, true, true, false, 0)
}

// ---- BoxCell (Captured Closure Upvalue) ----

// AllocBoxCell allocates a KindBoxCell holding val.
func (a *Arena) AllocBoxCell(val value.Value) (uint32, error) {
	off, err := a.allocRaw(KindBoxCell, boxCellSize)
	if err != nil {
		return NullOffset, err
	}
	a.putVal(off+boxValOff, val)
	return off, nil
}

// BoxGet reads the Value stored in a KindBoxCell.
func (a *Arena) BoxGet(off uint32) value.Value {
	return a.getVal(off + boxValOff)
}

// BoxSet updates the Value stored in a KindBoxCell.
func (a *Arena) BoxSet(off uint32, val value.Value) {
	a.putVal(off+boxValOff, val)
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
	a.putU32(off+ftNameOff, nameAtom)
	a.putU32(off+ftBytecodeOff, bytecode)
	a.putU32(off+ftConstsOff, constants)
	a.putU32(off+ftLinesOff, lineTable)
	a.putU16(off+ftParamsOff, paramCount)
	a.putU16(off+ftLocalsOff, localCount)
	a.putU16(off+ftUpvalsOff, upvalueCount)
	a.putU16(off+ftFlagsOff, funcFlags)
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
	a.putU32(off+clTemplateOff, template)
	a.putU32(off+clUpvaluesOff, upvalues)
	a.putU32(off+clProtoOff, proto)
	return off, nil
}

// ClosureHandles returns (template, upvalues, proto) for a KindClosure.
func (a *Arena) ClosureHandles(off uint32) (template, upvalues, proto uint32) {
	return a.getU32(off + clTemplateOff),
		a.getU32(off + clUpvaluesOff),
		a.getU32(off + clProtoOff)
}

// SetClosureProto updates the prototype offset of a KindClosure cell.
func (a *Arena) SetClosureProto(clOff, protoOff uint32) {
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
	a.putU32(off+fsCountOff, count)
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

// AccessorHandles returns (getter, setter) offsets for a KindAccessor cell.
func (a *Arena) AccessorHandles(off uint32) (getter, setter uint32) {
	return a.getU32(off + accGetterOff), a.getU32(off + accSetterOff)
}

// SetAccessorGetter updates the getter handle of a KindAccessor cell.
func (a *Arena) SetAccessorGetter(off, getter uint32) {
	a.putU32(off+accGetterOff, getter)
}

// SetAccessorSetter updates the setter handle of a KindAccessor cell.
func (a *Arena) SetAccessorSetter(off, setter uint32) {
	a.putU32(off+accSetterOff, setter)
}
