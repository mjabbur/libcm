package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestWave2B_MicrotaskFIFOOrder(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Queue >600 microtasks in a single script turn to exercise both O(1) head-index
	// dequeue and mid-drain slice compaction (>=256).
	const src = `(() => {
		const out = [];
		for (let i = 0; i < 650; i++) {
			Promise.resolve(i).then(x => out.push(x));
		}
		globalThis._check = () => {
			if (out.length !== 650) return "len=" + out.length;
			for (let i = 0; i < 650; i++) {
				if (out[i] !== i) return "mismatch@" + i + "=" + out[i];
			}
			return "ok";
		};
	})()`

	if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if v.PendingMicrotaskCount() != 0 || len(v.microtasks) != 0 || v.microtaskHead != 0 {
		t.Fatalf("microtask queue not reset after drain: count=%d len=%d head=%d",
			v.PendingMicrotaskCount(), len(v.microtasks), v.microtaskHead)
	}

	res, err := v.Eval("globalThis._check()", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("check Eval: %v", err)
	}
	if got := v.ToString(res); got != "ok" {
		t.Fatalf("FIFO check failed: %s", got)
	}
}

func TestWave2B_ReentrantMicrotaskEnqueueDuringDrain(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 10_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Each wave enqueues subsequent microtasks while draining, crossing multiple
	// head-index compaction boundaries (>256) and combining Promise.all with .then().
	const src = `(() => {
		const log = [];
		function spawnWave(id, remaining) {
			return Promise.resolve(id + ":" + remaining).then(tag => {
				log.push(tag);
				if (remaining > 0) {
					return spawnWave(id, remaining - 1);
				}
				return id;
			});
		}
		const batches = [];
		for (let i = 0; i < 80; i++) {
			batches.push(spawnWave(i, 4));
		}
		Promise.all(batches).then(done => {
			globalThis._done = done.length + ":" + log.length + ":" + log[0] + ":" + log[log.length - 1];
		});
	})()`

	if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if v.PendingMicrotaskCount() != 0 || len(v.microtasks) != 0 || v.microtaskHead != 0 {
		t.Fatalf("microtask queue not reset: count=%d len=%d head=%d",
			v.PendingMicrotaskCount(), len(v.microtasks), v.microtaskHead)
	}
	res, err := v.Eval("globalThis._done", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("read _done: %v", err)
	}
	// 80 batches * 5 steps = 400 log entries; wave 0 starts at "0:4", last step of wave 79 is "79:0".
	want := "80:400:0:4:79:0"
	if got := v.ToString(res); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave2B_GCCompactionWithQueuedMicrotasks(t *testing.T) {
	v := newTightSoundnessVM(t, 48*1024)
	if err := v.RegisterAsyncHostFunc("waitHost"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}

	// Pause with 3 pending async host calls inside Promise.all, plus chained .then()
	// reactions holding arena objects/strings, and trigger GC compaction both before
	// draining and mid-drain (when microtaskHead > 0 and tail microtasks remain!).
	const src = `
		const tagPrefix = { label: "item-" };
		const p0 = waitHost("k0").then(x => {
			// Allocate garbage and force GC while other microtasks are still queued!
			for (let g = 0; g < 20; g++) { const j = { g, s: "trash-" + g }; void j.s; }
			forceGC();
			return tagPrefix.label + x.val;
		});
		const p1 = waitHost("k1").then(x => tagPrefix.label + x.val);
		const p2 = waitHost("k2").then(x => {
			forceGC();
			return tagPrefix.label + x.val;
		});
		const joined = await Promise.all([p0, p1, p2]);
		return joined.join("|");
	`

	st, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}

	calls := v.PendingHostCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 pending calls, got %d", len(calls))
	}
	for i := 0; i < 3; i++ {
		c := v.PendingHostCalls()[0]
		argStr := v.ToString(c.Args[0])
		objOff, err := v.allocObject(v.arena.GetRoot(0))
		if err != nil {
			t.Fatalf("allocObject: %v", err)
		}
		po := len(v.pinOffs)
		v.pinOffs = append(v.pinOffs, objOff)
		sOff, err := v.internString(fmt.Sprintf("v%d-%s", i, argStr))
		if err != nil {
			v.pinOffs = v.pinOffs[:po]
			t.Fatalf("internString: %v", err)
		}
		if err := v.objectSetName(v.pinOffs[po], "val", value.StringRef(sOff)); err != nil {
			v.pinOffs = v.pinOffs[:po]
			t.Fatalf("objectSetName: %v", err)
		}
		objOff = v.pinOffs[po]
		v.pinOffs = v.pinOffs[:po]
		if err := v.ResolveHostCall(c.ID, value.ObjectRef(objOff)); err != nil {
			t.Fatalf("ResolveHostCall(%d): %v", i, err)
		}
	}

	if v.PendingMicrotaskCount() != 3 {
		t.Fatalf("expected 3 queued microtasks before CollectGC, got %d", v.PendingMicrotaskCount())
	}

	// Force compacting GC while all 3 microtasks are queued (with arena ObjectRefs).
	v.CollectGC()

	st, res, err := v.Step()
	if err != nil || st != StatusDone {
		t.Fatalf("Step: st=%v err=%v", st, err)
	}
	if v.PendingMicrotaskCount() != 0 || len(v.microtasks) != 0 || v.microtaskHead != 0 {
		t.Fatalf("microtask queue not empty after Step: count=%d len=%d head=%d",
			v.PendingMicrotaskCount(), len(v.microtasks), v.microtaskHead)
	}
	if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
		t.Fatalf("pin leak: pinVals=%d pinOffs=%d", len(v.pinVals), len(v.pinOffs))
	}
	want := "item-v0-k0|item-v1-k1|item-v2-k2"
	if got := v.ToString(res); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave2B_PromiseFastPathPreservesSemantics(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Verify fast-path bypasses in Promise.resolve, Promise.prototype.then, and
	// Promise.all still respect SpeciesConstructor, overridden .then, and overridden
	// Array.prototype[Symbol.iterator] / ArrayIterator.prototype.next.
	const src = `
		globalThis._results = {};

		// 1. Subclassed Promise with Symbol.species on .then()
		class SubPromise extends Promise {}
		const sp = SubPromise.resolve(7).then(x => x + 1);
		globalThis._results.isSub = sp instanceof SubPromise;
		sp.then(v => { globalThis._results.subVal = v; });

		// 2. Promise.resolve with non-Promise thenable + String primitive
		const thenable = { then(res) { res(42); } };
		Promise.resolve(thenable).then(v => { globalThis._results.thenable = v; });
		Promise.resolve("hi").then(v => { globalThis._results.str = v; });

		// 3. Promise.all with own .then override on a Promise element
		const pOwn = Promise.resolve(5);
		pOwn.then = function(res) { res(55); };
		Promise.all([pOwn, Promise.resolve(10)]).then(xs => {
			globalThis._results.ownThenAll = xs.join(",");
		});

		// 4. Promise.all when ArrayIterator.prototype.next is patched temporarily
		const arrProto = Object.getPrototypeOf([][Symbol.iterator]());
		const origNext = arrProto.next;
		let patchedCount = 0;
		arrProto.next = function() {
			patchedCount++;
			return origNext.call(this);
		};
		Promise.all([Promise.resolve(1), Promise.resolve(2)]).then(xs => {
			globalThis._results.patchedIter = patchedCount + ":" + xs.join("+");
		});
		arrProto.next = origNext;
	`

	if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	res, err := v.EvalJSON("JSON.stringify(globalThis._results)", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	got, ok := res.(string)
	if !ok {
		t.Fatalf("expected string, got %T", res)
	}
	for _, wantSub := range []string{
		`"isSub":true`,
		`"subVal":8`,
		`"thenable":42`,
		`"str":"hi"`,
		`"ownThenAll":"55,10"`,
		`"patchedIter":"3:1+2"`,
	} {
		if !strings.Contains(got, wantSub) {
			t.Fatalf("missing %s in %s", wantSub, got)
		}
	}
}

func TestWave2B_PromiseCombinatorMidLoopIterMutation(t *testing.T) {
	runCase := func(t *testing.T, name string, src string) string {
		t.Helper()
		v, err := New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("%s: vm.New: %v", name, err)
		}
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("%s: Eval: %v", name, err)
		}
		res, err := v.Eval("globalThis._out", compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("%s: read _out: %v", name, err)
		}
		return v.ToString(res)
	}

	t.Run("return_added_mid_loop_fastMode_noncallable_then", func(t *testing.T) {
		got := runCase(t, "return_fastMode", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			let closed = false;
			let thisIsIter = false;
			const p = Promise.resolve(1);
			Object.defineProperty(p, "then", {
				get() {
					iterProto.return = function() {
						thisIsIter = Object.getPrototypeOf(this) === iterProto;
						closed = true;
						return { done: true };
					};
					return 123;
				}
			});
			Promise.all([p, 2]).then(
				() => { globalThis._out = "unexpected-resolve"; },
				(e) => { globalThis._out = closed + ":" + thisIsIter + ":" + e.name; }
			);
		`)
		if got != "true:true:TypeError" {
			t.Fatalf("got %q, want %q", got, "true:true:TypeError")
		}
	})

	t.Run("return_added_mid_loop_custom_resolve", func(t *testing.T) {
		got := runCase(t, "return_custom_resolve", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			let closed = false;
			Promise.resolve = x => x;
			const arr = [
				{ get then() { iterProto.return = () => { closed = true; return { done: true }; }; return 123; } },
				2,
			];
			Promise.all(arr).then(
				() => { globalThis._out = "unexpected-resolve"; },
				(e) => { globalThis._out = closed + ":" + e.name; }
			);
		`)
		if got != "true:TypeError" {
			t.Fatalf("got %q, want %q", got, "true:TypeError")
		}
	})

	t.Run("return_added_on_Object_prototype_mid_loop", func(t *testing.T) {
		got := runCase(t, "return_object_proto", `
			let closed = false;
			const p = Promise.resolve(1);
			Object.defineProperty(p, "then", {
				get() {
					Object.prototype.return = () => { closed = true; return { done: true }; };
					throw new Error("boom");
				}
			});
			Promise.all([p, 2]).then(
				() => { globalThis._out = "unexpected-resolve"; },
				(e) => {
					delete Object.prototype.return;
					globalThis._out = closed + ":" + e.message;
				}
			);
		`)
		if got != "true:boom" {
			t.Fatalf("got %q, want %q", got, "true:boom")
		}
	})

	t.Run("next_mutated_mid_loop_then_getter", func(t *testing.T) {
		got := runCase(t, "next_then_getter", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			const origNext = iterProto.next;
			let nextCalls = 0;
			const arr = [
				{
					get then() {
						iterProto.next = function() {
							nextCalls++;
							return origNext.call(this);
						};
						return (res) => res(1);
					}
				},
				2,
			];
			Promise.all(arr).then(xs => {
				globalThis._out = nextCalls + ":" + xs.join(",");
			});
		`)
		if got != "0:1,2" {
			t.Fatalf("got %q, want %q", got, "0:1,2")
		}
	})

	t.Run("next_mutated_mid_loop_hole_getter", func(t *testing.T) {
		got := runCase(t, "next_hole_getter", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			const origNext = iterProto.next;
			let nextCalls = 0;
			Object.defineProperty(Array.prototype, 0, {
				configurable: true,
				get() {
					iterProto.next = function() {
						nextCalls++;
						return origNext.call(this);
					};
					return Promise.resolve(10);
				}
			});
			const sparse = [];
			sparse.length = 2;
			sparse[1] = 20;
			Promise.all(sparse).then(xs => {
				delete Array.prototype[0];
				globalThis._out = nextCalls + ":" + xs.join(",");
			});
		`)
		if got != "0:10,20" {
			t.Fatalf("got %q, want %q", got, "0:10,20")
		}
	})

	t.Run("next_mutated_mid_loop_array_prop_table_accessor", func(t *testing.T) {
		got := runCase(t, "next_prop_table_accessor", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			const origNext = iterProto.next;
			let nextCalls = 0;
			const arr = [0, 30];
			Object.defineProperty(arr, 0, {
				get() {
					iterProto.next = function() {
						nextCalls++;
						return origNext.call(this);
					};
					return Promise.resolve(5);
				}
			});
			Promise.all(arr).then(xs => {
				globalThis._out = nextCalls + ":" + xs.join(",");
			});
		`)
		if got != "0:5,30" {
			t.Fatalf("got %q, want %q", got, "0:5,30")
		}
	})

	t.Run("next_mutated_mid_loop_custom_promise_resolve", func(t *testing.T) {
		got := runCase(t, "next_custom_resolve", `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			const origNext = iterProto.next;
			const origResolve = Promise.resolve;
			let nextCalls = 0;
			Promise.resolve = function(x) {
				if (x === 1) {
					iterProto.next = function() {
						nextCalls++;
						return origNext.call(this);
					};
				}
				return origResolve.call(this, x);
			};
			Promise.all([1, 2, 3]).then(xs => {
				globalThis._out = nextCalls + ":" + xs.join(",");
			});
		`)
		if got != "0:1,2,3" {
			t.Fatalf("got %q, want %q", got, "0:1,2,3")
		}
	})

	t.Run("gc_pin_safety_during_mid_loop_materialization", func(t *testing.T) {
		v := newTightSoundnessVM(t, 48*1024)
		const src = `
			const iterProto = Object.getPrototypeOf([][Symbol.iterator]());
			const origNext = iterProto.next;
			let nextCalls = 0;
			let closed = false;
			const p0 = Promise.resolve(1);
			Object.defineProperty(p0, "then", {
				get() {
					for (let i = 0; i < 20; i++) { const g = { s: "junk-" + i }; void g.s; }
					forceGC();
					iterProto.next = function() {
						nextCalls++;
						forceGC();
						return origNext.call(this);
					};
					iterProto.return = function() {
						closed = true;
						forceGC();
						return { done: true };
					};
					return (res) => res(11);
				}
			});
			const p1 = Promise.resolve(2);
			Object.defineProperty(p1, "then", {
				get() {
					forceGC();
					throw { tag: "err-obj" };
				}
			});
			Promise.all([p0, p1, 3]).then(
				() => { globalThis._out = "unexpected"; },
				(e) => { globalThis._out = nextCalls + ":" + closed + ":" + e.tag; }
			);
		`
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("Eval: %v", err)
		}
		res, err := v.Eval("globalThis._out", compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("read _out: %v", err)
		}
		if got := v.ToString(res); got != "0:true:err-obj" {
			t.Fatalf("got %q, want %q", got, "0:true:err-obj")
		}
		if len(v.pinVals) != 0 || len(v.pinOffs) != 0 {
			t.Fatalf("pin leak: pinVals=%d pinOffs=%d", len(v.pinVals), len(v.pinOffs))
		}
	})
}
