package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func evalWave3C(t *testing.T, src string, _ compiler.CompileMode) string {
	t.Helper()
	got, ok := evalAsyncJSON(t, src).(string)
	if !ok {
		t.Fatalf("expected string result, got %T", got)
	}
	return got
}

func TestWave3C_AsyncGeneratorParamDestructuring(t *testing.T) {
	src := `
		// 1. Synchronous throw on parameter destructuring initializer before .next()
		let syncThrew = false;
		const fThrow = async function*([x = (() => { throw new Error("boom"); })()]) {
			yield x;
		};
		try {
			fThrow([undefined]);
		} catch (e) {
			syncThrew = (e instanceof Error) && e.message === "boom";
		}

		// 2. IteratorClose called when array pattern does not exhaust iterator
		let closeCount = 0;
		const iter = {
			[Symbol.iterator]() {
				return {
					next() { return { value: 42, done: false }; },
					return() { closeCount++; return { done: true }; }
				};
			}
		};
		let extracted = 0;
		const fClose = async function*([x]) {
			extracted = x;
			return closeCount;
		};
		const r1 = await fClose(iter).next();

		// 3. Anonymous function name inference in destructuring defaults
		let names = "";
		const fNames = async function*([
			fn = function() {},
			arrow = () => {},
			cover = (function() {}),
			xCover = (0, function() {})
		]) {
			names = [fn.name, arrow.name, cover.name, xCover.name].join(",");
		};
		await fNames([]).next();

		// 4. Object rest excludes extracted keys
		let restCheck = false;
		const fRest = async function*({a, b, ...rest} = {a: 1, b: 2, x: 3, y: 4}) {
			restCheck = (a === 1 && b === 2 && rest.a === undefined && rest.b === undefined && rest.x === 3 && rest.y === 4);
		};
		await fRest().next();

		// 5. Empty object destructuring rejects null/undefined
		let emptyObjThrew = false;
		const fEmpty = async function*({} = null) {};
		try {
			fEmpty();
		} catch (e) {
			emptyObjThrew = (e instanceof TypeError);
		}

		return JSON.stringify({ syncThrew, closeCount, extracted, r1Val: r1.value, names, restCheck, emptyObjThrew });
	`
	got := evalWave3C(t, src, compiler.ModeAsyncFunction)
	want := `{"syncThrew":true,"closeCount":1,"extracted":42,"r1Val":1,"names":"fn,arrow,cover,","restCheck":true,"emptyObjThrew":true}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestWave3C_DefaultParameterTDZ(t *testing.T) {
	src := `
		var x = 10, y = 20;
		const results = [];

		// Self-reference in arrow function
		try {
			((x = x) => x)();
			results.push("no-throw");
		} catch (e) {
			results.push(e instanceof ReferenceError ? "ref-self-arrow" : e.name);
		}

		// Forward reference to later parameter in function
		try {
			(function(a = b, b = 1) { return a + b; })();
			results.push("no-throw");
		} catch (e) {
			results.push(e instanceof ReferenceError ? "ref-later-fn" : e.name);
		}

		// Forward reference via closure invoked during default evaluation
		try {
			((a = (() => b)(), b = 1) => a)();
			results.push("no-throw");
		} catch (e) {
			results.push(e instanceof ReferenceError ? "ref-closure" : e.name);
		}

		// Synchronous ReferenceError in async generator method
		class C {
			async *m(x = x) { yield x; }
		}
		try {
			new C().m();
			results.push("no-throw");
		} catch (e) {
			results.push(e instanceof ReferenceError ? "ref-async-gen" : e.name);
		}

		// Async function rejects returned promise on parameter TDZ
		let asyncRejected = false;
		try {
			await (async function(a = b, b) {})();
		} catch (e) {
			asyncRejected = (e instanceof ReferenceError);
		}
		results.push(asyncRejected ? "ref-async-fn" : "no-reject");

		// Valid backward reference and lazy closure reference
		const ok1 = ((a = 3, b = a * 2) => b)();
		const ok2 = ((a = () => b, b = 7) => a())();
		results.push(String(ok1) + ":" + String(ok2));

		return results.join("|");
	`
	got := evalWave3C(t, src, compiler.ModeAsyncFunction)
	want := "ref-self-arrow|ref-later-fn|ref-closure|ref-async-gen|ref-async-fn|6:7"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestWave3C_ArrayFromAsyncSyncIterableRejectAndCtor(t *testing.T) {
	src := `
		// 1. Sync iterable yielding a rejecting thenable closes the iterator
		let finallyCount = 0;
		const rejectingThenable = { then(resolve, reject) { reject(new Error("nope")); } };
		function* gen() {
			try {
				yield rejectingThenable;
			} finally {
				finallyCount++;
			}
		}
		let rejMsg = "";
		try {
			await Array.fromAsync(gen());
		} catch (e) {
			rejMsg = e.message;
		}

		// 2. Custom this constructor + unsettable element closes async iterator
		function MyArray() {
			Object.defineProperty(this, 0, {
				enumerable: true,
				writable: true,
				configurable: false,
				value: 0
			});
		}
		let asyncClosed = false;
		const infIter = {
			next() { return Promise.resolve({ value: 1, done: false }); },
			return() { asyncClosed = true; return Promise.resolve({ done: true }); },
			[Symbol.asyncIterator]() { return this; }
		};
		let ctorThrew = false;
		try {
			await Array.fromAsync.call(MyArray, infIter);
		} catch (e) {
			ctorThrew = (e instanceof TypeError);
		}

		// 3. Custom this constructor happy path
		function Box() {}
		const boxed = await Array.fromAsync.call(Box, [10, 20]);
		const isBox = (boxed instanceof Box) && boxed[0] === 10 && boxed[1] === 20 && boxed.length === 2;

		return JSON.stringify({ finallyCount, rejMsg, asyncClosed, ctorThrew, isBox });
	`
	got := evalWave3C(t, src, compiler.ModeAsyncFunction)
	want := `{"finallyCount":1,"rejMsg":"nope","asyncClosed":true,"ctorThrew":true,"isBox":true}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
