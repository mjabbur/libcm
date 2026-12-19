package vm_test

import (
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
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
			extensible: Object.isExtensible(Function),
			frozen: Object.isFrozen(Function),
		};
	})()`).(map[string]any)

	if got["typeofFn"] != "function" {
		t.Fatalf(`typeof Function = %#v, want "function"`, got["typeofFn"])
	}
	for _, key := range []string{"protoMatchesArrowProto", "protoMatchesFunctionProto", "protoIsOwn", "ctorBackPointer", "extensible"} {
		if got[key] != true {
			t.Fatalf("%s = %#v, want true", key, got[key])
		}
	}
	if got["frozen"] != false {
		t.Fatalf("Object.isFrozen(Function) = %#v, want false", got["frozen"])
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

func TestWave1DOrdinaryToPrimitiveAndDiagnostics(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		function CustomError(msg) { this.message = msg || ""; }
		CustomError.prototype.toString = function () { return "CustomError: " + this.message; };

		class SubError extends Error {}
		SubError.prototype.name = "SubError";
		const sub = new SubError("sub-msg");
		delete sub.name;

		const errLike = { name: "LikeError", message: "like-msg" };
		const valObj = { valueOf() { return 41; }, toString() { return "ignored"; } };
		const fallbackObj = { toString() { return {}; }, valueOf() { return 99; } };

		let nullProtoThrew = false;
		try {
			String(Object.create(null));
		} catch (e) {
			nullProtoThrew = e instanceof TypeError;
		}

		return {
			strCustom: String(new CustomError("boom")),
			tplCustom: `+"`${new CustomError(\"tpl\")}`"+`,
			addCustom: "" + new CustomError("add"),
			subStr: String(sub),
			errLikeProto: Error.prototype.toString.call(errLike),
			plainWithMsg: String({ message: "plain" }),
			valAdd: valObj + 1,
			strFallback: String(fallbackObj),
			reStr: String(/abc/gi),
			fnStr: typeof String(() => {}),
			dateMs: new Date(1234).valueOf(),
			dateIso:      new Date(0).toISOString(),
			dateHasYear:  String(new Date(0)).includes("1970") || String(new Date(0)).includes("1969"),
			dateDay21970: String(new Date(86400000)).includes("1970"),
			nullProtoThrew,
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"strCustom":      "CustomError: boom",
		"tplCustom":      "CustomError: tpl",
		"addCustom":      "CustomError: add",
		"subStr":         "SubError: sub-msg",
		"errLikeProto":   "LikeError: like-msg",
		"plainWithMsg":   "[object Object]",
		"valAdd":         float64(42),
		"strFallback":    "99",
		"reStr":          "/abc/gi",
		"fnStr":          "string",
		"dateMs":         float64(1234),
		"dateIso":        "1970-01-01T00:00:00.000Z",
		"dateHasYear":    true,
		"dateDay21970":   true,
		"nullProtoThrew": true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s = %#v, want %#v", k, got[k], want)
		}
	}

	// Verify FormatDiagnostic handles Test262Error-style objects, Error subclasses,
	// null-prototype objects with .message, and plain {name, message} objects.
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.Start(`
		function Test262Error(m) { this.message = m || ""; }
		Test262Error.prototype.toString = function () { return "Test262Error: " + this.message; };
		var a = new Test262Error("expected x");
		var b = new Test262Error();
		var c = Object.create(Error.prototype);
		c.name = "ProtoErr";
		c.message = "inherited";
		var d = Object.create(null);
		d.message = "null-proto-msg";
		var e = { name: "PlainErr", message: "plain-msg" };
		({ a, b, c, d, e });
	`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st, res, err := v.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step: st=%v err=%v", st, err)
	}
	wantDiag := map[string]string{
		"a": "Test262Error: expected x",
		"b": "Test262Error: ",
		"c": "ProtoErr: inherited",
		"d": "null-proto-msg",
		"e": "PlainErr: plain-msg",
	}
	poRes := v.PushPinOff(res.RefOffset())
	defer v.PopPinOff(poRes)
	for k, want := range wantDiag {
		val, ok := v.ObjectGet(value.ObjectRef(v.GetPinOff(poRes)), k)
		if !ok {
			t.Fatalf("missing key %s", k)
		}
		if got := v.FormatDiagnostic(val); got != want {
			t.Fatalf("FormatDiagnostic(%s) = %q, want %q", k, got, want)
		}
	}
}

func TestWave1DBaseImageConcurrentReflectAndIterators(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := vm.NewFromBase(img, libcm.DefaultConfig())
			if err != nil {
				errs <- err
				return
			}
			if err := v.Start(`
				let threw = false;
				try { Reflect.isExtensible(Symbol(1)); } catch (e) { threw = e instanceof TypeError; }
				const arrIt = [1, 2][Symbol.iterator]();
				const sIt = "ab"[Symbol.iterator]();
				const mIt = new Map([["k", 1]])[Symbol.iterator]();
				const setIt = new Set([9])[Symbol.iterator]();
				threw && arrIt.next().value === 1 && sIt.next().value === "a" && mIt.next().value[0] === "k" && setIt.next().value === 9;
			`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
				errs <- err
				return
			}
			st, res, err := v.Step()
			if err != nil || st != vm.StatusDone || !res.IsBool() || !res.AsBool() {
				errs <- errors.New("unexpected execution result in concurrent BaseImage clone")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent BaseImage worker failed: %v", err)
	}
}

func TestWave1BMutabilityDescriptorsAndConstruct(t *testing.T) {
	// 1. Built-in prototype mutability + BaseImage isolation across VMs and GC.
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v1, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v1: %v", err)
	}
	v2, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase v2: %v", err)
	}
	got1, err := v1.EvalJSON(`(() => {
		Object.prototype.w1b = "from-v1";
		Array.prototype.w1bArr = function () { return this.length + 1; };
		Reflect.w1bRef = 99;
		Function.w1bFn = 7;
		// Allocate garbage to exercise GC with mutated base-image cells.
		let acc = 0;
		for (let i = 0; i < 200; i++) acc += ({ x: i }).x;
		return {
			obj: ({}).w1b,
			arr: [1, 2, 3].w1bArr(),
			ref: Reflect.w1bRef,
			fn: Function.w1bFn,
			acc,
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("v1 EvalJSON: %v", err)
	}
	m1 := got1.(map[string]any)
	if m1["obj"] != "from-v1" || m1["arr"] != float64(4) || m1["ref"] != float64(99) || m1["fn"] != float64(7) {
		t.Fatalf("v1 mutated prototypes = %#v", m1)
	}
	got2, err := v2.EvalJSON(`(() => ({
		obj: ("w1b" in Object.prototype),
		arr: ("w1bArr" in Array.prototype),
		ref: ("w1bRef" in Reflect),
		fn: ("w1bFn" in Function),
	}))()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("v2 EvalJSON: %v", err)
	}
	for k, val := range got2.(map[string]any) {
		if val != false {
			t.Fatalf("BaseImage isolation leak on %s = %#v, want false", k, val)
		}
	}

	// 2. Function name/length own-property descriptors & mutation semantics.
	descRes := evalJSONHelper(t, `(() => {
		function checkDesc(fn, expectedName, expectedLen) {
			const nd = Object.getOwnPropertyDescriptor(fn, "name");
			const ld = Object.getOwnPropertyDescriptor(fn, "length");
			if (!nd || nd.value !== expectedName || nd.writable !== false || nd.enumerable !== false || nd.configurable !== true) {
				throw new Error("bad name desc for " + expectedName + ": " + JSON.stringify(nd));
			}
			if (!ld || ld.value !== expectedLen || ld.writable !== false || ld.enumerable !== false || ld.configurable !== true) {
				throw new Error("bad length desc for " + expectedName + ": " + JSON.stringify(ld));
			}
			if (!Object.hasOwn(fn, "name") || !Object.hasOwn(fn, "length")) {
				throw new Error("missing hasOwn for " + expectedName);
			}
			if (Object.keys(fn).includes("name") || Object.keys(fn).includes("length")) {
				throw new Error("name/length must not be enumerable for " + expectedName);
			}
			const ownNames = Object.getOwnPropertyNames(fn);
			if (!ownNames.includes("name") || !ownNames.includes("length")) {
				throw new Error("getOwnPropertyNames missing name/length for " + expectedName);
			}
		}

		function regular(a, b = 1, c) { return a + b; }
		function withRest(a, b, ...r) { return a; }
		const arrow = (x, y) => x + y;
		const singleArrow = x => x;
		const obj = { m(a, b) { return a; }, get g() { return 1; }, set g(v) {} };
		class C { constructor(a, b) {} method(x) {} }

		checkDesc(regular, "regular", 1);
		checkDesc(withRest, "withRest", 2);
		checkDesc(arrow, "arrow", 2);
		checkDesc(singleArrow, "singleArrow", 1);
		checkDesc(obj.m, "m", 2);
		checkDesc(Object.getOwnPropertyDescriptor(obj, "g").get, "get g", 0);
		checkDesc(Object.getOwnPropertyDescriptor(obj, "g").set, "set g", 1);
		checkDesc(C, "C", 2);
		checkDesc(C.prototype.method, "method", 1);
		checkDesc(Function.prototype, "", 0);
		checkDesc(Function, "Function", 1);
		checkDesc(Object, "Object", 1);
		checkDesc(Array, "Array", 1);
		checkDesc(Map, "Map", 0);
		checkDesc(RegExp, "RegExp", 2);
		checkDesc(Date, "Date", 7);
		checkDesc(Proxy, "Proxy", 2);
		checkDesc(Array.prototype.map, "map", 1);
		checkDesc(Function.prototype.bind, "bind", 1);
		checkDesc(Function.prototype.apply, "apply", 2);
		checkDesc(Function.prototype.call, "call", 1);

		const bound = regular.bind(null, 10);
		checkDesc(bound, "bound regular", 0);
		const bound2 = withRest.bind(null, 10);
		checkDesc(bound2, "bound withRest", 1);

		// Strict-mode assignment to non-writable name/length must throw TypeError.
		let setNameThrew = false;
		try { regular.name = "x"; } catch (e) { setNameThrew = e instanceof TypeError; }
		let setLenThrew = false;
		try { regular.length = 99; } catch (e) { setLenThrew = e instanceof TypeError; }

		// Configurable: defineProperty and delete must work without resurrection.
		Object.defineProperty(regular, "name", { value: "renamed" });
		const renamed = regular.name;
		const deleted = delete regular.name;
		const afterDeleteHasOwn = Object.hasOwn(regular, "name");
		const afterDeleteVal = regular.name; // inherited "" from Function.prototype

		return {
			fpType: typeof Function.prototype,
			fpCall: Function.prototype() === undefined,
			setNameThrew,
			setLenThrew,
			renamed,
			deleted,
			afterDeleteHasOwn,
			afterDeleteVal,
		};
	})()`).(map[string]any)
	if descRes["fpType"] != "function" || descRes["fpCall"] != true ||
		descRes["setNameThrew"] != true || descRes["setLenThrew"] != true ||
		descRes["renamed"] != "renamed" || descRes["deleted"] != true ||
		descRes["afterDeleteHasOwn"] != false || descRes["afterDeleteVal"] != "" {
		t.Fatalf("unexpected descriptor/mutation result: %#v", descRes)
	}

	// 3. [[Construct]] enforcement on non-constructors vs constructors.
	ctorRes := evalJSONHelper(t, `(() => {
		function isCtor(f) {
			try {
				Reflect.construct(function () {}, [], f);
				return true;
			} catch (e) {
				if (e instanceof TypeError) return false;
				throw e;
			}
		}
		function newThrows(f) {
			try {
				new f();
				return false;
			} catch (e) {
				return e instanceof TypeError;
			}
		}

		function F(x) { this.x = x; }
		class C { constructor(x) { this.x = x; } m() {} }
		const arrow = () => {};
		const asyncFn = async function () {};
		const genFn = function* () {};
		const obj = { m() {}, get g() { return 1; } };
		const getter = Object.getOwnPropertyDescriptor(obj, "g").get;

		const nonCtors = [
			arrow,
			asyncFn,
			genFn,
			obj.m,
			getter,
			C.prototype.m,
			Function.prototype,
			Array.prototype.map,
			Object.keys,
			Math.max,
			arrow.bind(null),
			Array.prototype.map.bind(null),
			new Proxy(arrow, {}),
			new Proxy(Math.max, {}),
		];
		for (let i = 0; i < nonCtors.length; i++) {
			if (isCtor(nonCtors[i])) throw new Error("nonCtor #" + i + " reported as constructor");
			if (!newThrows(nonCtors[i])) throw new Error("new nonCtor #" + i + " did not throw TypeError");
		}

		const ctors = [
			F,
			C,
			F.bind(null, 5),
			C.bind(null, 7),
			Array.bind(null),
			new Proxy(F, {}),
			new Proxy(C, {}),
			Object,
			Array,
			Map,
			Set,
			Error,
			RegExp,
			Date,
			Promise,
			Proxy,
			Symbol,
			BigInt,
			Uint8Array,
			ArrayBuffer,
			DataView,
		];
		for (let i = 0; i < ctors.length; i++) {
			if (!isCtor(ctors[i])) throw new Error("ctor #" + i + " not reported as constructor");
		}

		const BF = F.bind(null, 42);
		const bfInst = new BF();
		const BC = C.bind(null, 99);
		const bcInst = new BC();
		return {
			bfX: bfInst.x,
			bfInstOf: bfInst instanceof F,
			bcX: bcInst.x,
			bcInstOf: bcInst instanceof C,
			ok: true,
		};
	})()`).(map[string]any)
	if ctorRes["ok"] != true || ctorRes["bfX"] != float64(42) || ctorRes["bfInstOf"] != true ||
		ctorRes["bcX"] != float64(99) || ctorRes["bcInstOf"] != true {
		t.Fatalf("unexpected construct result: %#v", ctorRes)
	}
}

// Iterator.prototype helpers must execute against the cloned VM (not a BaseImage-captured VM)
// and handle abrupt step throws, closed iterators, and concurrent BaseImage clones without panicking.
func TestTest262RegressionIteratorHelpersBaseImageAndSafety(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	src := `"use strict";
function Test262Error(message) {
  if (!(this instanceof Test262Error)) return new Test262Error(message);
  this.message = message || "";
}
Test262Error.prototype.toString = function () { return "Test262Error: " + this.message; };
function assertThrows(expectedErrorConstructor, func) {
  try { func(); } catch (thrown) {
    if (!thrown || thrown.constructor !== expectedErrorConstructor) {
      throw new Test262Error("expected " + expectedErrorConstructor.name);
    }
    return;
  }
  throw new Test262Error("no error thrown");
}

let returnCalls = 0;
class TestIterator extends Iterator {
  return() {
    ++returnCalls;
    return {};
  }
}
class ThrowingNextIterator extends TestIterator {
  next() { throw new Test262Error(); }
}
class ThrowingDoneIterator extends TestIterator {
  next() { return { get done() { throw new Test262Error(); }, value: 1 }; }
}
class ThrowingValueIterator extends TestIterator {
  next() { return { done: false, get value() { throw new Test262Error(); } }; }
}
class NonObjectIterator extends TestIterator {
  next() { return null; }
}

for (const method of ["every", "some", "find", "forEach", "reduce"]) {
  returnCalls = 0;
  assertThrows(Test262Error, () => new ThrowingNextIterator()[method](() => true));
  assertThrows(Test262Error, () => new ThrowingDoneIterator()[method](() => true));
  assertThrows(Test262Error, () => new ThrowingValueIterator()[method](() => true));
  assertThrows(TypeError, () => new NonObjectIterator()[method](() => true));
  if (returnCalls !== 0) throw new Error(method + " closed on step throw");
  assertThrows(TypeError, () => Iterator.prototype[method].call(1, () => true));
}

for (const method of ["map", "filter", "flatMap"]) {
  assertThrows(TypeError, () => Iterator.prototype[method].call(1, x => [x]));
  const it = [1, 2, 3].values()[method](x => [x]);
  it.return();
  const after = it.next();
  if (!after.done || after.value !== undefined) throw new Error(method + " did not stay done after return");
}

for (const method of ["take", "drop"]) {
  assertThrows(TypeError, () => Iterator.prototype[method].call(1, 1));
  assertThrows(RangeError, () => [1].values()[method](-1));
  assertThrows(RangeError, () => [1].values()[method](NaN));
  const it = [1, 2, 3].values()[method](1);
  it.return();
  const after = it.next();
  if (!after.done || after.value !== undefined) throw new Error(method + " did not stay done after return");
}

assertThrows(TypeError, () => Iterator.prototype.toArray.call(1));

// Exercise string, array, map, set, and typed-array iterators + sibling Array/TypedArray helpers.
const strIt = "ab"[Symbol.iterator]();
if (strIt.next().value !== "a" || strIt.next().value !== "b" || !strIt.next().done || !strIt.next().done) {
  throw new Error("string iterator mismatch");
}
const mapped = [1, 2, 3].values().map(x => x * 2).filter(x => x > 2).flatMap(x => [x, x + 1]).drop(1).take(2).toArray();
if (mapped.join(",") !== "5,6") throw new Error("pipeline mismatch: " + mapped.join(","));
if ([1, 2, 3].findLast(x => x < 3) !== 2) throw new Error("findLast mismatch");
if (new Int32Array([3, 1, 2]).sort().join(",") !== "1,2,3") throw new Error("typedArray sort mismatch");
if (new Int32Array([3, 1, 2]).findLast(x => x < 3) !== 2) throw new Error("typedArray findLast mismatch");
true;
`

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg := libcm.DefaultConfig()
			cfg.MemoryLimitBytes = 4 * 1024 * 1024
			cfg.FuelLimit = 2_000_000
			cfg.MaxCallDepth = 256
			v, err := vm.NewFromBase(img, cfg)
			if err != nil {
				errs <- err
				return
			}
			if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "test.js"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent BaseImage eval failed: %v", err)
	}
}

func TestWave4ConformanceRegressions(t *testing.T) {
	res := evalJSONHelper(t, `(() => {
		const lone = String.fromCharCode(0xD800);
		const loneOk = lone.codePointAt(0) === 0xD800 && !lone.isWellFormed() && lone.toWellFormed() === "\uFFFD";

		let toFixedRangeErr = false;
		try { (1).toFixed(200); } catch (e) { toFixedRangeErr = e instanceof RangeError; }

		const immTA = new Uint8Array(new ArrayBuffer(2).transferToImmutable());
		let immThrew = false;
		try { "use strict"; immTA[0] = 1; } catch (e) { immThrew = e instanceof TypeError; }

		const reBackref = /(a)\1/i.exec("aA")?.[0] === "aA";
		const reLookahead = /\w+(?=:)/.exec("k:v")?.[0] === "k" && /foo(?!bar)/.exec("foobar foobaz")?.[0] === "foo";
		const reMod = /(?i:abc)def/.test("ABCdef") && !/(?i:abc)def/.test("ABCDEF");
		const reEsc = RegExp.escape("\uD800") === "\\ud800";

		return {
			loneOk,
			toFixedRangeErr,
			immThrew,
			reBackref,
			reLookahead,
			reMod,
			reEsc,
		};
	})()`).(map[string]any)
	for k, v := range res {
		if v != true {
			t.Fatalf("Wave4 regression check %s = %#v, want true", k, v)
		}
	}
}

// Regression test: RegExp[Symbol.replace] substitution (getSubstitutionUTF16) and
// String.prototype.replaceAll must merge adjacent high/low surrogates into canonical WTF-8
// rather than leaving two separate 3-byte surrogate sequences.
func TestWave4RegExpSurrogateSubstitutionMerging(t *testing.T) {
	res := evalJSONHelper(t, `(() => {
		const astral = "\uD800\uDC00";
		const rMatch = "\uD800".replace(/./, "$&\uDC00");
		const rGroup = "(\uD800)".replace(/(\uD800)/, "$1\uDC00");
		const rPrefix = "\uD800x".replace(/x/, "$\x60\uDC00");
		const rSuffix = "\uD800xy".replace(/x/, "\uD800$'");
		const fakeRx = {
			[Symbol.replace]: RegExp.prototype[Symbol.replace],
			exec() {
				if (this.done) return null;
				this.done = true;
				const a = ["x"];
				a.index = 0;
				a.groups = { g: "\uD800" };
				return a;
			},
		};
		const rNamed = "x".replace(fakeRx, "$<g>\uDC00");
		const rAllStr = "\uD800x\uDC00".replaceAll("x", "");
		const rAllFn = "\uD800x\uDC00".replaceAll("x", () => "");
		return {
			rMatchOk: rMatch === astral && rMatch.codePointAt(0) === 0x10000,
			rGroupOk: rGroup === "(" + astral + ")" && rGroup.codePointAt(1) === 0x10000,
			rPrefixOk: rPrefix === "\uD800" + astral && rPrefix.codePointAt(1) === 0x10000,
			rSuffixOk: rSuffix === "\uD800\uD800yy",
			rNamedOk: rNamed === astral && rNamed.codePointAt(0) === 0x10000,
			rAllStrOk: rAllStr === astral && rAllStr.codePointAt(0) === 0x10000,
			rAllFnOk: rAllFn === astral && rAllFn.codePointAt(0) === 0x10000,
		};
	})()`).(map[string]any)
	for k, v := range res {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

// Regression test for the 10 Test262 cases broken by SEC-37 over-eager Proxy
// [[GetPrototypeOf]] traversal and arrFlagNonExtensible bit collision on closures/native fns.
func TestTest262Regression_SEC37_OrdinarySetPrototypeOf(t *testing.T) {
	res := evalJSONHelper(t, `(() => {
		// 1-4. Proxy traps on prototype must NOT invoke [[GetPrototypeOf]] during Object.setPrototypeOf.
		let getProtoCalled = false;
		const protoProxy = new Proxy({}, {
			getPrototypeOf() { getProtoCalled = true; throw new Error("[[GetPrototypeOf]] trap called"); },
			has(t, k) { return k === "0"; },
			set(t, k, v) { t[k] = v; return true; },
		});
		const arr = [];
		Object.setPrototypeOf(arr, protoProxy);
		const has0 = "0" in arr;
		arr[1] = 42;
		const idxOf = Array.prototype.indexOf.call({ length: 1, __proto__: protoProxy }, 99);
		const lastIdxOf = Array.prototype.lastIndexOf.call({ length: 1, __proto__: protoProxy }, 99);

		// 5. __proto__/set-cycle-shadowed: Proxy shadows ordinary cycle check per ES262 §10.1.2.1 step 7.c.i.
		const target = {};
		const shadow = new Proxy(target, {});
		const cycleShadowOk = Reflect.setPrototypeOf(target, shadow);

		// 6. AsyncFunction subclassing (native function has objFlagNativeFn == 1<<1).
		const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
		class SubAsync extends AsyncFunction {}
		const asyncSubOk = Object.getPrototypeOf(SubAsync) === AsyncFunction;

		// 7-10. Setting prototype of classes/closures (with closureFlagMetaInit == 1<<1) to null or non-ctor.
		class Base {}
		class Derived extends Base {
			constructor() { super(); }
		}
		void Derived.name; // materialize closureFlagMetaInit
		Object.setPrototypeOf(Derived, null);
		let superNullThrew = false;
		try { new Derived(); } catch (e) { superNullThrew = e instanceof TypeError; }

		class Derived2 extends Base {
			constructor() { super(); }
		}
		void Derived2.name;
		Object.setPrototypeOf(Derived2, {});
		let superNotCtorThrew = false;
		try { new Derived2(); } catch (e) { superNotCtorThrew = e instanceof TypeError; }

		const obj = { m() { delete super.x; } };
		Object.setPrototypeOf(obj, null);
		let delSuperNullThrew = false;
		try { obj.m(); } catch (e) { delSuperNullThrew = e instanceof ReferenceError || e instanceof TypeError; }

		return {
			noGetProtoTrap: !getProtoCalled,
			has0,
			idxOfOk: idxOf === -1 && lastIdxOf === -1,
			cycleShadowOk,
			asyncSubOk,
			superNullThrew,
			superNotCtorThrew,
			delSuperNullThrew,
		};
	})()`).(map[string]any)
	for k, v := range res {
		if v != true {
			t.Fatalf("SEC-37 Test262 regression check %s = %#v, want true", k, v)
		}
	}
}

