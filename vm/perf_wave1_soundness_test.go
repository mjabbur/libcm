package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func newTightSoundnessVM(t *testing.T, headroom uint32) *VM {
	t.Helper()
	baseCfg := libcm.DefaultConfig()
	baseCfg.FuelLimit = 5_000_000
	v0, err := New(baseCfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	used := v0.Arena().UsedBytes()
	if err := v0.Arena().SetLimit((used + headroom) &^ 7); err != nil {
		t.Fatalf("SetLimit: %v", err)
	}
	if err := v0.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc(forceGC): %v", err)
	}
	return v0
}

// TestWave1Soundness_JSONParseReviverCompaction verifies P0-01:
// internalizeJSONProperty must reload keysArrVal.RefOffset() on every iteration
// because recursive reviver calls can trigger GC compaction and relocate keysArrVal.
func TestWave1Soundness_JSONParseReviverCompaction(t *testing.T) {
	v := newTightSoundnessVM(t, 40*1024)

	const src = `(() => {
		const parts = [];
		for (let i = 0; i < 18; i++) {
			parts.push('"k' + i + '":{"v":' + i + ',"tag":"str-' + i + '"}');
		}
		parts.push('"drop":123');
		const raw = '{' + parts.join(',') + '}';

		let visited = 0;
		const revived = JSON.parse(raw, function(k, val) {
			visited++;
			// Allocate garbage and force GC compaction during recursive reviver calls.
			for (let g = 0; g < 15; g++) {
				const junk = { g, s: "reviver-junk-" + k + "-" + g };
				void junk.s;
			}
			forceGC();
			if (k === "drop") return undefined;
			if (k === "v") return val * 2;
			return val;
		});

		if ("drop" in revived) throw new Error("dropped key still present");
		for (let i = 0; i < 18; i++) {
			const entry = revived["k" + i];
			if (!entry || entry.v !== i * 2 || entry.tag !== "str-" + i) {
				throw new Error("corrupt revived entry at " + i + ": " + JSON.stringify(entry));
			}
		}
		return visited;
	})()`

	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	// 18 top-level objects * (1 'v' + 1 'tag' + 1 entry) + 1 'drop' + 1 root = 56 visits.
	if !res.IsInt32() || res.AsInt32() != 56 {
		t.Fatalf("visited = %v, want 56", res)
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
		t.Fatalf("leaked VM pins: pinVals=%d pinOffs=%d", len(v.pinVals), len(v.pinOffs))
	}
}

// TestWave1Soundness_JSONStringifyReplacerPinAndOrder verifies P0-02 and P1-01:
// 1. Fresh VM / tight arena where internString("toJSON") + GC pressure runs after replacer setup
//    must keep replacer pinned via replArgPin without stale copies.
// 2. Replacer evaluation (callable / array property list) must happen BEFORE space coercion.
func TestWave1Soundness_JSONStringifyReplacerPinAndOrder(t *testing.T) {
	// Fresh tight VM where "toJSON" has not been interned yet by any user code.
	v := newTightSoundnessVM(t, 28*1024)

	const src = `(() => {
		// 1. Replacer function under tight arena + GC inside replacer and before stringify.
		for (let i = 0; i < 60; i++) {
			const junk = { idx: i, text: "pad-" + i };
			void junk.text;
		}
		const fnOut = JSON.stringify({ a: 1, b: { c: 2 }, drop: 99 }, function(k, val) {
			forceGC();
			if (k === "drop") return undefined;
			if (typeof val === "number") return val + 10;
			return val;
		}, 2);
		const wantFnOut = '{\n  "a": 11,\n  "b": {\n    "c": 12\n  }\n}';
		if (fnOut !== wantFnOut) {
			throw new Error("fnOut mismatch:\ngot:  " + fnOut + "\nwant: " + wantFnOut);
		}

		// 2. Observable evaluation order: replacer list MUST be processed BEFORE space.valueOf().
		const order = [];
		const replacerArr = new Proxy(["b", "a"], {
			get(target, prop, receiver) {
				if (prop === "0") {
					order.push("replacer");
					forceGC();
				}
				return Reflect.get(target, prop, receiver);
			}
		});
		const spaceObj = new Number(2);
		spaceObj.valueOf = function() {
			order.push("space");
			forceGC();
			return 2;
		};
		const orderedOut = JSON.stringify({ a: 1, b: 2, c: 3 }, replacerArr, spaceObj);
		if (order.join(",") !== "replacer,space") {
			throw new Error("eval order mismatch: " + order.join(","));
		}
		const wantOrdered = '{\n  "b": 2,\n  "a": 1\n}';
		if (orderedOut !== wantOrdered) {
			throw new Error("orderedOut mismatch:\ngot:  " + orderedOut + "\nwant: " + wantOrdered);
		}
		return "ok";
	})()`

	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("got %q, want ok", v.ToString(res))
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
		t.Fatalf("leaked VM pins: pinVals=%d pinOffs=%d", len(v.pinVals), len(v.pinOffs))
	}
}

// TestWave1Soundness_PromiseAnySlowPathGC verifies P0-03:
// Promise.any on a custom Promise subclass (slow combinator path) must survive GC
// compaction inside makeCombElemFunc without leaving onFul (capResolve) stale.
func TestWave1Soundness_PromiseAnySlowPathGC(t *testing.T) {
	v := newTightSoundnessVM(t, 36*1024)

	const src = `
		class SubPromise extends Promise {}

		const results = [];
		for (let round = 0; round < 20; round++) {
			for (let g = 0; g < 30; g++) {
				const junk = { r: round, g, s: "any-pad-" + round + "-" + g };
				void junk.s;
			}
			const p = SubPromise.any([
				Promise.reject("err-" + round),
				new Promise((resolve) => {
					forceGC();
					resolve(100 + round);
				}),
				Promise.reject("err2-" + round),
			]);
			if (!(p instanceof SubPromise)) {
				throw new Error("expected SubPromise instance at round " + round);
			}
			results.push(await p);
		}

		// Also verify all-rejected AggregateError path under GC pressure.
		let aggOk = false;
		try {
			await SubPromise.any([Promise.reject("e1"), Promise.reject("e2")]);
		} catch (e) {
			aggOk = (e instanceof AggregateError) && e.errors.length === 2 && e.errors[0] === "e1" && e.errors[1] === "e2";
		}
		if (!aggOk) {
			throw new Error("expected AggregateError from SubPromise.any");
		}
		return results[results.length - 1];
	`

	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	if st != StatusDone {
		t.Fatalf("status = %s, want StatusDone", st)
	}
	if !res.IsInt32() || res.AsInt32() != 119 {
		t.Fatalf("got %v, want 119", res)
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
		t.Fatalf("leaked VM pins: pinVals=%d pinOffs=%d", len(v.pinVals), len(v.pinOffs))
	}
}

// TestWave1Soundness_PromiseAllNonPristineConstructor verifies P1-02:
// Promise.all fast path must not bypass Promise.prototype.then when constructor or
// Symbol.species is non-pristine (e.g., own getter on p.constructor).
func TestWave1Soundness_PromiseAllNonPristineConstructor(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	const src = `
		// 1. Own constructor getter on Promise instance:
		// Promise.resolve(p) accesses p.constructor once, and Promise.prototype.then
		// accesses p.constructor a second time via SpeciesConstructor.
		let ctorGets = 0;
		const p = Promise.resolve(42);
		Object.defineProperty(p, "constructor", {
			get() {
				ctorGets++;
				return Promise;
			},
			configurable: true
		});
		const allRes = await Promise.all([p]);
		if (allRes.length !== 1 || allRes[0] !== 42) {
			throw new Error("bad Promise.all result: " + JSON.stringify(allRes));
		}
		if (ctorGets !== 2) {
			throw new Error("expected p.constructor getter called 2 times, got " + ctorGets);
		}

		// 2. Modified Promise[Symbol.species] getter must be invoked during Promise.all.
		let speciesGets = 0;
		class SubPromise extends Promise {}
		const origSpeciesDesc = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
		Object.defineProperty(Promise, Symbol.species, {
			get() {
				speciesGets++;
				return SubPromise;
			},
			configurable: true
		});
		let raceRes = 0;
		try {
			raceRes = await Promise.race([Promise.resolve(7)]);
		} finally {
			Object.defineProperty(Promise, Symbol.species, origSpeciesDesc);
		}
		if (raceRes !== 7 || speciesGets < 1) {
			throw new Error("expected Promise[Symbol.species] getter called, speciesGets=" + speciesGets);
		}

		// 3. Modified Promise.prototype.constructor getter must be invoked during Promise.allSettled
		// and by Await's PromiseResolve(%Promise%, value) (ECMAScript §27.7.5.3):
		//   1: PromiseResolve in allSettled, 2: SpeciesConstructor in then, 3: PromiseResolve in await.
		let protoCtorGets = 0;
		const origProtoCtorDesc = Object.getOwnPropertyDescriptor(Promise.prototype, "constructor");
		Object.defineProperty(Promise.prototype, "constructor", {
			get() {
				protoCtorGets++;
				return Promise;
			},
			configurable: true
		});
		let settledRes;
		try {
			settledRes = await Promise.allSettled([Promise.resolve(9)]);
		} finally {
			Object.defineProperty(Promise.prototype, "constructor", origProtoCtorDesc);
		}
		if (settledRes[0].status !== "fulfilled" || settledRes[0].value !== 9 || protoCtorGets !== 3) {
			throw new Error("expected Promise.prototype.constructor called 3 times, got " + protoCtorGets);
		}
		return "ok";
	`

	st, res, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	if st != StatusDone {
		t.Fatalf("status = %s, want StatusDone", st)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("got %q, want ok", v.ToString(res))
	}
}

// TestWave1Soundness_AsyncModuleCallDepthPreservesCallerFrame verifies P1-03:
// When startAsyncFrame rejects synchronously (e.g. MaxCallDepth exceeded) without
// pushing a new frame, executeAsyncModule must not corrupt the caller's callFrame
// or re-enter runLoop on the caller's frame.
func TestWave1Soundness_AsyncModuleCallDepthPreservesCallerFrame(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MaxCallDepth = 2
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		if specifier == "/tla.js" {
			return "/tla.js", "export const x = await Promise.resolve(1);\n", nil
		}
		return "", "", fmt.Errorf("unexpected module: %s", specifier)
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	mod, err := v.loadModuleGraph("/tla.js", "", compiler.ImportPhaseEval, nil)
	if err != nil {
		t.Fatalf("loadModuleGraph: %v", err)
	}
	if err := v.instantiateModuleGraph(mod); err != nil {
		t.Fatalf("instantiateModuleGraph: %v", err)
	}

	// Simulate two active caller frames reaching MaxCallDepth == 2.
	callerLocals := []value.Value{value.Int32(111), value.Int32(222)}
	v.localsBuf = append(v.localsBuf, value.Int32(999))
	v.frames = append(v.frames,
		callFrame{baseLP: -1, localCount: 0, suspendID: -1},
		callFrame{
			baseLP:     1, // past caller's localsBuf slot 0
			localCount: len(callerLocals),
			locals:     callerLocals,
			suspendID:  -1,
		},
	)

	if err := v.executeAsyncModule(mod); err != nil {
		t.Fatalf("executeAsyncModule: %v", err)
	}

	// Caller frame stack, locals, and localsBuf must remain intact.
	if len(v.frames) != 2 {
		t.Fatalf("len(vm.frames) = %d, want 2", len(v.frames))
	}
	top := v.frames[len(v.frames)-1]
	if top.baseLP != 1 || len(top.locals) != 2 || top.locals[0].AsInt32() != 111 || top.locals[1].AsInt32() != 222 {
		t.Fatalf("caller frame corrupted: %+v", top)
	}
	if len(v.localsBuf) != 1 || v.localsBuf[0].AsInt32() != 999 {
		t.Fatalf("vm.localsBuf corrupted: %+v", v.localsBuf)
	}

	// Pop simulated caller frames and drain microtasks to verify async module rejection.
	v.frames = v.frames[:0]
	v.localsBuf = v.localsBuf[:0]
	if err := v.drainMicrotasks(); err != nil {
		t.Fatalf("drainMicrotasks: %v", err)
	}
	if mod.state != modStateError {
		t.Fatalf("mod.state = %v, want modStateError", mod.state)
	}
	errMsg := v.ToString(mod.evalErrVal)
	if !strings.Contains(errMsg, "Maximum call stack size exceeded") {
		t.Fatalf("unexpected module rejection reason: %q", errMsg)
	}
}
