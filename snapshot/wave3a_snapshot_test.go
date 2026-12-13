package snapshot_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestWave3A_SnapshotPreservesBigInt64Arrays(t *testing.T) {
	const script = `
		const i64 = new BigInt64Array([-42n, 2n ** 62n]);
		const u64 = new BigUint64Array([-1n, 7n]);
		const delta = await hostPause();
		return JSON.stringify({
			i0: i64[0].toString(),
			i1: i64[1].toString(),
			u0: u64[0].toString(),
			taLocale: i64.toLocaleString(),
			unscop: Array.prototype[Symbol.unscopables].flat,
			hasEval: typeof eval === "function",
			delta,
		});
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
	if err := v2.ResolveHostCall(v2.PendingHostCalls()[0].ID, value.Int32(9)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, res, err := v2.Step()
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("expected StatusDone, got st=%v err=%v", st2, err)
	}
	got, err := v2.ValueToGo(res)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	want := `{"i0":"-42","i1":"4611686018427387904","u0":"18446744073709551615","taLocale":"-42,4611686018427387904","unscop":true,"hasEval":true,"delta":9}`
	if got != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}
