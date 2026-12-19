package host_test

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestChallenger_HostDepthOver16AndCyclesAndDAG(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	lim := host.DefaultConvertLimits() // MaxDepth: 64

	// 1. Deep structure (>16 depth, e.g., 32) round-trip via GoToValue + ValueToGo + ValueToOrderedGo.
	var deep any = "leaf"
	for i := 0; i < 32; i++ {
		switch i % 3 {
		case 0:
			deep = map[string]any{"k": deep}
		case 1:
			deep = []any{deep}
		default:
			deep = host.OrderedObject{{Key: "o", Value: deep}}
		}
	}
	dv, err := host.GoToValue(v, deep, lim)
	if err != nil {
		t.Fatalf("GoToValue(depth=32): %v", err)
	}
	rt, err := host.ValueToGo(v, dv, lim)
	if err != nil {
		t.Fatalf("ValueToGo(depth=32): %v", err)
	}
	if _, err := host.ValueToOrderedGo(v, dv, lim); err != nil {
		t.Fatalf("ValueToOrderedGo(depth=32): %v", err)
	}
	if rt == nil {
		t.Fatalf("expected non-nil deep round-trip")
	}

	// 2. Depth 64 succeeds; depth 65 exceeds MaxDepth (64).
	var d64 any = 1
	for i := 0; i < 64; i++ {
		d64 = []any{d64}
	}
	if _, err := host.GoToValue(v, d64, lim); err != nil {
		t.Fatalf("GoToValue(depth=64) unexpected error: %v", err)
	}
	d65 := []any{d64}
	if _, err := host.GoToValue(v, d65, lim); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("GoToValue(depth=65) = %v, want ErrLimitExceeded", err)
	}

	// 3. Cycle at depth > 16 (root at depth 0 referenced at depth 20, and depth 18 referenced at depth 22).
	rootMap := map[string]any{}
	curMap := rootMap
	for i := 0; i < 20; i++ {
		nxt := map[string]any{}
		curMap["n"] = nxt
		curMap = nxt
	}
	curMap["back"] = rootMap
	if _, err := host.GoToValue(v, rootMap, lim); !errors.Is(err, host.ErrType) {
		t.Fatalf("GoToValue(deep map cycle) = %v, want ErrType", err)
	}

	// Cycle strictly inside visitingPtrs (>16): node18 -> node19 -> node20 -> node18.
	outerSlice := make([]any, 1)
	curSlice := outerSlice
	var node18 []any
	for i := 1; i <= 21; i++ {
		nxt := make([]any, 1)
		curSlice[0] = nxt
		curSlice = nxt
		if i == 18 {
			node18 = nxt
		}
	}
	curSlice[0] = node18
	if _, err := host.GoToValue(v, outerSlice, lim); !errors.Is(err, host.ErrType) {
		t.Fatalf("GoToValue(deep slice cycle >16) = %v, want ErrType", err)
	}

	// 4. Non-cyclic DAG at depth > 16 MUST succeed (push/pop cleanup).
	sharedLeaf := map[string]any{"x": 42, "y": "ok"}
	sharedSub := []any{sharedLeaf, sharedLeaf}
	var dag any = []any{sharedSub, sharedSub}
	for i := 0; i < 20; i++ {
		dag = map[string]any{"a": dag}
	}
	dagVal, err := host.GoToValue(v, dag, lim)
	if err != nil {
		t.Fatalf("GoToValue(deep DAG) failed: %v", err)
	}
	if _, err := host.ValueToGo(v, dagVal, lim); err != nil {
		t.Fatalf("ValueToGo(deep DAG) failed: %v", err)
	}

	// 5. Arena-side cycle at depth > 16 and DAG at depth > 16.
	aRoot, _ := v.NewObject()
	pins := []int{v.PushPinOff(aRoot.RefOffset())}
	defer func() {
		for i := len(pins) - 1; i >= 0; i-- {
			v.PopPinOff(pins[i])
		}
	}()
	poRoot := pins[0]
	poCur := poRoot
	po18 := poRoot
	for i := 1; i <= 20; i++ {
		nxt, _ := v.NewObject()
		poNxt := v.PushPinOff(nxt.RefOffset())
		pins = append(pins, poNxt)
		_ = v.ObjectSet(value.ObjectRef(v.GetPinOff(poCur)), "n", value.ObjectRef(v.GetPinOff(poNxt)))
		poCur = poNxt
		if i == 18 {
			po18 = poNxt
		}
	}
	_ = v.ObjectSet(value.ObjectRef(v.GetPinOff(poCur)), "loop", value.ObjectRef(v.GetPinOff(po18)))
	if _, err := host.ValueToGo(v, value.ObjectRef(v.GetPinOff(poRoot)), lim); !errors.Is(err, host.ErrType) {
		t.Fatalf("ValueToGo(deep arena cycle >16) = %v, want ErrType", err)
	}
	if _, err := host.ValueToOrderedGo(v, value.ObjectRef(v.GetPinOff(poRoot)), lim); !errors.Is(err, host.ErrType) {
		t.Fatalf("ValueToOrderedGo(deep arena cycle >16) = %v, want ErrType", err)
	}

	// Fix cycle into DAG: aCur.loop = sharedArenaLeaf
	aLeaf, _ := v.NewObject()
	poLeaf := v.PushPinOff(aLeaf.RefOffset())
	pins = append(pins, poLeaf)
	_ = v.ObjectSet(value.ObjectRef(v.GetPinOff(poLeaf)), "v", value.Int32(7))
	_ = v.ObjectSet(value.ObjectRef(v.GetPinOff(poCur)), "loop", value.ObjectRef(v.GetPinOff(poLeaf)))
	_ = v.ObjectSet(value.ObjectRef(v.GetPinOff(po18)), "dup", value.ObjectRef(v.GetPinOff(poLeaf)))
	if _, err := host.ValueToGo(v, value.ObjectRef(v.GetPinOff(poRoot)), lim); err != nil {
		t.Fatalf("ValueToGo(deep arena DAG) failed: %v", err)
	}
}

func TestChallenger_HostMapKeysOver16AndStringSliceAndLimits(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	lim := host.DefaultConvertLimits()

	// >16 map keys (e.g., 30) -> must sort lexicographically.
	m := make(map[string]any, 30)
	wantOrder := make([]string, 30)
	for i := 0; i < 30; i++ {
		k := fmt.Sprintf("k_%02d", 29-i)
		m[k] = i
		wantOrder[i] = fmt.Sprintf("k_%02d", i)
	}
	mv, err := host.GoToValue(v, m, lim)
	if err != nil {
		t.Fatalf("GoToValue(30 keys): %v", err)
	}
	ordAny, err := host.ValueToOrderedGo(v, mv, lim)
	if err != nil {
		t.Fatalf("ValueToOrderedGo(30 keys): %v", err)
	}
	ord := ordAny.(host.OrderedObject)
	if len(ord) != 30 {
		t.Fatalf("got %d keys, want 30", len(ord))
	}
	for i, wk := range wantOrder {
		if ord[i].Key != wk {
			t.Fatalf("key[%d]=%q, want %q", i, ord[i].Key, wk)
		}
	}

	// []string conversion + MaxDepth + MaxStringBytes + MaxNodes.
	ss := []string{"alpha", "beta", "gamma"}
	sv, err := host.GoToValue(v, ss, lim)
	if err != nil {
		t.Fatalf("GoToValue([]string): %v", err)
	}
	back, err := host.ValueToGo(v, sv, lim)
	if err != nil {
		t.Fatalf("ValueToGo([]string): %v", err)
	}
	if !reflect.DeepEqual(back, []any{"alpha", "beta", "gamma"}) {
		t.Fatalf("[]string round-trip = %#v", back)
	}

	// []string at depth=1 with MaxDepth=1 -> elements are at depth 2 -> ErrLimitExceeded.
	if _, err := host.GoToValue(v, map[string]any{"s": []string{"a"}}, host.ConvertLimits{MaxDepth: 1}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("[]string depth>MaxDepth = %v, want ErrLimitExceeded", err)
	}
	// Empty []string at depth=1 with MaxDepth=1 -> succeeds.
	if _, err := host.GoToValue(v, map[string]any{"s": []string{}}, host.ConvertLimits{MaxDepth: 1}); err != nil {
		t.Fatalf("empty []string at MaxDepth=1 unexpected err: %v", err)
	}
	// []string MaxStringBytes exceeded.
	if _, err := host.GoToValue(v, []string{"ok", "toolong"}, host.ConvertLimits{MaxStringBytes: 4}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("[]string MaxStringBytes = %v, want ErrLimitExceeded", err)
	}

	// Tight MaxBytes / MaxNodes / MaxStringBytes.
	if _, err := host.GoToValue(v, []any{1, 2, 3}, host.ConvertLimits{MaxNodes: 3}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("MaxNodes=3 on 4 nodes = %v, want ErrLimitExceeded", err)
	}
	if _, err := host.GoToValue(v, "abcd", host.ConvertLimits{MaxBytes: 5}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("MaxBytes=5 on 4-byte str (cost 6) = %v, want ErrLimitExceeded", err)
	}

	// Large []any / []string vs tight MaxNodes + tight MemoryLimitBytes: must return ErrLimitExceeded (NOT ErrOutOfMemory!).
	tightCfg := libcm.DefaultConfig()
	tightCfg.MemoryLimitBytes = 192 * 1024
	tightVM, err := vm.New(tightCfg)
	if err != nil {
		t.Fatalf("vm.New(tightCfg): %v", err)
	}
	hugeAny := make([]any, 50_000)
	if _, err := host.GoToValue(tightVM, hugeAny, host.ConvertLimits{MaxNodes: 5}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("GoToValue(50k []any, MaxNodes=5) = %v, want ErrLimitExceeded", err)
	}
	hugeStr := make([]string, 50_000)
	if _, err := host.GoToValue(tightVM, hugeStr, host.ConvertLimits{MaxNodes: 5}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("GoToValue(50k []string, MaxNodes=5) = %v, want ErrLimitExceeded", err)
	}

	// NaN / Inf / -0 / OrderedObject duplicates.
	nanVal, err := host.GoToValue(v, math.NaN(), lim)
	if err != nil {
		t.Fatalf("GoToValue(NaN): %v", err)
	}
	nanGo, err := host.ValueToGo(v, nanVal, lim)
	if err != nil || nanGo != nil {
		t.Fatalf("ValueToGo(NaN) = (%v, %v), want (nil, nil)", nanGo, err)
	}
	ooDup := host.OrderedObject{
		{Key: "a", Value: 1},
		{Key: "b", Value: 2},
		{Key: "a", Value: 3},
	}
	oov, err := host.GoToValue(v, ooDup, lim)
	if err != nil {
		t.Fatalf("GoToValue(ooDup): %v", err)
	}
	oort, err := host.ValueToOrderedGo(v, oov, lim)
	if err != nil {
		t.Fatalf("ValueToOrderedGo(ooDup): %v", err)
	}
	wantDup := host.OrderedObject{{Key: "a", Value: float64(3)}, {Key: "b", Value: float64(2)}}
	if !reflect.DeepEqual(oort, wantDup) {
		t.Fatalf("ooDup round-trip = %#v, want %#v", oort, wantDup)
	}
}

func TestChallenger_HostParallelBaseImage(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			v, err := vm.NewFromBase(img, cfg)
			if err != nil {
				errs <- err
				return
			}
			payload := map[string]any{
				"id":   id,
				"tags": []string{"a", "b", "c"},
				"ord":  host.OrderedObject{{Key: "z", Value: 1}, {Key: "a", Value: 2}},
			}
			val, err := host.GoToValue(v, payload, host.DefaultConvertLimits())
			if err != nil {
				errs <- err
				return
			}
			rt, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
			if err != nil {
				errs <- err
				return
			}
			if rt == nil {
				errs <- fmt.Errorf("nil roundtrip")
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
