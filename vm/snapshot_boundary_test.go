package vm

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func TestRestoreTypedSnapshotBoundary(t *testing.T) {
	const closureSrc = `let x = 1; globalThis.keep = () => x; await hold(); return x;`
	const trySrc = `try { return 40 + await hold(); } catch (err) { return 2; }`
	const pendingSrc = `try { return 1; } finally { await hold(); }`
	const genSrc = `const make = async function*(){ yield hold(); }; globalThis.g1 = make(); g1.next(); return await hold();`
	const completedSrc = `globalThis.it = (function*(){return 1})(); it.next(); return await hold();`
	type mutate func(*testing.T, *SnapshotState, *arena.Arena)
	tests := []struct {
		name, src, diagnostic string
		adjust                mutate
	}{
		{"captured local", closureSrc, "locals", func(t *testing.T, s *SnapshotState, a *arena.Arena) {
			f := &s.Suspended[0]
			for i, x := range f.Locals {
				if x.IsInternal() && a.CellKindOf(x.RefOffset()) == arena.KindBoxCell {
					f.Locals[i] = value.InternalRef(a.GetRoot(arena.RootUser0))
					return
				}
			}
			t.Fatal("missing captured local")
		}},
		{"closure upvalue", closureSrc, "upvalue", func(t *testing.T, s *SnapshotState, a *arena.Arena) {
			off := snapshotGlobal(t, a, "keep").RefOffset()
			_, uv, _ := a.ClosureHandles(off)
			a.ValueArraySet(uv, 0, value.InternalRef(a.GetRoot(arena.RootUser0)))
		}},
		{"missing frame closure", `let x=3; async function inner(){ await hold(); return x; } return await inner();`, "missing closure", func(t *testing.T, s *SnapshotState, a *arena.Arena) {
			for i := range s.Suspended {
				if f := &s.Suspended[i]; f.Present && f.ClosureOff != arena.NullOffset {
					_, uv, _ := a.ClosureHandles(f.ClosureOff)
					if uv != arena.NullOffset && a.ValueArrayLen(uv) != 0 {
						f.ClosureOff = arena.NullOffset
						return
					}
				}
			}
			t.Fatal("missing frame with upvalues")
		}},
		{"well-known type", closureSrc, "RootUser0 slot", func(t *testing.T, s *SnapshotState, a *arena.Arena) {
			wk := a.GetRoot(arena.RootUser0)
			a.ValueArraySet(wk, wkNumberProto, a.ValueArrayGet(wk, wkSymIterator))
		}},
		{"pending host name", closureSrc, "registered async function", func(_ *testing.T, s *SnapshotState, _ *arena.Arena) { s.PendingCalls[0].Name = "unbound" }},
		{"try stack prefix", trySrc, "try handler", func(t *testing.T, s *SnapshotState, _ *arena.Arena) {
			f := &s.Suspended[0]
			if len(f.OperandStack) < 1 || len(f.TryStack) != 1 {
				t.Fatal("missing try stack")
			}
			f.TryStack[0].SP = 1
		}},
		{"try catch target", trySrc, "try handler", func(_ *testing.T, s *SnapshotState, _ *arena.Arena) { s.Suspended[0].TryStack[0].CatchPC = 0 }},
		{"pending finally target", pendingSrc, "pending completion", func(_ *testing.T, s *SnapshotState, _ *arena.Arena) {
			f := &s.Suspended[0]
			f.Pending[0].FinallyPC = f.PC
		}},
		{"pending jump metadata", pendingSrc, "jump metadata", func(_ *testing.T, s *SnapshotState, _ *arena.Arena) {
			f := &s.Suspended[0]
			f.Pending[0].TargetPC = f.PC
		}},
		{"async generator slot", genSrc, "wrong frame", func(t *testing.T, s *SnapshotState, a *arena.Arena) {
			g := snapshotGlobal(t, a, "g1").RefOffset()
			atom, _ := a.FindInternedString(slotGenID)
			if err := a.ObjectDefineProp(g, atom, value.Int32(0), arena.PropFlagDefault); err != nil {
				t.Fatal(err)
			}
		}},
		{"async generator request", genSrc, "reaction and request", func(t *testing.T, s *SnapshotState, _ *arena.Arena) {
			for i := range s.Suspended {
				if s.Suspended[i].Kind == uint8(SuspendAsyncGenerator) {
					s.Suspended[i].PromiseID = s.TopPromiseID
					return
				}
			}
			t.Fatal("missing async generator")
		}},
		{"completed frame", completedSrc, "completed frame", func(t *testing.T, s *SnapshotState, _ *arena.Arena) {
			for i := range s.Suspended {
				if s.Suspended[i].State == uint8(SuspendCompleted) {
					s.Suspended[i].Locals = []value.Value{value.Undefined()}
					return
				}
			}
			t.Fatal("missing completed frame")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			v := remediationVM(t, cfg)
			s := remediationIdle(t, v, tc.src)
			if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, tc.src, nil); err != nil {
				t.Fatalf("valid snapshot: %v", err)
			}
			a, err := arena.RestoreSnapshot(s.Arena)
			if err != nil {
				t.Fatal(err)
			}
			tc.adjust(t, s, a)
			s.Arena = a.ExportSnapshot()
			target := remediationRestoreTarget(t, cfg)
			epoch := target.gcEpoch
			target.hot.nativeCache[0].epoch = epoch
			if err := target.RestoreIdleState(s, tc.src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("restore: %v (want %q)", err, tc.diagnostic)
			}
			if target.gcEpoch != epoch || target.hot.nativeCache[0].epoch != epoch || target.Status() != StatusReady {
				t.Fatal("validation failure mutated the destination VM")
			}
		})
	}
}

func snapshotGlobal(t *testing.T, a *arena.Arena, name string) value.Value {
	t.Helper()
	key, ok := a.FindInternedString(name)
	if !ok {
		t.Fatalf("missing atom %q", name)
	}
	v, ok := a.ObjectGet(a.GetRoot(arena.RootGlobalObject), key)
	if !ok {
		t.Fatalf("missing global %q", name)
	}
	return v
}

func TestRestoreCombinatorHandlerRequiresGateBox(t *testing.T) {
	const src = `return await hold();`
	cfg := libcm.DefaultConfig()
	v := remediationVM(t, cfg)
	s := remediationIdle(t, v, src)
	a, err := arena.RestoreSnapshot(s.Arena)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := a.AllocObject(arena.NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	a.SetCellFlags(handler, objFlagNativeFn)
	nativeID, _ := a.FindInternedString(slotNativeID)
	if err := a.ObjectDefineProp(handler, nativeID, value.Int32(v.combElemNativeID), arena.PropFlagDefault); err != nil {
		t.Fatal(err)
	}
	resArr, err := a.AllocArray(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ArrayPush(resArr, value.Undefined()); err != nil {
		t.Fatal(err)
	}
	stateArr, err := a.AllocArray(4)
	if err != nil {
		t.Fatal(err)
	}
	for _, elem := range []value.Value{value.ObjectRef(resArr), value.ObjectRef(handler), value.ObjectRef(handler), value.Int32(1)} {
		if _, err := a.ArrayPush(stateArr, elem); err != nil {
			t.Fatal(err)
		}
	}
	for _, slot := range []struct {
		name string
		val  value.Value
	}{
		{slotCapabilityState, value.ObjectRef(stateArr)},
		{slotCombinatorIndex, value.Int32(0)},
		{slotCombinatorMode, value.Int32(0)},
	} {
		atom, err := a.InternString(slot.name)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.ObjectDefineProp(handler, atom, slot.val, arena.PropFlagDefault); err != nil {
			t.Fatal(err)
		}
	}
	reject := func() {
		t.Helper()
		s.Arena = a.ExportSnapshot()
		if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), "gate box") {
			t.Fatalf("restore: %v", err)
		}
	}
	reject() // missing atom
	gate, err := a.InternString(combElemGateSlot)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ObjectDefineProp(handler, gate, value.InternalRef(a.GetRoot(arena.RootUser0)), arena.PropFlagDefault); err != nil {
		t.Fatal(err)
	}
	reject() // incorrect cell kind
	box, err := a.AllocBoxCell(value.Bool(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ObjectDefineProp(handler, gate, value.InternalRef(box), arena.PropFlagDefault); err != nil {
		t.Fatal(err)
	}
	s.Arena = a.ExportSnapshot()
	if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, src, nil); err != nil {
		t.Fatalf("valid gate: %v", err)
	}
}
