package snapshot_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/vm"
)

func makePanicTestSnapshot(t *testing.T) ([]byte, string) {
	t.Helper()
	const src = `return (await hostPause("x")) + 1;`
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("hostPause"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return blob, src
}

func TestSnapshotRestore_PanicRecoveryDefault(t *testing.T) {
	if libcm.EnvPanicRecoveryDisabled() {
		t.Skip("default recovery is disabled by LIBCM_NO_RECOVER")
	}
	blob, src := makePanicTestSnapshot(t)
	_, err := snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config: libcm.DefaultConfig(),
		BindHost: func(_ *vm.VM) error {
			panic("bindHost boom")
		},
	})
	if !errors.Is(err, libcm.ErrInternalPanic) {
		t.Fatalf("Restore error = %v, want errors.Is(ErrInternalPanic)", err)
	}
	var pe *libcm.InternalPanicError
	if !errors.As(err, &pe) {
		t.Fatalf("Restore error %T does not match *libcm.InternalPanicError", err)
	}
	if pe.Value != "bindHost boom" {
		t.Fatalf("InternalPanicError.Value = %v, want %q", pe.Value, "bindHost boom")
	}
	if len(pe.Stack) == 0 || len(pe.Stack) > 4096 {
		t.Fatalf("InternalPanicError.Stack len = %d, want in (0, 4096]", len(pe.Stack))
	}
}

func TestSnapshotRestore_PanicRecoveryDisabledPropagates(t *testing.T) {
	blob, src := makePanicTestSnapshot(t)
	cfg := libcm.DefaultConfig()
	cfg.DisablePanicRecovery = true

	defer func() {
		r := recover()
		if r != "bindHost unrecovered" {
			t.Fatalf("recovered = %v, want %q", r, "bindHost unrecovered")
		}
	}()
	_, _ = snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config: cfg,
		BindHost: func(_ *vm.VM) error {
			panic("bindHost unrecovered")
		},
	})
	t.Fatalf("expected panic to propagate when DisablePanicRecovery=true")
}

func TestSnapshotRestore_EnvNoRecoverPropagates(t *testing.T) {
	t.Setenv("LIBCM_NO_RECOVER", "1")
	blob, src := makePanicTestSnapshot(t)

	defer func() {
		r := recover()
		if r != "bindHost env no recover" {
			t.Fatalf("recovered = %v, want %q", r, "bindHost env no recover")
		}
	}()
	_, _ = snapshot.Restore(blob, src, snapshot.RestoreOptions{
		Config: libcm.DefaultConfig(),
		BindHost: func(_ *vm.VM) error {
			panic("bindHost env no recover")
		},
	})
	t.Fatalf("expected panic to propagate when LIBCM_NO_RECOVER=1")
}
