package arena

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

func newTestArenaWithCells(t *testing.T) (*Arena, uint32, uint32, uint32) {
	t.Helper()
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("arena.New: %v", err)
	}
	obj, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	arr, err := a.AllocArray(2)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	ba, err := a.AllocByteArray([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	if err != nil {
		t.Fatalf("AllocByteArray: %v", err)
	}
	a.SetRoot(RootGlobalObject, obj)
	a.SetRoot(RootArrayProto, arr)
	if _, err := a.InternString("alpha"); err != nil {
		t.Fatalf("InternString: %v", err)
	}
	return a, obj, arr, ba
}

func TestPhase3_SEC10_RootSlotKindValidation(t *testing.T) {
	a, obj, arr, ba := newTestArenaWithCells(t)
	va, err := a.AllocValueArrayCap(3, 3) // non-power-of-two len for atom-table test
	if err != nil {
		t.Fatalf("AllocValueArrayCap: %v", err)
	}
	baseSnap := a.ExportSnapshot()

	// Baseline snapshot must restore cleanly.
	if _, err := RestoreSnapshot(baseSnap); err != nil {
		t.Fatalf("baseline RestoreSnapshot failed: %v", err)
	}

	cloneSnap := func() Snapshot {
		cp := baseSnap
		cp.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
		return cp
	}

	setRootRaw := func(s *Snapshot, slot RootSlot, off uint32) {
		pos := rootsSlotsOff + uint32(slot)*4
		binary.LittleEndian.PutUint32(s.LiveBytes[pos:pos+4], off)
	}

	cases := []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{
			name: "RootAtomTable-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootAtomTable, ba)
			},
		},
		{
			name: "RootAtomTable-points-to-Object",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootAtomTable, obj)
			},
		},
		{
			name: "RootAtomTable-non-power-of-two-len",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootAtomTable, va)
			},
		},
		{
			name: "RootAtomTable-non-string-entry",
			mutate: func(s *Snapshot) {
				tbl := binary.LittleEndian.Uint32(s.LiveBytes[rootsSlotsOff : rootsSlotsOff+4])
				binary.LittleEndian.PutUint64(s.LiveBytes[tbl+vaDataOff:tbl+vaDataOff+8], uint64(value.Int32(7)))
			},
		},
		{
			name: "RootAtomTable-forged-atomCount",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint32(s.LiveBytes[rootsAtomCountOff:rootsAtomCountOff+4], math.MaxUint32)
			},
		},
		{
			name: "RootGlobalObject-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootGlobalObject, ba)
			},
		},
		{
			name: "RootObjectProto-points-to-Array",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootObjectProto, arr)
			},
		},
		{
			name: "RootArrayProto-points-to-Object",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootArrayProto, obj)
			},
		},
		{
			name: "RootFunctionProto-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootFunctionProto, ba)
			},
		},
		{
			name: "RootStringProto-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootStringProto, ba)
			},
		},
		{
			name: "RootErrorProto-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootErrorProto, ba)
			},
		},
		{
			name: "RootPromiseProto-points-to-ByteArray",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootPromiseProto, ba)
			},
		},
		{
			name: "RootMicrotaskQueue-points-to-Object",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootMicrotaskQueue, obj)
			},
		},
		{
			name: "RootPendingHostCalls-points-to-Object",
			mutate: func(s *Snapshot) {
				setRootRaw(s, RootPendingHostCalls, obj)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := cloneSnap()
			tc.mutate(&s)
			if _, err := RestoreSnapshot(s); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("%s: got %v, want ErrSnapshotCorrupt", tc.name, err)
			}
		})
	}
}

func TestPhase3_SEC11_ValueArrayTailAndArrayBacking(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("arena.New: %v", err)
	}
	vaOff, err := a.AllocValueArrayCap(1, 4)
	if err != nil {
		t.Fatalf("AllocValueArrayCap: %v", err)
	}
	a.ValueArraySet(vaOff, 0, value.Int32(42))

	arrOff, err := a.AllocArray(4)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	if err := a.ArraySet(arrOff, 0, value.Int32(1)); err != nil {
		t.Fatalf("ArraySet: %v", err)
	}
	if err := a.ArraySet(arrOff, 1, value.Int32(2)); err != nil {
		t.Fatalf("ArraySet: %v", err)
	}
	baOff, err := a.AllocByteArray([]byte{9, 8, 7, 6})
	if err != nil {
		t.Fatalf("AllocByteArray: %v", err)
	}

	// Out-of-bounds ValueArrayGet / ValueArraySet must never panic.
	if got := a.ValueArrayGet(vaOff, 4); !got.IsUndefined() {
		t.Fatalf("ValueArrayGet(oob) = %v, want undefined", got)
	}
	if got := a.ValueArrayGet(vaOff, math.MaxUint32); !got.IsUndefined() {
		t.Fatalf("ValueArrayGet(MaxUint32) = %v, want undefined", got)
	}
	if got := a.ValueArrayGet(NullOffset, 0); !got.IsUndefined() {
		t.Fatalf("ValueArrayGet(NullOffset) = %v, want undefined", got)
	}
	a.ValueArraySet(vaOff, 4, value.Int32(99))
	a.ValueArraySet(vaOff, math.MaxUint32, value.Int32(99))
	a.ValueArraySet(NullOffset, 0, value.Int32(99))

	baseSnap := a.ExportSnapshot()
	if _, err := RestoreSnapshot(baseSnap); err != nil {
		t.Fatalf("baseline RestoreSnapshot failed: %v", err)
	}

	// 1. Non-zero forged NaN-boxed ref in [vaLen, vaCap) tail slot must fail.
	tailRef := baseSnap
	tailRef.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
	binary.LittleEndian.PutUint64(
		tailRef.LiveBytes[vaOff+vaDataOff+2*8:vaOff+vaDataOff+3*8],
		uint64(value.ObjectRef(0xDEAD0000)),
	)
	if _, err := RestoreSnapshot(tailRef); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("forged ValueArray tail ref: got %v, want ErrSnapshotCorrupt", err)
	}

	// 2. Non-zero garbage scalar in [vaLen, vaCap) tail slot must fail.
	tailScalar := baseSnap
	tailScalar.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
	binary.LittleEndian.PutUint64(
		tailScalar.LiveBytes[vaOff+vaDataOff+1*8:vaOff+vaDataOff+2*8],
		uint64(value.Int32(123)),
	)
	if _, err := RestoreSnapshot(tailScalar); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("non-zero ValueArray tail scalar: got %v, want ErrSnapshotCorrupt", err)
	}

	// 3. vaLen > vaCap must fail.
	badLen := baseSnap
	badLen.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
	binary.LittleEndian.PutUint32(badLen.LiveBytes[vaOff+vaLenOff:vaOff+vaLenOff+4], 5)
	if _, err := RestoreSnapshot(badLen); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("vaLen > vaCap: got %v, want ErrSnapshotCorrupt", err)
	}

	// 4. KindArray backing ValueArrayLen > arrLen must fail.
	badArr := baseSnap
	badArr.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
	binary.LittleEndian.PutUint32(badArr.LiveBytes[arrOff+arrLenOff:arrOff+arrLenOff+4], 1)
	if _, err := RestoreSnapshot(badArr); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("KindArray backing vaLen > arrLen: got %v, want ErrSnapshotCorrupt", err)
	}

	// 5. KindArray proto pointing to non-object cell (KindByteArray) must fail.
	badProto := baseSnap
	badProto.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
	binary.LittleEndian.PutUint32(badProto.LiveBytes[arrOff+arrProtoOff:arrOff+arrProtoOff+4], baOff)
	if _, err := RestoreSnapshot(badProto); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("KindArray non-object proto: got %v, want ErrSnapshotCorrupt", err)
	}
}

func TestPhase3_SEC34_BitsetUint32Overflow(t *testing.T) {
	// Verify uint64 word-count calculation does not wrap to 0 for tops >= 0xFFFFFE01.
	for _, top := range []uint32{0xFFFFFE00, 0xFFFFFE08, 0xFFFFFFF8} {
		words := int((uint64(top) + 511) >> 9)
		if words <= 0 {
			t.Fatalf("numWords overflowed for top=0x%x: got %d", top, words)
		}
		if uint64(words)*512 < uint64(top) {
			t.Fatalf("numWords=%d too small for top=0x%x", words, top)
		}
	}

	// Crafted snapshot with near-MaxUint32 Limit/Top must fail cleanly without panicking.
	snap := Snapshot{
		Limit:     0xFFFFFFF8,
		Top:       0xFFFFFE08,
		BaseEnd:   rootsCellSize,
		LiveBytes: make([]byte, rootsCellSize),
	}
	if _, err := RestoreSnapshot(snap); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("overflow Top snapshot: got %v, want ErrSnapshotCorrupt", err)
	}
}

func TestPhase3_SEC35_SymbolMetadataValidation(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("arena.New: %v", err)
	}
	descA, err := a.InternString("privA")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	descB, err := a.InternString("pubB")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	sym1, err := a.AllocSymbol(descA, SymFlagHasDesc|SymFlagPrivate)
	if err != nil {
		t.Fatalf("AllocSymbol 1: %v", err)
	}
	sym2, err := a.AllocSymbol(descB, SymFlagHasDesc)
	if err != nil {
		t.Fatalf("AllocSymbol 2: %v", err)
	}
	baseSnap := a.ExportSnapshot()
	if _, err := RestoreSnapshot(baseSnap); err != nil {
		t.Fatalf("baseline RestoreSnapshot failed: %v", err)
	}

	cloneSnap := func() Snapshot {
		cp := baseSnap
		cp.LiveBytes = append([]byte(nil), baseSnap.LiveBytes...)
		return cp
	}

	cases := []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{
			name: "unknown-flag-bits",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint16(s.LiveBytes[sym2+2:sym2+4], SymFlagHasDesc|0x0080)
			},
		},
		{
			name: "private-and-registered-both-set",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint16(s.LiveBytes[sym1+2:sym1+4], SymFlagHasDesc|SymFlagPrivate|SymFlagRegistered)
			},
		},
		{
			name: "hasDesc-flag-with-null-desc",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint32(s.LiveBytes[sym2+symDescOff:sym2+symDescOff+4], NullOffset)
			},
		},
		{
			name: "non-null-desc-without-hasDesc-flag",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint16(s.LiveBytes[sym2+2:sym2+4], 0)
			},
		},
		{
			name: "duplicate-symID-aliasing-private-symbol",
			mutate: func(s *Snapshot) {
				id1 := binary.LittleEndian.Uint32(s.LiveBytes[sym1+symIDOff : sym1+symIDOff+4])
				binary.LittleEndian.PutUint32(s.LiveBytes[sym2+symIDOff:sym2+symIDOff+4], id1)
			},
		},
		{
			name: "zero-symID",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint32(s.LiveBytes[sym2+symIDOff:sym2+symIDOff+4], 0)
			},
		},
		{
			name: "symID-exceeds-roots-symbol-counter",
			mutate: func(s *Snapshot) {
				binary.LittleEndian.PutUint32(s.LiveBytes[rootsSymbolCounterOff:rootsSymbolCounterOff+4], 1)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := cloneSnap()
			tc.mutate(&s)
			if _, err := RestoreSnapshot(s); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("%s: got %v, want ErrSnapshotCorrupt", tc.name, err)
			}
		})
	}
}
