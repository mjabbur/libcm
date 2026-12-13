package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave5B(t *testing.T, src string) map[string]any {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON error: %v", err)
	}
	got, ok := gotAny.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %#v", gotAny)
	}
	return got
}

func assertWave5BAllTrue(t *testing.T, got map[string]any) {
	t.Helper()
	for k, v := range got {
		if v != true {
			t.Fatalf("%s = %#v, want true", k, v)
		}
	}
}

func TestWave5B_SetAlgebraMethods(t *testing.T) {
	src := `(() => {
		const s1 = new Set([1, 2]);
		const s2 = new Set([2, 3]);
		const s12 = new Set([1, 2]);
		const s123 = new Set([1, 2, 3]);
		const s34 = new Set([3, 4]);
		const m1 = new Map([[2, "two"], [3, "three"]]);

		const origAdd = Set.prototype.add;
		let addCalls = 0;
		Set.prototype.add = function(...rest) {
			addCalls++;
			return origAdd.apply(this, rest);
		};

		const u = [...s1.union(s2)];
		const inter = [...s1.intersection(s2)];
		const interSelf = [...s1.intersection(s1)];
		const interMap = [...s1.intersection(m1)];
		const diff = [...s1.difference(s2)];
		const diffMap = [...s1.difference(m1)];
		const symDiff = [...s1.symmetricDifference(s2)];
		const subTrue = s12.isSubsetOf(s123);
		const subFalse = s1.isSubsetOf(s2);
		const supTrue = s123.isSupersetOf(s1);
		const supFalse = s1.isSupersetOf(s2);
		const disjTrue = s12.isDisjointFrom(s34);
		const disjFalse = s1.isDisjointFrom(m1);

		Set.prototype.add = origAdd;

		// -0 normalization to +0 in set methods
		const negZeroLike = {
			size: 1,
			has() { return false; },
			keys() { return [-0].values(); },
		};
		const uNegZero = [...new Set([1]).union(negZeroLike)];
		const negZeroNormalized = uNegZero.length === 2 && Object.is(uNegZero[1], +0);

		// Negative size throws RangeError, NaN size throws TypeError
		let negSizeRangeErr = false;
		try { s1.union({ size: -1, has() {}, keys() { return [].values(); } }); } catch (e) { negSizeRangeErr = e instanceof RangeError; }
		let nanSizeTypeErr = false;
		try { s1.union({ size: NaN, has() {}, keys() { return [].values(); } }); } catch (e) { nanSizeTypeErr = e instanceof TypeError; }

		// Set.prototype.keys === Set.prototype.values and Set.prototype.entries
		const entriesOk = JSON.stringify([...s1.entries()]) === "[[1,1],[2,2]]";

		// Early-exit closes iterator on isSupersetOf / isDisjointFrom
		let closedSup = 0;
		const supLike = {
			size: 2,
			has() { return true; },
			keys() {
				return {
					next() { return { done: false, value: 99 }; },
					return() { closedSup++; return {}; },
				};
			},
		};
		const supClosedRes = new Set([1, 2, 3]).isSupersetOf(supLike);

		return {
			addNotCalled: addCalls === 0,
			unionOk: JSON.stringify(u) === "[1,2,3]",
			interOk: JSON.stringify(inter) === "[2]",
			interSelfOk: JSON.stringify(interSelf) === "[1,2]",
			interMapOk: JSON.stringify(interMap) === "[2]",
			diffOk: JSON.stringify(diff) === "[1]",
			diffMapOk: JSON.stringify(diffMap) === "[1]",
			symDiffOk: JSON.stringify(symDiff) === "[1,3]",
			subOk: subTrue && !subFalse,
			supOk: supTrue && !supFalse,
			disjOk: disjTrue && !disjFalse,
			negZeroNormalized,
			negSizeRangeErr,
			nanSizeTypeErr,
			keysAliasOk: Set.prototype.keys === Set.prototype.values,
			entriesOk,
			supClosedOk: supClosedRes === false && closedSup === 1,
		};
	})()`

	assertWave5BAllTrue(t, evalWave5B(t, src))

	// Verify BaseImage compatibility (no outer VM closure capture).
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v2, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	got2, err := v2.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("NewFromBase EvalJSON: %v", err)
	}
	assertWave5BAllTrue(t, got2.(map[string]any))
}

func TestWave5B_PromiseTryAndErrorIsError(t *testing.T) {
	got := evalWave5B(t, `(async () => {
		const v1 = await Promise.try((a, b) => a + b, 20, 22);
		let caught = "";
		try {
			await Promise.try(() => { throw new RangeError("boom"); });
		} catch (e) {
			caught = e.name + ":" + e.message;
		}
		let nonCtorThrew = false;
		try { Promise.try.call({}, () => 1); } catch (e) { nonCtorThrew = e instanceof TypeError; }

		class SubPromise extends Promise {}
		const sentinel = SubPromise.resolve(7);
		const unwrapped = SubPromise.try(() => sentinel);
		const subRes = await SubPromise.try(() => 99);

		class CustomErr extends Error {}
		return {
			lenOk: Promise.try.length === 1 && Promise.try.name === "try",
			valOk: v1 === 42,
			caughtOk: caught === "RangeError:boom",
			nonCtorThrew,
			sentinelIsSub: sentinel instanceof SubPromise,
			avoidsWrap: unwrapped === sentinel,
			subResOk: subRes === 99,
			isErrorOk: Error.isError(new Error("x")) && Error.isError(new CustomErr("y")) && !Error.isError({}) && !Error.isError(null),
		};
	})()`)
	assertWave5BAllTrue(t, got)
}

func TestWave5B_RegExpEscapeAndMathSumPrecise(t *testing.T) {
	got := evalWave5B(t, `(() => {
		let nonStrThrew = false;
		try { RegExp.escape(123); } catch (e) { nonStrThrew = e instanceof TypeError; }

		let nonNumThrew = false;
		let closedIter = 0;
		const badIter = {
			[Symbol.iterator]() {
				return {
					next() { return { done: false, value: {} }; },
					return() { closedIter++; return {}; },
				};
			},
		};
		try { Math.sumPrecise(badIter); } catch (e) { nonNumThrew = e instanceof TypeError; }

		return {
			reDescOk: RegExp.escape.length === 1 && RegExp.escape.name === "escape",
			reInitDigit: RegExp.escape("123") === "\\x3123",
			reInitAlpha: RegExp.escape("abc") === "\\x61bc",
			reSyntax: RegExp.escape("a.b+c*d?/e") === "\\x61\\.b\\+c\\*d\\?\\/e",
			reCtrl: RegExp.escape("\t\n\v\f\r") === "\\t\\n\\v\\f\\r",
			rePunct: RegExp.escape(",-=<>") === "\\x2c\\x2d\\x3d\\x3c\\x3e",
			reWS: RegExp.escape("\u0020\u00a0\u2028\u2029\ufeff") === "\\x20\\xa0\\u2028\\u2029\\ufeff",
			reNonStr: nonStrThrew,
			sumDescOk: Math.sumPrecise.length === 1 && Math.sumPrecise.name === "sumPrecise",
			sumCancel: Math.sumPrecise([1e308, 1e308, 0.1, 0.1, 1e30, 0.1, -1e30, -1e308, -1e308]) === 0.30000000000000004,
			sumEmptyNegZero: Object.is(Math.sumPrecise([]), -0),
			sumNegZero: Object.is(Math.sumPrecise([-0, -0]), -0),
			sumPosZero: Object.is(Math.sumPrecise([-0, +0]), +0),
			sumInfNaN: Number.isNaN(Math.sumPrecise([Infinity, -Infinity])),
			sumNonNumClosed: nonNumThrew && closedIter === 1,
		};
	})()`)
	assertWave5BAllTrue(t, got)
}

func TestWave5B_ArrayToStringIteratorsAndNumberToString(t *testing.T) {
	got := evalWave5B(t, `(() => {
		// Array.prototype.toString falls back to intrinsic %Object.prototype.toString%
		const origObjToString = Object.prototype.toString;
		delete Object.prototype.toString;
		const arrTagFallback = Array.prototype.toString.call({ join: null }) === "[object Object]" &&
			Array.prototype.toString.call({ [Symbol.toStringTag]: "Foo", join: 123 }) === "[object Foo]";
		const origSetTag = Object.getOwnPropertyDescriptor(Set.prototype, Symbol.toStringTag);
		delete Set.prototype[Symbol.toStringTag];
		const deletedSetTag = Array.prototype.toString.call(new Set()) === "[object Object]";
		Object.defineProperty(Set.prototype, Symbol.toStringTag, origSetTag);
		Object.defineProperty(Object.prototype, "toString", { value: origObjToString, writable: true, enumerable: false, configurable: true });

		// Iterator prototypes, descriptors, receiver validation, and exhaustion
		const iterProto = Object.getPrototypeOf(Object.getPrototypeOf([][Symbol.iterator]()));
		const arrIter = [1][Symbol.iterator]();
		const strIter = "a"[Symbol.iterator]();
		const mapIter = new Map([[1, 2]])[Symbol.iterator]();
		const setIter = new Set([1])[Symbol.iterator]();
		const arrIterProto = Object.getPrototypeOf(arrIter);
		const strIterProto = Object.getPrototypeOf(strIter);
		const mapIterProto = Object.getPrototypeOf(mapIter);
		const setIterProto = Object.getPrototypeOf(setIter);

		const protosOk = Object.getPrototypeOf(arrIterProto) === iterProto &&
			Object.getPrototypeOf(strIterProto) === iterProto &&
			Object.getPrototypeOf(mapIterProto) === iterProto &&
			Object.getPrototypeOf(setIterProto) === iterProto &&
			arrIterProto[Symbol.toStringTag] === "Array Iterator" &&
			strIterProto[Symbol.toStringTag] === "String Iterator" &&
			mapIterProto[Symbol.toStringTag] === "Map Iterator" &&
			setIterProto[Symbol.toStringTag] === "Set Iterator";

		const ownNextMissing = !Object.prototype.hasOwnProperty.call(arrIter, "next") &&
			!Object.prototype.hasOwnProperty.call(strIter, "next") &&
			!Object.prototype.hasOwnProperty.call(mapIter, "next") &&
			!Object.prototype.hasOwnProperty.call(setIter, "next");

		const nextDescOk = arrIterProto.next.length === 0 && arrIterProto.next.name === "next" &&
			strIterProto.next.length === 0 && strIterProto.next.name === "next" &&
			mapIterProto.next.length === 0 && mapIterProto.next.name === "next" &&
			setIterProto.next.length === 0 && setIterProto.next.name === "next";

		let badRecvThrew = false;
		try { arrIterProto.next.call(setIter); } catch (e) { badRecvThrew = e instanceof TypeError; }

		const mutArr = [1];
		const mutIt = mutArr[Symbol.iterator]();
		mutIt.next();
		mutIt.next(); // exhausted
		mutArr.push(2);
		const staysDone = mutIt.next().done === true;

		// Number.prototype.toString
		let rangeErrLow = false;
		try { (10).toString(1); } catch (e) { rangeErrLow = e instanceof RangeError; }
		let rangeErrInf = false;
		try { NaN.toString(Infinity); } catch (e) { rangeErrInf = e instanceof RangeError; }
		let nonNumReceiverThrew = false;
		try { Number.prototype.toString.call({}); } catch (e) { nonNumReceiverThrew = e instanceof TypeError; }
		let poisonedThrew = false;
		try { (0).toString({ valueOf() { throw new SyntaxError("poison"); } }); } catch (e) { poisonedThrew = e instanceof SyntaxError; }

		return {
			arrTagFallback,
			deletedSetTag,
			protosOk,
			ownNextMissing,
			nextDescOk,
			badRecvThrew,
			staysDone,
			numProtoToStr: Number.prototype.toString(15) === "0" && Number.prototype.toString.length === 1,
			rangeErrLow,
			rangeErrInf,
			nonNumReceiverThrew,
			poisonedThrew,
		};
	})()`)
	assertWave5BAllTrue(t, got)
}
