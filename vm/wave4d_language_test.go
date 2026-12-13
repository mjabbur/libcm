package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave4D(t *testing.T, src string) map[string]any {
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

func TestWave4D_LanguageParserAndRuntimeFixes(t *testing.T) {
	got := evalWave4D(t, `(() => {
		// 1. Contextual await identifier + class static blocks
		var await = 7;
		class awaitCls {}
		let staticSuper = "";
		let staticClassName = "";
		class Base { static baseVal() { return "base"; } }
		var AnonStatic = class extends Base {
			static {
				staticSuper = super.baseVal();
				staticClassName = this.name;
			}
		};

		// 2. Object literal super property access
		const proto = { m() { return "proto"; } };
		const obj = {
			get ['a']() { return "a:" + super.m(); },
			meth() { return "m:" + super.m(); },
		};
		Object.setPrototypeOf(obj, proto);

		// 3. Numeric literal property names (binary, non-canonical float)
		let setNonCanon = "";
		const NumCls = class {
			get 0b10() { return "bin"; }
			set 0.0000001(v) { setNonCanon = v; }
		};
		NumCls.prototype["1e-7"] = "ok";

		// 4. Class static ['prototype'] throws TypeError
		let protoRedefThrew = false;
		try {
			class Bad { static *['prototype']() {} }
		} catch (e) {
			protoRedefThrew = e instanceof TypeError;
		}

		// 5. new with spread + lexical new.target
		function Pair(a, b, c) {
			this.sum = a + b + c;
			this.arrowNT = () => new.target;
		}
		const p = new Pair(1, ...[2, 3]);

		// 6. delete super throws ReferenceError after evaluating key
		let delSuperPropThrew = false;
		let delSuperElemEvaluated = false;
		let delSuperElemThrew = false;
		class DelSuper extends Base {
			static test() {
				try { delete super.x; } catch (e) { delSuperPropThrew = e instanceof ReferenceError; }
				try { delete super[(delSuperElemEvaluated = true, "x")]; } catch (e) { delSuperElemThrew = e instanceof ReferenceError; }
			}
		}
		DelSuper.test();

		// 7. Strict arguments.callee & Object.prototype.toString
		let calleeThrew = false;
		let argsTag = "";
		(function() {
			argsTag = Object.prototype.toString.call(arguments);
			try { return arguments.callee; } catch (e) { calleeThrew = e instanceof TypeError; }
		})();

		// 8. Arrow parameter scope vs body var scope
		var outerX = "outside";
		var probeParam, probeBody;
		((_ = probeParam = () => outerX) => {
			var outerX = "inside";
			probeBody = () => outerX;
		})();

		// 9. Compound assignment ToPropertyKey once
		let keyCount = 0;
		const keyObj = { toString() { keyCount++; return "k"; } };
		const target = { k: 6 };
		target[keyObj] &= 3;

		// 10. BigInt ++/-- and Object(prim) in ToPrimitive + operator ToNumeric order
		let bi = 1n;
		const biPost = bi--;
		const biSum = 1n + { valueOf() { return Object(12345); }, toString() { return 2n; } };
		let divOrderThrewType = false;
		try {
			Symbol() / { valueOf() { throw new Error("wrong"); } };
		} catch (e) {
			divOrderThrewType = e instanceof TypeError;
		}

		// 11. Subclassing Number/Boolean/String & immutable Math.PI
		class SubNum extends Number {}
		const sn = new SubNum(42);
		let piThrew = false;
		try { Math.PI = 3; } catch (e) { piThrew = e instanceof TypeError; }

		// 12. Object spread integer-index key ordering
		const spreadKeys = Object.keys({ z: 0, ...{ a: 1, 1: 2 } }).join(",");

		// 13. NamedEvaluation (logical assignment, computed object key, private static field)
		let logFn = 1;
		logFn &&= () => {};
		const sym = Symbol("mySym");
		const compObj = { [sym]: class {} };
		class PrivFieldName {
			static #priv = () => {};
			static getPrivName() { return this.#priv.name; }
		}

		// 14. for-in const head TDZ
		let forInTDZ = false;
		try {
			let fk = 1;
			for (const fk in { fk }) {}
		} catch (e) {
			forInTDZ = e instanceof ReferenceError;
		}

		return {
			awaitVal: await,
			awaitClsOk: new awaitCls() instanceof awaitCls,
			staticSuper,
			staticClassName,
			objA: obj.a,
			objM: obj.meth(),
			binGet: NumCls.prototype["2"],
			setNonCanon,
			protoRedefThrew,
			spreadSum: p.sum,
			arrowNTMatches: p.arrowNT() === Pair,
			delSuperPropThrew,
			delSuperElemEvaluated,
			delSuperElemThrew,
			calleeThrew,
			argsTag,
			probeParam: probeParam(),
			probeBody: probeBody(),
			keyCount,
			targetK: target.k,
			biPost: biPost.toString(),
			biAfter: bi.toString(),
			biSum: biSum.toString(),
			divOrderThrewType,
			subNumOk: (sn instanceof SubNum) && (sn instanceof Number) && (sn.valueOf() === 42),
			piThrew,
			spreadKeys,
			logFnName: logFn.name,
			compClassName: compObj[sym].name,
			privFieldName: PrivFieldName.getPrivName(),
			forInTDZ,
		};
	})()`)

	checks := map[string]any{
		"awaitVal":              float64(7),
		"awaitClsOk":            true,
		"staticSuper":           "base",
		"staticClassName":       "AnonStatic",
		"objA":                  "a:proto",
		"objM":                  "m:proto",
		"binGet":                "bin",
		"setNonCanon":           "ok",
		"protoRedefThrew":       true,
		"spreadSum":             float64(6),
		"arrowNTMatches":        true,
		"delSuperPropThrew":     true,
		"delSuperElemEvaluated": true,
		"delSuperElemThrew":     true,
		"calleeThrew":           true,
		"argsTag":               "[object Arguments]",
		"probeParam":            "outside",
		"probeBody":             "inside",
		"keyCount":              float64(1),
		"targetK":               float64(2),
		"biPost":                "1",
		"biAfter":               "0",
		"biSum":                 "3",
		"divOrderThrewType":     true,
		"subNumOk":              true,
		"piThrew":               true,
		"spreadKeys":            "1,z,a",
		"logFnName":             "logFn",
		"compClassName":         "[mySym]",
		"privFieldName":         "#priv",
		"forInTDZ":              true,
	}
	for k, want := range checks {
		if got[k] != want {
			t.Fatalf("%s: got %#v, want %#v", k, got[k], want)
		}
	}
}

func TestWave4D_AsyncGeneratorYieldStarAndAsyncArrowNewTarget(t *testing.T) {
	got, ok := evalAsyncJSON(t, `
		let getNextCount = 0;
		let nextArgLen = -1;
		let returnArgLen = -1;
		const syncIterable = {
			[Symbol.iterator]() {
				return {
					get next() {
						getNextCount++;
						return function() {
							nextArgLen = arguments.length;
							return { value: Promise.resolve("v1"), done: false };
						};
					},
					return() {
						returnArgLen = arguments.length;
						return { value: Promise.resolve("ret"), done: true };
					}
				};
			}
		};
		async function* ag() {
			return yield* syncIterable;
		}
		function Ctor() {
			return async () => {
				await Promise.resolve();
				return new.target === Ctor;
			};
		}
		const checkNT = new Ctor();
		const it = ag();
		const r1 = await it.next("x");
		const r2 = await it.return("y");
		const ntOk = await checkNT();
		return [getNextCount, nextArgLen, r1.value, r1.done, returnArgLen, r2.value, r2.done, ntOk].join("|");
	`).(string)
	if !ok {
		t.Fatalf("expected string result, got %T", got)
	}
	want := "1|1|v1|false|1|ret|true|true"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
