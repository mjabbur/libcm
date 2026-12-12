package snapshot_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestSnapshotRestoreAsyncClassWithPrivateFieldsAndSymbol(t *testing.T) {
	const script = `
		const tagSym = Symbol.for("session.tag");
		const localSym = Symbol("local-marker");

		class Worker {
			#count: number = 10;
			#prefix: string;

			constructor(prefix: string) {
				this.#prefix = prefix;
				this[tagSym] = "v1";
				this[localSym] = 99;
			}

			async run(delta: number): Promise<string> {
				const remote = await fetchValue(this.#prefix, this.#count);
				this.#count += delta + remote;
				return this.#prefix + ":" + this.#count + ":" + this[tagSym] + ":" + this[localSym] + ":" + Symbol.keyFor(tagSym);
			}
		}

		const w = new Worker("job");
		return await w.run(5);
	`

	bindHost := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("fetchValue")
	}

	v1, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := bindHost(v1); err != nil {
		t.Fatalf("bindHost v1: %v", err)
	}
	status, _, err := v1.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got %v", status)
	}
	pending := v1.PendingHostCalls()
	if len(pending) != 1 || pending[0].Name != "fetchValue" {
		t.Fatalf("expected 1 pending fetchValue host call, got %+v", pending)
	}

	blob, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("snapshot.Encode: %v", err)
	}

	// Restore into a completely fresh VM and resume!
	v2, err := snapshot.Restore(blob, script, snapshot.RestoreOptions{
		Config:   libcm.DefaultConfig(),
		BindHost: bindHost,
	})
	if err != nil {
		t.Fatalf("snapshot.Restore: %v", err)
	}
	p2 := v2.PendingHostCalls()
	if len(p2) != 1 || p2[0].ID != pending[0].ID {
		t.Fatalf("restored pending host calls mismatch: %+v", p2)
	}
	if err := v2.ResolveHostCall(p2[0].ID, value.Int32(27)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	status2, res, err := v2.Step()
	if err != nil {
		t.Fatalf("v2 Step: %v", err)
	}
	if status2 != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", status2)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got %v", res)
	}
	got := v2.Arena().ReadString(res.RefOffset())
	want := "job:42:v1:99:session.tag"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
