package value

import (
	"math"
	"testing"
)

func TestZeroValue(t *testing.T) {
	var v Value
	if v.IsTagged() {
		t.Fatalf("zero Value must not be tagged")
	}
	if !v.IsFloat() || !v.IsNumber() {
		t.Fatalf("zero Value must be float64 Number")
	}
	if v.IsRef() {
		t.Fatalf("zero Value must not be a ref")
	}
	if f := v.AsFloat64(); f != 0 || math.Signbit(f) {
		t.Fatalf("zero Value must be +0.0, got %v (signbit=%v)", f, math.Signbit(f))
	}
}

func TestFloatAndNegativeZero(t *testing.T) {
	posZero := Number(0.0)
	negZero := Number(math.Copysign(0, -1))
	posInf := Number(math.Inf(1))
	negInf := Number(math.Inf(-1))
	pi := Number(math.Pi)
	subnormal := Number(math.SmallestNonzeroFloat64)

	for _, tc := range []struct {
		name string
		v    Value
		want float64
	}{
		{"+0", posZero, 0.0},
		{"-0", negZero, math.Copysign(0, -1)},
		{"+Inf", posInf, math.Inf(1)},
		{"-Inf", negInf, math.Inf(-1)},
		{"pi", pi, math.Pi},
		{"subnormal", subnormal, math.SmallestNonzeroFloat64},
	} {
		if !tc.v.IsFloat() || !tc.v.IsNumber() {
			t.Errorf("%s: expected float Number", tc.name)
		}
		if tc.v.IsTagged() || tc.v.IsRef() || tc.v.IsInt32() {
			t.Errorf("%s: unexpected tag/ref/int32", tc.name)
		}
		got := tc.v.AsFloat64()
		if math.Float64bits(got) != math.Float64bits(tc.want) {
			t.Errorf("%s: got bits %#x, want %#x", tc.name, math.Float64bits(got), math.Float64bits(tc.want))
		}
	}

	if posZero == negZero {
		t.Fatalf("+0.0 and -0.0 must have distinct bit patterns")
	}
	if !math.Signbit(negZero.AsFloat64()) {
		t.Fatalf("-0.0 lost sign bit")
	}
	if math.Signbit(posZero.AsFloat64()) {
		t.Fatalf("+0.0 unexpectedly has sign bit")
	}
	if !posZero.SameValueZero(negZero) {
		t.Fatalf("SameValueZero(+0.0, -0.0) must be true")
	}
}

func TestNaNCanonicalization(t *testing.T) {
	nanPatterns := []uint64{
		math.Float64bits(math.NaN()),
		0x7FF8_0000_0000_0001, // positive quiet NaN with payload
		0x7FF0_0000_0000_0001, // positive signaling NaN
		0xFFF8_0000_0000_0000, // negative quiet NaN (collides with tag prefix if uncanonicalized!)
		0xFFF8_0009_0000_1234, // negative quiet NaN that looks like an ObjectRef!
		0xFFFF_FFFF_FFFF_FFFF, // all-ones negative quiet NaN
		0xFFF0_0000_0000_0001, // negative signaling NaN
	}

	for _, bits := range nanPatterns {
		f := math.Float64frombits(bits)
		if !math.IsNaN(f) {
			t.Fatalf("test pattern %#x is not NaN", bits)
		}
		v := Number(f)
		if uint64(v) != CanonicalNaN {
			t.Errorf("pattern %#x canonicalized to %#x, want %#x", bits, uint64(v), CanonicalNaN)
		}
		if v.IsTagged() || v.IsRef() {
			t.Errorf("canonical NaN must not be tagged or ref")
		}
		if !v.IsFloat() || !v.IsNumber() {
			t.Errorf("canonical NaN must be float Number")
		}
		if !math.IsNaN(v.AsFloat64()) {
			t.Errorf("canonical NaN AsFloat64() must be NaN")
		}
	}

	nanA := Number(math.NaN())
	nanB := Number(math.Float64frombits(0xFFFF_1234_5678_9ABC))
	if !nanA.SameValueZero(nanB) {
		t.Fatalf("SameValueZero(NaN, NaN) must be true")
	}
}

func TestInt32AndTryInt32(t *testing.T) {
	cases := []int32{math.MinInt32, -1_000_000, -1, 0, 1, 42, math.MaxInt32}
	for _, n := range cases {
		v := Int32(n)
		if !v.IsInt32() || !v.IsNumber() || v.IsFloat() || v.IsRef() {
			t.Errorf("Int32(%d): predicate mismatch", n)
		}
		if got := v.AsInt32(); got != n {
			t.Errorf("Int32(%d).AsInt32() = %d", n, got)
		}
		if got := v.AsFloat64(); got != float64(n) {
			t.Errorf("Int32(%d).AsFloat64() = %v", n, got)
		}
		if !v.SameValueZero(Number(float64(n))) {
			t.Errorf("Int32(%d) SameValueZero float64(%d) must be true", n, n)
		}
	}

	// -0.0 must NOT be converted to Int32(0)
	if _, ok := TryInt32(math.Copysign(0, -1)); ok {
		t.Fatalf("TryInt32(-0.0) must be false")
	}
	if v := NumberOrInt32(math.Copysign(0, -1)); !v.IsFloat() || !math.Signbit(v.AsFloat64()) {
		t.Fatalf("NumberOrInt32(-0.0) must preserve -0.0 float")
	}
	if v := NumberOrInt32(42.0); !v.IsInt32() || v.AsInt32() != 42 {
		t.Fatalf("NumberOrInt32(42.0) must return Int32(42)")
	}
	if v := NumberOrInt32(42.5); !v.IsFloat() || v.AsFloat64() != 42.5 {
		t.Fatalf("NumberOrInt32(42.5) must return float 42.5")
	}
	if v := NumberOrInt32(float64(math.MaxInt32) + 1); !v.IsFloat() {
		t.Fatalf("NumberOrInt32(MaxInt32+1) must return float")
	}
	if v := NumberOrInt32(math.NaN()); !v.IsFloat() || uint64(v) != CanonicalNaN {
		t.Fatalf("NumberOrInt32(NaN) must return CanonicalNaN")
	}
}

func TestImmediateTags(t *testing.T) {
	u := Undefined()
	n := Null()
	bt := Bool(true)
	bf := Bool(false)
	h := Hole()
	tdz := TDZ()

	if !u.IsUndefined() || u.IsNull() || u.IsRef() || u.IsNumber() {
		t.Errorf("Undefined predicate mismatch")
	}
	if !n.IsNull() || n.IsUndefined() || n.IsRef() || n.IsNumber() {
		t.Errorf("Null predicate mismatch")
	}
	if !bt.IsBool() || !bt.AsBool() || bt.IsRef() {
		t.Errorf("Bool(true) predicate mismatch")
	}
	if !bf.IsBool() || bf.AsBool() || bf.IsRef() {
		t.Errorf("Bool(false) predicate mismatch")
	}
	if !h.IsHole() || h.IsRef() || h.IsTDZ() {
		t.Errorf("Hole predicate mismatch")
	}
	if !tdz.IsTDZ() || tdz.IsRef() || tdz.IsHole() {
		t.Errorf("TDZ predicate mismatch")
	}

	if u.SameValueZero(n) {
		t.Errorf("SameValueZero(undefined, null) must be false")
	}
	if !u.SameValueZero(Undefined()) || !n.SameValueZero(Null()) {
		t.Errorf("SameValueZero on identical immediates must be true")
	}
	if bt.SameValueZero(bf) || !bt.SameValueZero(Bool(true)) {
		t.Errorf("SameValueZero on booleans failed")
	}
	if !math.IsNaN(u.AsFloat64()) {
		t.Errorf("Undefined().AsFloat64() must be NaN")
	}
}

func TestRefTagsAndOffsetRoundTrip(t *testing.T) {
	offsets := []uint32{0, 8, 64, 0x00FF_FFF8, 0xFFFF_FFF8}
	makers := []struct {
		name  string
		make  func(uint32) Value
		check func(Value) bool
		tag   Tag
	}{
		{"StringRef", StringRef, Value.IsString, TagString},
		{"ObjectRef", ObjectRef, Value.IsObject, TagObject},
		{"HostRef", HostRef, Value.IsHostRef, TagHostRef},
		{"InternalRef", InternalRef, Value.IsInternal, TagInternal},
	}

	for _, m := range makers {
		for _, off := range offsets {
			v := m.make(off)
			if !v.IsRef() || !m.check(v) || v.Tag() != m.tag {
				t.Errorf("%s(%#x): tag/predicate mismatch", m.name, off)
			}
			if v.IsNumber() || v.IsFloat() {
				t.Errorf("%s(%#x): ref must not be Number/Float", m.name, off)
			}
			if got := v.RefOffset(); got != off {
				t.Errorf("%s(%#x).RefOffset() = %#x", m.name, off, got)
			}
			nextOff := off ^ 0x1234_5678
			v2 := v.WithRefOffset(nextOff)
			if v2.Tag() != m.tag || v2.RefOffset() != nextOff {
				t.Errorf("%s.WithRefOffset(%#x): got tag=%d off=%#x", m.name, nextOff, v2.Tag(), v2.RefOffset())
			}
		}
	}

	// Non-ref WithRefOffset is a no-op
	i := Int32(123)
	if i.WithRefOffset(999) != i {
		t.Errorf("WithRefOffset on non-ref must be a no-op")
	}
	if i.RefOffset() != 0 {
		t.Errorf("RefOffset on non-ref must return 0")
	}
}
