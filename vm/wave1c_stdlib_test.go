package vm_test

import (
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave1CErrorsAggregateAndURI(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const u = new URIError("bad uri", { cause: 42 });
		const ev = new EvalError("eval disabled", { cause: { code: "E1" } });
		const base = new Error();
		const agg = new AggregateError(new Set(["a", "b"]), "two", { cause: "root" });

		let aggNoArgThrew = false;
		try { new AggregateError(); } catch (e) { aggNoArgThrew = e instanceof TypeError; }
		let aggNullThrew = false;
		try { new AggregateError(null); } catch (e) { aggNullThrew = e instanceof TypeError; }
		let aggSymMsgThrew = false;
		try { new AggregateError([], Symbol("s")); } catch (e) { aggSymMsgThrew = e instanceof TypeError; }
		let errSymMsgThrew = false;
		try { new Error(Symbol("s")); } catch (e) { errSymMsgThrew = e instanceof TypeError; }

		const encoded = encodeURI("https://example.com/a b?q=😀#top");
		const decoded = decodeURI(encoded);
		const compEnc = encodeURIComponent("a=1&b=😀/2");
		const compDec = decodeURIComponent(compEnc);

		let badURIThrew = false;
		try { decodeURIComponent("%ZZ"); } catch (e) { badURIThrew = e instanceof URIError; }
		let badUTF8Threw = false;
		try { decodeURI("%E0%A4%A"); } catch (e) { badUTF8Threw = e instanceof URIError; }

		return {
			uIsErr: u instanceof Error && u instanceof URIError,
			uName: u.name,
			uMsg: u.message,
			uCause: u.cause,
			uProto: Object.getPrototypeOf(URIError) === Error,
			evIsErr: ev instanceof Error && ev instanceof EvalError,
			evCauseCode: ev.cause.code,
			baseHasOwnMsg: Object.hasOwn(base, "message"),
			baseHasOwnName: Object.hasOwn(base, "name"),
			baseMsg: base.message,
			baseName: base.name,
			baseKeysLen: Object.keys(base).length,
			aggKeysLen: Object.keys(agg).length,
			aggErrors: agg.errors.join(","),
			aggCause: agg.cause,
			aggProto: Object.getPrototypeOf(AggregateError) === Error,
			aggLen: AggregateError.length,
			aggNoArgThrew,
			aggNullThrew,
			aggSymMsgThrew,
			errSymMsgThrew,
			isErrTrue: Error.isError(u) && Error.isError(agg),
			isErrFalse: !Error.isError({}) && !Error.isError(123),
			encoded,
			decoded,
			compEnc,
			compDec,
			badURIThrew,
			badUTF8Threw,
		};
	})()`).(map[string]any)

	boolKeys := []string{
		"uIsErr", "uProto", "evIsErr", "aggProto",
		"aggNoArgThrew", "aggNullThrew", "aggSymMsgThrew", "errSymMsgThrew",
		"isErrTrue", "isErrFalse", "badURIThrew", "badUTF8Threw",
	}
	for _, k := range boolKeys {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if got["uName"] != "URIError" || got["uMsg"] != "bad uri" || got["uCause"] != float64(42) {
		t.Fatalf("URIError mismatch: %#v", got)
	}
	if got["evCauseCode"] != "E1" {
		t.Fatalf("EvalError cause mismatch: %#v", got["evCauseCode"])
	}
	if got["baseHasOwnMsg"] != false || got["baseHasOwnName"] != false || got["baseMsg"] != "" || got["baseName"] != "Error" {
		t.Fatalf("base Error mismatch: %#v", got)
	}
	if got["baseKeysLen"] != float64(0) || got["aggKeysLen"] != float64(0) {
		t.Fatalf("error own enumerable keys should be 0: base=%v agg=%v", got["baseKeysLen"], got["aggKeysLen"])
	}
	if got["aggErrors"] != "a,b" || got["aggCause"] != "root" || got["aggLen"] != float64(2) {
		t.Fatalf("AggregateError mismatch: %#v", got)
	}
	if got["encoded"] != "https://example.com/a%20b?q=%F0%9F%98%80#top" || got["decoded"] != "https://example.com/a b?q=😀#top" {
		t.Fatalf("encodeURI/decodeURI mismatch: %#v / %#v", got["encoded"], got["decoded"])
	}
	if got["compEnc"] != "a%3D1%26b%3D%F0%9F%98%80%2F2" || got["compDec"] != "a=1&b=😀/2" {
		t.Fatalf("encodeURIComponent/decodeURIComponent mismatch: %#v / %#v", got["compEnc"], got["compDec"])
	}
}

func TestWave1CFloat16AndTypedArrayExtensions(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const f16 = new Float16Array([1.5, -0, 65504, 65520, 2 ** -24, 1 + 2 ** -11, 1 + 3 * (2 ** -11), NaN]);
		const dv = new DataView(new ArrayBuffer(4));
		dv.setFloat16(0, 1.5, true);
		dv.setFloat16(2, -2.25, false);

		const taCtor = Object.getPrototypeOf(Float16Array);
		let abstractThrew = false;
		try { new taCtor(); } catch (e) { abstractThrew = e instanceof TypeError; }

		const fromArrLike = Uint8Array.from({ length: 3, 0: 10, 1: 20, 2: 30 }, x => x + 1);
		const ofF16 = Float16Array.of(0.5, 1.5, 2.5);
		const ctorArrLike = new Int16Array({ length: 2, 0: -5, 1: 9 });

		const a = new Float32Array([3, NaN, -0, +0, -2, 1]);
		const sortedCopy = a.toSorted();
		const reversedCopy = new Int32Array([1, 2, 3]).toReversed();
		const withCopy = new Int32Array([10, 20, 30]).with(1, 99);
		const cw = new Uint8Array([1, 2, 3, 4, 5]);
		cw.copyWithin(0, 3, 5);

		return {
			bpe: Float16Array.BYTES_PER_ELEMENT,
			sameTACtor: taCtor === Object.getPrototypeOf(Uint8Array),
			abstractThrew,
			f0: f16[0],
			negZero: Object.is(f16[1], -0),
			f2: f16[2],
			f3Inf: f16[3] === Infinity,
			f4Subnormal: f16[4] === 2 ** -24,
			f5EvenDown: f16[5] === 1,
			f6EvenUp: f16[6] === 1 + 2 ** -9,
			f7NaN: Number.isNaN(f16[7]),
			f16roundNegZero: Object.is(Math.f16round(-0), -0),
			f16roundVal: Math.f16round(1.337) === f16[0] ? false : Math.f16round(1.5) === 1.5,
			dvLE: dv.getFloat16(0, true),
			dvBE: dv.getFloat16(2, false),
			fromJoin: fromArrLike.join(","),
			ofJoin: ofF16.join(","),
			ctorArrLikeJoin: ctorArrLike.join(","),
			atNeg: withCopy.at(-1),
			findVal: withCopy.find(x => x > 15),
			findLastVal: withCopy.findLast(x => x > 15),
			findIdx: withCopy.findIndex(x => x === 99),
			findLastIdx: new Uint8Array([5, 10, 5]).findLastIndex(x => x === 5),
			someTrue: withCopy.some(x => x === 99),
			everyTrue: withCopy.every(x => x > 0),
			reduceR: new Uint8Array([1, 2, 3]).reduceRight((acc, x) => acc + String(x), ""),
			lastIdx: new Uint8Array([1, 2, 1, 3]).lastIndexOf(1),
			sortedNegZeroFirst: sortedCopy[0] === -2 && Object.is(sortedCopy[1], -0) && Object.is(sortedCopy[2], 0) && sortedCopy[3] === 1 && sortedCopy[4] === 3 && Number.isNaN(sortedCopy[5]),
			reversedJoin: reversedCopy.join(","),
			withJoin: withCopy.join(","),
			cwJoin: cw.join(","),
			keysArr: Array.from(new Uint8Array([7, 8]).keys()).join(","),
			entriesArr: Array.from(new Uint8Array([7, 8]).entries()).map(e => e.join(":")).join(","),
			iterSame: Uint8Array.prototype[Symbol.iterator] === Uint8Array.prototype.values,
		};
	})()`).(map[string]any)

	boolKeys := []string{
		"sameTACtor", "abstractThrew", "negZero", "f3Inf", "f4Subnormal",
		"f5EvenDown", "f6EvenUp", "f7NaN", "f16roundNegZero", "f16roundVal",
		"someTrue", "everyTrue", "sortedNegZeroFirst", "iterSame",
	}
	for _, k := range boolKeys {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if got["bpe"] != float64(2) || got["f0"] != 1.5 || got["f2"] != float64(65504) {
		t.Fatalf("Float16Array values mismatch: %#v", got)
	}
	if got["dvLE"] != 1.5 || got["dvBE"] != -2.25 {
		t.Fatalf("DataView Float16 mismatch: le=%v be=%v", got["dvLE"], got["dvBE"])
	}
	if got["fromJoin"] != "11,21,31" || got["ofJoin"] != "0.5,1.5,2.5" || got["ctorArrLikeJoin"] != "-5,9" {
		t.Fatalf("TypedArray from/of/ctor mismatch: %#v", got)
	}
	if got["atNeg"] != float64(30) || got["findVal"] != float64(99) || got["findLastVal"] != float64(30) ||
		got["findIdx"] != float64(1) || got["findLastIdx"] != float64(2) ||
		got["reduceR"] != "321" || got["lastIdx"] != float64(2) ||
		got["reversedJoin"] != "3,2,1" || got["withJoin"] != "10,99,30" ||
		got["cwJoin"] != "4,5,3,4,5" || got["keysArr"] != "0,1" || got["entriesArr"] != "0:7,1:8" {
		t.Fatalf("TypedArray prototype methods mismatch: %#v", got)
	}
}

func TestWave1CArrayFromAsyncAndArrayMethods(t *testing.T) {
	got := evalAsyncJSON(t, `
		async function* gen() {
			yield 10;
			yield await Promise.resolve(20);
			yield 30;
		}
		const fromGen = await Array.fromAsync(gen(), async (x, i) => x + i);
		const fromSyncPromises = await Array.fromAsync([Promise.resolve(1), 2, Promise.resolve(3)]);
		const fromArrayLike = await Array.fromAsync({ length: 2, 0: Promise.resolve("a"), 1: "b" }, s => s.toUpperCase());
		const fromStr = await Array.fromAsync("hi");

		let rejNull = false;
		try { await Array.fromAsync(null); } catch (e) { rejNull = e instanceof TypeError; }
		let rejMap = false;
		try { await Array.fromAsync([1], 123); } catch (e) { rejMap = e instanceof TypeError; }

		let closedOnErr = false;
		const customAsync = {
			[Symbol.asyncIterator]() {
				return {
					async next() { return { value: 1, done: false }; },
					async return() { closedOnErr = true; return { value: undefined, done: true }; },
				};
			},
		};
		let rejCallback = false;
		try {
			await Array.fromAsync(customAsync, () => { throw new Error("stop"); });
		} catch (e) {
			rejCallback = e.message === "stop";
		}

		const base = [1, 2, 3, 4];
		const filled = [0, 0, 0, 0].fill(7, 1, 3);
		const cw = [1, 2, 3, 4, 5].copyWithin(1, 3);
		return {
			fromGen,
			fromSyncPromises,
			fromArrayLike,
			fromStr,
			rejNull,
			rejMap,
			rejCallback,
			closedOnErr,
			keys: Array.from(base.keys()),
			entries: Array.from(base.entries()),
			iterSame: Array.prototype[Symbol.iterator] === Array.prototype.values,
			filled,
			cw,
			findLast: base.findLast(x => x < 4),
			findLastIdx: [5, 10, 5, 2].findLastIndex(x => x === 5),
			toRev: base.toReversed(),
			toSort: [10, 2, 1].toSorted(),
			toSpl: base.toSpliced(1, 2, 99),
			withRes: base.with(-1, 42),
			baseUnchanged: base.join(",") === "1,2,3,4",
		};
	`).(map[string]any)

	for _, k := range []string{"rejNull", "rejMap", "rejCallback", "closedOnErr", "iterSame", "baseUnchanged"} {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if !reflect.DeepEqual(got["fromGen"], []any{float64(10), float64(21), float64(32)}) {
		t.Fatalf("fromGen = %#v", got["fromGen"])
	}
	if !reflect.DeepEqual(got["fromSyncPromises"], []any{float64(1), float64(2), float64(3)}) {
		t.Fatalf("fromSyncPromises = %#v", got["fromSyncPromises"])
	}
	if !reflect.DeepEqual(got["fromArrayLike"], []any{"A", "B"}) {
		t.Fatalf("fromArrayLike = %#v", got["fromArrayLike"])
	}
	if !reflect.DeepEqual(got["fromStr"], []any{"h", "i"}) {
		t.Fatalf("fromStr = %#v", got["fromStr"])
	}
	if !reflect.DeepEqual(got["filled"], []any{float64(0), float64(7), float64(7), float64(0)}) {
		t.Fatalf("filled = %#v", got["filled"])
	}
	if !reflect.DeepEqual(got["cw"], []any{float64(1), float64(4), float64(5), float64(4), float64(5)}) {
		t.Fatalf("copyWithin = %#v", got["cw"])
	}
	if !reflect.DeepEqual(got["toRev"], []any{float64(4), float64(3), float64(2), float64(1)}) ||
		!reflect.DeepEqual(got["toSort"], []any{float64(1), float64(10), float64(2)}) ||
		!reflect.DeepEqual(got["toSpl"], []any{float64(1), float64(99), float64(4)}) ||
		!reflect.DeepEqual(got["withRes"], []any{float64(1), float64(2), float64(3), float64(42)}) {
		t.Fatalf("non-mutating array methods mismatch: %#v", got)
	}
	if got["findLast"] != float64(3) || got["findLastIdx"] != float64(2) {
		t.Fatalf("findLast/findLastIndex mismatch: %#v / %#v", got["findLast"], got["findLastIdx"])
	}
}

func TestWave1CIteratorHelpersAndAsyncProto(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		let abstractThrew = false;
		try { new Iterator(); } catch (e) { abstractThrew = e instanceof TypeError; }

		class RangeIter extends Iterator {
			constructor(n) { super(); this.i = 0; this.n = n; }
			next() { return this.i < this.n ? { value: this.i++, done: false } : { value: undefined, done: true }; }
		}
		const sub = new RangeIter(4);

		function* nats() { let i = 1; while (true) yield i++; }
		const pipeline = nats().drop(1).filter(x => x % 2 === 0).map(x => x * 10).take(3).toArray();

		let closedCount = 0;
		const srcObj = {
			i: 0,
			next() { return { value: ++this.i, done: false }; },
			return() { closedCount++; return { value: undefined, done: true }; },
		};
		const fromPlain = Iterator.from(srcObj);
		const taken = fromPlain.take(2).toArray();

		const fm = [1, 2, 3].values().flatMap(x => [x, x * 2]).toArray();
		const red = [1, 2, 3, 4].values().reduce((a, b) => a + b);
		const visited = [];
		[10, 20].values().forEach((v, idx) => visited.push(idx + ":" + v));

		let takeNegThrew = false;
		try { [1].values().take(-1); } catch (e) { takeNegThrew = e instanceof RangeError; }
		let dropNaNThrew = false;
		try { [1].values().drop(NaN); } catch (e) { dropNaNThrew = e instanceof RangeError; }

		async function* ag() { yield 1; }
		const asyncIterProto = Object.getPrototypeOf(Object.getPrototypeOf(ag()));

		return {
			abstractThrew,
			subIsIter: sub instanceof Iterator,
			subMapped: sub.map(x => x + 1).toArray().join(","),
			arrIterIsIter: [1].values() instanceof Iterator,
			genIsIter: nats() instanceof Iterator,
			pipeline: pipeline.join(","),
			taken: taken.join(","),
			closedCount,
			fm: fm.join(","),
			red,
			visited: visited.join(","),
			someTrue: [1, 3, 4].values().some(x => x % 2 === 0),
			everyFalse: [2, 4, 5].values().every(x => x % 2 === 0),
			findVal: [1, 4, 6].values().find(x => x > 3),
			takeNegThrew,
			dropNaNThrew,
			toStringTag: Object.prototype.toString.call([1].values()),
			hasAsyncSelfIter: typeof asyncIterProto[Symbol.asyncIterator] === "function",
		};
	})()`).(map[string]any)

	for _, k := range []string{
		"abstractThrew", "subIsIter", "arrIterIsIter", "genIsIter",
		"someTrue", "takeNegThrew", "dropNaNThrew", "hasAsyncSelfIter",
	} {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if got["everyFalse"] != false || got["findVal"] != float64(4) || got["red"] != float64(10) {
		t.Fatalf("consuming helper mismatch: %#v", got)
	}
	if got["subMapped"] != "1,2,3,4" || got["pipeline"] != "20,40,60" || got["taken"] != "1,2" ||
		got["closedCount"] != float64(1) || got["fm"] != "1,2,2,4,3,6" || got["visited"] != "0:10,1:20" ||
		got["toStringTag"] != "[object Array Iterator]" {
		t.Fatalf("iterator pipeline mismatch: %#v", got)
	}
}

func TestWave1CFunctionAndObjectEnhancements(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		function sum() {
			let s = 0;
			for (let i = 0; i < arguments.length; i++) s += arguments[i];
			return s;
		}
		function forward() {
			return sum.apply(null, arguments);
		}
		const applyObj = sum.apply(null, { length: 3, 0: 10, 1: 20, 2: 30 });
		const applyTA = sum.apply(null, new Uint8Array([4, 5, 6]));
		const applySparse = ((a, b) => a === undefined && b === 2).apply(null, [, 2]);

		let applyNonFn = false;
		try { Function.prototype.apply.call(123, null, []); } catch (e) { applyNonFn = e instanceof TypeError; }
		let applyBadArg = false;
		try { sum.apply(null, 42); } catch (e) { applyBadArg = e instanceof TypeError; }
		let callNonFn = false;
		try { Function.prototype.call.call(123, null); } catch (e) { callNonFn = e instanceof TypeError; }
		let hasOwnNullThrew = false;
		try { Object.prototype.hasOwnProperty.call(null, "a"); } catch (e) { hasOwnNullThrew = e instanceof TypeError; }

		function Base() {}
		const child = Object.create(Base.prototype);

		const sealed = Object.seal({ a: 1 });
		sealed.a = 2;
		let sealedDel = false;
		try { delete sealed.a; } catch (e) { sealedDel = true; }
		let sealedAdd = false;
		try { sealed.b = 3; } catch (e) { sealedAdd = true; }

		const sym = Symbol("s");
		const src = { a: 1, [sym]: 2 };
		Object.defineProperty(src, "hidden", { value: 9, enumerable: false, configurable: true });
		const descs = Object.getOwnPropertyDescriptors(src);

		const grpObj = Object.groupBy([1, 2, 3, 4], x => (x % 2 === 0 ? "even" : "odd"));
		const grpMap = Map.groupBy([1, 2], x => (x === 1 ? -0 : +0));

		const arr = [1, 2];
		Object.defineProperty(arr, 2, { value: 3 });

		const forInKeys = [];
		for (const k in {}) forInKeys.push(k);

		return {
			forwardRes: forward(1, 2, 3),
			applyObj,
			applyTA,
			applySparse,
			applyNonFn,
			applyBadArg,
			callNonFn,
			hasOwnNullThrew,
			isProtoTrue: Base.prototype.isPrototypeOf(child),
			isProtoFalse: !Base.prototype.isPrototypeOf(123),
			propEnumA: src.propertyIsEnumerable("a"),
			propEnumHidden: src.propertyIsEnumerable("hidden"),
			propEnumSym: src.propertyIsEnumerable(sym),
			isSealedTrue: Object.isSealed(sealed),
			isSealedFalse: Object.isSealed({}),
			sealedA: sealed.a,
			sealedDel,
			sealedAdd,
			descA: descs.a.value === 1 && descs.a.enumerable === true,
			descHidden: descs.hidden.value === 9 && descs.hidden.enumerable === false,
			descSym: descs[sym].value === 2,
			grpProtoNull: Object.getPrototypeOf(grpObj) === null,
			grpEven: grpObj.even.join(","),
			grpOdd: grpObj.odd.join(","),
			grpMapSize: grpMap.size,
			grpMapZero: grpMap.get(0).join(","),
			arrDef: arr.join(","),
			forInEmpty: forInKeys.length === 0,
			protoKeysEmpty: Object.keys(Array.prototype).length === 0,
		};
	})()`).(map[string]any)

	boolKeys := []string{
		"applySparse", "applyNonFn", "applyBadArg", "callNonFn", "hasOwnNullThrew",
		"isProtoTrue", "isProtoFalse", "propEnumA", "propEnumSym",
		"isSealedTrue", "sealedDel", "sealedAdd",
		"descA", "descHidden", "descSym", "grpProtoNull", "forInEmpty", "protoKeysEmpty",
	}
	for _, k := range boolKeys {
		if got[k] != true {
			t.Fatalf("%s = %#v, want true", k, got[k])
		}
	}
	if got["propEnumHidden"] != false || got["isSealedFalse"] != false {
		t.Fatalf("unexpected false check: %#v", got)
	}
	if got["forwardRes"] != float64(6) || got["applyObj"] != float64(60) || got["applyTA"] != float64(15) {
		t.Fatalf("apply results mismatch: %#v", got)
	}
	if got["sealedA"] != float64(2) || got["grpEven"] != "2,4" || got["grpOdd"] != "1,3" ||
		got["grpMapSize"] != float64(1) || got["grpMapZero"] != "1,2" || got["arrDef"] != "1,2,3" {
		t.Fatalf("object enhancement mismatch: %#v", got)
	}
}

func TestWave1CBaseImageAndGCStress(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	got, err := v.EvalJSON(`(() => {
		const f = new Float16Array(64);
		for (let i = 0; i < f.length; i++) f[i] = i * 0.5;
		const items = Iterator.from(f).filter(x => x >= 10).map(x => x * 2).take(4).toArray();
		const e = new URIError("gc", { cause: items });
		return { count: items.length, first: items[0], causeLen: e.cause.length };
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON under GC stress: %v", err)
	}
	m := got.(map[string]any)
	if m["count"] != float64(4) || m["first"] != float64(20) || m["causeLen"] != float64(4) {
		t.Fatalf("unexpected result under GC stress: %#v", m)
	}
}
