package snapshot_test

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestSnapshotRejectsWrongHiddenBackingKind(t *testing.T) {
	const src = `
		globalThis.map = new Map([[1, 2]]);
		globalThis.set = new Set([3]);
		globalThis.params = new URLSearchParams("a=b");
		await hostPause();
		return map.get(1) === 2 && set.has(3) && params.get("a") === "b";`
	state, blob := encodeValidA2Snapshot(t, src)
	opts := snapshot.RestoreOptions{BindHost: func(v *vm.VM) error { return v.RegisterAsyncHostFunc("hostPause") }}
	if _, err := snapshot.Restore(blob, src, opts); err != nil {
		t.Fatalf("valid snapshot: %v", err)
	}
	for _, tc := range []struct{ owner, slot string }{{"map", "\x00entries"}, {"set", "\x00entries"}, {"params", "\x00uparams"}} {
		t.Run(tc.owner, func(t *testing.T) {
			a, err := arena.RestoreSnapshot(state.Arena)
			if err != nil {
				t.Fatal(err)
			}
			bytes, err := a.AllocByteArray([]byte{1, 2})
			if err != nil {
				t.Fatal(err)
			}
			name, _ := a.FindInternedString(tc.owner)
			owner, _ := a.ObjectGet(a.GetRoot(arena.RootGlobalObject), name)
			slot, _ := a.FindInternedString(tc.slot)
			if old, ok := a.ObjectGet(owner.RefOffset(), slot); !ok || !old.IsInternal() || a.CellKindOf(old.RefOffset()) != arena.KindValueArray {
				t.Fatal("missing original backing array")
			}
			if err := a.ObjectSet(owner.RefOffset(), slot, value.InternalRef(bytes)); err != nil {
				t.Fatal(err)
			}
			bad := *state
			bad.Arena = a.ExportSnapshot()
			reserved := bad.Arena.LiveBytes[bytes+12 : bytes+16]
			if binary.LittleEndian.Uint32(reserved) != 0 {
				t.Fatal("AllocByteArray must zero the reserved word")
			}
			assertCorruptRestore(t, "wrong backing kind with zero reserved word", &bad, src)
			binary.LittleEndian.PutUint32(reserved, 1)
			if _, err := arena.RestoreSnapshot(bad.Arena); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("arena accepted nonzero reserved word: %v", err)
			}
			assertCorruptRestore(t, "wrong backing kind with nonzero reserved word", &bad, src)
		})
	}
}

func TestSnapshotRejectsUnrecognizedInternalProperties(t *testing.T) {
	const src = `
		globalThis.map = new Map([[1, 2]]);
		globalThis.ordinary = { get x() { return 1; }, [Symbol.iterator]() {} };
		await hostPause();
		return ordinary.x;`
	state, _ := encodeValidA2Snapshot(t, src)
	for _, tc := range []struct {
		name, owner, key string
		write            func(value.Value) value.Value
	}{
		{"unknown hidden name", "map", "\x00unrecognized", func(v value.Value) value.Value { return v }},
		{"public data slot", "ordinary", "public", func(v value.Value) value.Value { return v }},
		{"wrong owner", "ordinary", "\x00entries", func(v value.Value) value.Value { return v }},
		{"wrong tag", "map", "\x00entries", func(value.Value) value.Value { return value.Int32(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := arena.RestoreSnapshot(state.Arena)
			if err != nil {
				t.Fatal(err)
			}
			key, err := a.InternString(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			global := a.GetRoot(arena.RootGlobalObject)
			mapKey, _ := a.FindInternedString("map")
			m, _ := a.ObjectGet(global, mapKey)
			entriesKey, _ := a.FindInternedString("\x00entries")
			entries, _ := a.ObjectGet(m.RefOffset(), entriesKey)
			ownerKey, _ := a.FindInternedString(tc.owner)
			owner, _ := a.ObjectGet(global, ownerKey)
			if err := a.ObjectSet(owner.RefOffset(), key, tc.write(entries)); err != nil {
				t.Fatal(err)
			}
			bad := *state
			bad.Arena = a.ExportSnapshot()
			assertCorruptRestore(t, tc.name, &bad, src)
		})
	}
}

func TestSnapshotRestoresIteratorSlotShapes(t *testing.T) {
	const src = `
		const iter = Array.prototype.values.call("abc");
		const wrapped = Iterator.from({next: 42});
		const concat = Iterator.concat([1], [2]);
		const zip = Iterator.zip([[1], [2]], {mode: "longest"});
		const keyed = Iterator.zipKeyed({a: [1], b: [2]});
		await hostPause();
		let delayedTypeError = false;
		try { wrapped.next(); } catch (e) { delayedTypeError = e instanceof TypeError; }
		return delayedTypeError && iter.next().value === "a" && concat.next().value === 1 &&
			zip.next().value[1] === 2 && keyed.next().value.b === 2;`
	_, blob := encodeValidA2Snapshot(t, src)
	v, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		BindHost: func(v *vm.VM) error { return v.RegisterAsyncHostFunc("hostPause") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.ResolveHostCall(v.PendingHostCalls()[0].ID, value.Undefined()); err != nil {
		t.Fatal(err)
	}
	if st, got, err := v.Step(); st != vm.StatusDone || got != value.Bool(true) || err != nil {
		t.Fatalf("iterator state after restore: %v, %v, %v", st, got, err)
	}
}

func TestSnapshotRejectsPoisonedKeyedCombinatorState(t *testing.T) {
	const src = `return (await Promise.allKeyed({a: hostPause()})).a;`
	state, blob := encodeValidA2Snapshot(t, src)
	opts := snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: func(v *vm.VM) error { return v.RegisterAsyncHostFunc("hostPause") },
	}
	v, err := snapshot.Restore(blob, src, opts)
	if err != nil {
		t.Fatalf("valid Promise.allKeyed snapshot: %v", err)
	}
	if err := v.ResolveHostCall(v.PendingHostCalls()[0].ID, value.Int32(42)); err != nil {
		t.Fatal(err)
	}
	if st, got, err := v.Step(); st != vm.StatusDone || got != value.Int32(42) || err != nil {
		t.Fatalf("step after restore = %v, %v, %v; want Done, 42", st, got, err)
	}

	a, err := arena.RestoreSnapshot(state.Arena)
	if err != nil {
		t.Fatal(err)
	}
	modeAtom, ok := a.FindInternedString("\x00ck")
	if !ok {
		t.Fatal("missing combinator mode atom")
	}
	stateAtom, ok := a.FindInternedString("\x00cs")
	if !ok {
		t.Fatal("missing capability state atom")
	}
	var stateOff uint32
	used := a.UsedBytes()
	for off := uint32(0); off < used; off += a.CellSizeOf(off) {
		if a.CellKindOf(off) != arena.KindObject {
			continue
		}
		if mv, ok := a.ObjectGet(off, modeAtom); ok && mv == value.Int32(4) {
			sv, ok := a.ObjectGet(off, stateAtom)
			if !ok || !sv.IsObject() || a.CellKindOf(sv.RefOffset()) != arena.KindArray {
				t.Fatal("missing capability state array")
			}
			stateOff = sv.RefOffset()
			break
		}
	}
	if stateOff == 0 {
		t.Fatal("missing mode-4 combinator element in snapshot")
	}
	poisonObj, err := a.AllocObject(arena.NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ArraySet(stateOff, 4, value.ObjectRef(poisonObj)); err != nil {
		t.Fatal(err)
	}
	bad := *state
	bad.Arena = a.ExportSnapshot()
	assertCorruptRestore(t, "poisoned keyed combinator state[4] KindObject", &bad, src)
}
