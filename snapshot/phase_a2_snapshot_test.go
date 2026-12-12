package snapshot_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestSnapshotRestoreMidAsyncGeneratorWithBinaryBigIntURL(t *testing.T) {
	const script = `
		const enc = new TextEncoder();
		const dec = new TextDecoder();
		const header = enc.encode("pkt:");
		const baseBig = 1_000_000_000_000_000_000n;
		const endpoint = new URL("/v2/stream?mode=fast", "https://octo.local");

		async function* fetchChunks() {
			const c1 = await hostChunk(1);
			yield baseBig + BigInt(c1);
			const c2 = await hostChunk(2);
			yield baseBig + BigInt(c2);
		}

		let sum = 0n;
		for await (const x of fetchChunks()) {
			sum += x;
		}
		return dec.decode(header) + endpoint.pathname + ":" + endpoint.searchParams.get("mode") + ":" + sum.toString();
	`

	bindHost := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostChunk")
	}

	v1, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindHost(v1); err != nil {
		t.Fatalf("bindHost v1: %v", err)
	}

	// Step 1: pause at first hostChunk(1) inside async function*
	status, _, err := v1.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle at first hostChunk, got %v", status)
	}
	p1 := v1.PendingHostCalls()
	if len(p1) != 1 || p1[0].Name != "hostChunk" {
		t.Fatalf("expected 1 pending hostChunk, got %+v", p1)
	}

	// Snapshot mid-async-generator #1
	blob1, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("snapshot.Encode #1: %v", err)
	}

	// Restore into v2, resolve first chunk with 42, advance to second hostChunk(2)
	v2, err := snapshot.Restore(blob1, script, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("snapshot.Restore #1: %v", err)
	}
	if err := v2.ResolveHostCall(v2.PendingHostCalls()[0].ID, value.Int32(42)); err != nil {
		t.Fatalf("ResolveHostCall #1: %v", err)
	}
	status2, _, err := v2.Step()
	if err != nil {
		t.Fatalf("v2.Step: %v", err)
	}
	if status2 != vm.StatusIdle {
		t.Fatalf("expected StatusIdle at second hostChunk, got %v", status2)
	}

	// Snapshot mid-async-generator #2 (after first yield + await!)
	blob2, err := snapshot.Encode(v2)
	if err != nil {
		t.Fatalf("snapshot.Encode #2: %v", err)
	}

	// Restore into v3, resolve second chunk with 58, finish!
	v3, err := snapshot.Restore(blob2, script, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("snapshot.Restore #2: %v", err)
	}
	if err := v3.ResolveHostCall(v3.PendingHostCalls()[0].ID, value.Int32(58)); err != nil {
		t.Fatalf("ResolveHostCall #2: %v", err)
	}
	status3, res, err := v3.Step()
	if err != nil {
		t.Fatalf("v3.Step: %v", err)
	}
	if status3 != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", status3)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got %v", res)
	}
	got := v3.Arena().ReadString(res.RefOffset())
	want := "pkt:/v2/stream:fast:2000000000000000100"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
