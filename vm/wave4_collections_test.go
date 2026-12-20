package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestCollectionProbeBudget(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	set, err := v.Eval(`new Set(Array.from({length: 1024}, (_, i) => i));`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	defer v.PinVal(&set)()
	setOff := set.RefOffset()
	entries, _ := v.arena.ObjectGet(setOff, v.atoms.slotSetEntries)
	va := entries.RefOffset()
	n := v.arena.ValueArrayLen(va)
	idx, err := v.getOrBuildCollIndex(setOff, va, n, 1)
	if err != nil || idx == nil {
		t.Fatalf("building index: %v", err)
	}
	// Model a long chain left by colliding keys and deletions without
	// depending on the hash seed or the current rehash policy.
	key := value.Int32(0)
	hash := v.hashSameValueZero(key)
	mask := uint32(len(idx.buckets) - 1)
	start := hash & mask
	for i := uint32(0); i < 65; i++ {
		idx.buckets[(start+i)&mask] = collBucketTombstone
	}
	idx.buckets[(start+65)&mask] = uint64(hash)<<32 | 1
	v.ResetFuel(1 + uint64(n)/8)
	if _, err := v.setHasValue(setOff, key); !errors.Is(err, libcm.ErrOutOfFuel) || v.collIndex[setOff] != idx {
		t.Fatalf("exhausted lookup should not probe the index: %v", err)
	}
	v.ResetFuel(2 + uint64(n)/8)
	if found, err := v.setHasValue(setOff, key); !found || err != nil || v.collIndex[setOff] != nil || v.fuelUsed != v.fuelLimit {
		t.Fatalf("lookup should drop the index and finish within the linear budget: found=%t, err=%v, fuel=%d/%d", found, err, v.fuelUsed, v.fuelLimit)
	}
}

func TestCollectionBackingKindRuntimeGuards(t *testing.T) {
	v := remediationVM(t, libcm.DefaultConfig())
	_, err := v.Eval(`
		globalThis.m = new Map([[1, 2]]);
		globalThis.s = new Set([1]);
		globalThis.p = new URLSearchParams("a=b");
		globalThis.mi = m.entries(); globalThis.si = s.values();
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	bytes, err := v.allocByteArray([]byte{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	backing := value.InternalRef(bytes)
	defer v.PinVal(&backing)()
	for _, tc := range []struct{ owner, slot string }{{"m", slotMapEntries}, {"s", slotSetEntries}, {"p", slotURLParams}} {
		owner := snapshotGlobal(t, v.arena, tc.owner)
		atom, _ := v.arena.FindInternedString(tc.slot)
		if err := v.arena.ObjectSet(owner.RefOffset(), atom, backing); err != nil {
			t.Fatal(err)
		}
	}
	got, err := v.Eval(`m.get(1) === undefined && s.size === 0 && p.get("a") === null && mi.next().done && si.next().done;`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || got != value.Bool(true) {
		t.Fatalf("invalid backing arrays should be ignored: %v, %v", got, err)
	}
}
