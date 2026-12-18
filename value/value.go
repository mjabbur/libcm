// Package value implements the 64-bit NaN-boxed Value representation for libcm.
//
// All finite and infinite IEEE-754 float64 values are stored directly as their
// raw 64-bit bit patterns. All NaN values are canonicalized to CanonicalNaN
// (0x7FF8_0000_0000_0000). Tagged immediates and traced uint32 arena-offset
// references use the upper 16-bit prefix 0xFFF8, which in IEEE-754 corresponds
// exclusively to negative quiet NaNs and therefore never collides with any
// finite float64, +/-Inf, or CanonicalNaN.
//
// The zero value Value(0) represents +0.0, which is a non-reference float64
// and is safe for the garbage collector to trace without initialization.
package value

import (
	"math"
	"strconv"
	"strings"
)

// Value is a 64-bit NaN-boxed JavaScript/internal runtime value.
type Value uint64

// Tag identifies the kind of a NaN-boxed tagged value.
type Tag uint16

const (
	// CanonicalNaN is the canonical IEEE-754 positive quiet NaN bit pattern.
	CanonicalNaN uint64 = 0x7FF8_0000_0000_0000

	tagPrefixMask uint64 = 0xFFFF_0000_0000_0000
	tagPrefix     uint64 = 0xFFF8_0000_0000_0000
	tagShift             = 32
	tagMask       uint64 = 0x0000_FFFF_0000_0000
	payloadMask   uint64 = 0x0000_0000_FFFF_FFFF
)

// Immediate and traced reference tags stored in bits 47..32 of tagged Values.
const (
	// TagNone is returned by Tag() for unboxed float64 values.
	TagNone Tag = 0

	// Immediate tags (< 8): not traced by GC.
	TagUndefined Tag = 1
	TagNull      Tag = 2
	TagBool      Tag = 3
	TagInt32     Tag = 4
	TagHole      Tag = 5
	TagTDZ       Tag = 6

	// Traced uint32 arena-offset reference tags (>= 8).
	TagString   Tag = 8
	TagObject   Tag = 9
	TagHostRef  Tag = 10
	TagInternal Tag = 11
	TagSymbol   Tag = 12
	TagBigInt   Tag = 13

	tagRefMin Tag = TagString
)

func makeTagged(tag Tag, payload uint32) Value {
	return Value(tagPrefix | (uint64(tag) << tagShift) | uint64(payload))
}

// Undefined returns the JavaScript undefined value.
func Undefined() Value {
	return makeTagged(TagUndefined, 0)
}

// Null returns the JavaScript null value.
func Null() Value {
	return makeTagged(TagNull, 0)
}

// Bool returns the JavaScript boolean value for b.
func Bool(b bool) Value {
	if b {
		return makeTagged(TagBool, 1)
	}
	return makeTagged(TagBool, 0)
}

// Int32 returns a tagged 32-bit signed integer Number value.
func Int32(n int32) Value {
	return makeTagged(TagInt32, uint32(n))
}

// Number returns an unboxed IEEE-754 float64 Value, canonicalizing all NaNs
// (including signaling, quiet, and negative NaNs) to CanonicalNaN.
func Number(f float64) Value {
	if math.IsNaN(f) {
		return Value(CanonicalNaN)
	}
	return Value(math.Float64bits(f))
}

// TryInt32 checks whether f can be losslessly represented as a JS int32
// without losing the sign of -0.0.
func TryInt32(f float64) (int32, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f == 0 && math.Signbit(f) {
		return 0, false
	}
	n := int32(f)
	if float64(n) != f {
		return 0, false
	}
	return n, true
}

// NumberOrInt32 returns an Int32-tagged Value when f fits losslessly in int32
// (excluding -0.0), or a canonicalized float64 Value otherwise.
func NumberOrInt32(f float64) Value {
	if n, ok := TryInt32(f); ok {
		return Int32(n)
	}
	return Number(f)
}

// Hole returns the internal sparse-array hole marker.
func Hole() Value {
	return makeTagged(TagHole, 0)
}

// TDZ returns the internal Temporal Dead Zone (uninitialized binding) marker.
func TDZ() Value {
	return makeTagged(TagTDZ, 0)
}

// StringRef returns a traced reference to a KindString cell at arena offset off.
func StringRef(off uint32) Value {
	return makeTagged(TagString, off)
}

// ObjectRef returns a traced reference to an object/array/closure cell at arena offset off.
func ObjectRef(off uint32) Value {
	return makeTagged(TagObject, off)
}

// HostRef returns a traced reference to a host cell at arena offset off.
func HostRef(off uint32) Value {
	return makeTagged(TagHostRef, off)
}

// InternalRef returns a traced reference to an internal VM cell (e.g. ValueArray, BoxCell)
// at arena offset off.
func InternalRef(off uint32) Value {
	return makeTagged(TagInternal, off)
}

// SymbolRef returns a traced reference to a KindSymbol cell at arena offset off.
func SymbolRef(off uint32) Value {
	return makeTagged(TagSymbol, off)
}

// BigIntRef returns a traced reference to a KindBigInt cell at arena offset off.
func BigIntRef(off uint32) Value {
	return makeTagged(TagBigInt, off)
}

// IsTagged reports whether v carries the 0xFFF8 NaN-boxing tag prefix.
func (v Value) IsTagged() bool {
	return (uint64(v) & tagPrefixMask) == tagPrefix
}

// Tag returns the Tag of a tagged Value, or TagNone for unboxed float64 values.
func (v Value) Tag() Tag {
	if !v.IsTagged() {
		return TagNone
	}
	return Tag((uint64(v) & tagMask) >> tagShift)
}

// IsFloat reports whether v is an unboxed IEEE-754 float64 (including +/-0, +/-Inf, CanonicalNaN).
func (v Value) IsFloat() bool {
	return (uint64(v) & tagPrefixMask) != tagPrefix
}

// IsInt32 reports whether v is a tagged int32 Number.
func (v Value) IsInt32() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagInt32) << tagShift))
}

// IsNumber reports whether v is a JavaScript Number (either unboxed float64 or tagged int32).
func (v Value) IsNumber() bool {
	return (uint64(v)&tagPrefixMask) != tagPrefix || (uint64(v)&(tagPrefixMask|tagMask)) == (tagPrefix|(uint64(TagInt32)<<tagShift))
}

// IsUndefined reports whether v is undefined.
func (v Value) IsUndefined() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagUndefined) << tagShift))
}

// IsNull reports whether v is null.
func (v Value) IsNull() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagNull) << tagShift))
}

// IsBool reports whether v is a boolean.
func (v Value) IsBool() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagBool) << tagShift))
}

// IsHole reports whether v is the internal sparse-array hole marker.
func (v Value) IsHole() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagHole) << tagShift))
}

// IsTDZ reports whether v is the internal TDZ uninitialized marker.
func (v Value) IsTDZ() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagTDZ) << tagShift))
}

// IsRef reports whether v is a GC-traced arena-offset reference (tag >= 8).
func (v Value) IsRef() bool {
	return (uint64(v) & (tagPrefixMask | 0x0000_FFF8_0000_0000)) == (tagPrefix | (uint64(tagRefMin) << tagShift))
}

// IsString reports whether v is a StringRef.
func (v Value) IsString() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagString) << tagShift))
}

// IsObject reports whether v is an ObjectRef.
func (v Value) IsObject() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagObject) << tagShift))
}

// IsHostRef reports whether v is a HostRef.
func (v Value) IsHostRef() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagHostRef) << tagShift))
}

// IsInternal reports whether v is an InternalRef.
func (v Value) IsInternal() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagInternal) << tagShift))
}

// IsSymbol reports whether v is a SymbolRef.
func (v Value) IsSymbol() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagSymbol) << tagShift))
}

// IsBigInt reports whether v is a BigIntRef.
func (v Value) IsBigInt() bool {
	return (uint64(v) & (tagPrefixMask | tagMask)) == (tagPrefix | (uint64(TagBigInt) << tagShift))
}

// AsFloat64 extracts the float64 value of a Number (both unboxed float64 and tagged int32).
// For non-number values, it returns math.NaN().
func (v Value) AsFloat64() float64 {
	if v.IsFloat() {
		return math.Float64frombits(uint64(v))
	}
	if v.IsInt32() {
		return float64(v.AsInt32())
	}
	return math.NaN()
}

// AsInt32 extracts the int32 payload of a tagged Int32 Value.
// Returns 0 if v is not tagged as TagInt32.
func (v Value) AsInt32() int32 {
	if !v.IsInt32() {
		return 0
	}
	return int32(uint32(uint64(v) & payloadMask))
}

// AsBool extracts the bool payload of a tagged Bool Value.
// Returns false if v is not tagged as TagBool.
func (v Value) AsBool() bool {
	if !v.IsBool() {
		return false
	}
	return (uint64(v) & payloadMask) != 0
}

// RefOffset extracts the uint32 arena offset of a traced reference Value.
// Returns 0 if v is not a reference.
func (v Value) RefOffset() uint32 {
	if !v.IsRef() {
		return 0
	}
	return uint32(v)
}

// WithRefOffset returns a copy of v with its lower 32-bit payload replaced by off.
// Intended for GC pointer forwarding on reference Values; non-reference Values are returned unchanged.
func (v Value) WithRefOffset(off uint32) Value {
	if !v.IsRef() {
		return v
	}
	return Value((uint64(v) &^ payloadMask) | uint64(off))
}

// SameValueZero implements ECMAScript SameValueZero comparison for Values:
//   - NaN equals NaN
//   - +0.0 equals -0.0
//   - Int32 and Float64 representations of the same numeric value are equal
//   - Reference values are compared by tag and offset (non-interned string content
//     equality must be checked at the arena/VM layer).
func (v Value) SameValueZero(other Value) bool {
	if v.IsNumber() && other.IsNumber() {
		a := v.AsFloat64()
		b := other.AsFloat64()
		if math.IsNaN(a) && math.IsNaN(b) {
			return true
		}
		return a == b
	}
	return v == other
}

// FormatNumber formats a float64 following ECMAScript Number::toString rules.
func FormatNumber(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		return "0"
	}
	if math.Trunc(f) == f && f >= -9007199254740991 && f <= 9007199254740991 {
		return strconv.FormatInt(int64(f), 10)
	}
	abs := math.Abs(f)
	if abs >= 1e-6 && abs < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	if idx := strings.IndexByte(s, 'e'); idx >= 0 && idx+3 < len(s) && s[idx+2] == '0' {
		s = s[:idx+2] + s[idx+3:]
	}
	return s
}
