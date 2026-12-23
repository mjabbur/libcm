package arena

import (
	"encoding/binary"

	"github.com/mjabbur/libcm/value"
)

// PropKV describes an own string-keyed (keyOff, val) property table entry.
type PropKV struct {
	KeyOff uint32
	Val    value.Value
}

// AppendObjectStringKVs appends all own string-keyed (keyOff, val) pairs of objOff
// into dst without heap allocations when dst has sufficient capacity.
func (a *Arena) AppendObjectStringKVs(objOff uint32, dst []PropKV, skipInternal bool) []PropKV {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return dst
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		return dst
	}
	capVal := a.getU32(tableOff + ptCapOff)
	seen := uint32(0)
	for i := uint32(0); i < capVal && seen < count; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			continue
		}
		seen++
		if a.CellKindOf(k) != KindString {
			continue
		}
		if skipInternal {
			if a.getU32(k+strLenOff) > 0 && a.buf[k+strDataOff] == 0 {
				continue
			}
		}
		dst = append(dst, PropKV{
			KeyOff: k,
			Val:    a.getVal(eOff + ptEntryValOff),
		})
	}
	return dst
}

// ArrayValuesInfo returns the backing KindValueArray cell offset, dense element count
// clamped to ValueArrayLen, and logical array length for a KindArray cell.
func (a *Arena) ArrayValuesInfo(arrOff uint32) (elems, denseLen, totalLen uint32) {
	totalLen = a.getU32(arrOff + arrLenOff)
	elems = a.getU32(arrOff + arrElemsOff)
	if elems == NullOffset || totalLen == 0 {
		return NullOffset, 0, totalLen
	}
	vaLen := a.ValueArrayLen(elems)
	if vaLen < totalLen {
		denseLen = vaLen
	} else {
		denseLen = totalLen
	}
	return elems, denseLen, totalLen
}

// HasArrayIndexStringKey reports whether objOff has any own string property key
// that parses as an ECMAScript array index without allocating or capturing closures.
func (a *Arena) HasArrayIndexStringKey(objOff uint32) bool {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return false
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		return false
	}
	capVal := a.getU32(tableOff + ptCapOff)
	seen := uint32(0)
	for i := uint32(0); i < capVal && seen < count; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			continue
		}
		seen++
		if a.CellKindOf(k) != KindString {
			continue
		}
		if _, ok := a.StringParseArrayIndex(k); ok {
			return true
		}
	}
	return false
}

// PropKeySet3 precomputes hashes and string-kind flags for up to three property key atoms
// so callers scanning many objects (such as snapshot validation) avoid recomputing them per object.
type PropKeySet3 struct {
	K1, K2, K3             uint32
	H1, H2, H3             uint32
	IsStr1, IsStr2, IsStr3 bool
	AnyValid               bool
}

// NewPropKeySet3 precomputes lookup metadata for up to three key atoms in a.
func (a *Arena) NewPropKeySet3(k1, k2, k3 uint32) PropKeySet3 {
	ks := PropKeySet3{K1: k1, K2: k2, K3: k3}
	if k1 != NullOffset {
		ks.AnyValid = true
		if a.CellKindOf(k1) == KindString {
			ks.H1 = a.getU32(k1 + strHashOff)
			ks.IsStr1 = true
		}
	}
	if k2 != NullOffset {
		ks.AnyValid = true
		if a.CellKindOf(k2) == KindString {
			ks.H2 = a.getU32(k2 + strHashOff)
			ks.IsStr2 = true
		}
	}
	if k3 != NullOffset {
		ks.AnyValid = true
		if a.CellKindOf(k3) == KindString {
			ks.H3 = a.getU32(k3 + strHashOff)
			ks.IsStr3 = true
		}
	}
	return ks
}

// PropTableFindAny3 looks up up to three key atoms on objOff, skipping empty tables
// and scanning small tables once instead of issuing three separate hash probes.
func (a *Arena) PropTableFindAny3(objOff, k1, k2, k3 uint32) (
	v1 value.Value, has1 bool,
	v2 value.Value, has2 bool,
	v3 value.Value, has3 bool,
) {
	return a.PropTableFindAny3Hashed(objOff, a.NewPropKeySet3(k1, k2, k3))
}

// PropTableFindAny3Hashed looks up up to three pre-hashed key atoms on objOff.
func (a *Arena) PropTableFindAny3Hashed(objOff uint32, ks PropKeySet3) (
	v1 value.Value, has1 bool,
	v2 value.Value, has2 bool,
	v3 value.Value, has3 bool,
) {
	if !ks.AnyValid {
		return value.Undefined(), false, value.Undefined(), false, value.Undefined(), false
	}
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return value.Undefined(), false, value.Undefined(), false, value.Undefined(), false
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		return value.Undefined(), false, value.Undefined(), false, value.Undefined(), false
	}
	k1, k2, k3 := ks.K1, ks.K2, ks.K3
	capVal := a.getU32(tableOff + ptCapOff)
	if capVal <= 16 {
		h1, h2, h3 := ks.H1, ks.H2, ks.H3
		isStr1, isStr2, isStr3 := ks.IsStr1, ks.IsStr2, ks.IsStr3
		seen := uint32(0)
		for i := uint32(0); i < capVal && seen < count; i++ {
			eOff := tableOff + ptEntriesOff + i*ptEntrySize
			k := a.getU32(eOff + ptEntryKeyOff)
			if k == NullOffset {
				continue
			}
			seen++
			if k == k1 || k == k2 || k == k3 {
				val := a.getVal(eOff + ptEntryValOff)
				if k1 != NullOffset && !has1 && k == k1 {
					v1, has1 = val, true
				}
				if k2 != NullOffset && !has2 && k == k2 {
					v2, has2 = val, true
				}
				if k3 != NullOffset && !has3 && k == k3 {
					v3, has3 = val, true
				}
				continue
			}
			if a.CellKindOf(k) == KindString {
				kh := a.getU32(k + strHashOff)
				if k1 != NullOffset && !has1 && isStr1 && kh == h1 && a.StringsEqual(k, k1) {
					v1 = a.getVal(eOff + ptEntryValOff)
					has1 = true
				}
				if k2 != NullOffset && !has2 && isStr2 && kh == h2 && a.StringsEqual(k, k2) {
					v2 = a.getVal(eOff + ptEntryValOff)
					has2 = true
				}
				if k3 != NullOffset && !has3 && isStr3 && kh == h3 && a.StringsEqual(k, k3) {
					v3 = a.getVal(eOff + ptEntryValOff)
					has3 = true
				}
			} else {
				if k1 != NullOffset && !has1 && a.propKeysEqual(k, k1) {
					v1 = a.getVal(eOff + ptEntryValOff)
					has1 = true
				}
				if k2 != NullOffset && !has2 && a.propKeysEqual(k, k2) {
					v2 = a.getVal(eOff + ptEntryValOff)
					has2 = true
				}
				if k3 != NullOffset && !has3 && a.propKeysEqual(k, k3) {
					v3 = a.getVal(eOff + ptEntryValOff)
					has3 = true
				}
			}
		}
		return v1, has1, v2, has2, v3, has3
	}
	if k1 != NullOffset {
		if slot, ok := a.propTableFind(tableOff, k1); ok {
			v1 = a.getVal(tableOff + ptEntriesOff + slot*ptEntrySize + ptEntryValOff)
			has1 = true
		}
	}
	if k2 != NullOffset {
		if slot, ok := a.propTableFind(tableOff, k2); ok {
			v2 = a.getVal(tableOff + ptEntriesOff + slot*ptEntrySize + ptEntryValOff)
			has2 = true
		}
	}
	if k3 != NullOffset {
		if slot, ok := a.propTableFind(tableOff, k3); ok {
			v3 = a.getVal(tableOff + ptEntriesOff + slot*ptEntrySize + ptEntryValOff)
			has3 = true
		}
	}
	return v1, has1, v2, has2, v3, has3
}

// PropEntry describes an own string-keyed property table entry read in a single scan.
type PropEntry struct {
	KeyOff uint32
	Val    value.Value
	Flags  uint32
	Order  uint32
}

// AppendObjectStringEntries appends all own string-keyed property entries of objOff
// into dst without heap allocations when dst has sufficient capacity.
func (a *Arena) AppendObjectStringEntries(objOff uint32, dst []PropEntry, onlyEnum bool, skipInternal bool) []PropEntry {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return dst
	}
	count := a.getU32(tableOff + ptCountOff)
	if count == 0 {
		return dst
	}
	capVal := a.getU32(tableOff + ptCapOff)
	seen := uint32(0)
	for i := uint32(0); i < capVal && seen < count; i++ {
		eOff := tableOff + ptEntriesOff + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			continue
		}
		seen++
		if a.CellKindOf(k) != KindString {
			continue
		}
		if skipInternal {
			if b, ok := a.StringFirstByte(k); ok && b == 0 {
				continue
			}
		}
		rawFlg := a.getU32(eOff + ptEntryFlgOff)
		flg := rawFlg & 0xFF
		if onlyEnum && (flg&PropFlagEnumerable) == 0 {
			continue
		}
		dst = append(dst, PropEntry{
			KeyOff: k,
			Val:    a.getVal(eOff + ptEntryValOff),
			Flags:  flg,
			Order:  rawFlg >> propOrderShift,
		})
	}
	return dst
}

// AppendObjectStringEntriesJSON appends all own enumerable non-internal string-keyed
// property entries of objOff into dst in a single scan while detecting whether any
// entry has an array-index key (hasIdx) or requires non-primitive JSON serialization
// (hasComplex: accessor, object, or BigInt).
func (a *Arena) AppendObjectStringEntriesJSON(objOff uint32, dst []PropEntry) (entries []PropEntry, hasIdx bool, hasComplex bool) {
	tableOff := a.propTableOff(objOff)
	if tableOff == NullOffset {
		return dst, false, false
	}
	buf := a.buf
	count := uint32(buf[tableOff+ptCountOff]) | uint32(buf[tableOff+ptCountOff+1])<<8 |
		uint32(buf[tableOff+ptCountOff+2])<<16 | uint32(buf[tableOff+ptCountOff+3])<<24
	if count == 0 {
		return dst, false, false
	}
	capVal := uint32(buf[tableOff+ptCapOff]) | uint32(buf[tableOff+ptCapOff+1])<<8 |
		uint32(buf[tableOff+ptCapOff+2])<<16 | uint32(buf[tableOff+ptCapOff+3])<<24
	base := tableOff + ptEntriesOff
	seen := uint32(0)
	for i := uint32(0); i < capVal && seen < count; i++ {
		eOff := base + i*ptEntrySize
		k := a.getU32(eOff + ptEntryKeyOff)
		if k == NullOffset {
			continue
		}
		seen++
		if CellKind(buf[k]) != KindString {
			continue
		}
		kLen := a.getU32(k + strLenOff)
		var firstByte byte
		if kLen > 0 {
			firstByte = buf[k+strDataOff]
			if firstByte == 0 {
				continue
			}
		}
		rawFlg := a.getU32(eOff + ptEntryFlgOff)
		flg := rawFlg & 0xFF
		if (flg & PropFlagEnumerable) == 0 {
			continue
		}
		val := a.getVal(eOff + ptEntryValOff)
		if !hasIdx && kLen > 0 && firstByte >= '0' && firstByte <= '9' {
			if _, ok := a.StringParseArrayIndex(k); ok {
				hasIdx = true
			}
		}
		if !hasComplex && ((flg&PropFlagAccessor) != 0 || val.IsObject() || val.IsBigInt()) {
			hasComplex = true
		}
		dst = append(dst, PropEntry{
			KeyOff: k,
			Val:    val,
			Flags:  flg,
			Order:  rawFlg >> propOrderShift,
		})
	}
	return dst, hasIdx, hasComplex
}

// PropTableOffOf returns the KindPropTable cell offset for an Object, Array, or Closure
// when the caller already knows kind.
func (a *Arena) PropTableOffOf(objOff uint32, kind CellKind) uint32 {
	switch kind {
	case KindObject:
		return a.getU32(objOff + objPropTableOff)
	case KindArray:
		return a.getU32(objOff + arrPropTableOff)
	case KindClosure:
		return a.getU32(objOff + clPropTableOff)
	default:
		return NullOffset
	}
}

// AppendInternalProperties appends every '\x00'-prefixed internal string entry from a
// previously validated KindPropTable at tableOff into dst.
func (a *Arena) AppendInternalProperties(tableOff uint32, dst []PropEntry) []PropEntry {
	buf := a.buf
	cc := binary.LittleEndian.Uint64(buf[tableOff+ptCountOff : tableOff+ptCountOff+8])
	count := uint32(cc)
	if count == 0 {
		return dst
	}
	capVal := uint32(cc >> 32)
	base := tableOff + ptEntriesOff
	rem := buf[base : base+capVal*ptEntrySize]
	seen := uint32(0)
	for len(rem) >= int(ptEntrySize) && seen < count {
		e := rem[:ptEntrySize]
		rem = rem[ptEntrySize:]
		kf := binary.LittleEndian.Uint64(e[0:8])
		if kf == 0 {
			continue
		}
		k := uint32(kf)
		if k == NullOffset {
			continue
		}
		seen++
		if CellKind(buf[k]) == KindString && binary.LittleEndian.Uint32(buf[k+strLenOff:k+strLenOff+4]) > 0 && buf[k+strDataOff] == 0 {
			dst = append(dst, PropEntry{
				KeyOff: k,
				Val:    value.Value(binary.LittleEndian.Uint64(e[8:16])),
				Flags:  uint32(kf>>32) & 0xFF,
			})
		}
	}
	return dst
}

// StringBytes returns a read-only view of the UTF-8 bytes of a KindString cell at off.
// The returned slice aliases the arena buffer and is valid only until the next arena mutation or GC.
func (a *Arena) StringBytes(off uint32) []byte {
	n := a.getU32(off + strLenOff)
	return a.buf[off+strDataOff : off+strDataOff+n]
}

// LiveBytesView returns a read-only view of the arena's live buffer [0:top].
// Valid only until the next arena mutation or GC.
func (a *Arena) LiveBytesView() []byte {
	return a.buf[:a.top]
}

// ExportSnapshotView returns a Snapshot whose LiveBytes aliases the arena's internal
// buffer [0:top] without allocating or copying. Valid only until the next arena mutation or GC.
func (a *Arena) ExportSnapshotView() Snapshot {
	return Snapshot{
		Limit:       a.limit,
		Top:         a.top,
		BaseEnd:     a.baseEnd,
		GCThreshold: a.gcThreshold,
		GCPending:   a.gcPending,
		GCCount:     a.gcCount,
		LiveBytes:   a.buf[:a.top],
	}
}
