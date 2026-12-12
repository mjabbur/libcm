package snapshot_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPhase55_P0_03_ABIFingerprintAndCompileModeRejection(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("fetch"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	src := `const r = await fetch("k"); return r;`
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// 1. Mutating ABIFingerprint must fail Restore with ErrSnapshotMismatch.
	tampered := mutateAndResignSnapshot(t, blob, func(s *vm.SnapshotState) {
		s.ABIFingerprint[0] ^= 0xff
	})
	_, err = snapshot.Restore(tampered, src, snapshot.RestoreOptions{
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("fetch")
		},
	})
	if !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("tampered ABIFingerprint: got %v, want ErrSnapshotMismatch", err)
	}

	// 2. Diverging caller-supplied CompileOpts.Mode must fail Restore with ErrSnapshotMismatch.
	badMode := compiler.CompileOptions{Mode: compiler.ModeScript}
	_, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
		CompileOpts: &badMode,
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("fetch")
		},
	})
	if !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("diverging CompileOpts.Mode: got %v, want ErrSnapshotMismatch", err)
	}

	// 3. Matching CompileOpts.Mode (with custom Filename) succeeds.
	okMode := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "restored.ts"}
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		CompileOpts: &okMode,
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("fetch")
		},
	})
	if err != nil {
		t.Fatalf("Restore with matching mode: %v", err)
	}
	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	sVal, _ := restored.NewString("ok")
	if err := restored.ResolveHostCall(calls[0].ID, sVal); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step after restore: st=%s err=%v", st, err)
	}
	goRes, _ := restored.ValueToGo(res)
	if goRes != "ok" {
		t.Fatalf("got %v, want ok", goRes)
	}
}

func TestPhase55_P0_03_PreludeBytecodeMismatchRejected(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v1, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	// Evaluate prelude A before running the script.
	if _, err := v1.Eval(`function preludeHelper() { return 1; }`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("prelude A: %v", err)
	}
	if err := v1.RegisterAsyncHostFunc("wait"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	src := `const x = await wait(); return preludeHelper() + x;`
	st, _, err := v1.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	blob, err := snapshot.Encode(v1)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// Restore onto a VM with a DIFFERENT prelude body (same proto count = 2, different bytecode!).
	_, err = snapshot.Restore(blob, src, snapshot.RestoreOptions{
		BindHost: func(v *vm.VM) error {
			if _, err := v.Eval(`function preludeHelper() { return 999; }`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
				return err
			}
			return v.RegisterAsyncHostFunc("wait")
		},
	})
	if !errors.Is(err, libcm.ErrSnapshotMismatch) {
		t.Fatalf("expected ErrSnapshotMismatch for changed prelude bytecode, got %v", err)
	}
}

func TestPhase55_P1_04_CompletedGeneratorGCAndSnapshotRestore(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("pause"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *vm.VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		const obj = {
			base: 10,
			*makeGen() {
				const captured = this.base + 5;
				const fn = () => captured;
				yield fn();
			}
		};
		const g = obj.makeGen();
		const first = g.next().value;
		const end = g.next(); // completes generator -> clearState() tombstone

		// Allocate garbage and force compaction so the generator's old closure/this offsets move or vanish.
		for (let i = 0; i < 100; i++) {
			const tmp = { s: "garbage-" + i + "-" + "z".repeat(32) };
			void tmp;
		}
		forceGC();

		const after = await pause(first);
		const stillDone = g.next().done;
		return { first, endDone: end.done, after, stillDone };
	`

	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	v.CollectGC()

	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		BindHost: func(v *vm.VM) error {
			if err := v.RegisterAsyncHostFunc("pause"); err != nil {
				return err
			}
			return v.RegisterHostFunc("forceGC", func(vm *vm.VM, _ []value.Value) (value.Value, error) {
				vm.CollectGC()
				return value.Undefined(), nil
			})
		},
	})
	if err != nil {
		t.Fatalf("Restore failed after completed generator + GC: %v", err)
	}
	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := restored.ResolveHostCall(calls[0].ID, value.Int32(77)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step after restore: st=%s err=%v", st, err)
	}
	goVal, _ := restored.ValueToGo(res)
	m := goVal.(map[string]any)
	if m["first"] != float64(15) || m["endDone"] != true || m["after"] != float64(77) || m["stillDone"] != true {
		t.Fatalf("unexpected result: %#v", m)
	}
}

func TestPhase55_P0_01_And_P1_02_SnapshotPreservesResolverGateAndReportedFlag(t *testing.T) {
	var reportedCount int
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg, vm.WithUnhandledRejectionHandler(func(_ *vm.VM, _ value.Value) {
		reportedCount++
	}))
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("wait"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	src := `
		// Trigger one unhandled rejection before snapshot.
		Promise.reject("pre-snap-err");

		// Nested thenable that awaits a host call before calling its resolver.
		const p = new Promise((resolve) => {
			resolve({
				then(res) {
					wait("inside-thenable").then((v) => res(v + 1));
				}
			});
		});
		return await p;
	`
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	if reportedCount != 1 {
		t.Fatalf("expected 1 unhandled rejection report before snapshot, got %d", reportedCount)
	}

	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	var restoredReports int
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		VMOptions: []vm.Option{
			vm.WithUnhandledRejectionHandler(func(_ *vm.VM, _ value.Value) {
				restoredReports++
			}),
		},
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("wait")
		},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	if err := restored.ResolveHostCall(calls[0].ID, value.Int32(41)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step: st=%s err=%v", st, err)
	}
	if !res.IsInt32() || res.AsInt32() != 42 {
		t.Fatalf("got %v, want 42", res)
	}
	if restoredReports != 0 {
		t.Fatalf("expected 0 duplicate rejection reports after restore, got %d", restoredReports)
	}
	if len(restored.UnhandledRejections()) != 1 {
		t.Fatalf("expected 1 preserved unhandled rejection, got %d", len(restored.UnhandledRejections()))
	}
}

func TestPhase55_BaseImage_HostLibopsAndSnapshotInterop(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello from base image\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	bindAll := func(target *vm.VM) (*host.AgentEnv, error) {
		env, err := host.BindAgentEnv(target, host.EnvConfig{
			MaxOutputBytes: cfg.MaxOutputBytes,
		})
		if err != nil {
			return nil, err
		}
		if _, err := libops.Bind(target, libops.Config{WorkspaceRoot: ws}); err != nil {
			return nil, err
		}
		if err := target.RegisterAsyncHostFunc("remoteFetch"); err != nil {
			return nil, err
		}
		return env, nil
	}

	env, err := bindAll(v)
	if err != nil {
		t.Fatalf("bindAll: %v", err)
	}

	src := `
		const txt = lib.read("hello.txt").trim();
		const remote = await remoteFetch(txt);
		text(txt + ":" + remote);
		return txt + "|" + remote;
	`
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%s err=%v", st, err)
	}
	_ = env

	// Snapshot exported from a NewFromBase VM must restore cleanly via snapshot.Restore!
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode from NewFromBase VM: %v", err)
	}

	var restoredEnv *host.AgentEnv
	restored, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		BindHost: func(target *vm.VM) error {
			var bErr error
			restoredEnv, bErr = bindAll(target)
			return bErr
		},
	})
	if err != nil {
		t.Fatalf("Restore from NewFromBase snapshot: %v", err)
	}
	calls := restored.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending call, got %d", len(calls))
	}
	remoteVal, _ := restored.NewString("remote-ok")
	if err := restored.ResolveHostCall(calls[0].ID, remoteVal); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st, res, err := restored.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step: st=%s err=%v", st, err)
	}
	goRes, _ := restored.ValueToGo(res)
	if goRes != "hello from base image|remote-ok" {
		t.Fatalf("got %v, want hello from base image|remote-ok", goRes)
	}
	if len(restoredEnv.Outputs()) != 1 {
		t.Fatalf("expected 1 emitted output, got %d", len(restoredEnv.Outputs()))
	}
}
