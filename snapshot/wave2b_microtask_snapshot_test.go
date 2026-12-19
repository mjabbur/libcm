package snapshot_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestWave2B_SnapshotWithPendingMicrotasks(t *testing.T) {
	const script = `
		// Exercise >300 microtasks before pausing at StatusIdle so microtaskHead
		// compaction and reset run cleanly prior to snapshot capture.
		let preSum = 0;
		const preBatch = [];
		for (let i = 0; i < 320; i++) {
			preBatch.push(Promise.resolve(i).then(x => { preSum += x; }));
		}
		await Promise.all(preBatch);

		const results = await Promise.all([
			hostFetch("a").then(v => v + "!"),
			hostFetch("b").then(v => v + "?"),
		]);
		return preSum + ":" + results.join(",");
	`

	bindHost := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostFetch")
	}

	v1, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindHost(v1); err != nil {
		t.Fatalf("bindHost: %v", err)
	}

	st, _, err := v1.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	if v1.PendingMicrotaskCount() != 0 {
		t.Fatalf("expected 0 pending microtasks at StatusIdle, got %d", v1.PendingMicrotaskCount())
	}

	blob, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("Encode at StatusIdle: %v", err)
	}

	// Queue microtasks on v1 via ResolveHostCall (before Step) and verify Encode fails closed.
	v1Calls := v1.PendingHostCalls()
	if len(v1Calls) != 2 {
		t.Fatalf("expected 2 pending calls on v1, got %d", len(v1Calls))
	}
	for _, c := range v1Calls {
		s, err := v1.NewString("val_" + v1.ToString(c.Args[0]))
		if err != nil {
			t.Fatalf("NewString: %v", err)
		}
		if err := v1.ResolveHostCall(c.ID, s); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
	}
	if v1.PendingMicrotaskCount() != 2 {
		t.Fatalf("expected 2 pending microtasks after ResolveHostCall, got %d", v1.PendingMicrotaskCount())
	}
	if _, err := snapshot.Encode(v1); !errors.Is(err, libcm.ErrNotIdle) {
		t.Fatalf("Encode with pending microtasks: got %v, want ErrNotIdle", err)
	}

	// Restore snapshot into v2, queue microtasks, run GC compaction, and complete.
	v2, err := snapshot.Restore(blob, script, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if v2.PendingMicrotaskCount() != 0 {
		t.Fatalf("restored VM should start with 0 pending microtasks, got %d", v2.PendingMicrotaskCount())
	}

	v2Calls := v2.PendingHostCalls()
	if len(v2Calls) != 2 {
		t.Fatalf("expected 2 pending calls on v2, got %d", len(v2Calls))
	}
	for i := 0; i < 2; i++ {
		c := v2.PendingHostCalls()[0]
		s, err := v2.NewString(fmt.Sprintf("%s_%d", v2.ToString(c.Args[0]), i))
		if err != nil {
			t.Fatalf("NewString: %v", err)
		}
		if err := v2.ResolveHostCall(c.ID, s); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
	}
	if v2.PendingMicrotaskCount() != 2 {
		t.Fatalf("expected 2 pending microtasks on v2, got %d", v2.PendingMicrotaskCount())
	}

	// Compact arena while microtasks are pending in the queue!
	v2.CollectGC()

	st, res, err := v2.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step on v2: st=%v err=%v", st, err)
	}
	if v2.PendingMicrotaskCount() != 0 {
		t.Fatalf("expected 0 pending microtasks after Step, got %d", v2.PendingMicrotaskCount())
	}

	// sum(0..319) = 319 * 320 / 2 = 51040
	want := value.Undefined()
	_ = want
	if got := v2.ToString(res); got != "51040:a_0!,b_1?" {
		t.Fatalf("got %q, want %q", got, "51040:a_0!,b_1?")
	}
}
