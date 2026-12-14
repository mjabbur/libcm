package vm_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func evalAsyncJSON(t *testing.T, src string) any {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON(%s) failed: %v", src, err)
	}
	return res
}

func TestPromiseBasicsAndCombinators(t *testing.T) {
	src := `
		const log = [];
		const p1 = new Promise((resolve) => {
			log.push("exec");
			resolve(10);
		});
		const v1 = await p1.then(x => x * 2).then(x => x + 5);
		log.push("v1:" + v1);

		const v2 = await Promise.reject("boom").catch(e => "caught:" + e);
		log.push(v2);

		let finRan = false;
		const v3 = await Promise.resolve(42).finally(() => { finRan = true; return 999; });
		log.push("v3:" + v3 + ":" + finRan);

		let finRejRan = false;
		const v4 = await Promise.reject("err1")
			.finally(() => { finRejRan = true; })
			.catch(e => "afterFin:" + e);
		log.push(v4 + ":" + finRejRan);

		const allRes = await Promise.all([
			Promise.resolve(1),
			2,
			new Promise(r => r(3)),
		]);

		const settled = await Promise.allSettled([
			Promise.resolve("ok"),
			Promise.reject("bad"),
		]);

		const raced = await Promise.race([
			new Promise(() => {}),
			Promise.resolve("winner"),
		]);

		return { log, allRes, settled, raced };
	`
	got := evalAsyncJSON(t, src).(map[string]any)
	wantLog := []any{"exec", "v1:25", "caught:boom", "v3:42:true", "afterFin:err1:true"}
	if !reflect.DeepEqual(got["log"], wantLog) {
		t.Fatalf("log mismatch:\ngot:  %#v\nwant: %#v", got["log"], wantLog)
	}
	wantAll := []any{float64(1), float64(2), float64(3)}
	if !reflect.DeepEqual(got["allRes"], wantAll) {
		t.Fatalf("allRes mismatch: %#v", got["allRes"])
	}
	wantSettled := []any{
		map[string]any{"status": "fulfilled", "value": "ok"},
		map[string]any{"status": "rejected", "reason": "bad"},
	}
	if !reflect.DeepEqual(got["settled"], wantSettled) {
		t.Fatalf("settled mismatch: %#v", got["settled"])
	}
	if got["raced"] != "winner" {
		t.Fatalf("raced = %v, want winner", got["raced"])
	}
}

func TestAsyncAwaitNestedAndTryCatchFinally(t *testing.T) {
	src := `
		const trace = [];
		async function inner(x) {
			trace.push("inner-start:" + x);
			const y = await Promise.resolve(x * 2);
			if (x < 0) {
				throw new Error("neg:" + x);
			}
			trace.push("inner-end:" + y);
			return y;
		}
		const arrow = async (a, b) => (await inner(a)) + (await inner(b));

		const sum = await arrow(3, 4);

		let caughtMsg = "";
		let finallyRan = false;
		try {
			await inner(-5);
		} catch (e) {
			caughtMsg = e.message;
		} finally {
			finallyRan = true;
		}
		return { sum, caughtMsg, finallyRan, trace };
	`
	got := evalAsyncJSON(t, src).(map[string]any)
	if got["sum"] != float64(14) {
		t.Fatalf("sum = %v, want 14", got["sum"])
	}
	if got["caughtMsg"] != "neg:-5" {
		t.Fatalf("caughtMsg = %v, want neg:-5", got["caughtMsg"])
	}
	if got["finallyRan"] != true {
		t.Fatalf("finallyRan = %v, want true", got["finallyRan"])
	}
}

func TestPromiseDeadlockDetection(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"neverSettled", `await new Promise(() => {});`},
		{"emptyRace", `await Promise.race([]);`},
		{"chainedPending", `const p = new Promise(() => {}); await p.then(x => x + 1);`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := vm.New(libcm.DefaultConfig())
			if err != nil {
				t.Fatalf("vm.New: %v", err)
			}
			status, _, err := v.RunAsync(tc.src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			if !errors.Is(err, libcm.ErrDeadlock) {
				t.Fatalf("expected ErrDeadlock, got status=%v err=%v", status, err)
			}
		})
	}
}

func TestGeneratorsBasicAndBidirectional(t *testing.T) {
	src := `
		function* fib(limit) {
			let a = 0, b = 1;
			for (let i = 0; i < limit; i++) {
				yield a;
				const next = a + b;
				a = b;
				b = next;
			}
		}

		// for..of
		const forOf = [];
		for (const n of fib(7)) {
			forOf.push(n);
		}

		// spread, Array.from, destructuring
		const spread = [...fib(5)];
		const arrFrom = Array.from(fib(5), x => x * 10);
		const [d0, d1, d2, d3] = fib(6);

		// Bidirectional .next(x)
		function* accum() {
			let total = 0;
			while (true) {
				const add = yield total;
				if (add === null) return total;
				total += add;
			}
		}
		const g = accum();
		const s0 = g.next(999); // first arg ignored per spec
		const s1 = g.next(10);
		const s2 = g.next(25);
		const s3 = g.next(null);
		const s4 = g.next(100); // already completed

		return { forOf, spread, arrFrom, destr: [d0, d1, d2, d3], steps: [s0, s1, s2, s3, s4] };
	`
	got := evalAsyncJSON(t, src).(map[string]any)
	wantForOf := []any{float64(0), float64(1), float64(1), float64(2), float64(3), float64(5), float64(8)}
	if !reflect.DeepEqual(got["forOf"], wantForOf) {
		t.Fatalf("forOf = %#v, want %#v", got["forOf"], wantForOf)
	}
	wantSpread := []any{float64(0), float64(1), float64(1), float64(2), float64(3)}
	if !reflect.DeepEqual(got["spread"], wantSpread) {
		t.Fatalf("spread = %#v, want %#v", got["spread"], wantSpread)
	}
	wantFrom := []any{float64(0), float64(10), float64(10), float64(20), float64(30)}
	if !reflect.DeepEqual(got["arrFrom"], wantFrom) {
		t.Fatalf("arrFrom = %#v, want %#v", got["arrFrom"], wantFrom)
	}
	wantDestr := []any{float64(0), float64(1), float64(1), float64(2)}
	if !reflect.DeepEqual(got["destr"], wantDestr) {
		t.Fatalf("destr = %#v, want %#v", got["destr"], wantDestr)
	}
	steps := got["steps"].([]any)
	if steps[0].(map[string]any)["value"] != float64(0) || steps[0].(map[string]any)["done"] != false {
		t.Fatalf("s0 = %#v", steps[0])
	}
	if steps[2].(map[string]any)["value"] != float64(35) || steps[2].(map[string]any)["done"] != false {
		t.Fatalf("s2 = %#v", steps[2])
	}
	if steps[3].(map[string]any)["value"] != float64(35) || steps[3].(map[string]any)["done"] != true {
		t.Fatalf("s3 = %#v", steps[3])
	}
	if steps[4].(map[string]any)["done"] != true {
		t.Fatalf("s4 = %#v", steps[4])
	}
}

func TestGeneratorThrowReturnAndFinally(t *testing.T) {
	src := `
		const log = [];
		function* withTry() {
			try {
				const x = yield 1;
				log.push("x:" + x);
				yield 2;
			} catch (e) {
				log.push("caught:" + e);
				yield 99;
			} finally {
				log.push("finally");
			}
			return "done";
		}

		// .throw() caught inside generator
		const g1 = withTry();
		const a1 = g1.next();
		const a2 = g1.throw("oops");
		const a3 = g1.next();

		// .return() running finally block (which can even yield!)
		const rlog = [];
		function* retFinally() {
			try {
				yield "a";
				yield "b";
			} finally {
				rlog.push("cleanup");
				yield "from-finally";
			}
		}
		const g2 = retFinally();
		const r1 = g2.next();
		const r2 = g2.return("early");
		const r3 = g2.next();

		return { log, a1, a2, a3, rlog, r1, r2, r3 };
	`
	got := evalAsyncJSON(t, src).(map[string]any)
	wantLog := []any{"caught:oops", "finally"}
	if !reflect.DeepEqual(got["log"], wantLog) {
		t.Fatalf("log = %#v, want %#v", got["log"], wantLog)
	}
	if got["a2"].(map[string]any)["value"] != float64(99) {
		t.Fatalf("a2 = %#v", got["a2"])
	}
	if got["a3"].(map[string]any)["value"] != "done" || got["a3"].(map[string]any)["done"] != true {
		t.Fatalf("a3 = %#v", got["a3"])
	}
	if got["r2"].(map[string]any)["value"] != "from-finally" || got["r2"].(map[string]any)["done"] != false {
		t.Fatalf("r2 = %#v", got["r2"])
	}
	if got["r3"].(map[string]any)["value"] != "early" || got["r3"].(map[string]any)["done"] != true {
		t.Fatalf("r3 = %#v", got["r3"])
	}
}

func TestGeneratorYieldStarDelegation(t *testing.T) {
	src := `
		function* inner() {
			const a = yield "in1";
			const b = yield "in2:" + a;
			return "innerRet:" + b;
		}
		function* outer() {
			yield "start";
			const ret = yield* inner();
			yield ret;
			yield* [10, 20];
			yield* "ab";
			yield* new Set(["s1", "s2"]);
			return "outerDone";
		}

		const g = outer();
		const out = [];
		out.push(g.next().value);       // start
		out.push(g.next().value);       // in1
		out.push(g.next("X").value);    // in2:X
		out.push(g.next("Y").value);    // innerRet:Y
		let step;
		while (!(step = g.next()).done) {
			out.push(step.value);
		}
		out.push("final:" + step.value);

		// Custom iterator with yield*
		function* customDelegator() {
			let i = 0;
			const it = {
				next() {
					if (i < 2) return { value: "c" + (i++), done: false };
					return { value: "cDone", done: true };
				}
			};
			const r = yield* it;
			yield r;
		}
		const customOut = [...customDelegator()];

		// Propagate .throw() into delegated generator
		function* innerCatch() {
			try {
				yield "waiting";
			} catch (e) {
				return "innerCaught:" + e;
			}
		}
		function* outerThrow() {
			const r = yield* innerCatch();
			yield r;
		}
		const gt = outerThrow();
		const t1 = gt.next().value;
		const t2 = gt.throw("boom").value;

		return { out, customOut, t1, t2 };
	`
	got := evalAsyncJSON(t, src).(map[string]any)
	wantOut := []any{"start", "in1", "in2:X", "innerRet:Y", float64(10), float64(20), "a", "b", "s1", "s2", "final:outerDone"}
	if !reflect.DeepEqual(got["out"], wantOut) {
		t.Fatalf("out = %#v\nwant = %#v", got["out"], wantOut)
	}
	wantCustom := []any{"c0", "c1", "cDone"}
	if !reflect.DeepEqual(got["customOut"], wantCustom) {
		t.Fatalf("customOut = %#v", got["customOut"])
	}
	if got["t1"] != "waiting" || got["t2"] != "innerCaught:boom" {
		t.Fatalf("throw delegation: t1=%v t2=%v", got["t1"], got["t2"])
	}
}

func TestAsyncHostCallsPromiseAllAndGCStress(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024 // tight arena to force frequent GC
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("fetch"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	src := `
		// Allocate garbage before suspend to exercise GC across suspend/resume.
		let keep = { prefix: "res", items: [1, 2, 3] };
		for (let i = 0; i < 50; i++) {
			let tmp = "garbage-" + i;
		}
		const [a, b, c] = await Promise.all([
			fetch("alpha"),
			fetch("beta"),
			fetch("gamma"),
		]);

		// Also test rejected async host call caught by try/catch.
		let errCaught = "";
		try {
			await fetch("fail-me");
		} catch (e) {
			errCaught = e.message;
		}

		return {
			joined: keep.prefix + ":" + a + "," + b + "," + c,
			items: keep.items,
			errCaught,
		};
	`
	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("status = %v, want StatusIdle", status)
	}

	pending := v.PendingHostCalls()
	if len(pending) != 3 {
		t.Fatalf("expected 3 concurrent pending host calls, got %d", len(pending))
	}

	// Force a mark-compact GC while all 3 calls and the suspended async frame are live!
	v.CollectGC()
	// Re-fetch pending calls after compacting GC so Arg value offsets reflect remapped arena cells.
	pending = v.PendingHostCalls()
	if len(pending) != 3 {
		t.Fatalf("expected 3 concurrent pending host calls after GC, got %d", len(pending))
	}

	for _, call := range pending {
		if call.Name != "fetch" || len(call.Args) != 1 {
			t.Fatalf("unexpected call: %+v", call)
		}
		argStr := v.ToString(call.Args[0])
		val, err := v.NewString("OK_" + argStr)
		if err != nil {
			t.Fatalf("NewString: %v", err)
		}
		if err := v.ResolveHostCall(call.ID, val); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
	}

	// Force another GC right after resolving promises (while microtasks are queued)!
	v.CollectGC()

	status, _, err = v.Step()
	if err != nil {
		t.Fatalf("second Step failed: %v", err)
	}
	if status != vm.StatusIdle {
		t.Fatalf("second status = %v, want StatusIdle for fail-me", status)
	}
	pending = v.PendingHostCalls()
	if len(pending) != 1 || v.ToString(pending[0].Args[0]) != "fail-me" {
		t.Fatalf("expected 1 fail-me call, got %+v", pending)
	}

	v.CollectGC()
	if err := v.RejectHostCallError(pending[0].ID, fmt.Errorf("upstream 503")); err != nil {
		t.Fatalf("RejectHostCallError: %v", err)
	}

	status, resVal, err := v.Step()
	if err != nil {
		t.Fatalf("final Step failed: %v", err)
	}
	if status != vm.StatusDone {
		t.Fatalf("final status = %v, want StatusDone", status)
	}

	got, err := v.ValueToGo(resVal)
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	m := got.(map[string]any)
	if m["joined"] != "res:OK_alpha,OK_beta,OK_gamma" {
		t.Fatalf("joined = %v", m["joined"])
	}
	if m["errCaught"] != "upstream 503" {
		t.Fatalf("errCaught = %v", m["errCaught"])
	}
}

func TestFuelLimitAcrossAsyncResume(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("tick"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	v.ResetFuel(500)
	src := `
		await tick();
		let s = 0;
		for (let i = 0; i < 10000; i++) s += i;
		return s;
	`
	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || status != vm.StatusIdle {
		t.Fatalf("expected StatusIdle, got status=%v err=%v", status, err)
	}
	pending := v.PendingHostCalls()
	if err := v.ResolveHostCall(pending[0].ID, value.Int32(1)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	status, _, err = v.Step()
	if status != vm.StatusOutOfFuel || !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected StatusOutOfFuel/ErrOutOfFuel, got status=%v err=%v", status, err)
	}
}
