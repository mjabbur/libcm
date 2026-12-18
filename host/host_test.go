package host_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func TestGoToValueAndValueToGoDeterminism(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	lim := host.DefaultConvertLimits()

	// map[string]any keys must be inserted in deterministic sorted order.
	m := map[string]any{
		"zeta":  json.Number("3.5"),
		"alpha": true,
		"mid":   []any{1, "two", nil},
	}
	val, err := host.GoToValue(v, m, lim)
	if err != nil {
		t.Fatalf("GoToValue(map): %v", err)
	}
	ordered, err := host.ValueToOrderedGo(v, val, lim)
	if err != nil {
		t.Fatalf("ValueToOrderedGo: %v", err)
	}
	oo := ordered.(host.OrderedObject)
	wantKeys := []string{"alpha", "mid", "zeta"}
	if len(oo) != 3 {
		t.Fatalf("expected 3 keys, got %d", len(oo))
	}
	for i, wk := range wantKeys {
		if oo[i].Key != wk {
			t.Fatalf("key[%d] = %q, want %q", i, oo[i].Key, wk)
		}
	}

	// OrderedObject preserves caller's explicit order (non-alphabetical).
	srcOrdered := host.OrderedObject{
		{Key: "z", Value: 1},
		{Key: "a", Value: 2},
		{Key: "m", Value: 3},
	}
	oval, err := host.GoToValue(v, srcOrdered, lim)
	if err != nil {
		t.Fatalf("GoToValue(OrderedObject): %v", err)
	}
	back, err := host.ValueToOrderedGo(v, oval, lim)
	if err != nil {
		t.Fatalf("ValueToOrderedGo(OrderedObject): %v", err)
	}
	boo := back.(host.OrderedObject)
	if boo[0].Key != "z" || boo[1].Key != "a" || boo[2].Key != "m" {
		t.Fatalf("OrderedObject order not preserved: %#v", boo)
	}
}

func TestConvertLimitsAndCycleRejection(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// 1. Go-side cyclic map rejected fail-closed with ErrType.
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap
	if _, err := host.GoToValue(v, cyclicMap, host.DefaultConvertLimits()); !errors.Is(err, host.ErrType) {
		t.Fatalf("expected ErrType for cyclic map, got %v", err)
	}

	// 2. Go-side cyclic slice rejected fail-closed with ErrType.
	cyclicSlice := make([]any, 1)
	cyclicSlice[0] = cyclicSlice
	if _, err := host.GoToValue(v, cyclicSlice, host.DefaultConvertLimits()); !errors.Is(err, host.ErrType) {
		t.Fatalf("expected ErrType for cyclic slice, got %v", err)
	}

	// 3. Arena-side cyclic JS object rejected fail-closed with ErrType.
	circVal, err := v.Eval(`const o = { a: 1 }; o.self = o; o`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval circular: %v", err)
	}
	if _, err := host.ValueToGo(v, circVal, host.DefaultConvertLimits()); !errors.Is(err, host.ErrType) {
		t.Fatalf("expected ErrType for arena circular ref, got %v", err)
	}

	// 4. MaxDepth limit.
	deep := map[string]any{"a": map[string]any{"b": map[string]any{"c": 1}}}
	if _, err := host.GoToValue(v, deep, host.ConvertLimits{MaxDepth: 2}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for MaxDepth, got %v", err)
	}

	// 5. MaxNodes limit.
	if _, err := host.GoToValue(v, []any{1, 2, 3, 4, 5}, host.ConvertLimits{MaxNodes: 3}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for MaxNodes, got %v", err)
	}

	// 6. MaxStringBytes limit.
	if _, err := host.GoToValue(v, "abcdefghij", host.ConvertLimits{MaxStringBytes: 5}); !errors.Is(err, host.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded for MaxStringBytes, got %v", err)
	}
}

func TestAgentEnvTextImageConsoleStoreAndTools(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	st := host.NewMemoryStore(32, 64*1024)
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		MaxOutputBytes: 64 * 1024,
		Store:          st,
		Tools: []host.ToolSpec{
			{
				Name:        "math-add",
				Description: "Adds two numbers synchronously",
				Async:       false,
				SyncHandler: func(args []any) (any, error) {
					a := args[0].(float64)
					b := args[1].(float64)
					return a + b, nil
				},
			},
			{
				Name:        "mcp__files__read",
				Description: "Reads a file asynchronously",
				Async:       true,
			},
		},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	sampleB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'})
	src := fmt.Sprintf(`
		console.log("starting", 1);
		console.warn("careful");

		const sum = tools.math_add(20, 22);
		const sumOrig = tools["math-add"](1, 2);

		text("sum=" + sum);
		image("data:image/png;base64,%s");
		image({ data: "%s", mimeType: "image/jpeg" });

		// Verify remote image URLs are rejected fail-closed!
		let remoteErr = "";
		try {
			image("https://evil.example/a.png");
		} catch (e) {
			remoteErr = e.message;
		}

		// Store & load persistence
		store("lastSum", { sum, sumOrig });

		// Async tool batching
		const [f1, f2] = await Promise.all([
			tools.mcp__files__read({ path: "a.txt" }),
			tools.mcp__files__read({ path: "b.txt" }),
		]);

		return {
			sum,
			sumOrig,
			remoteErr,
			toolCount: ALL_TOOLS.length,
			firstTool: ALL_TOOLS[0].name,
			files: [f1, f2],
		};
	`, sampleB64, sampleB64)

	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got status=%v err=%v", status, err)
	}

	pending := v.PendingHostCalls()
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending tool calls, got %d", len(pending))
	}
	for _, call := range pending {
		args, err := env.DecodeCallArgs(call)
		if err != nil {
			t.Fatalf("DecodeCallArgs: %v", err)
		}
		path := args[0].(map[string]any)["path"].(string)
		if err := env.ResolveToolCall(call.ID, "content-of-"+path); err != nil {
			t.Fatalf("ResolveToolCall: %v", err)
		}
	}

	status, resVal, err := v.Step()
	if err != nil || status != vm.StatusDone {
		t.Fatalf("expected StatusDone, got status=%v err=%v", status, err)
	}

	res, err := host.ValueToGo(v, resVal, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	m := res.(map[string]any)
	if m["sum"] != float64(42) || m["sumOrig"] != float64(3) {
		t.Fatalf("unexpected sync tool results: %#v", m)
	}
	if m["remoteErr"] == "" {
		t.Fatalf("expected image(https://...) to throw TypeError")
	}
	if m["toolCount"] != float64(2) || m["firstTool"] != "math-add" {
		t.Fatalf("ALL_TOOLS mismatch: %#v", m)
	}
	wantFiles := []any{"content-of-a.txt", "content-of-b.txt"}
	if !reflect.DeepEqual(m["files"], wantFiles) {
		t.Fatalf("files = %#v, want %#v", m["files"], wantFiles)
	}

	outs := env.Outputs()
	if len(outs) != 3 {
		t.Fatalf("expected 3 outputs (1 text + 2 images), got %d: %#v", len(outs), outs)
	}
	if outs[0].Kind != "text" || outs[0].Text != "sum=42" {
		t.Fatalf("outs[0] = %+v", outs[0])
	}
	if outs[1].Kind != "image" || outs[1].MimeType != "image/png" || outs[1].Data != sampleB64 {
		t.Fatalf("outs[1] = %+v", outs[1])
	}
	if outs[2].Kind != "image" || outs[2].MimeType != "image/jpeg" || outs[2].Data != sampleB64 {
		t.Fatalf("outs[2] = %+v", outs[2])
	}

	logs := env.Logs()
	if len(logs) != 2 || logs[0].Level != "log" || logs[0].Message != "starting 1" || logs[1].Level != "warn" {
		t.Fatalf("unexpected logs: %+v", logs)
	}

	// Second invocation reads back store() data via load()!
	status, resVal2, err := v.RunAsync(`const prev = load("lastSum"); return prev.sum + (load("missing") === undefined ? 1 : 0);`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusDone {
		t.Fatalf("second invocation failed: status=%v err=%v", status, err)
	}
	r2, _ := host.ValueToGo(v, resVal2, host.DefaultConvertLimits())
	if r2 != float64(43) {
		t.Fatalf("second invocation result = %v, want 43", r2)
	}
}

func TestExitIsUncatchableAndPreservesOutputsAndStore(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	src := `
		text("before-exit");
		store("saved", "yes");
		try {
			exit(7);
			text("unreachable-1");
		} catch (e) {
			text("unreachable-catch");
		} finally {
			text("unreachable-finally");
		}
		text("unreachable-2");
	`
	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("expected clean exit without error, got %v", err)
	}
	if status != vm.StatusDone {
		t.Fatalf("status = %v, want StatusDone", status)
	}
	if !v.Exited() || v.ExitCode() != 7 {
		t.Fatalf("expected Exited()=true ExitCode()=7, got %v %d", v.Exited(), v.ExitCode())
	}
	outs := env.Outputs()
	if len(outs) != 1 || outs[0].Text != "before-exit" {
		t.Fatalf("expected only 'before-exit' output, got %+v", outs)
	}
	saved, ok, err := env.Store().Get("saved")
	if err != nil || !ok || saved != "yes" {
		t.Fatalf("expected store('saved') == 'yes', got %v %v %v", saved, ok, err)
	}
}

func TestRegression_P1_DecodeCallArgsSurvivesGCTriggeredByEarlierResolve(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 128 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Tools: []host.ToolSpec{
			{Name: "work", Description: "Async work", Async: true},
		},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	src := `
		// Allocate transient garbage first so compaction moves later cells when GC fires.
		for (let i = 0; i < 40; i++) {
			let g = { s: "trash-" + i + "-" + "x".repeat(64) };
		}
		const [r1, r2] = await Promise.all([
			tools.work({ id: "first", payload: "alpha-payload" }),
			tools.work({ id: "second", payload: "beta-payload" }),
		]);
		return [r1, r2];
	`
	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got status=%v err=%v", status, err)
	}

	pending := v.PendingHostCalls()
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending calls, got %d", len(pending))
	}

	// Resolving call #1 with a sizable payload + CollectGC shifts call #2's arena offsets.
	beforeGC := v.Arena().GCCount()
	bigResp := strings.Repeat("Z", 8192)
	if err := env.ResolveToolCall(pending[0].ID, bigResp); err != nil {
		t.Fatalf("ResolveToolCall(0): %v", err)
	}
	v.CollectGC()
	if v.Arena().GCCount() <= beforeGC {
		t.Fatalf("expected GC count to advance")
	}

	// Decoding call #2 using the pre-GC PendingHostCall struct must read live remapped args!
	args2, err := env.DecodeCallArgs(pending[1])
	if err != nil {
		t.Fatalf("DecodeCallArgs(pending[1]): %v", err)
	}
	m2, ok := args2[0].(map[string]any)
	if !ok || m2["id"] != "second" || m2["payload"] != "beta-payload" {
		t.Fatalf("stale/corrupted decoded args after GC: %#v", args2)
	}

	// DecodePendingCallArgs(id) must match as well.
	args2ByID, err := env.DecodePendingCallArgs(pending[1].ID)
	if err != nil {
		t.Fatalf("DecodePendingCallArgs: %v", err)
	}
	if !reflect.DeepEqual(args2ByID, args2) {
		t.Fatalf("DecodePendingCallArgs mismatch: got %#v want %#v", args2ByID, args2)
	}

	if err := env.ResolveToolCall(pending[1].ID, "ok-2"); err != nil {
		t.Fatalf("ResolveToolCall(1): %v", err)
	}

	status, resVal, err := v.Step()
	if err != nil || status != vm.StatusDone {
		t.Fatalf("expected StatusDone, got status=%v err=%v", status, err)
	}
	res, err := host.ValueToGo(v, resVal, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	arr := res.([]any)
	if arr[0] != bigResp || arr[1] != "ok-2" {
		t.Fatalf("unexpected final results: len0=%d r1=%v", len(arr[0].(string)), arr[1])
	}
}

func TestRegression_P2_ImageLeadingWhitespaceAndGoToValueErrors(t *testing.T) {
	// 1. Leading/trailing whitespace in data:image/... URL
	sampleB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'})
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 96 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Limits: host.ConvertLimits{MaxStringBytes: 64},
		Tools: []host.ToolSpec{
			{
				Name: "bad_type",
				SyncHandler: func(_ []any) (any, error) {
					return func() {}, nil
				},
			},
			{
				Name: "too_long",
				SyncHandler: func(_ []any) (any, error) {
					return strings.Repeat("a", 128), nil
				},
			},
			{
				Name: "oom_tool",
				SyncHandler: func(_ []any) (any, error) {
					return strings.Repeat("b", 256*1024), nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}

	// Manually seed a huge value in Store to verify load() OOM is uncatchable too.
	if err := env.Store().Set("huge", strings.Repeat("s", 256*1024)); err != nil {
		t.Fatalf("Store.Set: %v", err)
	}

	src := fmt.Sprintf(`
		image("  data:image/png;base64,%s  ");
		let badName = "";
		try { tools.bad_type(); } catch (e) { badName = e.name; }
		let limitName = "";
		try { tools.too_long(); } catch (e) { limitName = e.name; }
		return { badName, limitName };
	`, sampleB64)
	status, resVal, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusDone {
		t.Fatalf("expected StatusDone, got status=%v err=%v", status, err)
	}
	res, err := host.ValueToGo(v, resVal, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	m := res.(map[string]any)
	if m["badName"] != "TypeError" || m["limitName"] != "RangeError" {
		t.Fatalf("expected TypeError and RangeError, got %#v", m)
	}
	outs := env.Outputs()
	if len(outs) != 1 || outs[0].MimeType != "image/png" || outs[0].Data != sampleB64 {
		t.Fatalf("image whitespace trim mismatch: %+v", outs)
	}

	// Uncatchable OOM from SyncHandler (with higher MaxStringBytes so OOM triggers in arena)
	vOOM, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	envOOM, err := host.BindAgentEnv(vOOM, host.EnvConfig{
		Limits: host.ConvertLimits{MaxStringBytes: 512 * 1024, MaxBytes: 512 * 1024},
		Tools: []host.ToolSpec{
			{
				Name: "oom_tool",
				SyncHandler: func(_ []any) (any, error) {
					return strings.Repeat("b", 256*1024), nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BindAgentEnv: %v", err)
	}
	if err := envOOM.Store().Set("huge", strings.Repeat("s", 256*1024)); err != nil {
		t.Fatalf("Store.Set: %v", err)
	}
	st, _, err := vOOM.RunAsync(`try { tools.oom_tool(); } catch (e) { return "caught:" + e.message; }`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if st != vm.StatusOutOfMemory || !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected StatusOutOfMemory from SyncHandler OOM, got status=%v err=%v", st, err)
	}
	st, _, err = vOOM.RunAsync(`try { load("huge"); } catch (e) { return "caught:" + e.message; }`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if st != vm.StatusOutOfMemory || !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected StatusOutOfMemory from load() OOM, got status=%v err=%v", st, err)
	}
}

func TestValueToGoOrderedParityWithNonEnumerable(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	val, err := v.Eval(`
		const sym = Symbol("sym");
		const obj = { visible: "ok", nested: { count: 2 }, fn() { return 1; } };
		obj[sym] = "ignored";
		Object.defineProperty(obj, "hidden", { enumerable: false, value: 42 });
		Object.defineProperty(obj, "hiddenNested", { enumerable: false, value: { inner: true } });
		Object.defineProperty(obj, "hiddenUndef", { enumerable: false, value: undefined });
		Object.defineProperty(obj, "hiddenFn", { enumerable: false, value: function() {} });
		obj;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}

	lim := host.DefaultConvertLimits()
	gotUnordered, err := host.ValueToGo(v, val, lim)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	gotOrdered, err := host.ValueToOrderedGo(v, val, lim)
	if err != nil {
		t.Fatalf("ValueToOrderedGo: %v", err)
	}

	wantMap := map[string]any{
		"visible":      "ok",
		"nested":       map[string]any{"count": float64(2)},
		"hidden":       float64(42),
		"hiddenNested": map[string]any{"inner": true},
	}
	if !reflect.DeepEqual(gotUnordered, wantMap) {
		t.Fatalf("ValueToGo mismatch:\ngot:  %#v\nwant: %#v", gotUnordered, wantMap)
	}

	wantOrdered := host.OrderedObject{
		{Key: "visible", Value: "ok"},
		{Key: "nested", Value: host.OrderedObject{{Key: "count", Value: float64(2)}}},
		{Key: "hidden", Value: float64(42)},
		{Key: "hiddenNested", Value: host.OrderedObject{{Key: "inner", Value: true}}},
	}
	if !reflect.DeepEqual(gotOrdered, wantOrdered) {
		t.Fatalf("ValueToOrderedGo mismatch:\ngot:  %#v\nwant: %#v", gotOrdered, wantOrdered)
	}

	// Verify ValueToGo and ValueToOrderedGo produce identical key/value sets.
	orderedAsMap := orderedToMap(gotOrdered).(map[string]any)
	if !reflect.DeepEqual(gotUnordered, orderedAsMap) {
		t.Fatalf("ValueToGo vs ValueToOrderedGo parity mismatch:\nunordered: %#v\nordered:   %#v", gotUnordered, orderedAsMap)
	}
}

func orderedToMap(v any) any {
	switch x := v.(type) {
	case host.OrderedObject:
		m := make(map[string]any, len(x))
		for _, kv := range x {
			m[kv.Key] = orderedToMap(kv.Value)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = orderedToMap(elem)
		}
		return out
	default:
		return v
	}
}
