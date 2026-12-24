package arena

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/mjabbur/libcm"
)

// A forged prop-table key atom near the uint32 ceiling must fail validation
// with ErrSnapshotCorrupt, not panic: k+16 used to wrap uint32 and then index
// the cell-start bitset far out of range.
func TestWave4ValidatePropTableKeyAtomOverflow(t *testing.T) {
	const top = 256
	live := make([]byte, top)
	starts := make([]uint64, 1)
	const off = 64
	size := uint32(ptBaseSize + 2*ptEntrySize)
	binary.LittleEndian.PutUint64(live[off:off+8], uint64(KindPropTable)|(uint64(size)<<32))
	binary.LittleEndian.PutUint32(live[off+ptCountOff:off+ptCountOff+4], 1)
	binary.LittleEndian.PutUint32(live[off+ptCapOff:off+ptCapOff+4], 2)
	eOff := off + ptEntriesOff
	binary.LittleEndian.PutUint32(live[eOff+ptEntryKeyOff:eOff+ptEntryKeyOff+4], 0xfffffff0)
	binary.LittleEndian.PutUint32(live[eOff+ptEntryFlgOff:eOff+ptEntryFlgOff+4], PropFlagDefault)
	setCellStart(starts, off)
	var scratch validateRefScratch
	err := validatePropTableRefs(live, starts, nil, top, off, &scratch)
	if !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("expected ErrSnapshotCorrupt, got %v", err)
	}
}

// Property lookups probe with a power-of-two mask and snapshot validation
// enforces the same invariant, so allocation must reject broken capacities
// instead of publishing an unreadable, unrestorable table.
func TestWave4PropTableCapPowerOfTwoEnforced(t *testing.T) {
	a, err := New(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.allocPropTable(3); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("allocPropTable(3) err = %v, want ErrOutOfMemory", err)
	}
	if _, err := a.allocPropTable(0); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("allocPropTable(0) err = %v, want ErrOutOfMemory", err)
	}
	if _, err := a.allocPropTable(4); err != nil {
		t.Fatalf("allocPropTable(4): %v", err)
	}
	if _, _, ok := a.TryAllocLiteralObjectWithPT(NullOffset, 3); ok {
		t.Fatal("TryAllocLiteralObjectWithPT accepted non-power-of-two cap 3")
	}
	if _, _, ok := a.TryAllocLiteralObjectWithPT(NullOffset, 4); !ok {
		t.Fatal("TryAllocLiteralObjectWithPT rejected power-of-two cap 4")
	}
}

// SetClosureProto must invalidate prototype watches like its object/array
// siblings, or method-IC caches keep stale state after a closure's proto changes.
func TestWave4SetClosureProtoBumpsPrototypeEpoch(t *testing.T) {
	a, err := New(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := a.AllocClosure(NullOffset, NullOffset, NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	var watch [10]uint32
	watch[0] = cl
	a.WatchPrototypeSet(watch)
	before := a.PrototypeEpoch()
	a.SetClosureProto(cl, NullOffset)
	if a.PrototypeEpoch() <= before {
		t.Fatal("SetClosureProto did not bump PrototypeEpoch for a watched closure")
	}
}

// With exactly cloneHeadroom bytes below the limit, the headroom computation
// used to wrap uint32 and silently hand the clone no headroom.
func TestWave4CloneBufferLenNearUint32Max(t *testing.T) {
	const top = 0xFFFFEFF8
	const limit = 0xFFFFFFF8
	if got := cloneBufferLen(top, limit); got != limit {
		t.Fatalf("cloneBufferLen(%#x, %#x) = %#x, want %#x", top, limit, got, limit)
	}
}

// Align8(initialCap) wrapped uint32 for huge requests, silently falling back to
// the minimum buffer instead of clamping to the configured limit.
func TestWave4NewWithInitialCapClampsHugeRequest(t *testing.T) {
	a, err := NewWithInitialCap(1<<20, math.MaxUint32)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(a.Bytes()); got != 1<<20 {
		t.Fatalf("initial buffer len = %d, want %d", got, 1<<20)
	}
}
