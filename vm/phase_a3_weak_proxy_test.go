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

func newA3VM(t *testing.T, cfg libcm.Config) *vm.VM {
	t.Helper()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("gc", func(v *vm.VM, _ []value.Value) (value.Value, error) {
		v.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc gc: %v", err)
	}
	if err := v.RegisterHostFunc("flushFinalizers", func(v *vm.VM, _ []value.Value) (value.Value, error) {
		if err := v.DrainFinalizers(); err != nil {
			return value.Undefined(), err
		}
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc flushFinalizers: %v", err)
	}
	return v
}

func evalA3String(t *testing.T, v *vm.VM, src string) string {
	t.Helper()
	res, err := v.Eval(src, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if !res.IsString() {
		t.Fatalf("expected string result, got tag=%d val=%v", res.Tag(), res)
	}
	return v.Arena().ReadString(res.RefOffset())
}

func TestPhaseA3WeakMapEphemeronAndCycleCollection(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	got := evalA3String(t, v, `(() => {
		// Basic operations + iterable constructor + growth beyond cap 4
		const kA = { id: "A" };
		const kB = { id: "B" };
		const sym = Symbol("weak-key");
		const wm = new WeakMap([[kA, 10], [kB, 20]]);
		if (wm.get(kA) !== 10 || wm.get(kB) !== 20) throw new Error("ctor init");
		if (!wm.has(kA) || wm.has({})) throw new Error("has");
		wm.set(sym, "sym-val");
		if (wm.get(sym) !== "sym-val") throw new Error("symbol key");
		if (!wm.delete(kB) || wm.has(kB) || wm.delete(kB)) throw new Error("delete");

		// Growth beyond initial capacity 4
		const keys = [];
		for (let i = 0; i < 12; i++) {
			const o = { i };
			keys.push(o);
			wm.set(o, i * 10);
		}
		for (let i = 0; i < 12; i++) {
			if (wm.get(keys[i]) !== i * 10) throw new Error("grow mismatch at " + i);
		}

		// Invalid keys: primitives & registered symbols throw on set, return false/undefined on has/get/delete
		const badKeys = [null, undefined, 42, "str", true, 1n, Symbol.for("registered")];
		for (const bk of badKeys) {
			let threw = false;
			try { wm.set(bk, 1); } catch (e) { threw = e instanceof TypeError; }
			if (!threw) throw new Error("expected TypeError for bad key");
			if (wm.get(bk) !== undefined || wm.has(bk) !== false || wm.delete(bk) !== false) {
				throw new Error("bad key lookup should be undefined/false");
			}
		}

		// Calling without new throws TypeError
		let noNewThrew = false;
		try { WeakMap(); } catch (e) { noNewThrew = e instanceof TypeError; }
		if (!noNewThrew) throw new Error("WeakMap() without new must throw");

		// Ephemeron chain: k1 -> { next: k2 }, k2 -> { next: k3 }, k3 -> "leaf"
		// Only k1 is strongly rooted!
		const rootKey = { name: "root" };
		(() => {
			const k2 = { name: "mid" };
			const k3 = { name: "leaf-key" };
			wm.set(rootKey, { next: k2 });
			wm.set(k2, { next: k3 });
			wm.set(k3, { payload: "ephemeron-ok" });
		})();
		gc();
		const v1 = wm.get(rootKey);
		if (!v1 || !v1.next) throw new Error("ephemeron k1->k2 lost");
		const v2 = wm.get(v1.next);
		if (!v2 || !v2.next) throw new Error("ephemeron k2->k3 lost");
		const v3 = wm.get(v2.next);
		if (!v3 || v3.payload !== "ephemeron-ok") throw new Error("ephemeron k3->payload lost");

		// Unreachable ephemeron cycle MUST be collected by GC!
		let wrC1, wrC2;
		(() => {
			const c1 = { name: "cycle1" };
			const c2 = { name: "cycle2" };
			wm.set(c1, c2);
			wm.set(c2, c1);
			wrC1 = new WeakRef(c1);
			wrC2 = new WeakRef(c2);
		})();
		gc();
		if (wrC1.deref() !== undefined || wrC2.deref() !== undefined) {
			throw new Error("unreachable ephemeron cycle was NOT collected!");
		}
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA3WeakSetWeakRefFinalizationRegistry(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	got := evalA3String(t, v, `(() => {
		// WeakSet
		const a = { a: 1 };
		const s = Symbol("ws");
		const ws = new WeakSet([a, s]);
		if (!ws.has(a) || !ws.has(s) || ws.has({})) throw new Error("WeakSet has");
		ws.delete(a);
		if (ws.has(a)) throw new Error("WeakSet delete");

		let wrDead;
		(() => {
			const tmp = { dead: true };
			ws.add(tmp);
			wrDead = new WeakRef(tmp);
		})();
		gc();
		if (wrDead.deref() !== undefined) throw new Error("WeakSet retained dead entry");

		// Bad WeakSet keys
		for (const bad of [null, 123, "x", Symbol.for("reg-ws")]) {
			let threw = false;
			try { ws.add(bad); } catch (e) { threw = e instanceof TypeError; }
			if (!threw) throw new Error("WeakSet bad key must throw TypeError");
		}

		// WeakRef with live target survives GC and relocates properly
		const live = { answer: 42 };
		const wrLive = new WeakRef(live);
		// Allocate garbage before live to force compaction movement
		for (let i = 0; i < 50; i++) { ({ g: i, s: "garbage-" + i }); }
		gc();
		if (wrLive.deref() !== live || wrLive.deref().answer !== 42) {
			throw new Error("WeakRef live target corrupted after GC");
		}

		// FinalizationRegistry: fires on collected target, respects unregister(token)
		const finalized = [];
		const reg = new FinalizationRegistry((held) => {
			finalized.push(held);
		});
		const kept = { kept: true };
		const tok = {};
		reg.register(kept, "should-not-fire-live");

		(() => {
			const victim1 = { v: 1 };
			const victim2 = { v: 2 };
			reg.register(victim1, "victim-1");
			reg.register(victim2, "victim-2-unregistered", tok);
			if (!reg.unregister(tok)) throw new Error("unregister should return true");
			if (reg.unregister(tok)) throw new Error("second unregister should return false");
		})();

		// target === heldValue must throw TypeError
		let sameThrew = false;
		try { reg.register(kept, kept); } catch (e) { sameThrew = e instanceof TypeError; }
		if (!sameThrew) throw new Error("register(target, target) must throw TypeError");

		gc();
		flushFinalizers();
		if (finalized.length !== 1 || finalized[0] !== "victim-1") {
			throw new Error("unexpected finalized list: " + JSON.stringify(finalized));
		}
		if (kept.kept !== true) throw new Error("kept object lost");
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA3ProxyAll13TrapsAndReflect(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	got := evalA3String(t, v, `(() => {
		const log = [];
		const sym = Symbol("s");
		const target = { a: 1, b: 2, [sym]: 99 };
		const handler = {
			get(t, prop, recv) {
				log.push("get:" + String(prop));
				return Reflect.get(t, prop, recv);
			},
			set(t, prop, val, recv) {
				log.push("set:" + String(prop));
				return Reflect.set(t, prop, val, recv);
			},
			has(t, prop) {
				log.push("has:" + String(prop));
				return Reflect.has(t, prop);
			},
			deleteProperty(t, prop) {
				log.push("delete:" + String(prop));
				return Reflect.deleteProperty(t, prop);
			},
			ownKeys(t) {
				log.push("ownKeys");
				return Reflect.ownKeys(t);
			},
			getOwnPropertyDescriptor(t, prop) {
				log.push("gopd:" + String(prop));
				return Reflect.getOwnPropertyDescriptor(t, prop);
			},
			defineProperty(t, prop, desc) {
				log.push("define:" + String(prop));
				return Reflect.defineProperty(t, prop, desc);
			},
			getPrototypeOf(t) {
				log.push("getProto");
				return Reflect.getPrototypeOf(t);
			},
			setPrototypeOf(t, p) {
				log.push("setProto");
				return Reflect.setPrototypeOf(t, p);
			},
			isExtensible(t) {
				log.push("isExt");
				return Reflect.isExtensible(t);
			},
			preventExtensions(t) {
				log.push("preventExt");
				return Reflect.preventExtensions(t);
			},
		};

		const p = new Proxy(target, handler);
		if (p.a !== 1 || p[sym] !== 99) throw new Error("get trap");
		p.c = 3;
		if (target.c !== 3) throw new Error("set trap");
		if (!("a" in p) || ("missing" in p)) throw new Error("has trap");
		if (!delete p.b || ("b" in target)) throw new Error("deleteProperty trap");

		const keys = Object.keys(p);
		if (keys.join(",") !== "a,c") throw new Error("Object.keys: " + keys.join(","));
		const syms = Object.getOwnPropertySymbols(p);
		if (syms.length !== 1 || syms[0] !== sym) throw new Error("getOwnPropertySymbols");

		const forInKeys = [];
		for (const k in p) forInKeys.push(k);
		if (forInKeys.join(",") !== "a,c") throw new Error("for..in: " + forInKeys.join(","));

		const d = Object.getOwnPropertyDescriptor(p, "a");
		if (!d || d.value !== 1 || d.enumerable !== true) throw new Error("getOwnPropertyDescriptor");

		Object.defineProperty(p, "d", { value: 4, enumerable: true, configurable: true, writable: true });
		if (target.d !== 4) throw new Error("defineProperty");

		const proto = { inherited: 77 };
		Object.setPrototypeOf(p, proto);
		if (Object.getPrototypeOf(p) !== proto) throw new Error("get/setPrototypeOf");
		if (p.inherited !== 77) throw new Error("inherited via proxy");

		if (!Object.isExtensible(p)) throw new Error("isExtensible true");
		Object.preventExtensions(p);
		if (Object.isExtensible(p)) throw new Error("isExtensible false after preventExtensions");

		// apply & construct traps on function target
		function Greeter(name) {
			this.name = name;
		}
		const fnProxy = new Proxy(Greeter, {
			apply(t, thisArg, argList) {
				log.push("apply");
				return "hello:" + argList[0];
			},
			construct(t, argList, newTarget) {
				log.push("construct");
				const inst = Reflect.construct(t, argList, newTarget);
				inst.viaProxy = true;
				return inst;
			},
		});
		if (typeof fnProxy !== "function") throw new Error("typeof fnProxy must be function");
		if (fnProxy("world") !== "hello:world") throw new Error("apply trap");
		const g = new fnProxy("jabbur");
		if (g.name !== "jabbur" || g.viaProxy !== true) throw new Error("construct trap");

		// Verify all 13 trap kinds fired
		const expected = ["get:a", "set:c", "has:a", "delete:b", "ownKeys", "gopd:a", "define:d", "setProto", "getProto", "isExt", "preventExt", "apply", "construct"];
		for (const e of expected) {
			if (!log.includes(e)) throw new Error("missing trap log: " + e + " in " + log.join(","));
		}

		// Reflect extensible per ES262 & non-constructible
		if (!Object.isExtensible(Reflect) || Object.isFrozen(Reflect)) throw new Error("Reflect must be extensible per ES262");
		let refNewThrew = false;
		try { new Reflect(); } catch (e) { refNewThrew = e instanceof TypeError; }
		if (!refNewThrew) throw new Error("new Reflect() must throw");

		// Reflect.apply & Reflect.construct directly
		function add(x, y) { return x + y + (this ? this.bias : 0); }
		if (Reflect.apply(add, { bias: 10 }, [3, 4]) !== 17) throw new Error("Reflect.apply");
		const g2 = Reflect.construct(Greeter, ["octo"]);
		if (g2.name !== "octo") throw new Error("Reflect.construct");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA3ProxyRevocableNestedAndGCStress(t *testing.T) {
	v := newA3VM(t, libcm.DefaultConfig())
	got := evalA3String(t, v, `(() => {
		// Proxy.revocable
		const target = { x: 10 };
		const { proxy, revoke } = Proxy.revocable(target, {
			get(t, k) { return t[k] * 2; },
		});
		if (proxy.x !== 20) throw new Error("before revoke");
		revoke();
		revoke(); // idempotent

		const ops = [
			() => proxy.x,
			() => { proxy.x = 1; },
			() => ("x" in proxy),
			() => delete proxy.x,
			() => Object.keys(proxy),
			() => Object.getOwnPropertyDescriptor(proxy, "x"),
			() => Object.defineProperty(proxy, "y", { value: 1 }),
			() => Object.getPrototypeOf(proxy),
			() => Object.setPrototypeOf(proxy, null),
			() => Object.isExtensible(proxy),
			() => Object.preventExtensions(proxy),
		];
		for (let i = 0; i < ops.length; i++) {
			let threw = false;
			try { ops[i](); } catch (e) {
				threw = e instanceof TypeError && String(e.message).includes("revoked");
			}
			if (!threw) throw new Error("revoked op " + i + " did not throw TypeError");
		}

		// Nested proxies + null/undefined trap fallthrough
		const inner = new Proxy({ n: 5 }, {
			get: undefined,
			set: null,
		});
		const outer = new Proxy(inner, {
			get(t, k, r) { return Reflect.get(t, k, r) + 1; },
		});
		if (outer.n !== 6) throw new Error("nested proxy get");
		outer.n = 20;
		if (outer.n !== 21) throw new Error("nested proxy set fallthrough");

		// Non-callable trap throws TypeError
		const badTrapProxy = new Proxy({}, { get: 123 });
		let badTrapThrew = false;
		try { badTrapProxy.a; } catch (e) { badTrapThrew = e instanceof TypeError; }
		if (!badTrapThrew) throw new Error("non-callable trap must throw TypeError");

		// Proxy without new throws TypeError
		let noNewThrew = false;
		try { Proxy({}, {}); } catch (e) { noNewThrew = e instanceof TypeError; }
		if (!noNewThrew) throw new Error("Proxy() without new must throw");

		// GC-stress inside every proxy trap (allocating garbage + forcing compaction mid-trap!)
		function churn() {
			for (let i = 0; i < 30; i++) { ({ pad: "stress-" + i, arr: [i, i + 1] }); }
			gc();
		}
		const stressTarget = { v: 100 };
		const stressProxy = new Proxy(stressTarget, {
			get(t, k, r) { churn(); return Reflect.get(t, k, r); },
			set(t, k, val, r) { churn(); return Reflect.set(t, k, val, r); },
			has(t, k) { churn(); return Reflect.has(t, k); },
			deleteProperty(t, k) { churn(); return Reflect.deleteProperty(t, k); },
			ownKeys(t) { churn(); return Reflect.ownKeys(t); },
			getOwnPropertyDescriptor(t, k) { churn(); return Reflect.getOwnPropertyDescriptor(t, k); },
		});
		for (let i = 0; i < 10; i++) {
			stressProxy["k" + i] = i;
			if (!("k" + i in stressProxy)) throw new Error("stress has " + i);
			if (stressProxy["k" + i] !== i) throw new Error("stress get " + i);
			if (Object.keys(stressProxy).length < 2) throw new Error("stress keys");
			delete stressProxy["k" + i];
		}
		if (stressProxy.v !== 100) throw new Error("stress final get");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPhaseA3ProxyInfiniteRecursionProtected(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MaxCallDepth = 32
	v := newA3VM(t, cfg)
	_, err := v.Eval(`(() => {
		const p = new Proxy({}, {
			get(t, k, r) { return r[k]; }
		});
		return p.boom;
	})()`, compiler.CompileOptions{})
	if err == nil {
		t.Fatalf("expected RangeError or OutOfFuel on infinite proxy recursion")
	}
	if !errors.Is(err, libcm.ErrRuntime) && !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("unexpected error type: %v", err)
	}
	if errors.Is(err, libcm.ErrRuntime) && !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("expected RangeError, got: %v", err)
	}
}

func TestPhaseA3BaseImageCloneWeakAndProxy(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	for i := 0; i < 2; i++ {
		v, err := vm.NewFromBase(img, libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("NewFromBase #%d: %v", i, err)
		}
		got := evalA3String(t, v, `(() => {
			const k = { x: 1 };
			const wm = new WeakMap([[k, 42]]);
			const ws = new WeakSet([k]);
			const wr = new WeakRef(k);
			const p = new Proxy({ a: 10 }, { get(t, prop) { return Reflect.get(t, prop) + 5; } });
			const { proxy, revoke } = Proxy.revocable({ b: 2 }, {});
			if (wm.get(k) !== 42 || !ws.has(k) || wr.deref() !== k || p.a !== 15 || proxy.b !== 2) {
				throw new Error("base image check failed");
			}
			revoke();
			return "cloned-ok";
		})()`)
		if got != "cloned-ok" {
			t.Fatalf("clone #%d got %q", i, got)
		}
	}
}
