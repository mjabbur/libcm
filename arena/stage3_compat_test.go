package arena

import (
	"testing"

	"github.com/mjabbur/libcm/value"
)

func TestStage3_REV17_REV18_CompatAndDenseElemUndefined(t *testing.T) {
	a, err := New(256 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// REV-17: Preserve legacy WatchPrototypes([5]uint32) signature and behavior.
	p0, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	p1, err := a.AllocObject(p0)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	a.WatchPrototypes([5]uint32{p0, p1})
	ep0 := a.PrototypeEpoch()
	keyOff, err := a.InternString("k")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	if err := a.ObjectDefineProp(p1, keyOff, value.Int32(1), PropFlagDefault); err != nil {
		t.Fatalf("ObjectDefineProp: %v", err)
	}
	if a.PrototypeEpoch() == ep0 {
		t.Fatalf("expected WatchPrototypes([5]uint32) to bump PrototypeEpoch on mutation")
	}

	// REV-17: Preserve legacy TryInsertLiteralSlot (6-arg) signature.
	obj, err := a.AllocObjectWithPropCap(p0, 4)
	if err != nil {
		t.Fatalf("AllocObjectWithPropCap: %v", err)
	}
	k0, err := a.InternString("alpha")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	slot := a.StringHash(k0) & 3
	if !a.TryInsertLiteralSlot(obj, k0, slot, 0, 4, value.Int32(42)) {
		t.Fatalf("TryInsertLiteralSlot failed on fresh literal object")
	}
	if got, ok := a.ObjectGet(obj, k0); !ok || got != value.Int32(42) {
		t.Fatalf("ObjectGet after TryInsertLiteralSlot = (%v, %v), want (42, true)", got, ok)
	}

	// REV-18: ArrayHasDenseElem returns (value.Undefined(), false) for absent,
	// out-of-range, and hole indices.
	arr, err := a.AllocDenseArray(3)
	if err != nil {
		t.Fatalf("AllocDenseArray: %v", err)
	}
	a.ArraySetDense(arr, 0, value.Int32(7))
	a.ArraySetDense(arr, 1, value.Hole())
	a.ArraySetDense(arr, 2, value.Int32(9))

	if v, ok := a.ArrayHasDenseElem(arr, 0); !ok || v != value.Int32(7) {
		t.Fatalf("idx 0: got (%v, %v), want (7, true)", v, ok)
	}
	if v, ok := a.ArrayHasDenseElem(arr, 1); ok || v != value.Undefined() {
		t.Fatalf("hole idx 1: got (%v, %v), want (Undefined, false)", v, ok)
	}
	if v, ok := a.ArrayHasDenseElem(arr, 99); ok || v != value.Undefined() {
		t.Fatalf("out-of-range idx 99: got (%v, %v), want (Undefined, false)", v, ok)
	}
	emptyArr, err := a.AllocArray(0)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	if v, ok := a.ArrayHasDenseElem(emptyArr, 0); ok || v != value.Undefined() {
		t.Fatalf("empty array idx 0: got (%v, %v), want (Undefined, false)", v, ok)
	}
}
