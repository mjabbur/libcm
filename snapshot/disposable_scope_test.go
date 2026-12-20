package snapshot_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestSnapshotUsingBeforeAndDuringDisposal(t *testing.T) {
	const src = `
		const log = [];
		try {
			using first = {name: "first", [Symbol.dispose]() { log.push(this.name); throw this; }};
			await using last = {name: "last", [Symbol.asyncDispose]() { log.push(this.name); return step(2); }};
			await step(1);
			throw {name: "body"};
		} catch (e) {
			return log.join(",") === "last,first" && e instanceof SuppressedError && e.error.name === "first" &&
				e.suppressed instanceof SuppressedError && e.suppressed.error === 42 && e.suppressed.suppressed.name === "body";
		}
	`
	v, err := vm.New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatal(err)
	}
	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	for checkpoint := 1; checkpoint <= 2; checkpoint++ {
		if err != nil || st != vm.StatusIdle {
			t.Fatalf("checkpoint %d: status=%s, err=%v; want idle", checkpoint, st, err)
		}
		blob, err := snapshot.Encode(v)
		if err != nil {
			t.Fatal(err)
		}
		v, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: testConfig(), BindHost: bindStepHost})
		if err != nil {
			t.Fatal(err)
		}
		calls := v.PendingHostCalls()
		if len(calls) != 1 || len(calls[0].Args) != 1 || calls[0].Args[0] != value.Int32(int32(checkpoint)) {
			t.Fatalf("checkpoint %d: unexpected calls %+v", checkpoint, calls)
		}
		if checkpoint == 1 {
			err = v.ResolveHostCall(calls[0].ID, value.Undefined())
		} else {
			err = v.RejectHostCall(calls[0].ID, value.Int32(42))
		}
		if err != nil {
			t.Fatal(err)
		}
		st, res, err = v.Step()
	}
	if err != nil || st != vm.StatusDone || res != value.Bool(true) {
		t.Fatalf("Step = %s, %v, %v; want StatusDone, true", st, res, err)
	}
}

func TestSnapshotRejectsMalformedDisposalState(t *testing.T) {
	const using = `using first = { [Symbol.dispose]() {} };`
	const reaction = `
		const stack = new AsyncDisposableStack();
		stack.use({ [Symbol.asyncDispose]() {} });
		stack.use({ [Symbol.asyncDispose]() {} });
		stack.defer(() => step(1));
		await stack.disposeAsync();`
	for _, fixture := range []struct {
		name, src string
	}{
		{"reaction", reaction},
		{"suspended-list", using + `await using last = { [Symbol.asyncDispose]() { return step(1); } };`},
		{"suspended-capability", using + `await step(1);`},
		{"sync-stack", `const stack = new DisposableStack(); stack.use({ [Symbol.dispose]() {} }); await step(1);`},
		{"async-stack", `const stack = new AsyncDisposableStack(); stack.use({ [Symbol.asyncDispose]() {} }); await step(1);`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			blob, opts := encodeDisposalFixture(t, fixture.src)
			for _, tc := range []struct {
				name string
				set  func(*arena.Arena, uint32)
			}{
				{"non-int-mode", func(a *arena.Arena, off uint32) { a.ValueArraySet(off, 0, value.Number(0)) }},
				{"unknown-mode", func(a *arena.Arena, off uint32) { a.ValueArraySet(off, 0, value.Int32(99)) }},
				{"invalid-resource", func(a *arena.Arena, off uint32) { a.ValueArraySet(off, 1, value.Null()) }},
				{"missing-method", func(a *arena.Arena, off uint32) { a.ValueArraySet(off, 2, value.Undefined()) }},
				{"noncallable-method", func(a *arena.Arena, off uint32) { a.ValueArraySet(off, 2, a.ValueArrayGet(off, 1)) }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					state, a := decodeDisposalFixture(t, blob)
					off := disposalFixtureList(t, fixture.name, state, a)
					tc.set(a, off)
					state.Arena = a.ExportSnapshot()
					assertDisposalRestoreCorrupt(t, state, opts, fixture.src)
				})
			}
			// Test state outside the record triples as well.
			t.Run("invalid-state", func(t *testing.T) {
				state, a := decodeDisposalFixture(t, blob)
				switch fixture.name {
				case "reaction":
					disposalFixtureReaction(t, state).OnRejected = value.Int32(1) // not throwing
				case "suspended-list":
					stack := state.Suspended[0].OperandStack
					stack[len(stack)-3] = value.Bool(true) // flags must be Int32
				case "suspended-capability":
					locals := state.Suspended[0].Locals
					for i, local := range locals {
						if local.IsInternal() {
							locals[i] = value.Null()
							break
						}
					}
				case "sync-stack":
					off := disposalFixtureList(t, fixture.name, state, a)
					a.ValueArraySet(off, 0, value.Int32(3)) // async mode in a sync stack
				case "async-stack":
					capability := disposalFixtureStackSlot(t, a, "\x00asyncDisposableStack")
					a.ValueArraySet(capability.RefOffset(), 0, value.Null())
				}
				state.Arena = a.ExportSnapshot()
				assertDisposalRestoreCorrupt(t, state, opts, fixture.src)
			})
			if fixture.name == "suspended-list" {
				t.Run("internal-awaited-operand", func(t *testing.T) {
					state, _ := decodeDisposalFixture(t, blob)
					stack := state.Suspended[0].OperandStack
					stack[len(stack)-1] = stack[len(stack)-4] // internal disposal list
					assertDisposalRestoreCorrupt(t, state, opts, fixture.src)
				})
			}
		})
	}
}

func encodeDisposalFixture(t *testing.T, src string) ([]byte, snapshot.RestoreOptions) {
	t.Helper()
	cfg := testConfig()
	cfg.DisablePanicRecovery = true
	opts := snapshot.RestoreOptions{Config: cfg, BindHost: bindStepHost}
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatal(err)
	}
	if st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}); err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync = %s, %v; want idle", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Restore(blob, src, opts); err != nil {
		t.Fatalf("restore unmodified fixture: %v", err)
	}
	return blob, opts
}

func decodeDisposalFixture(t *testing.T, blob []byte) (*vm.SnapshotState, *arena.Arena) {
	t.Helper()
	decoded, err := snapshot.Decode(blob)
	if err != nil {
		t.Fatal(err)
	}
	a, err := arena.RestoreSnapshot(decoded.State.Arena)
	if err != nil {
		t.Fatal(err)
	}
	return decoded.State, a
}

func assertDisposalRestoreCorrupt(t *testing.T, state *vm.SnapshotState, opts snapshot.RestoreOptions, src string) {
	t.Helper()
	blob, err := snapshot.EncodeState(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Restore(blob, src, opts); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("Restore: got %v, want ErrSnapshotCorrupt", err)
	}
}

func disposalFixtureReaction(t *testing.T, state *vm.SnapshotState) *vm.ReactionSnapshot {
	t.Helper()
	for _, p := range state.Promises {
		for i := range p.Reactions {
			if r := &p.Reactions[i]; r.OnFulfilled.IsInternal() { // detached disposal list
				return r
			}
		}
	}
	t.Fatal("fixture has no disposal reaction")
	return nil
}

func disposalFixtureStackSlot(t *testing.T, a *arena.Arena, name string) value.Value {
	t.Helper()
	key, ok := a.FindInternedString(name)
	if !ok {
		t.Fatalf("fixture has no atom for %q", name)
	}
	for off := uint32(0); off < a.UsedBytes(); off += a.CellSizeOf(off) {
		if a.CellKindOf(off) == arena.KindObject {
			if cap, ok := a.ObjectGet(off, key); ok {
				return cap
			}
		}
	}
	t.Fatalf("fixture has no %q slot", name)
	return value.Undefined()
}

func disposalFixtureList(t *testing.T, fixture string, state *vm.SnapshotState, a *arena.Arena) uint32 {
	t.Helper()
	var list value.Value
	switch fixture {
	case "reaction":
		list = disposalFixtureReaction(t, state).OnFulfilled
	case "suspended-list":
		stack := state.Suspended[0].OperandStack
		list = stack[len(stack)-4]
	case "suspended-capability":
		for _, local := range state.Suspended[0].Locals {
			if local.IsInternal() {
				list = a.ValueArrayGet(local.RefOffset(), 0)
				break
			}
		}
	case "sync-stack", "async-stack":
		slot := "\x00disposableStack"
		if fixture == "async-stack" {
			slot = "\x00asyncDisposableStack"
		}
		list = a.ValueArrayGet(disposalFixtureStackSlot(t, a, slot).RefOffset(), 0)
	}
	if !list.IsInternal() || a.CellKindOf(list.RefOffset()) != arena.KindValueArray || a.ValueArrayLen(list.RefOffset()) < 3 {
		t.Fatal("fixture has no disposal records")
	}
	return list.RefOffset()
}
