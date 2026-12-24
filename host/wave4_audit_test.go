package host_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

// Decoding a host call that is no longer pending must fail closed: a copied
// PendingHostCall holds unrooted arena offsets that GC may have remapped or
// reclaimed, so reading them is unsafe.
func TestWave4DecodeCallArgsRejectsStaleCall(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Tools: []host.ToolSpec{{Name: "work", Description: "Async work", Async: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const src = `const r = await tools.work({ id: "first" }); return r;`
	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusIdle {
		t.Fatalf("RunAsync = %v, %v", status, err)
	}
	pending := v.PendingHostCalls()
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	if _, err := env.DecodeCallArgs(vm.PendingHostCall{ID: 999999}); err == nil {
		t.Fatal("DecodeCallArgs accepted a never-issued call ID")
	}
	if err := env.ResolveToolCall(pending[0].ID, "done"); err != nil {
		t.Fatal(err)
	}
	if _, stillPending := v.PendingHostCallByID(pending[0].ID); !stillPending {
		if _, err := env.DecodeCallArgs(pending[0]); err == nil {
			t.Fatal("DecodeCallArgs accepted an already-resolved call")
		}
	}
}

// Sparse indexed elements live in the array property table, not the dense
// elements array; ValueToGo must convert them and detect cycles through them.
func TestWave4ValueToGoSparseArrayElements(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	// 70000 >= sparseDenseIndexLimit (1<<16), so the element is stored in the
	// property table. Limits are raised because hole charging is per slot.
	lim := host.ConvertLimits{MaxDepth: 64, MaxNodes: 1_000_000, MaxBytes: 16 * 1024 * 1024, MaxStringBytes: 1 * 1024 * 1024}
	val, err := v.Eval(`var a = []; a[70000] = 42; a`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	got, err := host.ValueToGo(v, val, lim)
	if err != nil {
		t.Fatal(err)
	}
	arr, ok := got.([]any)
	if !ok {
		t.Fatalf("ValueToGo returned %T, want []any", got)
	}
	if len(arr) != 70001 {
		t.Fatalf("len = %d, want 70001", len(arr))
	}
	if arr[70000] != float64(42) {
		t.Fatalf("arr[70000] = %#v, want float64(42)", arr[70000])
	}

	cyc, err := v.Eval(`var b = []; b[70000] = b; b`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.ValueToGo(v, cyc, lim); err == nil {
		t.Fatal("ValueToGo missed a reference cycle through a sparse element")
	}
}
