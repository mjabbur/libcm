package vm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalPhase4AUnderZeal(t *testing.T, zeal uint32, src string, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic under GCZeal(%d): %v", zeal, r)
		}
	}()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	v.SetGCZeal(zeal)
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "phase4a.js"})
	if err != nil {
		t.Fatalf("Eval under GCZeal(%d) failed: %v", zeal, err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GCZeal(%d) to trigger at least one GC cycle", zeal)
	}
	if got := v.ToString(val); got != want {
		t.Fatalf("GCZeal(%d): got %q, want %q", zeal, got, want)
	}
}

func evalPhase4AAsyncUnderZeal(t *testing.T, zeal uint32, src string, want string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic under GCZeal(%d): %v", zeal, r)
		}
	}()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	v.SetGCZeal(zeal)
	st, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "phase4a_async.js"})
	if err != nil || st != vm.StatusDone {
		t.Fatalf("RunAsync under GCZeal(%d) failed: st=%v err=%v", zeal, st, err)
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GCZeal(%d) to trigger at least one GC cycle", zeal)
	}
	if got := v.ToString(val); got != want {
		t.Fatalf("GCZeal(%d): got %q, want %q", zeal, got, want)
	}
}

func TestPhase4A_CollectGCDoubleRemapSafety(t *testing.T) {
	// Exercises native methods that call pinVal(&args[i]) while args aliases
	// vm.nativeArgBuf or vm.stack so double-remapping would corrupt arguments.
	evalPhase4AUnderZeal(t, 1, `
		const s1 = "abc".padStart(8, "xy");
		const s2 = "abc".padEnd(7, "12");
		const c1 = [1, 2].concat([3, 4], "five", { a: 6 });
		const bound = (function(a, b, c) { return this.tag + ":" + a + ":" + b + ":" + c; }).bind({ tag: "ok" }, "x", "y");
		const bRes = bound("z");
		const assigned = Object.assign({ a: "1" }, { b: "2" }, { c: "3" });
		JSON.stringify([s1, s2, c1.length, c1[4], c1[5].a, bRes, assigned.a + assigned.b + assigned.c]);
	`, `["xyxyxabc","abc1212",6,"five",6,"ok:x:y:z","123"]`)
}

func TestPhase4A_SEC14_ReadPropDescFieldsGCZeal(t *testing.T) {
	evalPhase4AUnderZeal(t, 1, `
		const target = {};
		const proxy = new Proxy(target, {
			defineProperty(t, k, d) {
				const junk = [1, 2, 3].map(n => "pad-" + n).join(",");
				void junk;
				return Reflect.defineProperty(t, k, d);
			}
		});
		const dataDesc = {
			get value() { return ["v", "a", "l"].map(x => x.toUpperCase()).join("-"); },
			get writable() { const tmp = { a: "alloc" + 1 }; void tmp; return true; },
			get enumerable() { const tmp = [1, 2, 3].join(":"); void tmp; return true; },
			get configurable() { return true; },
		};
		Object.defineProperty(proxy, "data", dataDesc);

		const accDesc = {
			get get() {
				const tag = ["g", "e", "t"].join("");
				return () => tag + ":42";
			},
			get set() {
				const tmp = { x: "s" + 1 };
				void tmp;
				return function(v) { this._v = v; };
			},
			get enumerable() { return true; },
			get configurable() { return true; },
		};
		Object.defineProperty(proxy, "acc", accDesc);
		proxy.acc = "saved";
		JSON.stringify([target.data, proxy.acc, target._v]);
	`, `["V-A-L","get:42","saved"]`)
}

func TestPhase4A_SEC15_LookupGetterSetterGCZeal(t *testing.T) {
	evalPhase4AUnderZeal(t, 1, `
		const base = {};
		let stored = "";
		Object.defineProperty(base, "prop", {
			get() { return "got:" + stored; },
			set(v) { stored = String(v); },
			configurable: true,
		});
		const mid = new Proxy(Object.create(base), {
			getOwnPropertyDescriptor(t, k) {
				const junk = ["a", "b", "c"].map(s => s + "!").join("-");
				void junk;
				return Reflect.getOwnPropertyDescriptor(t, k);
			},
			getPrototypeOf(t) {
				const junk = { s: "alloc" + Math.floor(1.5) };
				void junk;
				return Reflect.getPrototypeOf(t);
			},
		});
		const leaf = Object.create(mid);
		const keyObj = { toString() { const junk = [1, 2, 3].join(","); void junk; return "prop"; } };
		const getter = leaf.__lookupGetter__(keyObj);
		const setter = leaf.__lookupSetter__(keyObj);
		setter.call(leaf, "ok");
		JSON.stringify([typeof getter, typeof setter, getter.call(leaf)]);
	`, `["function","function","got:ok"]`)
}

func TestPhase4A_SEC36_IsPrototypeOfGCZeal(t *testing.T) {
	evalPhase4AUnderZeal(t, 1, `
		const root = { id: "root" };
		const mid = Object.create(root);
		const p1 = new Proxy(mid, {
			getPrototypeOf(t) {
				const junk = ["x", "y", "z"].map(s => s + "1").join(",");
				void junk;
				return Reflect.getPrototypeOf(t);
			}
		});
		const leaf = Object.create(p1);
		const p2 = new Proxy(leaf, {
			getPrototypeOf(t) {
				const junk = { arr: [1, 2, 3, 4] };
				void junk;
				return Reflect.getPrototypeOf(t);
			}
		});
		JSON.stringify([root.isPrototypeOf(p2), p1.isPrototypeOf(p2), leaf.isPrototypeOf(root)]);
	`, `[true,true,false]`)
}

func TestPhase4A_SEC37_SetPrototypeOfProxyCycleAndFuel(t *testing.T) {
	t.Run("OrdinaryCycleRejectedAndProxyStopConformsES262", func(t *testing.T) {
		evalPhase4AUnderZeal(t, 1, `
			// Ordinary prototype cycles are rejected per ES262 §10.1.2.1.
			const a = {};
			const b = Object.create(a);
			const ordCycle = Reflect.setPrototypeOf(a, b);
			let ordThrew = false;
			try { Object.setPrototypeOf(a, b); } catch (e) { ordThrew = e instanceof TypeError; }

			// ES262 §10.1.2.1 step 7.c.i: OrdinarySetPrototypeOf stops at a Proxy
			// without invoking its [[GetPrototypeOf]] trap.
			let trapCalls = 0;
			const o = {};
			const pCycle = new Proxy({}, { getPrototypeOf() { trapCalls++; return o; } });
			const rProxy = Reflect.setPrototypeOf(o, pCycle);
			const callsAfterSet = trapCalls;

			// Walking a cyclic Proxy prototype chain must still stay bounded (SEC-37).
			const inst = o instanceof Object;
			const isP = ({}).isPrototypeOf(o);
			for (const _k in o) {}
			const callsAfterWalk = trapCalls > 0;

			// Native functions and closures with materialized meta remain extensible for setPrototypeOf.
			function fn() {}
			void fn.name;
			const rFnNull = Reflect.setPrototypeOf(fn, null);
			const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
			class SubAsync extends AsyncFunction {}
			const subOk = Object.getPrototypeOf(SubAsync) === AsyncFunction;

			// Valid non-cyclic proxy prototype still works.
			const o2 = {};
			const validProxy = new Proxy({ k: 7 }, { getPrototypeOf(t) { return Reflect.getPrototypeOf(t); } });
			const rValid = Reflect.setPrototypeOf(o2, validProxy);
			JSON.stringify([ordCycle, ordThrew, rProxy, callsAfterSet, inst, isP, callsAfterWalk, rFnNull, subOk, rValid, o2.k]);
		`, `[false,true,true,0,false,false,true,true,true,true,7]`)
	})

	t.Run("FuelBoundedInfiniteProxyProtoChain", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 200
		v, err := vm.New(cfg)
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		_, err = v.Eval(`
			const o = {};
			const p = new Proxy({}, { getPrototypeOf() { return p; } });
			Reflect.setPrototypeOf(o, p);
			o instanceof Object;
		`, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err == nil {
			t.Fatalf("expected ErrOutOfFuel on tight fuel limit")
		}
		if !errors.Is(err, libcm.ErrOutOfFuel) {
			t.Fatalf("expected ErrOutOfFuel, got %v", err)
		}
	})
}

func TestPhase4A_GCZealFixedPaths(t *testing.T) {
	t.Run("ArrayFrom_MapSet_Descriptors_Zip_Subclasses_ForIn_Delete", func(t *testing.T) {
		evalPhase4AUnderZeal(t, 1, `
			// Array.from iterable + mapFn (non-LIFO pinVal regression)
			function* gen() { yield "a"; yield "b"; yield "c"; }
			const fromGen = Array.from(gen(), (x, i) => x.toUpperCase() + i);

			// Array.from TypedArray fast path
			const fromTA = Array.from(new Uint16Array([100, 200, 300]));

			// Map & Set
			const m = new Map([["k1", "v1"]]);
			m.set("k2", "v2");
			const s = new Set(["s1"]);
			s.add("s2");

			// Object.getOwnPropertyDescriptors
			const descs = Object.getOwnPropertyDescriptors({ x: "hello", y: 99 });

			// Subclass super() new.target preservation across initFrame GC
			class Base {
				constructor(v) { this.v = v; this.nt = new.target.name; }
			}
			class Derived extends Base {
				constructor(v) { super(v + "!"); }
			}
			const inst = new Derived("sub");

			// deletePropertyAtom on Proxy returning false
			const dp = new Proxy({ a: 1 }, {
				deleteProperty() { const tmp = [1, 2].join(","); void tmp; return false; }
			});
			let delErr = "";
			try { "use strict"; delete dp.a; } catch (e) { delErr = e.name; }

			// Iterator.zipKeyed
			const zk = Array.from(Iterator.zipKeyed({ a: [1, 2], b: ["x", "y"] }));

			JSON.stringify([
				fromGen,
				fromTA,
				m.get("k1") + ":" + m.get("k2"),
				s.size,
				descs.x.value,
				inst instanceof Derived,
				inst.nt,
				delErr,
				zk[1].a + ":" + zk[1].b,
			]);
		`, `[["A0","B1","C2"],[100,200,300],"v1:v2",2,"hello",true,"Derived","TypeError","2:y"]`)
	})

	t.Run("PromiseWithResolversAndFromAsyncAndCombinator", func(t *testing.T) {
		evalPhase4AAsyncUnderZeal(t, 1, `
			const { promise, resolve } = Promise.withResolvers();
			resolve("wr-ok");
			const wr = await promise;

			const fa = await Array.fromAsync([Promise.resolve("a"), "b"], async (x, i) => x + i);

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
			let combRes = "";
			try {
				const xs = await Promise.all([1, 2, 3]);
				combRes = nextCalls + ":" + xs.join(",");
			} catch (e) {
				combRes = "ERR:" + String(e);
			} finally {
				iterProto.next = origNext;
				Promise.resolve = origResolve;
			}
			if (!combRes.startsWith("3:")) {
				throw new Error("combinator failed: " + combRes);
			}
			return JSON.stringify([wr, fa, combRes]);
		`, `["wr-ok",["a0","b1"],"3:1,2,3"]`)
	})
}

func TestPhase4A_DiagnosticAndStringifyCheck(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	v.SetGCZeal(1)
	val, err := v.Eval(`(() => { const d = Object.create(null); d.message = "null-proto-msg"; return d; })()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	got := v.FormatDiagnostic(val)
	if !strings.Contains(got, "null-proto-msg") {
		t.Fatalf("FormatDiagnostic got %q, want null-proto-msg", got)
	}
}
