package vm_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

// JSON.stringify/Object.keys over a proxy must read through the empty target
// instead of panicking on an unresolved proxy target.
func TestTest262RegressionProxyStringifyAndKeys(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const p = new Proxy({}, {});
		return {
			json: JSON.stringify(p),
			keys: Object.keys(p).length,
			values: Object.values(p).length,
			entries: Object.entries(p).length,
			nested: JSON.stringify({ inner: new Proxy({}, {}) }),
		};
	})()`).(map[string]any)

	if got["json"] != "{}" {
		t.Fatalf(`JSON.stringify(new Proxy({}, {})) = %#v, want "{}"`, got["json"])
	}
	if got["nested"] != `{"inner":{}}` {
		t.Fatalf(`JSON.stringify({inner: new Proxy({}, {})}) = %#v, want {"inner":{}}`, got["nested"])
	}
	for _, key := range []string{"keys", "values", "entries"} {
		if got[key] != float64(0) {
			t.Fatalf("Object.%s(new Proxy({}, {})).length = %#v, want 0", key, got[key])
		}
	}
}

// Static private methods must resolve through the class constructor as receiver.
func TestTest262RegressionStaticPrivateMethodSelfDispatch(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		class C {
			static #m() { return 42; }
			static run() { return this.#m(); }
		}
		const direct = C.run();
		const viaThis = (() => { class D { static #n() { return "n"; } static call() { return this.#n(); } } return D.call(); })();
		return { direct, viaThis };
	})()`).(map[string]any)

	if got["direct"] != float64(42) {
		t.Fatalf("C.run() = %#v, want 42", got["direct"])
	}
	if got["viaThis"] != "n" {
		t.Fatalf(`D.call() = %#v, want "n"`, got["viaThis"])
	}
}

// The global Function constructor is registered for identity/introspection but
// never compiles or evaluates guest strings.
func TestTest262RegressionFunctionConstructorIsFailClosed(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const protoDesc = Object.getOwnPropertyDescriptor(Function, "prototype");
		return {
			typeofFn: typeof Function,
			protoMatchesArrowProto: Function.prototype === Object.getPrototypeOf(() => {}),
			protoMatchesFunctionProto: Function.prototype === Object.getPrototypeOf(function () {}),
			protoIsOwn: Object.prototype.hasOwnProperty.call(Function, "prototype"),
			ctorBackPointer: Function.prototype.constructor === Function,
			length: Function.length,
			name: Function.name,
			protoWritable: protoDesc.writable,
			protoEnumerable: protoDesc.enumerable,
			protoConfigurable: protoDesc.configurable,
			frozen: Object.isFrozen(Function),
		};
	})()`).(map[string]any)

	if got["typeofFn"] != "function" {
		t.Fatalf(`typeof Function = %#v, want "function"`, got["typeofFn"])
	}
	for _, key := range []string{"protoMatchesArrowProto", "protoMatchesFunctionProto", "protoIsOwn", "ctorBackPointer", "frozen"} {
		if got[key] != true {
			t.Fatalf("%s = %#v, want true", key, got[key])
		}
	}
	if got["length"] != float64(1) {
		t.Fatalf("Function.length = %#v, want 1", got["length"])
	}
	if got["name"] != "Function" {
		t.Fatalf(`Function.name = %#v, want "Function"`, got["name"])
	}
	for _, key := range []string{"protoWritable", "protoEnumerable", "protoConfigurable"} {
		if got[key] != false {
			t.Fatalf("Function.prototype.%s = %#v, want false", key, got[key])
		}
	}

	// Fail closed: direct, `new`, and indirect calls never reach a compiler.
	for _, src := range []string{
		`Function("return 1")`,
		`new Function("return 1")`,
		`const F = Function; F("return 1")`,
		`const F = Function; new F("return 1")`,
		`Function.call(undefined, "return 1")`,
		`Function.apply(undefined, ["return 1"])`,
		`const F = Function; try { F("return 1"); } catch (e) { globalThis.leak = e; }`,
	} {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrUnsupportedSyntax) {
			t.Fatalf("%q: expected libcm.ErrUnsupportedSyntax, got %v", src, err)
		}
	}
}

// yield* inside an async generator delegates to async iterators and awaits every step.
func TestTest262RegressionAsyncGeneratorYieldStar(t *testing.T) {
	got := evalAsyncJSON(t, `
		async function* fromArray() {
			yield "start";
			yield* [1, 2];
		}
		async function* inner() {
			const sent = yield "inner1";
			yield "inner2:" + sent;
			return "innerDone";
		}
		async function* fromGen() {
			const ret = yield* inner();
			yield ret;
		}

		const arr = [];
		for await (const v of fromArray()) arr.push(v);

		const it = fromGen();
		const gen = [];
		gen.push((await it.next()).value);
		gen.push((await it.next("X")).value);
		gen.push((await it.next()).value);
		const final = await it.next();

		return { arr, gen, finalValue: final.value, finalDone: final.done };
	`).(map[string]any)

	wantArr := []any{"start", float64(1), float64(2)}
	if !reflect.DeepEqual(got["arr"], wantArr) {
		t.Fatalf("yield* [1, 2] = %#v, want %#v", got["arr"], wantArr)
	}
	wantGen := []any{"inner1", "inner2:X", "innerDone"}
	if !reflect.DeepEqual(got["gen"], wantGen) {
		t.Fatalf("yield* asyncGenerator() = %#v, want %#v", got["gen"], wantGen)
	}
	if got["finalDone"] != true {
		t.Fatalf("delegating generator did not complete: done=%#v", got["finalDone"])
	}
}

// A rejected inner step and an explicit .return() must both end delegation cleanly.
func TestTest262RegressionAsyncGeneratorYieldStarPropagation(t *testing.T) {
	got := evalAsyncJSON(t, `
		async function* failing() {
			yield 1;
			throw new Error("inner-fail");
		}
		async function* delegateThrow() {
			yield* failing();
		}
		const caught = [];
		try {
			for await (const v of delegateThrow()) caught.push(v);
		} catch (e) {
			caught.push("err:" + e.message);
		}

		async function* closable() {
			try {
				yield 1;
				yield 2;
			} finally {
				yield "fin";
			}
		}
		async function* delegateReturn() {
			yield* closable();
			yield "unreached";
		}
		const it = delegateReturn();
		const first = await it.next();
		const second = await it.return("stop");
		const third = await it.next();

		return {
			caught,
			first: first.value,
			second: second.value,
			thirdValue: third.value,
			thirdDone: third.done,
		};
	`).(map[string]any)

	wantCaught := []any{float64(1), "err:inner-fail"}
	if !reflect.DeepEqual(got["caught"], wantCaught) {
		t.Fatalf("delegated rejection = %#v, want %#v", got["caught"], wantCaught)
	}
	if got["first"] != float64(1) || got["second"] != "fin" {
		t.Fatalf("delegated return: first=%#v second=%#v, want 1/fin", got["first"], got["second"])
	}
	if got["thirdDone"] != true || got["thirdValue"] != "stop" {
		t.Fatalf("delegated return completion = (%#v, %#v), want (stop, true)", got["thirdValue"], got["thirdDone"])
	}
}

// Generic array-like objects work across Array.prototype iteration methods.
func TestTest262RegressionArrayPrototypeGenericArrayLike(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const obj = { length: 2, 0: "a", 1: "b" };
		const sparse = { length: 3, 0: "x", 2: "z" };

		const visited = [];
		Array.prototype.forEach.call(obj, function (v, i, recv) {
			visited.push(i + ":" + v + ":" + (recv === obj) + ":" + this.tag);
		}, { tag: "t" });

		const mapped = Array.prototype.map.call(obj, (v, i) => v.toUpperCase() + i);
		const mappedSparse = Array.prototype.map.call(sparse, v => v + "!");
		const filtered = Array.prototype.filter.call(sparse, v => v !== "x");
		const reduced = Array.prototype.reduce.call(obj, (acc, v, i) => acc + v + i);
		const reducedRight = Array.prototype.reduceRight.call(obj, (acc, v, i) => acc + v + i, "");
		const reducedRightNoInit = Array.prototype.reduceRight.call(sparse, (acc, v) => acc + v);
		const hasB = Array.prototype.some.call(obj, v => v === "b");
		const allPresent = Array.prototype.every.call(sparse, v => typeof v === "string");
		const foundUndef = Array.prototype.find.call(sparse, v => v === undefined);
		const foundHoleIdx = Array.prototype.findIndex.call(sparse, v => v === undefined);
		const fromStr = Array.prototype.map.call("ab", ch => ch.toUpperCase());

		let nullThrew = false;
		try {
			Array.prototype.forEach.call(null, () => {});
		} catch (e) {
			nullThrew = e instanceof TypeError;
		}
		let emptyReduceThrew = false;
		try {
			Array.prototype.reduceRight.call({ length: 0 }, (a, b) => a + b);
		} catch (e) {
			emptyReduceThrew = e instanceof TypeError;
		}

		return {
			visited,
			mapped,
			mappedSparseLen: mappedSparse.length,
			mappedSparse0: mappedSparse[0],
			mappedSparse2: mappedSparse[2],
			filtered,
			reduced,
			reducedRight,
			reducedRightNoInit,
			hasB,
			allPresent,
			foundUndefIsUndef: foundUndef === undefined,
			foundHoleIdx,
			fromStr,
			nullThrew,
			emptyReduceThrew,
		};
	})()`).(map[string]any)

	if !reflect.DeepEqual(got["visited"], []any{"0:a:true:t", "1:b:true:t"}) {
		t.Fatalf("forEach on array-like = %#v", got["visited"])
	}
	if !reflect.DeepEqual(got["mapped"], []any{"A0", "B1"}) {
		t.Fatalf("map on array-like = %#v", got["mapped"])
	}
	if got["mappedSparseLen"] != float64(3) || got["mappedSparse0"] != "x!" || got["mappedSparse2"] != "z!" {
		t.Fatalf("map on sparse array-like = len:%#v [0]:%#v [2]:%#v", got["mappedSparseLen"], got["mappedSparse0"], got["mappedSparse2"])
	}
	if !reflect.DeepEqual(got["filtered"], []any{"z"}) {
		t.Fatalf("filter on sparse array-like = %#v", got["filtered"])
	}
	if got["reduced"] != "ab1" {
		t.Fatalf(`reduce = %#v, want "ab1"`, got["reduced"])
	}
	if got["reducedRight"] != "b1a0" {
		t.Fatalf(`reduceRight = %#v, want "b1a0"`, got["reducedRight"])
	}
	if got["reducedRightNoInit"] != "zx" {
		t.Fatalf(`reduceRight (no init, sparse) = %#v, want "zx"`, got["reducedRightNoInit"])
	}
	for _, key := range []string{"hasB", "allPresent", "foundUndefIsUndef", "nullThrew", "emptyReduceThrew"} {
		if got[key] != true {
			t.Fatalf("%s = %#v, want true", key, got[key])
		}
	}
	if got["foundHoleIdx"] != float64(1) {
		t.Fatalf("findIndex(undefined) on sparse array-like = %#v, want 1", got["foundHoleIdx"])
	}
	if !reflect.DeepEqual(got["fromStr"], []any{"A", "B"}) {
		t.Fatalf(`Array.prototype.map.call("ab") = %#v`, got["fromStr"])
	}
}
