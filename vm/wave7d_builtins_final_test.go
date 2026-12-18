package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func runWave7DScript(t *testing.T, v *vm.VM, src string) string {
	t.Helper()
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res)
}

func TestWave7D_IteratorPrototypeDropTakeAndDescriptor(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		const assertType = (fn, Ctor, label) => {
			let threw = false;
			try { fn(); } catch (e) { threw = e instanceof Ctor; }
			if (!threw) throw new Error(label + ": expected " + Ctor.name);
		};
		const assertSameErr = (fn, expected, label) => {
			let gotErr;
			try { fn(); } catch (e) { gotErr = e; }
			if (gotErr !== expected) throw new Error(label + ": unexpected error " + gotErr);
		};

		// 1. drop/take get-return-method-throws
		const boom = { tag: "return-getter-boom" };
		const mkThrowReturn = () => ({
			i: 0,
			next() { return { value: ++this.i, done: false }; },
			get return() { throw boom; },
		});

		assertSameErr(() => Iterator.prototype.drop.call(mkThrowReturn(), 1).return(), boom, "drop.return");
		assertSameErr(() => Iterator.prototype.take.call(mkThrowReturn(), 1).return(), boom, "take.return");
		assertSameErr(() => Iterator.prototype.take.call(mkThrowReturn(), 0).next(), boom, "take(0).next");

		const take1 = Iterator.prototype.take.call(mkThrowReturn(), 1);
		if (take1.next().value !== 1) throw new Error("take(1) first step");
		assertSameErr(() => take1.next(), boom, "take(1) second step closes");

		assertType(() => Iterator.prototype.take.call({
			next() { return { value: 1, done: false }; },
			return() { return 42; },
		}, 0).next(), TypeError, "take(0) non-object return()");

		assertType(() => Iterator.prototype.drop.call({
			next() { return { value: 1, done: false }; },
			return: {},
		}, 1).return(), TypeError, "drop.return non-callable return");

		// Abrupt limit validation closes iterator and preserves original error even if get return throws.
		let closedBadLim = 0;
		assertType(() => Iterator.prototype.take.call({
			next() { return { done: true }; },
			return() { closedBadLim++; return {}; },
		}, -1), RangeError, "take(-1) RangeError");
		if (closedBadLim !== 1) throw new Error("take(-1) should close iterator");
		assertType(() => Iterator.prototype.drop.call(mkThrowReturn(), -1), RangeError, "drop(-1) preserves RangeError");

		// some/every/find propagate return getter throw on early exit
		assertSameErr(() => Iterator.prototype.some.call(mkThrowReturn(), () => true), boom, "some early close");
		assertSameErr(() => Iterator.prototype.every.call(mkThrowReturn(), () => false), boom, "every early close");
		assertSameErr(() => Iterator.prototype.find.call(mkThrowReturn(), () => true), boom, "find early close");

		// 2. Iterator.prototype[Symbol.toStringTag] accessor descriptor
		const desc = Object.getOwnPropertyDescriptor(Iterator.prototype, Symbol.toStringTag);
		if (!desc || typeof desc.get !== "function" || typeof desc.set !== "function") {
			throw new Error("Iterator.prototype[Symbol.toStringTag] must be accessor");
		}
		if (desc.enumerable !== false || desc.configurable !== true || "value" in desc || "writable" in desc) {
			throw new Error("bad Symbol.toStringTag descriptor flags");
		}
		if (desc.get.length !== 0 || desc.set.length !== 1) {
			throw new Error("bad Symbol.toStringTag getter/setter length");
		}
		if (Iterator.prototype[Symbol.toStringTag] !== "Iterator") {
			throw new Error("bad Iterator.prototype[Symbol.toStringTag] value");
		}
		assertType(() => { Iterator.prototype[Symbol.toStringTag] = "X"; }, TypeError, "direct assign on Iterator.prototype");
		assertType(() => { desc.set.call(1, "X"); }, TypeError, "setter on primitive");

		class SubIter extends Iterator {}
		const sub = new SubIter();
		sub[Symbol.toStringTag] = "SubIter";
		if (sub[Symbol.toStringTag] !== "SubIter" || Object.prototype.toString.call(sub) !== "[object SubIter]") {
			throw new Error("subclass toStringTag shadow failed");
		}
		if (Iterator.prototype[Symbol.toStringTag] !== "Iterator") {
			throw new Error("Iterator.prototype tag mutated");
		}

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_IteratorChunksWindowsJoin(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		const assertThrows = (fn, Ctor, label) => {
			let threw = false;
			try { fn(); } catch (e) { threw = e instanceof Ctor; }
			if (!threw) throw new Error(label + ": expected " + Ctor.name);
		};

		// chunks
		if (Iterator.prototype.chunks.length !== 1) throw new Error("chunks length");
		const c1 = [1, 2, 3, 4, 5].values().chunks(2).toArray();
		if (JSON.stringify(c1) !== "[[1,2],[3,4],[5]]") throw new Error("c1: " + JSON.stringify(c1));
		if (JSON.stringify([].values().chunks(2).toArray()) !== "[]") throw new Error("empty chunks");
		if (JSON.stringify([1, 2].values().chunks(4294967295).toArray()) !== "[[1,2]]") throw new Error("max chunks");

		let closedChunk = 0;
		const mkClosable = () => ({
			next() { return { value: 1, done: false }; },
			return() { closedChunk++; return {}; },
		});
		assertThrows(() => Iterator.prototype.chunks.call(1, 2), TypeError, "chunks non-obj");
		assertThrows(() => Iterator.prototype.chunks.call(mkClosable(), 1.5), TypeError, "chunks 1.5");
		assertThrows(() => Iterator.prototype.chunks.call(mkClosable(), "2"), TypeError, "chunks str");
		assertThrows(() => Iterator.prototype.chunks.call(mkClosable(), 0), RangeError, "chunks 0");
		assertThrows(() => Iterator.prototype.chunks.call(mkClosable(), 4294967296), RangeError, "chunks >2^32-1");
		if (closedChunk !== 4) throw new Error("chunks invalid arg must close: " + closedChunk);

		// windows
		if (Iterator.prototype.windows.length !== 1) throw new Error("windows length");
		const w1 = [1, 2, 3, 4].values().windows(2).toArray();
		if (JSON.stringify(w1) !== "[[1,2],[2,3],[3,4]]") throw new Error("w1: " + JSON.stringify(w1));
		if (w1[0] === w1[1]) throw new Error("windows must yield fresh arrays");
		if (JSON.stringify([1].values().windows(3).toArray()) !== "[]") throw new Error("only-full default");
		if (JSON.stringify([1, 2].values().windows(3, "only-full").toArray()) !== "[]") throw new Error("only-full explicit");
		if (JSON.stringify([1, 2].values().windows(3, "allow-partial").toArray()) !== "[[1,2]]") throw new Error("allow-partial");
		if (JSON.stringify([1, 2, 3].values().windows(2, "allow-partial").toArray()) !== "[[1,2],[2,3]]") throw new Error("allow-partial full");

		let closedWin = 0;
		const mkClosableWin = () => ({
			next() { return { value: 1, done: false }; },
			return() { closedWin++; return {}; },
		});
		assertThrows(() => Iterator.prototype.windows.call(mkClosableWin(), 2, "invalid"), TypeError, "windows bad undersized");
		assertThrows(() => Iterator.prototype.windows.call(mkClosableWin(), 2, null), TypeError, "windows null undersized");
		assertThrows(() => Iterator.prototype.windows.call(mkClosableWin(), NaN), TypeError, "windows NaN");
		assertThrows(() => Iterator.prototype.windows.call(mkClosableWin(), -1), RangeError, "windows -1");
		if (closedWin !== 4) throw new Error("windows invalid arg must close: " + closedWin);

		// join
		if (Iterator.prototype.join.length !== 1) throw new Error("join length");
		if ([1, 2, 3].values().join() !== "1,2,3") throw new Error("join default");
		if ([1, undefined, null, 4].values().join("-") !== "1---4") throw new Error("join sep");
		if ([].values().join("-") !== "") throw new Error("join empty");
		if ([1, 2].values().join({ toString() { return ":"; } }) !== "1:2") throw new Error("join obj sep");

		let joinClosed = 0;
		const boom = new Error("join-boom");
		try {
			Iterator.prototype.join.call({
				next() { return { value: { toString() { throw boom; } }, done: false }; },
				return() { joinClosed++; return {}; },
			}, ",");
			throw new Error("should have thrown");
		} catch (e) {
			if (e !== boom || joinClosed !== 1) throw new Error("join element throw should close");
		}

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_BigIntWrapperOrdinaryToPrimitive(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		const obj = Object(42n);
		if (typeof obj !== "object" || obj[Symbol.toPrimitive] !== undefined) {
			throw new Error("bad BigInt wrapper");
		}
		if (BigInt(obj) !== 42n || obj + 8n !== 50n || obj - 2n !== 40n) {
			throw new Error("BigInt wrapper arithmetic/conversion");
		}
		if (!(obj == 42n) || !(obj == 42) || !(obj == "42") || !(Object(1n) == true) || !(obj < 43n)) {
			throw new Error("BigInt wrapper comparison");
		}
		if (String(obj) !== "42" || ("" + obj) !== "42" || ` + "`" + `${obj}` + "`" + ` !== "42") {
			throw new Error("BigInt wrapper string conversion");
		}
		if (parseInt(obj, 10) !== 42 || parseFloat(obj) !== 42 || Symbol(obj).description !== "42" || !"x42y".includes(obj)) {
			throw new Error("BigInt wrapper ToString builtins");
		}

		let numThrew = false;
		try { Number(obj); } catch (e) { numThrew = e instanceof TypeError; }
		let posThrew = false;
		try { +obj; } catch (e) { posThrew = e instanceof TypeError; }
		if (!numThrew || !posThrew) throw new Error("BigInt wrapper toNumber must throw TypeError");

		// OrdinaryToPrimitive method order and object-return fallback
		const order = [];
		const w1 = Object(7n);
		Object.defineProperty(w1, "valueOf", { value() { order.push("valueOf"); return {}; } });
		Object.defineProperty(w1, "toString", { value() { order.push("toString"); return "99"; } });
		if (BigInt(w1) !== 99n || order.join(",") !== "valueOf,toString") {
			throw new Error("number hint order: " + order.join(","));
		}

		const order2 = [];
		const w2 = Object(7n);
		Object.defineProperty(w2, "toString", { value() { order2.push("toString"); return {}; } });
		Object.defineProperty(w2, "valueOf", { value() { order2.push("valueOf"); return 88n; } });
		if (String(w2) !== "88" || order2.join(",") !== "toString,valueOf") {
			throw new Error("string hint order: " + order2.join(","));
		}

		const w3 = Object(7n);
		Object.defineProperty(w3, "toString", { value() { return {}; } });
		Object.defineProperty(w3, "valueOf", { value() { return {}; } });
		let bothObjThrew = false;
		try { BigInt(w3); } catch (e) { bothObjThrew = e instanceof TypeError; }
		if (!bothObjThrew) throw new Error("both returning object must throw TypeError");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_ErrorPrototypeStackShadowing(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		const desc = Object.getOwnPropertyDescriptor(Error.prototype, "stack");
		if (!desc || typeof desc.get !== "function" || typeof desc.set !== "function") {
			throw new Error("Error.prototype.stack must be accessor");
		}
		if (desc.enumerable !== false || desc.configurable !== true || "value" in desc) {
			throw new Error("bad Error.prototype.stack descriptor");
		}

		const e = new Error("boom");
		if (Object.getOwnPropertyDescriptor(e, "stack") !== undefined) {
			throw new Error("stack must not be own property initially");
		}
		if (typeof e.stack !== "string" || !e.stack.includes("Error: boom")) {
			throw new Error("unexpected stack: " + e.stack);
		}
		if (Error.prototype.stack !== undefined || Object.create(Error.prototype).stack !== undefined || desc.get.call({}) !== undefined) {
			throw new Error("non-Error receiver must return undefined");
		}

		let primGetThrew = false;
		try { desc.get.call(1); } catch (err) { primGetThrew = err instanceof TypeError; }
		if (!primGetThrew) throw new Error("primitive getter receiver must throw");

		// Shadowing via assignment
		e.stack = "custom-stack";
		const ownDesc = Object.getOwnPropertyDescriptor(e, "stack");
		if (!ownDesc || ownDesc.value !== "custom-stack" || !ownDesc.writable || !ownDesc.enumerable || !ownDesc.configurable) {
			throw new Error("assigned stack must create own data property");
		}
		if (e.stack !== "custom-stack" || Error.prototype.stack !== undefined) {
			throw new Error("shadowed stack mismatch");
		}

		// Shadowing via defineProperty
		const e2 = new TypeError("oops");
		Object.defineProperty(e2, "stack", { value: 123, configurable: true });
		if (e2.stack !== 123) throw new Error("defineProperty data shadow failed");

		const plain = Object.create(Error.prototype);
		Object.defineProperty(plain, "stack", { value: "shadowed" });
		if (plain.stack !== "shadowed") throw new Error("plain prototype shadow failed");

		// Setter errors
		let protoSetThrew = false;
		try { Error.prototype.stack = "x"; } catch (err) { protoSetThrew = err instanceof TypeError; }
		let nonStrThrew = false;
		try { new Error("y").stack = 123; } catch (err) { nonStrThrew = err instanceof TypeError; }
		const frozenErr = Object.preventExtensions(new Error("z"));
		let nonExtThrew = false;
		try { frozenErr.stack = "x"; } catch (err) { nonExtThrew = err instanceof TypeError; }
		if (!protoSetThrew || !nonStrThrew || !nonExtThrew) {
			throw new Error("setter guards failed");
		}

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_JSONParseReviverPrototypeLookup(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		// Prototype lookup during array revival
		let seen1;
		Array.prototype[1] = "from-proto";
		try {
			const parsed = JSON.parse('[10, 20]', function(k, val) {
				if (k === "0") {
					delete this[1];
				}
				if (k === "1") {
					seen1 = val;
					return val + "-revived";
				}
				return val;
			});
			if (seen1 !== "from-proto" || parsed[1] !== "from-proto-revived") {
				throw new Error("reviver proto lookup: seen1=" + seen1 + " p1=" + parsed[1]);
			}
		} finally {
			delete Array.prototype[1];
		}

		// Deletion when reviver returns undefined & holder binding
		const obj = JSON.parse('{"a":1,"b":2,"nested":{"c":3}}', function(k, val) {
			if (k === "a") return undefined;
			if (k === "c") return val * 10;
			return val;
		});
		if ("a" in obj || obj.b !== 2 || obj.nested.c !== 30) {
			throw new Error("reviver transform/delete failed");
		}

		// ToString coercion on input + non-callable reviver ignored
		const coerced = JSON.parse({ toString() { return '{"k":5}'; } }, 123);
		if (coerced.k !== 5) throw new Error("coerced input failed");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_StringMatchersOnPrimitivesAndRevokedProxyConstruct(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	got := runWave7DScript(t, v, `(() => {
		// 1. Custom symbol matchers are ignored on primitive arguments (ES2025 Type(regexp) is Object)
		let called = false;
		Boolean.prototype[Symbol.match] = function() { called = true; return ["bad"]; };
		Boolean.prototype[Symbol.matchAll] = function() { called = true; return "bad"; };
		Boolean.prototype[Symbol.replace] = function() { called = true; return "bad"; };
		Boolean.prototype[Symbol.search] = function() { called = true; return -1; };
		Boolean.prototype[Symbol.split] = function() { called = true; return ["bad"]; };
		try {
			if (String.prototype.match.call(123, true) !== null) {
				throw new Error("match on non-matching boolean primitive failed");
			}
			const m = "true".match(true);
			if (!m || m[0] !== "true") throw new Error("match on boolean primitive failed");
			const ma = [..."afalsebc".matchAll(false)];
			if (ma.length !== 1 || ma[0][0] !== "false") throw new Error("matchAll on boolean primitive failed");
			if ("atruebc".replace(true, "z") !== "azbc") throw new Error("replace on boolean primitive failed");
			if ("atruebctrue".replaceAll(true, "z") !== "azbcz") throw new Error("replaceAll on boolean primitive failed");
			if ("atruebc".search(true) !== 1) throw new Error("search on boolean primitive failed");
			const sp = "afalsebc".split(false, 2);
			if (sp.length !== 2 || sp[0] !== "a" || sp[1] !== "bc") throw new Error("split on boolean primitive failed");
			if (called !== false) throw new Error("Symbol matcher must not be called for boolean primitives");

			Boolean.prototype[Symbol.match] = 42;
			const m2 = "true".match(true);
			if (!m2 || m2[0] !== "true") throw new Error("non-callable Symbol.match on prototype must be ignored for primitives");
		} finally {
			delete Boolean.prototype[Symbol.match];
			delete Boolean.prototype[Symbol.matchAll];
			delete Boolean.prototype[Symbol.replace];
			delete Boolean.prototype[Symbol.search];
			delete Boolean.prototype[Symbol.split];
		}

		// 2. Construct on revoked Proxy
		const assertTypeError = (fn, label) => {
			let threw = false;
			try { fn(); } catch (e) { threw = e instanceof TypeError; }
			if (!threw) throw new Error(label + ": expected TypeError");
		};
		class Target { constructor(x) { this.x = x; } }
		const { proxy, revoke } = Proxy.revocable(Target, {});
		const bound = proxy.bind(null, 1);
		const wrapped = new Proxy(proxy, {});
		revoke();

		assertTypeError(() => new proxy(1), "new revoked proxy");
		assertTypeError(() => Reflect.construct(proxy, [1]), "Reflect.construct(revoked)");
		assertTypeError(() => Reflect.construct(Target, [1], proxy), "Reflect.construct newTarget=revoked");
		assertTypeError(() => Reflect.construct(Array, [1], proxy), "Reflect.construct(Array, revoked)");
		assertTypeError(() => Reflect.construct(ArrayBuffer, [4], proxy), "Reflect.construct(ArrayBuffer, revoked)");
		assertTypeError(() => new bound(), "new bound(revoked)");
		assertTypeError(() => new wrapped(1), "new Proxy(revoked)");
		assertTypeError(() => { class Sub extends proxy {} }, "class extends revoked");

		const postRevokeWrap = new Proxy(proxy, {});
		assertTypeError(() => new postRevokeWrap(1), "new Proxy(already-revoked)");

		return "ok";
	})()`)
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestWave7D_BaseImageAndSnapshotCompatibility(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	src := `(() => {
		const c = [1, 2, 3].values().chunks(2).toArray();
		const w = [1, 2, 3].values().windows(2).toArray();
		const j = [1, 2, 3].values().join("|");
		const e = new Error("base");
		e.stack = "custom";
		const p = JSON.parse('{"a":1}', (k, val) => k === "a" ? val + 10 : val);
		return JSON.stringify({ c, w, j, stack: e.stack, a: p.a });
	})()`
	got := runWave7DScript(t, v, src)
	want := `{"c":[[1,2],[3]],"w":[[1,2],[2,3]],"j":"1|2|3","stack":"custom","a":11}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	// Verify BaseImage isolation across independent clones and idle snapshot round-trip.
	const asyncSrc = `
		const it = [10, 20, 30, 40].values().chunks(2);
		const first = it.next().value;
		const e = new Error("snap-err");
		const delta = await hostPause();
		const second = it.next().value;
		return JSON.stringify({ first, second, stackOk: e.stack.includes("Error: snap-err"), delta });
	`
	v2, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v2: %v", err)
	}
	if err := v2.RegisterAsyncHostFunc("hostPause"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc v2: %v", err)
	}
	st, _, err := v2.RunAsync(asyncSrc, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync expected StatusIdle, got st=%v err=%v", st, err)
	}
	snap, err := v2.ExportIdleState()
	if err != nil {
		t.Fatalf("ExportIdleState: %v", err)
	}
	v3, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v3: %v", err)
	}
	if err := v3.RegisterAsyncHostFunc("hostPause"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc v3: %v", err)
	}
	if err := v3.RestoreIdleState(snap, asyncSrc, &compiler.CompileOptions{Mode: compiler.ModeAsyncFunction}); err != nil {
		t.Fatalf("RestoreIdleState: %v", err)
	}
	calls := v3.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 pending host call, got %d", len(calls))
	}
	if err := v3.ResolveHostCall(calls[0].ID, value.Int32(99)); err != nil {
		t.Fatalf("ResolveHostCall: %v", err)
	}
	st2, res2, err := v3.Step()
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("Step expected StatusDone, got st=%v err=%v", st2, err)
	}
	wantSnap := `{"first":[10,20],"second":[30,40],"stackOk":true,"delta":99}`
	if got2 := v3.ToString(res2); got2 != wantSnap {
		t.Fatalf("snapshot got %s, want %s", got2, wantSnap)
	}
}
