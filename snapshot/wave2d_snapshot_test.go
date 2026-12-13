package snapshot_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestWave2D_SnapshotPreservesArrayPropTableAndAccessors(t *testing.T) {
	const script = `
		let backing = 5;
		const arr = [1, 2];
		Object.defineProperty(arr, "0", {
			get() { return backing; },
			set(v) { backing = v; },
			enumerable: true,
			configurable: true,
		});
		Object.defineProperty(arr, "3", {
			value: 77,
			writable: false,
			enumerable: false,
			configurable: false,
		});
		const delta = await hostPause();
		arr[0] = backing + delta;
		return { a0: arr[0], a3: arr[3], len: arr.length, keys: Object.keys(arr).join(",") };
	`

	bindHost := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostPause")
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
		t.Fatalf("expected StatusIdle, got st=%v err=%v", st, err)
	}
	calls := v1.PendingHostCalls()
	if len(calls) != 1 || calls[0].Name != "hostPause" {
		t.Fatalf("expected 1 pending hostPause, got %+v", calls)
	}

	blob, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("snapshot.Encode: %v", err)
	}

	v2, err := snapshot.Restore(blob, script, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("snapshot.Restore: %v", err)
	}
	if err := v2.ResolveHostCall(v2.PendingHostCalls()[0].ID, value.Int32(37)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, res, err := v2.Step()
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("expected StatusDone, got st=%v err=%v", st2, err)
	}
	gotAny, err := v2.ValueToGo(res)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	got := gotAny.(map[string]any)
	if got["a0"] != float64(42) || got["a3"] != float64(77) || got["len"] != float64(4) || got["keys"] != "0,1" {
		t.Fatalf("restored array mismatch: %#v", got)
	}
}
