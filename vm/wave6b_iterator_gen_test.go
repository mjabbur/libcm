package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave6B(t *testing.T, src string) map[string]any {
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

func evalWave6BFromBase(t *testing.T, src string) map[string]any {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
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

func assertBoolMapTrue(t *testing.T, got map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		b, ok := got[k].(bool)
		if !ok || !b {
			t.Fatalf("expected %s == true, got %#v (all: %#v)", k, got[k], got)
		}
	}
}

func TestWave6B_IteratorFromWrapForValidIterator(t *testing.T) {
	got := evalWave6B(t, `(() => {
		const res = {};

		// 1. Throwing next getter is invoked eagerly inside Iterator.from
		const boom = new Error("next-getter");
		try {
			Iterator.from({ get next() { throw boom; } });
			res.nextGetterThrows = false;
		} catch (e) {
			res.nextGetterThrows = (e === boom);
		}

		// 2. GetIteratorDirect reads .next exactly once and wrapper delegates .next() / .return()
		let nextGets = 0;
		let returnGets = 0;
		let returnCalls = 0;
		const customRes = { value: 42, done: false, extra: "ok" };
		const base = {
			get next() {
				nextGets++;
				return () => customRes;
			},
			get return() {
				returnGets++;
				return () => {
					returnCalls++;
					return { value: "closed", done: true };
				};
			},
		};
		const wrapper = Iterator.from(base);
		const WrapProto = Object.getPrototypeOf(wrapper);
		res.protoChain = Object.getPrototypeOf(WrapProto) === Iterator.prototype;
		res.noOwnNext = !Object.prototype.hasOwnProperty.call(wrapper, "next");
		res.noOwnReturn = !Object.prototype.hasOwnProperty.call(wrapper, "return");
		res.nextGetsBefore = nextGets === 1;
		res.returnGetsBefore = returnGets === 0;
		res.rawNextIdentity = wrapper.next() === customRes;
		res.nextGetsAfter = nextGets === 1;
		const r = wrapper.return();
		res.returnForwarded = returnGets === 1 && returnCalls === 1 && r.value === "closed" && r.done === true;

		// 3. Invalid receiver on WrapProto.return throws TypeError without reading base.return
		let touched = false;
		const untarget = { get return() { touched = true; return () => ({}); } };
		try {
			WrapProto.return.call(untarget);
			res.invalidThisThrows = false;
		} catch (e) {
			res.invalidThisThrows = (e instanceof TypeError) && !touched;
		}

		// 4. Primitives: string works, number throws TypeError; generator returned as-is
		res.strItems = JSON.stringify(Array.from(Iterator.from("ab"))) === '["a","b"]';
		try {
			Iterator.from(5);
			res.numThrows = false;
		} catch (e) {
			res.numThrows = e instanceof TypeError;
		}
		function* gen() { yield 1; }
		const g = gen();
		res.genIdentity = Iterator.from(g) === g;

		return res;
	})()`)
	assertBoolMapTrue(t, got,
		"nextGetterThrows", "protoChain", "noOwnNext", "noOwnReturn",
		"nextGetsBefore", "returnGetsBefore", "rawNextIdentity", "nextGetsAfter",
		"returnForwarded", "invalidThisThrows", "strItems", "numThrows", "genIdentity",
	)
}

func TestWave6B_IteratorConcat(t *testing.T) {
	got := evalWave6B(t, `(() => {
		const res = {};

		// 1. Arguments validated in order up front
		const events = [];
		const it1 = {
			get [Symbol.iterator]() {
				events.push("get1");
				return () => ({ next: () => ({ value: 1, done: true }) });
			},
		};
		const it3 = {
			get [Symbol.iterator]() {
				events.push("get3");
				return () => ({ next: () => ({ value: 3, done: true }) });
			},
		};
		try {
			Iterator.concat(it1, 123, it3);
			res.nonObjOrder = false;
		} catch (e) {
			res.nonObjOrder = (e instanceof TypeError) && events.length === 1 && events[0] === "get1";
		}

		// 2. Prototype is %IteratorHelperPrototype%
		const ihp = Object.getPrototypeOf([].values().map((x) => x));
		const empty = Iterator.concat();
		res.helperProto = Object.getPrototypeOf(empty) === ihp &&
			Object.prototype.toString.call(empty) === "[object Iterator Helper]";

		// 3. Lazy open and return() forwarding / before-start / after-throw
		let opened2 = false;
		let closed1 = 0;
		const seq = Iterator.concat(
			{
				[Symbol.iterator]() {
					let i = 0;
					return {
						next() {
							i++;
							return i <= 2 ? { value: i, done: false } : { value: undefined, done: true };
						},
						return() {
							closed1++;
							return {};
						},
					};
				},
			},
			{
				[Symbol.iterator]() {
					opened2 = true;
					return { next() { return { value: 99, done: false }; } };
				},
			},
		);
		const s1 = seq.next();
		res.firstStep = s1.value === 1 && s1.done === false && !opened2;
		const r1 = seq.return();
		res.returnClosed = closed1 === 1 && r1.done === true && r1.value === undefined && !opened2;
		const r2 = seq.return();
		res.returnOnce = closed1 === 1 && r2.done === true;

		// 4. return() before first next() does not open iterables
		let openedPre = false;
		const pre = Iterator.concat({
			[Symbol.iterator]() { openedPre = true; return { next: () => ({ done: true }) }; },
		});
		const preRet = pre.return();
		res.preStartReturn = !openedPre && preRet.done === true && preRet.value === undefined;

		// 5. Abrupt completion marks completed without opening remaining iterables
		let openedAfterThrow = false;
		const boom = new Error("step-boom");
		const abrupt = Iterator.concat(
			{ [Symbol.iterator]() { return { next() { throw boom; } }; } },
			{ [Symbol.iterator]() { openedAfterThrow = true; return { next: () => ({ done: true }) }; } },
		);
		try {
			abrupt.next();
			res.abruptThrew = false;
		} catch (e) {
			res.abruptThrew = (e === boom);
		}
		const afterAbrupt = abrupt.next();
		res.abruptCompleted = afterAbrupt.done === true && afterAbrupt.value === undefined && !openedAfterThrow;

		return res;
	})()`)
	assertBoolMapTrue(t, got,
		"nonObjOrder", "helperProto", "firstStep", "returnClosed",
		"returnOnce", "preStartReturn", "abruptThrew", "abruptCompleted",
	)
}

func TestWave6B_GeneratorAndAsyncGeneratorToStringTagAndLengths(t *testing.T) {
	src := `(() => {
		const res = {};
		function* g() {}
		async function* ag() {}
		const gp = Object.getPrototypeOf(Object.getPrototypeOf(g()));
		const agp = Object.getPrototypeOf(Object.getPrototypeOf(ag()));

		const gTag = Object.getOwnPropertyDescriptor(gp, Symbol.toStringTag);
		res.genTag = gTag && gTag.value === "Generator" && !gTag.writable && !gTag.enumerable && gTag.configurable;
		res.genProtoToString = Object.prototype.toString.call(g()) === "[object Generator]";
		res.genLens = gp.next.length === 1 && gp.return.length === 1 && gp.throw.length === 1;

		const agTag = Object.getOwnPropertyDescriptor(agp, Symbol.toStringTag);
		res.asyncGenTag = agTag && agTag.value === "AsyncGenerator" && !agTag.writable && !agTag.enumerable && agTag.configurable;
		res.asyncGenProtoToString = Object.prototype.toString.call(ag()) === "[object AsyncGenerator]";
		res.asyncGenLens = agp.next.length === 1 && agp.return.length === 1 && agp.throw.length === 1;

		const badP = agp.next.call({});
		res.asyncGenReturnsPromise = badP instanceof Promise;

		return res;
	})()`

	assertBoolMapTrue(t, evalWave6B(t, src),
		"genTag", "genProtoToString", "genLens",
		"asyncGenTag", "asyncGenProtoToString", "asyncGenLens", "asyncGenReturnsPromise",
	)
	assertBoolMapTrue(t, evalWave6BFromBase(t, src),
		"genTag", "genProtoToString", "genLens",
		"asyncGenTag", "asyncGenProtoToString", "asyncGenLens", "asyncGenReturnsPromise",
	)
}

func TestWave6B_StringMatchAllIndexOfAndFunctionBind(t *testing.T) {
	got := evalWave6B(t, `(() => {
		const res = {};

		// 1. String.prototype.matchAll non-global RegExp throws TypeError
		try {
			"abc".matchAll(/a/);
			res.nonGlobalThrows = false;
		} catch (e) {
			res.nonGlobalThrows = e instanceof TypeError;
		}

		const rx = /a/g;
		Object.defineProperty(rx, "flags", { value: "i" });
		try {
			"abc".matchAll(rx);
			res.overriddenFlagsThrows = false;
		} catch (e) {
			res.overriddenFlagsThrows = e instanceof TypeError;
		}

		// 2. Custom [Symbol.matchAll] and string/undefined coercion
		const custom = { [Symbol.matchAll](s) { return "custom:" + s; } };
		res.customMatchAll = "hi".matchAll(custom) === "custom:hi";
		res.strCoerce = Array.from("a,b,c".matchAll(",")).length === 2;
		res.undefCoerce = Array.from("a".matchAll(undefined)).length === 2;
		res.iterTag = Object.prototype.toString.call("a".matchAll(/a/g)) === "[object RegExp String Iterator]";

		// 3. String.prototype.indexOf pos > len & ToString/ToIntegerOrInfinity coercions
		res.idxPosGtLenEmpty = "abc".indexOf("", 10) === 3;
		res.idxPosInfNonEmpty = "aaaa".indexOf("aa", Infinity) === -1;
		res.idxPosMaxSafe = "aaaa".indexOf("aa", 2147483648) === -1;
		try {
			"abc".indexOf("a", 1n);
			res.idxBigIntThrows = false;
		} catch (e) {
			res.idxBigIntThrows = e instanceof TypeError;
		}
		try {
			"abc".indexOf(Symbol());
			res.idxSymbolThrows = false;
		} catch (e) {
			res.idxSymbolThrows = e instanceof TypeError;
		}

		// 4. Function.prototype & bind length > int32 and Infinity
		function fn() {}
		Object.defineProperty(fn, "length", { value: 2147483648 });
		res.bindInt32Plus = fn.bind().length === 2147483648;
		Object.defineProperty(fn, "length", { value: Infinity });
		res.bindInfinity = fn.bind(null, 1).length === Infinity;
		const fpLenDesc = Object.getOwnPropertyDescriptor(Function.prototype, "length");
		res.fpLen = fpLenDesc && fpLenDesc.value === 0 && !fpLenDesc.writable && !fpLenDesc.enumerable && fpLenDesc.configurable;
		res.fpToStrLen = Function.prototype.toString.length === 0;

		return res;
	})()`)
	assertBoolMapTrue(t, got,
		"nonGlobalThrows", "overriddenFlagsThrows", "customMatchAll", "strCoerce",
		"undefCoerce", "iterTag", "idxPosGtLenEmpty", "idxPosInfNonEmpty",
		"idxPosMaxSafe", "idxBigIntThrows", "idxSymbolThrows",
		"bindInt32Plus", "bindInfinity", "fpLen", "fpToStrLen",
	)
}
