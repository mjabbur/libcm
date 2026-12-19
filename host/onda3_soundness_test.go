package host_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestOnda3_ConvertStackMapBoundary16(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Build a tree with depth 18 (crossing the stack array boundary len == 16)
	// with two sibling branches to verify pushPtr/popPtr & pushOff/popOff restore cleanly.
	makeDeep := func(depth int, leaf any) any {
		cur := leaf
		for i := depth; i >= 1; i-- {
			if i%2 == 0 {
				cur = []any{cur}
			} else {
				cur = map[string]any{"n": cur}
			}
		}
		return cur
	}
	root := map[string]any{
		"left":  makeDeep(18, "L"),
		"right": makeDeep(18, "R"),
	}
	lim := host.ConvertLimits{MaxDepth: 32, MaxNodes: 1000, MaxBytes: 1 << 20, MaxStringBytes: 1024}
	val, err := host.GoToValue(v, root, lim)
	if err != nil {
		t.Fatalf("GoToValue: %v", err)
	}
	got, err := host.ValueToGo(v, val, lim)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	if !reflect.DeepEqual(got, root) {
		t.Fatalf("deep round-trip mismatch:\n got: %#v\nwant: %#v", got, root)
	}

	// Verify cyclic reference at depth 18 (inside map fallback) still fails closed with ErrType.
	inner := make([]any, 1)
	inner[0] = inner
	cyclicDeep := makeDeep(17, inner)
	if _, err := host.GoToValue(v, cyclicDeep, lim); !errors.Is(err, host.ErrType) {
		t.Fatalf("expected ErrType for depth-18 cycle, got %v", err)
	}
}

func TestOnda3_SparseArrayMaxDepth(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	sparseVal, err := v.Eval(`({ a: new Array(3), empty: [] })`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	aVal, _ := v.ObjectGet(sparseVal, "a")
	eVal, _ := v.ObjectGet(sparseVal, "empty")
	poE := v.PushPinOff(eVal.RefOffset())
	defer v.PopPinOff(poE)

	// At MaxDepth=1: root (depth 0) -> elements (depth 1) succeeds.
	if _, err := host.ValueToGo(v, aVal, host.ConvertLimits{MaxDepth: 1}); err != nil {
		t.Fatalf("sparse array at MaxDepth=1 failed: %v", err)
	}
	// Wrapped inside object {a: new Array(3)}: root(0) -> sparse(1) -> elements(2) > MaxDepth(1).
	if _, err := host.ValueToGo(v, sparseVal, host.ConvertLimits{MaxDepth: 1}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for sparse array exceeding MaxDepth, got %v", err)
	}
	// Empty array inside object at MaxDepth=1: root(0) -> empty(1) succeeds.
	if _, err := host.GoToValue(v, map[string]any{"e": []any{}}, host.ConvertLimits{MaxDepth: 1}); err != nil {
		t.Fatalf("Go empty array at MaxDepth=1 failed: %v", err)
	}
	objEmpty, err := host.GoToValue(v, map[string]any{"e": []any{}}, host.ConvertLimits{MaxDepth: 2})
	if err != nil {
		t.Fatalf("GoToValue empty: %v", err)
	}
	if _, err := host.ValueToGo(v, objEmpty, host.ConvertLimits{MaxDepth: 1}); err != nil {
		t.Fatalf("ValueToGo empty array at MaxDepth=1 failed: %v", err)
	}
	// Empty array directly at MaxDepth=0 should also succeed if MaxDepth normalized, or check eVal directly.
	if _, err := host.ValueToGo(v, value.ObjectRef(v.GetPinOff(poE)), host.ConvertLimits{MaxDepth: 1}); err != nil {
		t.Fatalf("ValueToGo direct empty array failed: %v", err)
	}
}

func TestOnda3_ConvertAtomCacheAcrossGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	// Populate a large OrderedObject with repeated keys across tight memory to force GC mid-conversion.
	oo := make(host.OrderedObject, 0, 200)
	for i := 0; i < 200; i++ {
		oo = append(oo, host.KV{
			Key:   fmt.Sprintf("k_%d", i%12),
			Value: fmt.Sprintf("payload-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", i),
		})
	}
	lim := host.DefaultConvertLimits()
	val, err := host.GoToValue(v, oo, lim)
	if err != nil {
		t.Fatalf("GoToValue: %v", err)
	}
	got, err := host.ValueToGo(v, val, lim)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	m := got.(map[string]any)
	if len(m) != 12 {
		t.Fatalf("len(m) = %d, want 12", len(m))
	}
}

func TestOnda3_ValueToGoDoesNotMutateArena(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	val, err := v.Eval(`({ a: [1, "two", true, null, new Date(1700000000000)], b: { c: "three" } })`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	gcBefore := v.Arena().GCCount()
	usedBefore := v.Arena().UsedBytes()
	for i := 0; i < 20; i++ {
		if _, err := host.ValueToGo(v, val, host.DefaultConvertLimits()); err != nil {
			t.Fatalf("ValueToGo: %v", err)
		}
		if _, err := host.ValueToOrderedGo(v, val, host.DefaultConvertLimits()); err != nil {
			t.Fatalf("ValueToOrderedGo: %v", err)
		}
	}
	if v.Arena().GCCount() != gcBefore || v.Arena().UsedBytes() != usedBefore {
		t.Fatalf("ValueToGo mutated arena: gc %d->%d, used %d->%d",
			gcBefore, v.Arena().GCCount(), usedBefore, v.Arena().UsedBytes())
	}
}
