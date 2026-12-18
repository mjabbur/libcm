package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave3A_EvalGlobalIsPresentAndFailClosed(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const desc = Object.getOwnPropertyDescriptor(globalThis, "eval");
		const identOk = typeof eval === "function" &&
			eval === globalThis.eval &&
			eval.length === 1 &&
			eval.name === "eval" &&
			!Object.keys(globalThis).includes("eval") &&
			!!desc && desc.value === eval && desc.writable === true && desc.enumerable === false && desc.configurable === true;

		let notTopThis = false;
		// Verify global reference inside top-level expression without ReferenceError.
		let newThrew = false;
		try { new eval("1"); } catch (e) { newThrew = e instanceof TypeError; }
		let reflectThrew = false;
		try { Reflect.construct(function () {}, [], eval); } catch (e) { reflectThrew = e instanceof TypeError; }
		notTopThis = (globalThis !== eval);
		return { identOk, notTopThis, newThrew, reflectThrew };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}

	// Verify top-level `this === eval` evaluates cleanly without ReferenceError.
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.EvalJSON(`this === eval`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("this === eval failed: %v", err)
	}
	if res != false {
		t.Fatalf("this === eval = %#v, want false", res)
	}

	// Fail-closed invariant: direct and indirect calls must always return ErrUnsupportedSyntax.
	for _, src := range []string{
		`eval("1 + 1")`,
		`eval?.("1 + 1")`,
		`(0, eval)("1 + 1")`,
		`const e = eval; e("1 + 1")`,
		`globalThis.eval("1 + 1")`,
		`eval.call(undefined, "1 + 1")`,
		`eval.apply(undefined, ["1 + 1"])`,
		`Reflect.apply(eval, undefined, ["1 + 1"])`,
		`const e = eval; try { e("1 + 1"); } catch (err) { globalThis.caught = err; }`,
	} {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatalf("vm.New: %v", err)
		}
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrUnsupportedSyntax) {
			t.Fatalf("%q: expected ErrUnsupportedSyntax, got %v", src, err)
		}
	}
}

func TestWave3A_EscapeAndUnescape(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const descEsc = Object.getOwnPropertyDescriptor(globalThis, "escape");
		const descUnesc = Object.getOwnPropertyDescriptor(globalThis, "unescape");
		const metaOk = typeof escape === "function" && typeof unescape === "function" &&
			escape.length === 1 && escape.name === "escape" &&
			unescape.length === 1 && unescape.name === "unescape" &&
			!!descEsc && !descEsc.enumerable && descEsc.writable && descEsc.configurable &&
			!!descUnesc && !descUnesc.enumerable && descUnesc.writable && descUnesc.configurable;

		const safe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789@*_+-./";
		const safeOk = escape(safe) === safe && unescape(safe) === safe;
		const undefOk = escape() === "undefined" && unescape() === "undefined";
		const asciiOk = escape("a b?c!\xFF") === "a%20b%3Fc%21%FF" &&
			unescape("a%20b%3fc%21%ff") === "a b?c!\xFF";
		const unicodeOk = escape("€😀") === "%u20AC%uD83D%uDE00" &&
			unescape("%u20ac%ud83d%ude00") === "€😀";
		const malformedOk = unescape("%") === "%" &&
			unescape("%2") === "%2" &&
			unescape("%GZ") === "%GZ" &&
			unescape("%u123") === "%u123" &&
			unescape("%u12%41") === "%u12A";

		let symEscThrew = false;
		try { escape(Symbol("x")); } catch (e) { symEscThrew = e instanceof TypeError; }
		let symUnescThrew = false;
		try { unescape(Symbol("x")); } catch (e) { symUnescThrew = e instanceof TypeError; }

		return { metaOk, safeOk, undefOk, asciiOk, unicodeOk, malformedOk, symEscThrew, symUnescThrew };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave3A_SymbolUnscopables(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const symDesc = Object.getOwnPropertyDescriptor(Symbol, "unscopables");
		const symOk = typeof Symbol.unscopables === "symbol" &&
			Symbol.unscopables.description === "Symbol.unscopables" &&
			String(Symbol.unscopables) === "Symbol(Symbol.unscopables)" &&
			Symbol.keyFor(Symbol.unscopables) === undefined &&
			!!symDesc && !symDesc.writable && !symDesc.enumerable && !symDesc.configurable;

		const arrDesc = Object.getOwnPropertyDescriptor(Array.prototype, Symbol.unscopables);
		const arrDescOk = !!arrDesc && !arrDesc.writable && !arrDesc.enumerable && arrDesc.configurable;

		const u = Array.prototype[Symbol.unscopables];
		const protoIsNull = Object.getPrototypeOf(u) === null;
		const expected = [
			"at", "copyWithin", "entries", "fill", "find", "findIndex",
			"findLast", "findLastIndex", "flat", "flatMap", "includes",
			"keys", "toReversed", "toSorted", "toSpliced", "values",
		];
		const propsOk = expected.every((k) => {
			const d = Object.getOwnPropertyDescriptor(u, k);
			return !!d && d.value === true && d.writable === true && d.enumerable === true && d.configurable === true;
		});
		const withAbsent = !("with" in u);

		return { symOk, arrDescOk, protoIsNull, propsOk, withAbsent };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave3A_ToLocaleStringMethods(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const objDesc = Object.getOwnPropertyDescriptor(Object.prototype, "toLocaleString");
		const objMetaOk = !!objDesc && objDesc.writable && !objDesc.enumerable && objDesc.configurable &&
			Object.prototype.toLocaleString.length === 0 && Object.prototype.toLocaleString.name === "toLocaleString";

		const objOk = ({}).toLocaleString() === "[object Object]" &&
			({ toString() { return "custom"; } }).toLocaleString() === "custom" &&
			("hello").toLocaleString() === "hello" &&
			(true).toLocaleString() === "true" &&
			(new Map()).toLocaleString() === "[object Map]" &&
			(new Set()).toLocaleString() === "[object Set]" &&
			(/ab/g).toLocaleString() === "/ab/g" &&
			(new Error("boom")).toLocaleString() === "Error: boom" &&
			Object.prototype.toLocaleString.call(42) === "42";

		let nullThrew = false;
		try { Object.prototype.toLocaleString.call(null); } catch (e) { nullThrew = e instanceof TypeError; }
		let undefThrew = false;
		try { Object.prototype.toLocaleString.call(undefined); } catch (e) { undefThrew = e instanceof TypeError; }
		let badToStrThrew = false;
		try { ({ toString: 123 }).toLocaleString(); } catch (e) { badToStrThrew = e instanceof TypeError; }

		// Array.prototype.toLocaleString with mixed elements, sparse holes, and 0-arg element invocation (ES262 non-Intl402)
		const sparse = [1, "a", true, { toLocaleString(...args) { return "obj:" + args.length; } }, null, undefined];
		sparse.length = 7;
		sparse[7] = 2n;
		const arrOk = sparse.toLocaleString("pt") === "1,a,true,obj:0,,,,2";

		// %TypedArray%.prototype.toLocaleString
		const taProto = Object.getPrototypeOf(Uint8Array.prototype);
		const taDesc = Object.getOwnPropertyDescriptor(taProto, "toLocaleString");
		const taMetaOk = !!taDesc && taDesc.writable && !taDesc.enumerable && taDesc.configurable &&
			taProto.toLocaleString.length === 0 && taProto.toLocaleString.name === "toLocaleString";
		const taOk = new Uint8Array([1, 2, 3]).toLocaleString() === "1,2,3" &&
			new Int32Array(0).toLocaleString() === "" &&
			new Float32Array([1.5, 2.5]).toLocaleString() === "1.5,2.5" &&
			new BigInt64Array([-5n, 10n]).toLocaleString() === "-5,10";

		let taBadThisThrew = false;
		try { taProto.toLocaleString.call([1, 2]); } catch (e) { taBadThisThrew = e instanceof TypeError; }

		return { objMetaOk, objOk, nullThrew, undefThrew, badToStrThrew, arrOk, taMetaOk, taOk, taBadThisThrew };
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave3A_BigInt64AndBigUint64Arrays(t *testing.T) {
	got := evalWave2C(t, `(() => {
		const ctorsOk = typeof BigInt64Array === "function" &&
			typeof BigUint64Array === "function" &&
			BigInt64Array.BYTES_PER_ELEMENT === 8 &&
			BigUint64Array.BYTES_PER_ELEMENT === 8 &&
			BigInt64Array.prototype.BYTES_PER_ELEMENT === 8 &&
			BigUint64Array.prototype.BYTES_PER_ELEMENT === 8 &&
			Object.getPrototypeOf(BigInt64Array) === Object.getPrototypeOf(Uint8Array) &&
			Object.getPrototypeOf(BigInt64Array.prototype) === Object.getPrototypeOf(Uint8Array.prototype);

		// Wrapping semantics (two's complement mod 2^64)
		const i64 = BigInt64Array.of(-1n, 2n ** 63n, (2n ** 64n) - 1n, 42n);
		const u64 = BigUint64Array.of(-1n, 2n ** 64n, 2n ** 63n);
		const wrapOk = i64.length === 4 && i64.byteLength === 32 &&
			i64[0] === -1n &&
			i64[1] === -(2n ** 63n) &&
			i64[2] === -1n &&
			i64[3] === 42n &&
			u64[0] === (2n ** 64n) - 1n &&
			u64[1] === 0n &&
			u64[2] === 2n ** 63n;

		// ArrayBuffer sharing with DataView
		const ab = new ArrayBuffer(16);
		const viewI = new BigInt64Array(ab);
		const dv = new DataView(ab);
		viewI[0] = -2n;
		viewI[1] = 1234567890123456789n;
		const bufShareOk = dv.getBigInt64(0, true) === -2n &&
			dv.getBigInt64(8, true) === 1234567890123456789n;

		// Conversion & error rules
		const validStr = new BigInt64Array(["100", true, "0xff", false, "-10"]);
		const convOk = validStr[0] === 100n && validStr[1] === 1n && validStr[2] === 255n && validStr[3] === 0n && validStr[4] === -10n;
		let badHexStrThrew = false;
		try { new BigInt64Array(["-0x10"]); } catch (e) { badHexStrThrew = e instanceof SyntaxError; }

		let numElemThrew = false;
		try { i64[0] = 1; } catch (e) { numElemThrew = e instanceof TypeError; }
		let numCtorElemThrew = false;
		try { new BigInt64Array([1]); } catch (e) { numCtorElemThrew = e instanceof TypeError; }
		let bigLenThrew = false;
		try { new BigInt64Array(2n); } catch (e) { bigLenThrew = e instanceof TypeError; }
		let mixTaCtorThrew = false;
		try { new Uint8Array(i64); } catch (e) { mixTaCtorThrew = e instanceof TypeError; }
		let mixTaSetThrew = false;
		try { new Uint8Array(4).set(i64); } catch (e) { mixTaSetThrew = e instanceof TypeError; }

		// Methods: from, slice, subarray, set, fill, sort, toSorted, reverse, toReversed, with, map, filter, reduce, join, iterators
		const mapped = BigInt64Array.from([3n, -1n, 2n], x => x * 2n);
		const sorted = mapped.toSorted();
		const reversed = sorted.toReversed();
		const withOne = sorted.with(1, 99n);
		const filtered = sorted.filter(x => x > 0n);
		const sum = sorted.reduce((a, b) => a + b, 0n);
		const filled = new BigInt64Array(3).fill(7n, 1, 3);
		const copied = new BigUint64Array(i64);
		const methodsOk = sorted.join(",") === "-2,4,6" &&
			reversed.join(",") === "6,4,-2" &&
			withOne.join(",") === "-2,99,6" &&
			filtered.join(",") === "4,6" &&
			sum === 8n &&
			filled.join(",") === "0,7,7" &&
			copied[0] === (2n ** 64n) - 1n &&
			sorted.includes(-2n) && sorted.indexOf(6n) === 2 &&
			[...sorted].length === 3;

		return {
			ctorsOk,
			wrapOk,
			bufShareOk,
			convOk,
			badHexStrThrew,
			numElemThrew,
			numCtorElemThrew,
			bigLenThrew,
			mixTaCtorThrew,
			mixTaSetThrew,
			methodsOk,
		};
	})()`)
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave3A_BaseImageRoundTrip(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	src := `
		const ta = new BigInt64Array([-42n, 99n]);
		const ack = await Promise.resolve("ok-resumed");
		return JSON.stringify({
			hasEval: typeof eval === "function",
			unscop: Array.prototype[Symbol.unscopables].flat,
			esc: unescape(escape("hi!")),
			objLocale: ({ toString() { return "ok"; } }).toLocaleString(),
			taLocale: ta.toLocaleString(),
			ack,
		});
	`
	goRes, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	want := `{"hasEval":true,"unscop":true,"esc":"hi!","objLocale":"ok","taLocale":"-42,99","ack":"ok-resumed"}`
	if goRes != want {
		t.Fatalf("got %v, want %s", goRes, want)
	}
}
