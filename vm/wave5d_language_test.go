package vm_test

import (
	"testing"
)

func TestWave5D_ObjectProtoAndPropertySemantics(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		let setterCalled = false;
		Object.defineProperty(Object.prototype, "__proto__", {
			set() { setterCalled = true; },
			configurable: true,
		});
		Object.defineProperty(Object.prototype, "ro", {
			value: 100, writable: false, configurable: true,
		});

		const proto = { tag: "custom" };
		const o1 = { __proto__: proto, ro: 42 };
		const o2 = { __proto__: null };
		const o3 = { __proto__: 123 };
		const __proto__ = "own";
		const o4 = { __proto__ };
		const o5 = { ["__proto__"]: "computed" };
		const o6 = { a: 1, [2]: "two", b: 2, [0]: "zero" };

		return {
			setterCalled,
			o1Proto: Object.getPrototypeOf(o1) === proto,
			o1HasOwnProto: Object.hasOwn(o1, "__proto__"),
			o1Ro: o1.ro,
			o1HasRo: Object.hasOwn(o1, "ro"),
			o2ProtoNull: Object.getPrototypeOf(o2) === null,
			o3ProtoObj: Object.getPrototypeOf(o3) === Object.prototype,
			o3HasOwnProto: Object.hasOwn(o3, "__proto__"),
			o4Own: o4.__proto__,
			o4HasOwn: Object.hasOwn(o4, "__proto__"),
			o5Own: o5.__proto__,
			o5HasOwn: Object.hasOwn(o5, "__proto__"),
			keysOrder: Object.getOwnPropertyNames(o6).join(","),
		};
	})()`).(map[string]any)

	checks := map[string]any{
		"setterCalled":  false,
		"o1Proto":       true,
		"o1HasOwnProto": false,
		"o1Ro":          float64(42),
		"o1HasRo":       true,
		"o2ProtoNull":   true,
		"o3ProtoObj":    true,
		"o3HasOwnProto": false,
		"o4Own":         "own",
		"o4HasOwn":      true,
		"o5Own":         "computed",
		"o5HasOwn":      true,
		"keysOrder":     "0,2,a,b",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s: got %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave5D_ConstRuntimeTypeErrorAndIterClose(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const res = {};
		const c = 10;

		let rhsRan = false;
		try {
			c = (rhsRan = true, 20);
			res.directTypeErr = false;
		} catch (e) {
			res.directTypeErr = (e instanceof TypeError) && rhsRan && c === 10;
		}

		let closedCount = 0;
		const iter = {
			next() { return { value: 99, done: false }; },
			return() { closedCount++; return {}; },
		};
		const iterable = { [Symbol.iterator]() { return iter; } };
		try {
			[c] = iterable;
			res.destrTypeErr = false;
		} catch (e) {
			res.destrTypeErr = (e instanceof TypeError) && closedCount === 1;
		}

		// TDZ ReferenceError must take precedence over const TypeError.
		try {
			tdzConst = 1;
			res.tdzPrecedence = false;
		} catch (e) {
			res.tdzPrecedence = (e instanceof ReferenceError);
		}
		const tdzConst = 5;

		// Named function expression immutable self-binding throws TypeError.
		const namedFn = function selfName() {
			selfName = 1;
		};
		try {
			namedFn();
			res.namedFnTypeErr = false;
		} catch (e) {
			res.namedFnTypeErr = (e instanceof TypeError);
		}

		// Generator destructuring return() closes inner iterator (propagating return() throw).
		let genRetClosed = 0;
		const retIter = {
			[Symbol.iterator]() {
				return {
					next() { return { done: false, value: 1 }; },
					return() { genRetClosed++; return {}; },
				};
			},
		};
		function* g() {
			[{} = yield] = retIter;
		}
		const gi = g();
		gi.next();
		const r = gi.return(777);
		res.genReturnClose = genRetClosed === 1 && r.value === 777 && r.done === true;

		return res;
	})()`).(map[string]any)

	for _, k := range []string{"directTypeErr", "destrTypeErr", "tdzPrecedence", "namedFnTypeErr", "genReturnClose"} {
		if got[k] != true {
			t.Fatalf("%s: got %#v, want true", k, got[k])
		}
	}
}

func TestWave5D_StdlibSuperClassAndGeneratorFixes(t *testing.T) {
	got := evalJSONHelper(t, `(() => {
		const res = {};

		// Number.MAX_VALUE / Math.LN10 / String.prototype.charAt
		let roErr = false;
		try { Number.MAX_VALUE = 1; } catch (e) { roErr = e instanceof TypeError; }
		res.numMaxRo = Number.MAX_VALUE > 1e300 && Number.MIN_VALUE > 0 && roErr;
		res.mathLn10 = Math.LN10 > 2.3 && Math.LN2 > 0.69;
		res.strCharAt = new String("abc")["charAt"](1) === "b" && "hi".charAt(5) === "";

		// Function name inference & parenthesized LHS
		const arrow = () => {};
		let parenFn;
		(parenFn) = function() {};
		const genFn = function*() {};
		res.fnNames = arrow.name === "arrow" && parenFn.name === "" && genFn.name === "genFn";

		// Generator prototype & yield* incomplete result without accessing .value
		const GenProto = Object.getPrototypeOf(genFn).prototype;
		genFn.prototype = null;
		res.genDefaultProto = Object.getPrototypeOf(genFn()) === GenProto;
		let valAccessed = 0;
		const spy = Object.defineProperty({ done: false }, "value", { get() { valAccessed++; return 1; } });
		const badIterable = { [Symbol.iterator]() { return { next() { return spy; } }; } };
		function* delegator() { yield* badIterable; }
		const di = delegator();
		const step1 = di.next();
		res.yieldStarNoValue = step1 === spy && valAccessed === 0;

		// Super on null prototype & optional super call
		class NullSub extends null {
			m() { return super.x; }
		}
		try {
			NullSub.prototype.m();
			res.superNullErr = false;
		} catch (e) {
			res.superNullErr = e instanceof TypeError;
		}
		class Base { m() { return this.v; } }
		class Sub extends Base { constructor() { super(); this.v = 7; } callOpt() { return super.m?.(); } }
		res.superOptCall = new Sub().callOpt() === 7;

		// Private method identity & frozen field error
		class WithPriv {
			#pm() { return 1; }
			getPm() { return this.#pm; }
		}
		res.privShared = new WithPriv().getPm() === new WithPriv().getPm();

		class FreezeSelf {
			a = Object.freeze(this);
			b = 1;
		}
		try {
			new FreezeSelf();
			res.freezeFieldErr = false;
		} catch (e) {
			res.freezeFieldErr = e instanceof TypeError;
		}

		return res;
	})()`).(map[string]any)

	for k, v := range got {
		if v != true {
			t.Fatalf("%s: got %#v, want true", k, v)
		}
	}
}
