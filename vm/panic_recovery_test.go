package vm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPanicRecovery_DefaultRecoversHostPanicAndKeepsVMClean(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("boom", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		panic("injected host panic")
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	// 1. Eval recovers panic as InternalPanicError wrapping ErrInternalPanic.
	_, err = v.Eval(`boom()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrInternalPanic) {
		t.Fatalf("Eval error = %v, want errors.Is(ErrInternalPanic)", err)
	}
	var pe *libcm.InternalPanicError
	if !errors.As(err, &pe) {
		t.Fatalf("Eval error %T does not match *libcm.InternalPanicError", err)
	}
	if pe.Value != "injected host panic" {
		t.Fatalf("InternalPanicError.Value = %v, want %q", pe.Value, "injected host panic")
	}
	if len(pe.Stack) == 0 || len(pe.Stack) > 4096 {
		t.Fatalf("InternalPanicError.Stack len = %d, want in (0, 4096]", len(pe.Stack))
	}
	if !strings.Contains(err.Error(), "injected host panic") {
		t.Fatalf("Error() = %q, want substring %q", err.Error(), "injected host panic")
	}

	// VM remains clean and usable after recovery.
	got, err := v.Eval(`2 + 3`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("subsequent Eval after panic recovery failed: %v", err)
	}
	if !got.IsInt32() || got.AsInt32() != 5 {
		t.Fatalf("subsequent Eval = %v, want 5", got)
	}

	// 2. Call recovers panic cleanly too.
	fn, err := v.Eval(`() => boom()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval fn: %v", err)
	}
	_, err = v.Call(fn, value.Undefined())
	if !errors.Is(err, libcm.ErrInternalPanic) {
		t.Fatalf("Call error = %v, want ErrInternalPanic", err)
	}

	// 3. RunAsync recovers panic cleanly too.
	_, _, err = v.RunAsync(`boom()`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if !errors.Is(err, libcm.ErrInternalPanic) {
		t.Fatalf("RunAsync error = %v, want ErrInternalPanic", err)
	}

	// 4. EvalJSON recovers panic cleanly too.
	_, err = v.EvalJSON(`boom()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if !errors.Is(err, libcm.ErrInternalPanic) {
		t.Fatalf("EvalJSON error = %v, want ErrInternalPanic", err)
	}
}

func TestPanicRecovery_DisabledPropagatesPanic(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.DisablePanicRecovery = true
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("boom", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		panic("unrecovered host panic")
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	defer func() {
		r := recover()
		if r != "unrecovered host panic" {
			t.Fatalf("recovered = %v, want %q", r, "unrecovered host panic")
		}
	}()
	_, _ = v.Eval(`boom()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	t.Fatalf("expected panic to propagate when DisablePanicRecovery=true")
}

func TestPanicRecovery_EnvNoRecoverPropagatesPanic(t *testing.T) {
	t.Setenv("LIBCM_NO_RECOVER", "1")
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("boom", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		panic("env no recover panic")
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	defer func() {
		r := recover()
		if r != "env no recover panic" {
			t.Fatalf("recovered = %v, want %q", r, "env no recover panic")
		}
	}()
	_, _ = v.Eval(`boom()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	t.Fatalf("expected panic to propagate when LIBCM_NO_RECOVER=1")
}
