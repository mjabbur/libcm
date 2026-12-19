package snapshot_test

import (
	"errors"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestWaveC_RestoreNoAliasingAndShellPath(t *testing.T) {
	src := `
		let total = 0;
		for (let i = 0; i < 16; i++) total += i;
		const res = await step("wave-c");
		return total + res + Date.now();
	`
	fixedNow := func() time.Time { return time.UnixMilli(123456) }
	v, err := vm.New(testConfig(), vm.WithNowFn(fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	if err := bindStepHost(v); err != nil {
		t.Fatal(err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}

	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	blobCopy := append([]byte(nil), blob...)

	// Restore with BindHost (reuses pre-sized arena buffer in place on commit).
	v2, err := snapshot.Restore(blobCopy, src, snapshot.RestoreOptions{
		Config:    testConfig(),
		BindHost:  bindStepHost,
		VMOptions: []vm.Option{vm.WithNowFn(fixedNow)},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Mutate input bytes after Restore; restored VM must not alias them.
	for i := range blobCopy {
		blobCopy[i] ^= 0xFF
	}

	calls := v2.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := v2.ResolveHostCall(calls[0].ID, value.Int32(7)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, val2, err := v2.Step()
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("Step after restore: st=%s err=%v", st2, err)
	}
	if val2.AsFloat64() != 120+7+123456 {
		t.Fatalf("got %v, want %v", val2.AsFloat64(), 120+7+123456)
	}

	// Restore with BindHost == nil exercises vm.RestoreFromBase (no base arena clone):
	// missing host function returns ErrSnapshotMismatch and nil VM.
	vMiss, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{Config: testConfig()})
	if err == nil || vMiss != nil || !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("expected ErrSnapshotMismatch and nil VM, got vm=%v err=%v", vMiss, err)
	}

	// Corrupt snapshot with BindHost == nil returns ErrSnapshotCorrupt and nil VM.
	bad := append([]byte(nil), blob...)
	bad[len(bad)-1] ^= 0x55
	vBad, err := snapshot.Restore(bad, src, snapshot.RestoreOptions{Config: testConfig()})
	if err == nil || vBad != nil || !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("expected ErrSnapshotCorrupt and nil VM, got vm=%v err=%v", vBad, err)
	}
}

func TestWaveC_RestoreIdleStateAtomicFailureAndReuse(t *testing.T) {
	src := `
		const state = { a: 42, b: "ok" };
		const suffix = await step("go");
		return state.a + ":" + state.b + ":" + suffix;
	`
	v1, err := vm.New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := bindStepHost(v1); err != nil {
		t.Fatal(err)
	}
	st, _, err := v1.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	snap1, err := v1.ExportIdleState()
	if err != nil {
		t.Fatal(err)
	}

	// Prepare an existing VM with distinct arena state and matching host binding.
	vExisting, err := vm.New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := bindStepHost(vExisting); err != nil {
		t.Fatal(err)
	}
	sentinelOff, err := vExisting.AllocStringBytes([]byte("intact"))
	if err != nil {
		t.Fatal(err)
	}
	if err := vExisting.SetGlobal("sentinel", value.StringRef(sentinelOff)); err != nil {
		t.Fatal(err)
	}
	beforeUsed := vExisting.Arena().UsedBytes()

	// Corrupt a copy of snap1 (bad hot atom offset -> fails after ValidateSnapshotForRestore).
	corruptSnap := *snap1
	corruptSnap.HotAtoms[0] = 3 // unaligned / invalid
	err = vExisting.RestoreIdleState(&corruptSnap, src, &compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("expected ErrSnapshotCorrupt, got %v", err)
	}

	// Atomic failure guarantee: vExisting's arena must remain completely untouched.
	if vExisting.Arena().UsedBytes() != beforeUsed {
		t.Fatalf("arena UsedBytes changed after failed RestoreIdleState: got %d, want %d", vExisting.Arena().UsedBytes(), beforeUsed)
	}
	sentinelKey, ok := vExisting.Arena().FindInternedString("sentinel")
	if !ok {
		t.Fatalf("sentinel key missing after failed RestoreIdleState")
	}
	sentinelVal, ok := vExisting.Arena().ObjectGet(vExisting.Arena().GetRoot(arena.RootGlobalObject), sentinelKey)
	if !ok || !sentinelVal.IsString() {
		t.Fatalf("sentinel global missing after failed RestoreIdleState")
	}
	if gotStr := vExisting.Arena().ReadString(sentinelVal.RefOffset()); gotStr != "intact" {
		t.Fatalf("sentinel = %q, want intact", gotStr)
	}

	// Now valid RestoreIdleState succeeds and reuses backing buffer cleanly.
	if err := vExisting.RestoreIdleState(snap1, src, &compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}); err != nil {
		t.Fatalf("valid RestoreIdleState failed: %v", err)
	}
	calls := vExisting.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := vExisting.ResolveHostCall(calls[0].ID, value.Int32(9)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, got2, err := vExisting.Step()
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("Step after valid RestoreIdleState: st=%s err=%v", st2, err)
	}
	if gotStr := vExisting.Arena().ReadString(got2.RefOffset()); gotStr != "42:ok:9" {
		t.Fatalf("got %q, want 42:ok:9", gotStr)
	}
}
