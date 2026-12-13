package snapshot_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestWave4A_SnapshotPreservesResizableDetachedAndLengthTracking(t *testing.T) {
	const script = `
		const rab = new ArrayBuffer(8, { maxByteLength: 16 });
		const taAuto = new Int32Array(rab);
		const taFixed = new Uint8Array(rab, 0, 8);
		const dvAuto = new DataView(rab, 4);
		taAuto[0] = 42;
		taAuto[1] = 99;

		// Temporarily shrink rab so taFixed is out-of-bounds across snapshot boundary.
		rab.resize(4);

		// Also create a detached buffer + view via transfer().
		const oldBuf = new ArrayBuffer(4, { maxByteLength: 8 });
		new Uint8Array(oldBuf).set([1, 2, 3, 4]);
		const oldView = new Uint8Array(oldBuf);
		const movedBuf = oldBuf.transfer(6);

		const delta = await hostPause();

		// Grow rab back and verify all views survived snapshot round-trip.
		const shrunkLen = [taAuto.length, taFixed.length, dvAuto.byteLength];
		rab.resize(12);
		taAuto[2] = delta;

		return JSON.stringify({
			rab: [rab.byteLength, rab.maxByteLength, rab.resizable, rab.detached],
			shrunkLen,
			grown: [taAuto.length, taAuto[0], taAuto[2], taFixed.length, dvAuto.byteLength, dvAuto.getInt32(4, true)],
			oldBuf: [oldBuf.byteLength, oldBuf.maxByteLength, oldBuf.resizable, oldBuf.detached, oldView.length],
			movedBuf: [movedBuf.byteLength, movedBuf.maxByteLength, movedBuf.resizable, Array.from(new Uint8Array(movedBuf))],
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

	calls := v2.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending host call, got %d", len(calls))
	}
	if err := v2.ResolveHostCall(calls[0].ID, value.Int32(777)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := v2.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got st=%v err=%v", st, err)
	}

	want := `{"rab":[12,16,true,false],"shrunkLen":[1,0,0],"grown":[3,42,777,8,8,777],"oldBuf":[0,0,true,true,0],"movedBuf":[6,8,true,[1,2,3,4,0,0]]}`
	if got := v2.ToString(res); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
