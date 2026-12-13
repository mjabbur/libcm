package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave5C(t *testing.T, src string, mode compiler.CompileMode) map[string]any {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000_000
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gotAny, err := v.EvalJSON(src, compiler.CompileOptions{Mode: mode})
	if err != nil {
		t.Fatalf("EvalJSON error: %v", err)
	}
	got, ok := gotAny.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %#v", gotAny)
	}
	return got
}

func TestWave5C_DateToPrimitiveAndAbruptCompletions(t *testing.T) {
	got := evalWave5C(t, `(() => {
		const boom = new Error("date-boom");
		const caught = {};

		// 1. new Date(obj) propagates throwing Symbol.toPrimitive getter
		try {
			const x = Object.defineProperty({}, Symbol.toPrimitive, {
				get() { throw boom; }
			});
			new Date(x);
			caught.getSymToPrim = false;
		} catch (e) {
			caught.getSymToPrim = (e === boom);
		}

		// 2. new Date(obj) throws TypeError when Symbol.toPrimitive returns an object
		try {
			const x = { [Symbol.toPrimitive]() { return {}; } };
			new Date(x);
			caught.symToPrimObj = false;
		} catch (e) {
			caught.symToPrimObj = (e instanceof TypeError);
		}

		// 3. new Date(Symbol()) throws TypeError
		try {
			new Date(Symbol("s"));
			caught.symbolArg = false;
		} catch (e) {
			caught.symbolArg = (e instanceof TypeError);
		}

		// 4. new Date(dateObj) copies [[DateValue]] without calling ToPrimitive
		let primCalled = 0;
		const srcDate = new Date(123456);
		Object.defineProperty(srcDate, Symbol.toPrimitive, {
			value: () => { primCalled++; return 0; },
			configurable: true
		});
		const copied = new Date(srcDate);
		caught.dateCopyMs = copied.getTime();
		caught.dateCopyNoToPrim = (primCalled === 0);

		// 5. Date(throwingObj) called as function ignores args
		let fnCallCoerced = false;
		const fnRes = Date({ valueOf() { fnCallCoerced = true; throw boom; } });
		caught.dateFnNoCoerce = (!fnCallCoerced && typeof fnRes === "string");

		// 6. new Date(y, m, ...) coercion order & abrupt completion propagation
		let log = "";
		new Date(
			{ toString() { log += "y"; return 2020; } },
			{ toString() { log += "m"; return 0; } },
			{ toString() { log += "d"; return 2; } },
			{ toString() { log += "h"; return 3; } },
			{ toString() { log += "min"; return 4; } },
			{ toString() { log += "s"; return 5; } },
			{ toString() { log += "ms"; return 6; } }
		);
		caught.coercionOrder = log;

		try {
			new Date(2020, { valueOf() { throw boom; } });
			caught.multiArgAbrupt = false;
		} catch (e) {
			caught.multiArgAbrupt = (e === boom);
		}

		// 7. TimeClip(-0) -> +0
		caught.negZeroClipped = Object.is(new Date(-0).getTime(), +0);

		// 8. Date.UTC abrupt completion and max 7 coerced args
		let extraCoerced = false;
		const utcMs = Date.UTC(2020, 0, 1, 0, 0, 0, 0, { valueOf() { extraCoerced = true; throw boom; } });
		caught.utcExtraIgnored = (!extraCoerced && utcMs === Date.UTC(2020, 0, 1));
		try {
			Date.UTC(2020, { valueOf() { throw boom; } });
			caught.utcAbrupt = false;
		} catch (e) {
			caught.utcAbrupt = (e === boom);
		}

		// 9. Date.parse abrupt completion
		try {
			Date.parse({ toString() { throw boom; } });
			caught.parseAbrupt = false;
		} catch (e) {
			caught.parseAbrupt = (e === boom);
		}

		// 10. setDate on invalid Date reads [[DateValue]] before ToNumber and does not overwrite mutation
		const dInvalid = new Date(NaN);
		const setDateRes = dInvalid.setDate({
			valueOf() {
				dInvalid.setTime(0);
				return 1;
			}
		});
		caught.setDateInvalidRetNaN = Number.isNaN(setDateRes);
		caught.setDateInvalidPreserved = (dInvalid.getTime() === 0);

		// 11. setFullYear on invalid Date resets NaN to +0
		const dFull = new Date(NaN);
		const setFullRes = dFull.setFullYear(2024);
		caught.setFullYearRecovered = (!Number.isNaN(setFullRes) && dFull.getFullYear() === 2024);

		return caught;
	})()`, compiler.ModeScript)

	checks := map[string]any{
		"getSymToPrim":            true,
		"symToPrimObj":            true,
		"symbolArg":               true,
		"dateCopyMs":              float64(123456),
		"dateCopyNoToPrim":        true,
		"dateFnNoCoerce":          true,
		"coercionOrder":           "ymdhminsms",
		"multiArgAbrupt":          true,
		"negZeroClipped":          true,
		"utcExtraIgnored":         true,
		"utcAbrupt":               true,
		"parseAbrupt":             true,
		"setDateInvalidRetNaN":    true,
		"setDateInvalidPreserved": true,
		"setFullYearRecovered":    true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Errorf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave5C_FunctionSymbolHasInstanceAndInstanceof(t *testing.T) {
	got := evalWave5C(t, `(() => {
		const res = {};
		const desc = Object.getOwnPropertyDescriptor(Function.prototype, Symbol.hasInstance);
		res.hasDesc = !!desc;
		res.writable = desc ? desc.writable : null;
		res.enumerable = desc ? desc.enumerable : null;
		res.configurable = desc ? desc.configurable : null;
		res.length = Function.prototype[Symbol.hasInstance].length;
		res.name = Function.prototype[Symbol.hasInstance].name;

		// Non-callable receiver returns false
		res.nonCallableFalse = (Function.prototype[Symbol.hasInstance].call({}, {}) === false);

		// Bound function delegates to target
		function Foo() {}
		const BoundFoo = Foo.bind(null);
		const inst = new Foo();
		res.boundPositive = (Function.prototype[Symbol.hasInstance].call(BoundFoo, inst) === true);
		res.boundInstanceof = (inst instanceof BoundFoo);

		// Poisoned prototype getter propagates abrupt completion
		const protoErr = new Error("proto-boom");
		const fnPoisonProto = function() {};
		Object.defineProperty(fnPoisonProto, "prototype", {
			get() { throw protoErr; }
		});
		try {
			Function.prototype[Symbol.hasInstance].call(fnPoisonProto, {});
			res.poisonProtoDirect = false;
		} catch (e) {
			res.poisonProtoDirect = (e === protoErr);
		}
		try {
			({}) instanceof fnPoisonProto;
			res.poisonProtoOp = false;
		} catch (e) {
			res.poisonProtoOp = (e === protoErr);
		}

		// Non-object prototype throws TypeError
		const fnBadProto = function() {};
		fnBadProto.prototype = 42;
		try {
			Function.prototype[Symbol.hasInstance].call(fnBadProto, {});
			res.nonObjProtoDirect = false;
		} catch (e) {
			res.nonObjProtoDirect = (e instanceof TypeError);
		}
		try {
			({}) instanceof fnBadProto;
			res.nonObjProtoOp = false;
		} catch (e) {
			res.nonObjProtoOp = (e instanceof TypeError);
		}

		// Throwing Proxy getPrototypeOf trap propagates abrupt completion
		const trapErr = new Error("getProto-boom");
		const proxyObj = new Proxy({}, {
			getPrototypeOf() { throw trapErr; }
		});
		try {
			Function.prototype[Symbol.hasInstance].call(Foo, proxyObj);
			res.proxyTrapDirect = false;
		} catch (e) {
			res.proxyTrapDirect = (e === trapErr);
		}
		try {
			proxyObj instanceof Foo;
			res.proxyTrapOp = false;
		} catch (e) {
			res.proxyTrapOp = (e === trapErr);
		}

		return res;
	})()`, compiler.ModeScript)

	checks := map[string]any{
		"hasDesc":           true,
		"writable":          false,
		"enumerable":        false,
		"configurable":      false,
		"length":            float64(1),
		"name":              "[Symbol.hasInstance]",
		"nonCallableFalse":  true,
		"boundPositive":     true,
		"boundInstanceof":   true,
		"poisonProtoDirect": true,
		"poisonProtoOp":     true,
		"nonObjProtoDirect": true,
		"nonObjProtoOp":     true,
		"proxyTrapDirect":   true,
		"proxyTrapOp":       true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Errorf("%s = %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave5C_PromiseCombinatorAbruptRejections(t *testing.T) {
	got := evalWave5C(t, `
		const results = {};

		// 1. Promise.all closes iterator and rejects capability when Promise.resolve throws
		let closeCount1 = 0;
		const iter1 = {
			[Symbol.iterator]() {
				return {
					next() { return { value: 1, done: false }; },
					return() { closeCount1++; return {}; }
				};
			}
		};
		const CustomP = class extends Promise {
			static resolve() { throw new Error("resolve-boom"); }
		};
		let err1 = "";
		try {
			await CustomP.all(iter1);
		} catch (e) {
			err1 = e.message;
		}
		results.resolveErrClose = (closeCount1 === 1 && err1 === "resolve-boom");

		// 2. Promise.all rejects capability when custom capability resolve throws (no iterator close)
		let closeCount2 = 0;
		const iter2 = {
			[Symbol.iterator]() {
				return {
					next() { return { done: true }; },
					return() { closeCount2++; return {}; }
				};
			}
		};
		let capRejected = null;
		const ThrowResolveCtor = function(exec) {
			exec(
				() => { throw new Error("cap-resolve-boom"); },
				(r) => { capRejected = r; }
			);
		};
		ThrowResolveCtor.resolve = (v) => Promise.resolve(v);
		Promise.all.call(ThrowResolveCtor, iter2);
		results.capResolveReject = (closeCount2 === 0 && capRejected && capRejected.message === "cap-resolve-boom");

		// 3. Promise.all([]) with poisoned Array.prototype.then rejects with thrown error
		const thenErr = new Error("array-then-boom");
		Object.defineProperty(Array.prototype, "then", {
			configurable: true,
			get() { throw thenErr; }
		});
		let caughtThenErr = false;
		try {
			await Promise.all([]);
		} catch (e) {
			caughtThenErr = (e === thenErr);
		} finally {
			delete Array.prototype.then;
		}
		results.arrayPoisonThen = caughtThenErr;

		return results;
	`, compiler.ModeAsyncFunction)

	for _, k := range []string{"resolveErrClose", "capResolveReject", "arrayPoisonThen"} {
		if got[k] != true {
			t.Errorf("%s = %#v, want true", k, got[k])
		}
	}
}
