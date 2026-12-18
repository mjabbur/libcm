package vm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func runWave8AScript(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res)
}

func TestWave8A_MathAndNumberCoercion(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		const log = [];
		const makeArg = (name, val) => ({
			valueOf() { log.push(name); return val; }
		});

		const minRes = Math.min(NaN, makeArg("a", 1), makeArg("b", -Infinity), makeArg("c", 2));
		if (!Number.isNaN(minRes)) throw new Error("Math.min should return NaN");
		if (log.join(",") !== "a,b,c") throw new Error("Math.min did not coerce all args: " + log.join(","));

		log.length = 0;
		const maxRes = Math.max(Infinity, makeArg("x", 0), makeArg("y", NaN));
		if (!Number.isNaN(maxRes)) throw new Error("Math.max should return NaN");
		if (log.join(",") !== "x,y") throw new Error("Math.max did not coerce all args: " + log.join(","));

		// Throwing later valueOf must still execute even after NaN/Infinity.
		let threw = false;
		try {
			Math.min(-Infinity, { valueOf() { throw new RangeError("boom"); } });
		} catch (e) {
			threw = e instanceof RangeError;
		}
		if (!threw) throw new Error("Math.min must coerce args after -Infinity");

		// Preserve -0 vs +0.
		if (!Object.is(Math.min(0, -0), -0)) throw new Error("Math.min(0, -0) should be -0");
		if (!Object.is(Math.max(-0, 0), 0)) throw new Error("Math.max(-0, 0) should be +0");
		if (!Object.is(Math.round(-0.5), -0)) throw new Error("Math.round(-0.5) should be -0");
		if (!Object.is(Math.round(0.25), 0)) throw new Error("Math.round(0.25) should be +0");

		if (Number.parseInt !== parseInt) throw new Error("Number.parseInt identity mismatch");
		if (Number.parseFloat !== parseFloat) throw new Error("Number.parseFloat identity mismatch");
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_StringAndBigIntCoercion(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		// Primitive matchers (including BigInt) must not do GetMethod on primitive arg.
		if ("1a2".match(1n)[0] !== "1") throw new Error("match(1n) failed");
		if ("a1b".replace(1n, "X") !== "aXb") throw new Error("replace(1n) failed");
		if ("a1b1c".replaceAll(1n, "X") !== "aXbXc") throw new Error("replaceAll(1n) failed");
		if ("a1b".split(1n).join(",") !== "a,b") throw new Error("split(1n) failed");
		if ("a1b".search(1n) !== 1) throw new Error("search(1n) failed");
		if (Array.from("121".matchAll(1n)).length !== 2) throw new Error("matchAll(1n) failed");

		// String.prototype.concat & trim with BOM.
		if ("".concat("a", 1, true) !== "a1true") throw new Error("concat failed");
		if ("\uFEFF hi \uFEFF".trim() !== "hi") throw new Error("trim BOM failed");
		if ("\uFEFFhi".trimStart() !== "hi") throw new Error("trimStart BOM failed");
		if ("hi\uFEFF".trimEnd() !== "hi") throw new Error("trimEnd BOM failed");

		// startsWith/endsWith/includes reject RegExp.
		for (const m of ["startsWith", "endsWith", "includes"]) {
			let threw = false;
			try { "abc"[m](/a/); } catch (e) { threw = e instanceof TypeError; }
			if (!threw) throw new Error(m + " must reject RegExp");
		}
		if (String.fromCharCode(0x10041) !== "A") throw new Error("fromCharCode ToUint16 failed");
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_JSONRawAndAbruptGetters(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		// JSON.isRawJSON is non-constructor and enforces internal slot.
		let ctorThrew = false;
		try { new JSON.isRawJSON({}); } catch (e) { ctorThrew = e instanceof TypeError; }
		if (!ctorThrew) throw new Error("JSON.isRawJSON must not be a constructor");

		const raw = JSON.rawJSON("12345678901234567890");
		if (!JSON.isRawJSON(raw)) throw new Error("isRawJSON(raw) should be true");
		if (Object.getPrototypeOf(raw) !== null || !Object.isFrozen(raw)) {
			throw new Error("rawJSON must be null-proto frozen object");
		}
		if (JSON.isRawJSON({ rawJSON: "1" })) throw new Error("plain object is not rawJSON");
		if (JSON.stringify({ big: raw }) !== '{"big":12345678901234567890}') {
			throw new Error("stringify rawJSON failed");
		}

		// Abrupt getter on array element inside JSON.stringify.
		const arr = [1, 2];
		Object.defineProperty(arr, 1, { get() { throw new URIError("arr-getter"); } });
		let getterThrew = false;
		try { JSON.stringify(arr); } catch (e) { getterThrew = e instanceof URIError; }
		if (!getterThrew) throw new Error("JSON.stringify must propagate array getter error");

		// Integer key ordering in JSON.stringify.
		const mixed = { b: 1, "10": 2, a: 3, "2": 4 };
		if (JSON.stringify(mixed) !== '{"2":4,"10":2,"b":1,"a":3}') {
			throw new Error("JSON.stringify key ordering mismatch: " + JSON.stringify(mixed));
		}

		// JSON.parse reviver { source } context for primitive tokens only.
		const seen = [];
		JSON.parse('{"n":1.50,"o":{"k":"x"}}', function(k, v, ctx) {
			seen.push(k + ":" + (ctx && "source" in ctx ? ctx.source : "none"));
			return v;
		});
		if (seen.join("|") !== "n:1.50|k:\"x\"|o:none|:none") {
			throw new Error("JSON.parse context mismatch: " + seen.join("|"));
		}
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_IteratorPrototypeAndHelpers(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		const desc = Object.getOwnPropertyDescriptor(Iterator.prototype, "constructor");
		if (typeof desc.get !== "function" || typeof desc.set !== "function") {
			throw new Error("Iterator.prototype.constructor must be accessor");
		}
		if (Iterator.prototype.constructor !== Iterator) {
			throw new Error("Iterator.prototype.constructor getter mismatch");
		}
		const obj = Object.create(Iterator.prototype);
		obj.constructor = 42;
		if (!Object.prototype.hasOwnProperty.call(obj, "constructor") || obj.constructor !== 42) {
			throw new Error("setterThatIgnoresPrototypeProperties failed");
		}

		// Iterator.prototype.includes: skips without reading .value, closes on invalid skippedElements.
		let valueReads = 0;
		let closed = 0;
		const iter = {
			i: 0,
			next() {
				this.i++;
				if (this.i > 4) return { done: true };
				return {
					done: false,
					get value() { valueReads++; return this.i; }
				};
			},
			return() { closed++; return { done: true }; }
		};
		// Manually wrap via Iterator.from to get prototype method.
		const it = Iterator.from(iter);
		if (!it.includes(undefined, 999)) {
			// Skip all 4 elements -> returns false without reading value.
		}
		if (valueReads !== 0) throw new Error("includes skipped elements read .value");

		let badSkipThrew = false;
		const badIter = {
			next() { return { done: false, value: 1 }; },
			return() { closed++; return { done: true }; }
		};
		try {
			Iterator.prototype.includes.call(badIter, 1, -1);
		} catch (e) {
			badSkipThrew = e instanceof RangeError;
		}
		if (!badSkipThrew || closed !== 1) throw new Error("includes must validate skippedElements and close");

		// Re-entrancy check on iterator helper.
		let reentrantThrew = false;
		let helper;
		const src = Iterator.from({
			next() { return { done: false, value: 1 }; }
		});
		helper = src.map((x) => {
			try { helper.next(); } catch (e) { reentrantThrew = e instanceof TypeError; }
			return x * 2;
		});
		if (helper.next().value !== 2 || !reentrantThrew) {
			throw new Error("iterator helper re-entrancy check failed");
		}

		// RangeError > MAX_SAFE_INTEGER closes underlying iterator in take/drop.
		let takeClosed = 0;
		const src2 = { next() { return { done: false, value: 1 }; }, return() { takeClosed++; return { done: true }; } };
		let takeThrew = false;
		try { Iterator.prototype.take.call(src2, 2 ** 53); } catch (e) { takeThrew = e instanceof RangeError; }
		if (!takeThrew || takeClosed !== 1) throw new Error("take > MAX_SAFE_INTEGER must close");

		// find() under allocation pressure (GC pinning check).
		const found = Iterator.from([1, 2, 3, 4, 5]).find((x) => {
			const tmp = new Array(200).fill(x);
			return tmp[0] === 4;
		});
		if (found !== 4) throw new Error("find mismatch: " + found);
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_PromiseConformanceAndFromAsync(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(`
		// Resolver function name & length.
		let resFn, rejFn;
		new Promise((res, rej) => { resFn = res; rejFn = rej; });
		if (resFn.name !== "" || resFn.length !== 1 || rejFn.name !== "" || rejFn.length !== 1) {
			throw new Error("resolver fn name/length mismatch");
		}

		// Promise.prototype.catch delegates to .then(undefined, onRejected).
		let thenArgs = null;
		Promise.prototype.catch.call({ then(a, b) { thenArgs = [a, b]; return "ok"; } }, () => 1);
		if (thenArgs[0] !== undefined || typeof thenArgs[1] !== "function") {
			throw new Error("Promise.prototype.catch delegation mismatch");
		}

		// Modified .then on Promise must still be observed during resolution.
		const inner = Promise.resolve(10);
		let customThenCalled = false;
		inner.then = function(onF) {
			customThenCalled = true;
			onF(99);
		};
		const p1 = Promise.resolve().then(() => inner);

		// Array.fromAsync must only get Symbol.iterator once.
		let symIterReads = 0;
		const iterable = {
			get [Symbol.iterator]() {
				symIterReads++;
				return function* () { yield 1; yield 2; };
			}
		};
		const p2 = Array.fromAsync(iterable);

		// Promise.withResolvers with custom constructor.
		const wr = Promise.withResolvers();
		wr.resolve(7);

		const [v1, v2, v3] = await Promise.all([p1, p2, wr.promise]);
		if (!customThenCalled || v1 !== 99) throw new Error("custom .then not called");
		if (symIterReads !== 1 || v2.join(",") !== "1,2") throw new Error("fromAsync double lookup");
		if (v3 !== 7) throw new Error("withResolvers mismatch");

		let finErr = null;
		try {
			await Promise.reject("boom").finally(() => "ignored");
		} catch (e) {
			finErr = e;
		}
		if (finErr !== "boom") throw new Error("finally changed rejection reason: " + finErr);
		return "ok";
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "promise_test.js"})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("async promise check failed: %s", v.ToString(res))
	}
}

func TestWave8A_CollectionsObjectArrayAndProxy(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		// Map/WeakMap getOrInsert & getOrInsertComputed (-0 normalization).
		const m = new Map();
		if (m.getOrInsert(-0, 11) !== 11 || !m.has(0)) throw new Error("Map getOrInsert failed");
		let computedCalls = 0;
		if (m.getOrInsertComputed(0, () => { computedCalls++; return 22; }) !== 11 || computedCalls !== 0) {
			throw new Error("Map getOrInsertComputed should not call when key exists");
		}
		if (m.getOrInsertComputed("k", (k) => k + "!") !== "k!") {
			throw new Error("Map getOrInsertComputed mismatch");
		}
		const wm = new WeakMap();
		const wk = {};
		if (wm.getOrInsertComputed(wk, () => 99) !== 99 || wm.getOrInsert(wk, 100) !== 99) {
			throw new Error("WeakMap getOrInsert mismatch");
		}

		// WeakMap constructor iterator close on throwing set method + TypeError on missing set.
		let wmNext = 0;
		let wmClosed = 0;
		const wmIter = {
			[Symbol.iterator]() { return this; },
			next() { wmNext++; return { done: false, value: [{}, 1] }; },
			return() { wmClosed++; return { done: true }; }
		};
		class BadWM extends WeakMap {}
		BadWM.prototype.set = null;
		let badWMThrew = false;
		try { new BadWM(wmIter); } catch (e) { badWMThrew = e instanceof TypeError; }
		if (!badWMThrew || wmNext !== 0 || wmClosed !== 0) {
			throw new Error("WeakMap ctor must throw TypeError before iterating when set non-callable");
		}
		BadWM.prototype.set = () => { throw new RangeError("set-err"); };
		let setThrew = false;
		try { new BadWM(wmIter); } catch (e) { setThrew = e instanceof RangeError; }
		if (!setThrew || wmClosed !== 1) throw new Error("WeakMap ctor must close iter when set throws");

		// Object.prototype.valueOf, Object.hasOwn, Object.fromEntries, Object.assign, Object.isFrozen on Proxy.
		let voThrew = false;
		try { Object.prototype.valueOf.call(null); } catch (e) { voThrew = e instanceof TypeError; }
		if (!voThrew || !(Object.prototype.valueOf.call("a") instanceof String)) {
			throw new Error("Object.prototype.valueOf mismatch");
		}
		const sym = Symbol("s");
		const hasObj = { [sym]: 1 };
		if (!Object.hasOwn(hasObj, { toString() { return sym; } })) {
			throw new Error("Object.hasOwn ToPropertyKey mismatch");
		}
		let feClosed = 0;
		try {
			Object.fromEntries({
				[Symbol.iterator]() { return this; },
				next() { return { done: false, value: "not-obj" }; },
				return() { feClosed++; return { done: true }; }
			});
		} catch (e) {}
		if (feClosed !== 1) throw new Error("Object.fromEntries must close iter on non-object entry");
		if (Object.assign({}, "ab")[1] !== "b") throw new Error("Object.assign string source failed");

		// Proxy invariants & revocable metadata.
		const rev = Proxy.revocable({}, {});
		if (rev.revoke.name !== "" || rev.revoke.length !== 0) {
			throw new Error("Proxy.revocable revoke metadata mismatch");
		}
		const tObj = Object.preventExtensions({ a: 1 });
		const pObj = new Proxy(tObj, { ownKeys() { return ["a", "extra"]; } });
		let okThrew = false;
		try { Object.keys(pObj); } catch (e) { okThrew = e instanceof TypeError; }
		if (!okThrew) throw new Error("Proxy ownKeys extra key on non-extensible target must throw");

		// Array.prototype primitive receiver boxing & toLocaleString 0 args & Array.from close.
		let wasBoxed = false;
		Array.prototype.every.call("hi", function(v, i, o) { wasBoxed = o instanceof String; return true; });
		if (!wasBoxed || !([].sort.call("") instanceof String)) throw new Error("Array primitive receiver boxing failed");

		let elemArgsLen = -1;
		[{ toLocaleString(...a) { elemArgsLen = a.length; return "x"; } }].toLocaleString("en");
		if (elemArgsLen !== 0) throw new Error("toLocaleString must invoke elements with 0 args");

		let fromClosed = 0;
		try {
			Array.from({
				[Symbol.iterator]() { return this; },
				next() { return { done: false, value: 1 }; },
				return() { fromClosed++; return { done: true }; }
			}, () => { throw new Error("map boom"); });
		} catch (e) {}
		if (fromClosed !== 1) throw new Error("Array.from must close iterator on mapfn throw");

		// ArrayBuffer.sliceToImmutable & TypedArray.prototype.join.
		const ab = new ArrayBuffer(4);
		new Uint8Array(ab).set([10, 20, 30, 40]);
		const imm = ab.sliceToImmutable(1, 3);
		if (!imm.immutable || imm.byteLength !== 2 || new Uint8Array(imm)[1] !== 30) {
			throw new Error("sliceToImmutable mismatch");
		}
		const ta = new Uint8Array([1, 2, 3]);
		let sepCalls = 0;
		const j = ta.join({ toString() { sepCalls++; return "-"; } });
		if (sepCalls !== 1 || j !== "1-2-3") throw new Error("TypedArray.prototype.join failed");

		// Reflect.has ToPropertyKey order.
		let rkThrew = false;
		try { Reflect.has({}, { toString() { throw new RangeError("k"); } }); } catch (e) { rkThrew = e instanceof RangeError; }
		if (!rkThrew) throw new Error("Reflect.has ToPropertyKey order failed");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_Regression_ProxyHasAndDeleteInvariants(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		"use strict";

		// 1. Proxy [[HasProperty]] invariant (ES262 §10.5.7):
		// Trap returning truthy for non-configurable or non-extensible target MUST NOT throw.
		const nonCfgTarget = {};
		Object.defineProperty(nonCfgTarget, "nc", { value: 1, configurable: false });
		const pTrue = new Proxy(nonCfgTarget, { has() { return true; } });
		if (!("nc" in pTrue) || !Reflect.has(pTrue, "nc")) {
			throw new Error("has trap returning true for non-configurable prop must return true");
		}
		const nonExtTarget = Object.preventExtensions({ c: 1 });
		const pTrueNonExt = new Proxy(nonExtTarget, { has() { return true; } });
		if (!("c" in pTrueNonExt) || !Reflect.has(pTrueNonExt, "c")) {
			throw new Error("has trap returning true for non-extensible target prop must return true");
		}

		// Trap returning falsy for non-configurable own property MUST throw TypeError ('has' on proxy).
		const pFalseNC = new Proxy(nonCfgTarget, { has() { return false; } });
		let errNC = null;
		try { "nc" in pFalseNC; } catch (e) { errNC = e; }
		if (!(errNC instanceof TypeError) || !errNC.message.includes("'has' on proxy")) {
			throw new Error("expected TypeError ('has' on proxy) for non-configurable prop, got: " + errNC);
		}

		// Trap returning falsy for own property on non-extensible target MUST throw TypeError ('has' on proxy).
		const pFalseNE = new Proxy(nonExtTarget, { has() { return false; } });
		let errNE = null;
		try { Reflect.has(pFalseNE, "c"); } catch (e) { errNE = e; }
		if (!(errNE instanceof TypeError) || !errNE.message.includes("'has' on proxy")) {
			throw new Error("expected TypeError ('has' on proxy) for non-extensible target, got: " + errNE);
		}

		// Trap returning falsy for absent property on non-extensible target or configurable prop on extensible target -> false.
		if ("missing" in pFalseNE) throw new Error("absent prop on non-extensible target should return false");
		const extTarget = { a: 1 };
		const pFalseExt = new Proxy(extTarget, { has() { return false; } });
		if ("a" in pFalseExt) throw new Error("configurable prop on extensible target should return false");

		// 2. Proxy [[Delete]] invariant remains intact.
		const pDel = new Proxy(nonCfgTarget, { deleteProperty() { return true; } });
		let errDel = null;
		try { Reflect.deleteProperty(pDel, "nc"); } catch (e) { errDel = e; }
		if (!(errDel instanceof TypeError) || !errDel.message.includes("'deleteProperty' on proxy")) {
			throw new Error("expected TypeError ('deleteProperty' on proxy), got: " + errDel);
		}
		const pDelFalse = new Proxy(nonCfgTarget, { deleteProperty() { return false; } });
		if (Reflect.deleteProperty(pDelFalse, "nc") !== false) {
			throw new Error("deleteProperty returning false must return false");
		}
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_Regression_ProxyOwnKeysAndDefinePropertiesUnderGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 128 * 1024
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `(() => {
		// 1. Proxy ownKeys under heavy GC during getOwnPropertyDescriptor invariant checks.
		const syms = [];
		const target = {};
		const expectedKeys = [];
		for (let i = 0; i < 20; i++) {
			const k = "k" + i;
			expectedKeys.push(k);
			if (i % 2 === 0) {
				Object.defineProperty(target, k, { value: i, configurable: false, enumerable: true });
			} else {
				target[k] = i;
			}
		}
		for (let i = 0; i < 6; i++) {
			const s = Symbol("s" + i);
			syms.push(s);
			expectedKeys.push(s);
			Object.defineProperty(target, s, { value: i, configurable: i % 2 === 1, enumerable: true });
		}
		Object.preventExtensions(target);

		// Nested proxy target whose getOwnPropertyDescriptor allocates garbage to trigger GC compaction.
		const gcTarget = new Proxy(target, {
			getOwnPropertyDescriptor(t, prop) {
				let trash = { pad: [1, 2, 3, 4, 5], s: "gc-" + String(prop) };
				return Reflect.getOwnPropertyDescriptor(t, prop);
			}
		});
		const outerProxy = new Proxy(gcTarget, {
			ownKeys() {
				return expectedKeys.slice();
			}
		});
		for (let round = 0; round < 10; round++) {
			const got = Reflect.ownKeys(outerProxy);
			if (got.length !== expectedKeys.length) {
				throw new Error("ownKeys length mismatch: " + got.length);
			}
			for (let i = 0; i < expectedKeys.length; i++) {
				if (got[i] !== expectedKeys[i]) {
					throw new Error("ownKeys element mismatch at " + i);
				}
			}
		}

		// 2. Object.defineProperties under heavy GC during both key interning and descriptor collection.
		for (let round = 0; round < 12; round++) {
			const props = {};
			const symA = Symbol("a" + round);
			const symB = Symbol("b" + round);
			for (let i = 0; i < 16; i++) {
				const key = "prop_" + round + "_" + i;
				Object.defineProperty(props, key, {
					enumerable: true,
					configurable: true,
					get() {
						// Allocate garbage during getElem to force GC compaction while pending slice grows.
						const junk = new Array(40).fill("val-" + round + "-" + i);
						return { value: junk[0], enumerable: true, writable: true, configurable: true };
					}
				});
			}
			props[symA] = { value: "symA-" + round, enumerable: true };
			props[symB] = { value: "symB-" + round, enumerable: true };

			const dst = {};
			Object.defineProperties(dst, props);
			if (dst["prop_" + round + "_0"] !== "val-" + round + "-0" ||
				dst["prop_" + round + "_15"] !== "val-" + round + "-15" ||
				dst[symA] !== "symA-" + round ||
				dst[symB] !== "symB-" + round) {
				throw new Error("Object.defineProperties GC corruption at round " + round +
					" got0=" + dst["prop_" + round + "_0"] +
					" got15=" + dst["prop_" + round + "_15"] +
					" gotA=" + dst[symA] +
					" gotB=" + dst[symB]);
			}
		}
		return "ok";
	})()`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("unexpected result: %q", v.ToString(res))
	}
	if v.Arena().GCCount() == 0 {
		t.Fatalf("expected GC cycles under tight MemoryLimitBytes, got GCCount=0")
	}
}

func TestWave8A_Regression_ArrayIntegrityLevels(t *testing.T) {
	got := runWave8AScript(t, `(() => {
		"use strict";

		// 1. Empty array: preventExtensions alone seals, making length non-writable freezes.
		const emptyManual = [];
		Object.preventExtensions(emptyManual);
		if (!Object.isSealed(emptyManual) || Object.isFrozen(emptyManual)) {
			throw new Error("preventExtensions([]) must be sealed but not frozen");
		}
		Object.defineProperty(emptyManual, "length", { writable: false });
		if (!Object.isSealed(emptyManual) || !Object.isFrozen(emptyManual)) {
			throw new Error("emptyManual with non-writable length must be frozen");
		}

		// Object.seal([]) vs Object.freeze([]).
		const emptySealed = Object.seal([]);
		if (!Object.isSealed(emptySealed) || Object.isFrozen(emptySealed)) {
			throw new Error("Object.seal([]) must be sealed but not frozen");
		}
		if (Object.getOwnPropertyDescriptor(emptySealed, "length").writable !== true) {
			throw new Error("Object.seal([]) must keep length writable");
		}
		const emptyFrozen = Object.freeze([]);
		if (!Object.isSealed(emptyFrozen) || !Object.isFrozen(emptyFrozen)) {
			throw new Error("Object.freeze([]) must be sealed and frozen");
		}

		// 2. Dense non-empty array: manual seal and manual freeze.
		const dense = [10, 20];
		Object.preventExtensions(dense);
		if (Object.isSealed(dense) || Object.isFrozen(dense)) {
			throw new Error("non-extensible dense array with configurable elements must not be sealed/frozen");
		}
		Object.defineProperty(dense, "0", { configurable: false });
		Object.defineProperty(dense, "1", { configurable: false });
		if (!Object.isSealed(dense) || Object.isFrozen(dense)) {
			throw new Error("manually sealed dense array must be sealed but not frozen");
		}
		Object.defineProperty(dense, "length", { writable: false });
		if (!Object.isSealed(dense) || Object.isFrozen(dense)) {
			throw new Error("array with writable elements and non-writable length must not be frozen");
		}
		Object.defineProperty(dense, "0", { writable: false });
		Object.defineProperty(dense, "1", { writable: false });
		if (!Object.isSealed(dense) || !Object.isFrozen(dense)) {
			throw new Error("manually frozen dense array must be sealed and frozen");
		}

		// Object.seal([10, 20]) and Object.freeze([10, 20]).
		const denseSealed = Object.seal([10, 20]);
		if (!Object.isSealed(denseSealed) || Object.isFrozen(denseSealed)) {
			throw new Error("Object.seal([10, 20]) must be sealed and not frozen");
		}
		denseSealed[0] = 99;
		if (denseSealed[0] !== 99) throw new Error("sealed array element must remain writable");
		let delThrew = false;
		try { delete denseSealed[0]; } catch (e) { delThrew = e instanceof TypeError; }
		if (!delThrew) throw new Error("deleting element of sealed array must throw in strict mode");

		const denseFrozen = Object.freeze([10, 20]);
		if (!Object.isSealed(denseFrozen) || !Object.isFrozen(denseFrozen)) {
			throw new Error("Object.freeze([10, 20]) must be sealed and frozen");
		}

		// 3. Sparse / holey arrays.
		const holey = [];
		holey.length = 3;
		Object.preventExtensions(holey);
		if (!Object.isSealed(holey) || Object.isFrozen(holey)) {
			throw new Error("non-extensible holey array must be sealed and not frozen");
		}
		Object.defineProperty(holey, "length", { writable: false });
		if (!Object.isFrozen(holey)) {
			throw new Error("holey array with non-writable length must be frozen");
		}

		const sparse = [1, , 3];
		Object.defineProperty(sparse, "0", { writable: false, configurable: false });
		Object.defineProperty(sparse, "2", { writable: false, configurable: false });
		Object.defineProperty(sparse, "length", { writable: false });
		Object.preventExtensions(sparse);
		if (!Object.isSealed(sparse) || !Object.isFrozen(sparse)) {
			throw new Error("manually frozen sparse array must be sealed and frozen");
		}

		// 4. Array with accessor property + Object.freeze.
		const accArr = [1];
		Object.defineProperty(accArr, "1", { get() { return 2; }, enumerable: true, configurable: true });
		Object.freeze(accArr);
		if (!Object.isSealed(accArr) || !Object.isFrozen(accArr)) {
			throw new Error("frozen array with accessor must be sealed and frozen");
		}
		if (Object.getOwnPropertyDescriptor(accArr, "0").writable !== false) {
			throw new Error("frozen array dense elem must become non-writable even with accessor");
		}
		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("unexpected result: %q", got)
	}
}

func TestWave8A_Regression_FatalOutOfFuelSkipsIterClose(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "WeakMap_ctor",
			src: `
				var closed = 0;
				class CustomWM extends WeakMap {}
				CustomWM.prototype.set = function() { while (true) {} };
				new CustomWM({
					[Symbol.iterator]() { return this; },
					next() { return { done: false, value: [{}, 1] }; },
					return() { closed++; return { done: true }; }
				});
			`,
		},
		{
			name: "WeakSet_ctor",
			src: `
				var closed = 0;
				class CustomWS extends WeakSet {}
				CustomWS.prototype.add = function() { while (true) {} };
				new CustomWS({
					[Symbol.iterator]() { return this; },
					next() { return { done: false, value: {} }; },
					return() { closed++; return { done: true }; }
				});
			`,
		},
		{
			name: "Map_ctor",
			src: `
				var closed = 0;
				class CustomMap extends Map {}
				CustomMap.prototype.set = function() { while (true) {} };
				new CustomMap({
					[Symbol.iterator]() { return this; },
					next() { return { done: false, value: ["k", 1] }; },
					return() { closed++; return { done: true }; }
				});
			`,
		},
		{
			name: "Set_ctor",
			src: `
				var closed = 0;
				class CustomSet extends Set {}
				CustomSet.prototype.add = function() { while (true) {} };
				new CustomSet({
					[Symbol.iterator]() { return this; },
					next() { return { done: false, value: 1 }; },
					return() { closed++; return { done: true }; }
				});
			`,
		},
		{
			name: "Array_from_mapFn",
			src: `
				var closed = 0;
				Array.from({
					[Symbol.iterator]() { return this; },
					next() { return { done: false, value: 1 }; },
					return() { closed++; return { done: true }; }
				}, function() { while (true) {} });
			`,
		},
		{
			name: "Object_fromEntries_getter",
			src: `
				var closed = 0;
				Object.fromEntries({
					[Symbol.iterator]() { return this; },
					next() {
						return {
							done: false,
							value: { get 0() { while (true) {} } }
						};
					},
					return() { closed++; return { done: true }; }
				});
			`,
		},
		{
			name: "Iterator_take_coercion",
			src: `
				var closed = 0;
				const it = {
					next() { return { done: false, value: 1 }; },
					return() { closed++; return { done: true }; }
				};
				Iterator.prototype.take.call(it, { valueOf() { while (true) {} } });
			`,
		},
		{
			name: "Iterator_forEach_callback",
			src: `
				var closed = 0;
				const it = {
					next() { return { done: false, value: 1 }; },
					return() { closed++; return { done: true }; }
				};
				Iterator.prototype.forEach.call(it, function() { while (true) {} });
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := libcm.DefaultConfig()
			cfg.FuelLimit = 400
			v, err := vm.New(cfg)
			if err != nil {
				t.Fatalf("vm.New: %v", err)
			}
			st, _, runErr := v.RunAsync(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if st != vm.StatusOutOfFuel || !errors.Is(runErr, libcm.ErrOutOfFuel) {
				t.Fatalf("expected StatusOutOfFuel/ErrOutOfFuel, got status=%v err=%v", st, runErr)
			}
			// Even if fuel is restored to inspect `closed`, .return() must NOT have been called.
			v.ResetFuel(10_000)
			closedVal, evalErr := v.Eval("closed", compiler.CompileOptions{Mode: compiler.ModeScript})
			if evalErr != nil {
				t.Fatalf("reading closed failed: %v", evalErr)
			}
			if got := strings.TrimSpace(v.ToString(closedVal)); got != "0" {
				t.Fatalf("%s: .return() was called on ErrOutOfFuel (closed=%s, want 0)", tc.name, got)
			}
		})
	}
}
