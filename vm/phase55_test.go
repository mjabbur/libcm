package vm_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestPhase55_P0_01_NestedThenableAssimilation(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Single and nested thenable assimilation must resolve cleanly without ErrDeadlock.
	src := `
		const p1 = new Promise((resolve) => {
			resolve({
				then(res) {
					res(42);
				}
			});
		});

		const p2 = new Promise((resolve) => {
			resolve({
				then(res1) {
					res1({
						then(res2) {
							res2("deep-ok");
						}
					});
				}
			});
		});

		// Per-pair AlreadyResolved: second call in the same pair is ignored.
		const p3 = new Promise((resolve) => {
			resolve({
				then(res, rej) {
					res("first-wins");
					rej("ignored-reject");
					throw new Error("ignored-throw");
				}
			});
		});

		const [a, b, c] = await Promise.all([p1, p2, p3]);
		return { a, b, c };
	`
	val, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	m, ok := val.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T (%v)", val, val)
	}
	if m["a"] != float64(42) || m["b"] != "deep-ok" || m["c"] != "first-wins" {
		t.Fatalf("unexpected result: %#v", m)
	}
}

func TestPhase55_P1_01_ExecutorThrowAfterResolvePending(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
		let finish;
		const inner = new Promise((r) => { finish = r; });
		const outer = new Promise((resolve) => {
			resolve(inner);
			throw new Error("must-be-ignored");
		});
		finish(99);
		const v1 = await outer;

		// Conversely, throwing before resolve must reject.
		let caught = "";
		try {
			await new Promise(() => {
				throw new Error("must-reject");
			});
		} catch (e) {
			caught = e.message;
		}
		return { v1, caught };
	`
	val, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	m := val.(map[string]any)
	if m["v1"] != float64(99) || m["caught"] != "must-reject" {
		t.Fatalf("unexpected result: %#v", m)
	}
}

func TestPhase55_P0_02_CombinatorForcedCompactionGC(t *testing.T) {
	// Tight memory limit forces mark-compact GC during Promise.all / Promise.allSettled
	// while multiple reactions share the same combinator and resultsArrOff.
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("waitStep"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *vm.VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		function churn(tag) {
			let last = "";
			for (let i = 0; i < 60; i++) {
				last = tag + "-" + i + "-" + "x".repeat(40);
			}
			forceGC();
			return last.slice(0, tag.length);
		}

		const ps = [
			waitStep(0).then((x) => churn("a" + x)),
			waitStep(1).then((x) => churn("b" + x)),
			waitStep(2).then((x) => churn("c" + x)),
			waitStep(3).then((x) => churn("d" + x)),
		];
		const allP = Promise.all(ps);
		const settledP = Promise.allSettled(ps);
		const [allRes, settledRes] = await Promise.all([allP, settledP]);
		return { allRes, settledLen: settledRes.length, s2: settledRes[2].value };
	`

	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if st != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got %s", st)
	}

	// Resolve host calls one by one with forced compaction GC between each step.
	calls := v.PendingHostCalls()
	if len(calls) != 4 {
		t.Fatalf("expected 4 pending calls, got %d", len(calls))
	}
	var finalVal value.Value
	for i, c := range calls {
		v.CollectGC()
		if err := v.ResolveHostCall(c.ID, value.Int32(int32(i+10))); err != nil {
			t.Fatalf("ResolveHostCall(%d): %v", c.ID, err)
		}
		v.CollectGC()
		st, finalVal, err = v.Step()
		if err != nil {
			t.Fatalf("Step %d: %v", i, err)
		}
		if i < len(calls)-1 && st != vm.StatusIdle {
			t.Fatalf("step %d: expected StatusIdle, got %s", i, st)
		}
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	goVal, err := v.ValueToGo(finalVal)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	m := goVal.(map[string]any)
	allRes := m["allRes"].([]any)
	want := []string{"a10", "b11", "c12", "d13"}
	for i, w := range want {
		if allRes[i] != w {
			t.Fatalf("allRes[%d] = %v, want %q", i, allRes[i], w)
		}
	}
	if m["settledLen"] != float64(4) || m["s2"] != "c12" {
		t.Fatalf("unexpected settled result: %#v", m)
	}
}

func TestPhase55_P1_05_YieldStarMissingThrowSemantics(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// 1. Built-in iterator (array) lacks .throw -> must throw TypeError into outer generator.
	src1 := `
		function* outer() {
			try {
				yield* [10, 20];
				return "no-error";
			} catch (e) {
				return e.name;
			}
		}
		const g = outer();
		const first = g.next().value;
		const res = g.throw(new Error("caller-err")).value;
		({ first, res });
	`
	val1, err := v.EvalJSON(src1, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON builtin yield*: %v", err)
	}
	m1 := val1.(map[string]any)
	if m1["first"] != float64(10) || m1["res"] != "TypeError" {
		t.Fatalf("builtin yield* throw: got %#v, want first=10 res=TypeError", m1)
	}

	// 2. Custom iterator without .throw whose .return() throws a non-fatal JS exception:
	// the return() exception must propagate rather than being masked by TypeError.
	src2 := `
		let closed = false;
		const custom = {
			next() { return { value: 1, done: false }; },
			return() {
				closed = true;
				throw new RangeError("cleanup-boom");
			}
		};
		function* outer() {
			try {
				yield* custom;
			} catch (e) {
				return e.name + ":" + e.message;
			}
		}
		const g = outer();
		g.next();
		const res = g.throw("ignored").value;
		({ closed, res });
	`
	val2, err := v.EvalJSON(src2, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON custom yield* return throw: %v", err)
	}
	m2 := val2.(map[string]any)
	if m2["closed"] != true || m2["res"] != "RangeError:cleanup-boom" {
		t.Fatalf("custom yield* return throw: got %#v", m2)
	}

	// 3. Custom iterator without .throw whose .return() succeeds -> TypeError.
	src3 := `
		let closed = false;
		const custom = {
			next() { return { value: 1, done: false }; },
			return() {
				closed = true;
				return { value: undefined, done: true };
			}
		};
		function* outer() {
			try {
				yield* custom;
			} catch (e) {
				return e.name;
			}
		}
		const g = outer();
		g.next();
		const res = g.throw("ignored").value;
		({ closed, res });
	`
	val3, err := v.EvalJSON(src3, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON custom yield* clean return: %v", err)
	}
	m3 := val3.(map[string]any)
	if m3["closed"] != true || m3["res"] != "TypeError" {
		t.Fatalf("custom yield* clean return: got %#v", m3)
	}
}

func TestPhase55_P1_06_YieldStarReentrantGuardAndGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *vm.VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		let outerGen;
		const reentrantErrors = [];
		const inner = {
			step: 0,
			next() {
				// Force GC while outer generator is in SuspendDelegating state.
				forceGC();
				try {
					outerGen.next();
				} catch (e) {
					reentrantErrors.push(e.name);
				}
				this.step++;
				if (this.step === 1) {
					return { value: "from-inner", done: false };
				}
				return { value: "inner-done", done: true };
			}
		};
		function* outer(prefix) {
			const kept = prefix + "-kept";
			const ret = yield* inner;
			return kept + ":" + ret;
		}
		outerGen = outer("ctx");
		const a = outerGen.next();
		const b = outerGen.next();
		({ aVal: a.value, bVal: b.value, bDone: b.done, reentrantErrors });
	`
	val, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	m := val.(map[string]any)
	errs := m["reentrantErrors"].([]any)
	if len(errs) != 2 || errs[0] != "TypeError" || errs[1] != "TypeError" {
		t.Fatalf("expected 2 TypeError reentrant guards, got %#v", errs)
	}
	if m["aVal"] != "from-inner" || m["bVal"] != "ctx-kept:inner-done" || m["bDone"] != true {
		t.Fatalf("unexpected generator result after GC in SuspendDelegating: %#v", m)
	}
}

func TestPhase55_P1_02_UnhandledRejections(t *testing.T) {
	var reported []string
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg, vm.WithUnhandledRejectionHandler(func(vm *vm.VM, reason value.Value) {
		goVal, _ := vm.ValueToGo(reason)
		reported = append(reported, fmt.Sprint(goVal))
	}))
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
		// Handled rejection: must NOT be reported.
		Promise.reject("handled-err").catch(() => {});
		// Detached unhandled rejection: must be reported exactly once.
		Promise.reject("detached-boom");
		return "ok";
	`
	val, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	if val != "ok" {
		t.Fatalf("got %v, want ok", val)
	}
	if len(reported) != 1 || reported[0] != "detached-boom" {
		t.Fatalf("reported = %#v, want [detached-boom]", reported)
	}
	unhandled := v.UnhandledRejections()
	if len(unhandled) != 1 {
		t.Fatalf("UnhandledRejections len = %d, want 1", len(unhandled))
	}
}

func TestPhase55_P1_03_HasPendingHostCallsOnAsyncDone(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("bgWork"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	src := `
		bgWork("fire-and-forget");
		return "done-early";
	`
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %s", st)
	}
	goVal, _ := v.ValueToGo(val)
	if goVal != "done-early" {
		t.Fatalf("got %v, want done-early", goVal)
	}
	if !v.HasPendingHostCalls() || v.PendingHostCallCount() != 1 {
		t.Fatalf("expected 1 pending host call, got has=%v count=%d", v.HasPendingHostCalls(), v.PendingHostCallCount())
	}
}

func TestPhase55_P1_09_TenThousandRepeatedEvalsWithoutOOM(t *testing.T) {
	// Tight 256 KB arena + 10,000 repeated async + generator Eval calls on one VM.
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	cfg.FuelLimit = 100_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	asyncSrc := `
		function* seq() { yield 1; yield 2; }
		let s = 0;
		for (const x of seq()) { s += x; }
		const p = await Promise.resolve(s + 39);
		return p;
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}
	for i := 0; i < 10_000; i++ {
		v.ResetFuel(cfg.FuelLimit)
		res, err := v.Eval(asyncSrc, opts)
		if err != nil {
			t.Fatalf("Eval iter %d failed: %v", i, err)
		}
		if !res.IsInt32() || res.AsInt32() != 42 {
			t.Fatalf("Eval iter %d = %v, want 42", i, res)
		}
	}
	// Completed metadata must be reclaimed across warm Evals, not 10,000+ entries.
	if got := len(v.SuspendedFrames()); got > 4 {
		t.Fatalf("expected reclaimed suspended frames <= 4, got %d", got)
	}
}

func TestPhase55_BaseImage_NewFromBaseAndConcurrency(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	if img.ArenaBytes() == 0 {
		t.Fatalf("expected non-zero base image arena size")
	}

	// Verify concurrent NewFromBase under -race with isolated global mutations.
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			v, err := vm.NewFromBase(img, cfg)
			if err != nil {
				errs <- fmt.Errorf("worker %d NewFromBase: %w", id, err)
				return
			}
			src := fmt.Sprintf(`
				globalThis.workerID = %d;
				const p = await Promise.resolve(globalThis.workerID * 10);
				return JSON.stringify({ id: globalThis.workerID, p });
			`, id)
			got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			if err != nil {
				errs <- fmt.Errorf("worker %d EvalJSON: %w", id, err)
				return
			}
			want := fmt.Sprintf(`{"id":%d,"p":%d}`, id, id*10)
			if got != want {
				errs <- fmt.Errorf("worker %d got %v, want %s", id, got, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// Verify smaller memory limit below base image size returns ErrOutOfMemory.
	smallCfg := cfg
	smallCfg.MemoryLimitBytes = 4096
	if _, err := vm.NewFromBase(img, smallCfg); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory for tiny limit, got %v", err)
	}
}
