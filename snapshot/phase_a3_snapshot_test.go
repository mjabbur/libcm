package snapshot_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPhaseA3Snapshot_RejectsLoadedESModules(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, referrer string) (string, string, error) {
		if spec == "./m.js" {
			return "m.js", `export const answer = 42;`, nil
		}
		return "", "", fmt.Errorf("not found")
	}

	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("step"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	src := `import { answer } from "./m.js"; const x = await step(answer); return x;`
	if err := v.Start(src, compiler.CompileOptions{
		Mode:     compiler.ModeAsyncFunction,
		Filename: "entry.js",
	}); err != nil {
		t.Fatalf("Start ESM: %v", err)
	}
	status, _, err := v.Step()
	if err != nil {
		t.Fatalf("Step ESM: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle at await step(), got %s", status)
	}

	if _, err := v.ExportIdleState(); !errors.Is(err, libcm.ErrSnapshotUnsupported) {
		t.Fatalf("ExportIdleState with loaded ES modules: got %v, want ErrSnapshotUnsupported", err)
	}
	if _, err := snapshot.Encode(v); !errors.Is(err, libcm.ErrSnapshotUnsupported) {
		t.Fatalf("snapshot.Encode with loaded ES modules: got %v, want ErrSnapshotUnsupported", err)
	}
}

func TestPhaseA3Snapshot_RejectsInvalidWeakRefsAndCallbacks(t *testing.T) {
	// Helper that creates a valid arena snapshot, mutates a specific Weak cell slot,
	// and asserts arena.RestoreSnapshot rejects it with ErrSnapshotCorrupt.
	checkMutated := func(t *testing.T, name string, setup func(a *arena.Arena) (cellOff uint32, mutateOff uint32, badVal value.Value)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			a, err := arena.New(256 * 1024)
			if err != nil {
				t.Fatalf("arena.New: %v", err)
			}
			_, mutateOff, badVal := setup(a)
			snap := a.ExportSnapshot()
			// Sanity check: unmodified snapshot restores cleanly.
			if _, err := arena.RestoreSnapshot(snap); err != nil {
				t.Fatalf("baseline RestoreSnapshot failed: %v", err)
			}
			// Corrupt the target 8-byte Value slot in LiveBytes.
			corrupted := snap
			corrupted.LiveBytes = append([]byte(nil), snap.LiveBytes...)
			binary.LittleEndian.PutUint64(corrupted.LiveBytes[mutateOff:mutateOff+8], uint64(badVal))
			if _, err := arena.RestoreSnapshot(corrupted); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("RestoreSnapshot(%s): got %v, want ErrSnapshotCorrupt", name, err)
			}
		})
	}

	// 1. KindWeakRef.target = InternalRef (KindBoxCell)
	checkMutated(t, "WeakRef_InternalRef", func(a *arena.Arena) (uint32, uint32, value.Value) {
		objOff, _ := a.AllocObject(arena.NullOffset)
		boxOff, _ := a.AllocBoxCell(value.Int32(1))
		wrOff, _ := a.AllocWeakRef(value.ObjectRef(objOff))
		// wrTargetOff = 8
		return wrOff, wrOff + 8, value.InternalRef(boxOff)
	})

	// 2. KindWeakRef.target = registered Symbol (SymFlagRegistered)
	checkMutated(t, "WeakRef_RegisteredSymbol", func(a *arena.Arena) (uint32, uint32, value.Value) {
		objOff, _ := a.AllocObject(arena.NullOffset)
		descOff, _ := a.AllocString("reg")
		symOff, _ := a.AllocSymbol(descOff, arena.SymFlagHasDesc|arena.SymFlagRegistered)
		wrOff, _ := a.AllocWeakRef(value.ObjectRef(objOff))
		return wrOff, wrOff + 8, value.SymbolRef(symOff)
	})

	// 3. KindWeakMap key = InternalRef
	checkMutated(t, "WeakMap_InternalRefKey", func(a *arena.Arena) (uint32, uint32, value.Value) {
		objOff, _ := a.AllocObject(arena.NullOffset)
		boxOff, _ := a.AllocBoxCell(value.Int32(2))
		wmOff, _ := a.AllocWeakMap(2)
		if !a.WeakMapSet(wmOff, value.ObjectRef(objOff), value.Int32(7)) {
			t.Fatalf("WeakMapSet failed")
		}
		// wmDataOff = 16, first entry key at wmOff + 16
		return wmOff, wmOff + 16, value.InternalRef(boxOff)
	})

	// 4. KindWeakSet key = Int32 primitive
	checkMutated(t, "WeakSet_PrimitiveKey", func(a *arena.Arena) (uint32, uint32, value.Value) {
		objOff, _ := a.AllocObject(arena.NullOffset)
		wsOff, _ := a.AllocWeakSet(2)
		if !a.WeakSetAdd(wsOff, value.ObjectRef(objOff)) {
			t.Fatalf("WeakSetAdd failed")
		}
		// wsDataOff = 16, first entry key at wsOff + 16
		return wsOff, wsOff + 16, value.Int32(123)
	})

	// 5. KindFinalizationRegistry callback = InternalRef
	checkMutated(t, "FinalizationRegistry_InternalRefCallback", func(a *arena.Arena) (uint32, uint32, value.Value) {
		cbOff, _ := a.AllocObject(arena.NullOffset)
		boxOff, _ := a.AllocBoxCell(value.Int32(3))
		frOff, _ := a.AllocFinalizationRegistry(value.ObjectRef(cbOff), 2)
		// frCallbackOff = 8
		return frOff, frOff + 8, value.InternalRef(boxOff)
	})

	// 6. KindFinalizationRegistry entry target = InternalRef
	checkMutated(t, "FinalizationRegistry_InternalRefTarget", func(a *arena.Arena) (uint32, uint32, value.Value) {
		cbOff, _ := a.AllocObject(arena.NullOffset)
		tgtOff, _ := a.AllocObject(arena.NullOffset)
		boxOff, _ := a.AllocBoxCell(value.Int32(4))
		frOff, _ := a.AllocFinalizationRegistry(value.ObjectRef(cbOff), 2)
		if !a.FinRegRegister(frOff, value.ObjectRef(tgtOff), value.Int32(1), value.Undefined()) {
			t.Fatalf("FinRegRegister failed")
		}
		// frDataOff = 24, first entry target at frOff + 24
		return frOff, frOff + 24, value.InternalRef(boxOff)
	})

	// 7. KindFinalizationRegistry entry token = registered Symbol
	checkMutated(t, "FinalizationRegistry_RegisteredSymbolToken", func(a *arena.Arena) (uint32, uint32, value.Value) {
		cbOff, _ := a.AllocObject(arena.NullOffset)
		tgtOff, _ := a.AllocObject(arena.NullOffset)
		descOff, _ := a.AllocString("regtok")
		symOff, _ := a.AllocSymbol(descOff, arena.SymFlagHasDesc|arena.SymFlagRegistered)
		frOff, _ := a.AllocFinalizationRegistry(value.ObjectRef(cbOff), 2)
		if !a.FinRegRegister(frOff, value.ObjectRef(tgtOff), value.Int32(1), value.Undefined()) {
			t.Fatalf("FinRegRegister failed")
		}
		// frDataOff = 24, token at +16 => frOff + 40
		return frOff, frOff + 40, value.SymbolRef(symOff)
	})
}
