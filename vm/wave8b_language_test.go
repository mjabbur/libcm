package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave8BScript(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "wave8b.js"})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res)
}

func evalWave8BAsync(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "wave8b_async.js"})
	if err != nil {
		t.Fatalf("Eval async failed: %v", err)
	}
	return v.ToString(res)
}

func TestWave8B_UTF16StringCompareSurrogatesAndUnaryPlus(t *testing.T) {
	got := evalWave8BScript(t, `(() => {
		const orderLog = [];
		const L = { valueOf() { orderLog.push("L"); return 1; } };
		const R = { valueOf() { orderLog.push("R"); return 2; } };
		const gtRes = L > R;
		const gteRes = L >= R;

		const concatPair = "\uD800" + "\uDC00";
		const spreadLen = [...concatPair].length;

		return JSON.stringify({
			lt_surrogates: "\uD800" < "\uDC00",
			lt_astral_ffff: "\u{10000}" < "\uFFFF",
			lte_astral_ffff: "\u{10000}" <= "\uFFFF",
			gt_astral_d800: "\u{10000}" > "\uD800",
			lt_astral_dc00: "\u{10000}" < "\uDC00",
			gt_res: gtRes,
			gte_res: gteRes,
			order: orderLog,
			concatEq: concatPair === "\u{10000}",
			spreadLen: spreadLen,
			plusINF: Number.isNaN(+"INFINITY"),
			plusInf: Number.isNaN(+"inf"),
			plusNaN: Number.isNaN(+"nan"),
			plusInfinity: +"Infinity" === Infinity,
			plusNegInfinity: +"-Infinity" === -Infinity,
			plusHex: +"0x10" === 16,
			plusHexFloat: Number.isNaN(+"0x10.5"),
		});
	})()`)
	want := `{"lt_surrogates":true,"lt_astral_ffff":true,"lte_astral_ffff":true,"gt_astral_d800":true,"lt_astral_dc00":true,"gt_res":false,"gte_res":false,"order":["L","R","L","R"],"concatEq":true,"spreadLen":1,"plusINF":true,"plusInf":true,"plusNaN":true,"plusInfinity":true,"plusNegInfinity":true,"plusHex":true,"plusHexFloat":true}`
	if got != want {
		t.Fatalf("UTF-16/unary+ mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave8B_ClassLexicalSuperStaticTDZPrivateOrderAndRevokedProxy(t *testing.T) {
	got := evalWave8BScript(t, `(() => {
		const isType = (fn, Ctor) => {
			try { fn(); return false; } catch (e) { return e instanceof Ctor; }
		};

		// 1. Lexical super() inside arrow + shared this + base primitive return ignored / derived primitive throws TypeError + return object overrides
		class Base {
			constructor(x) {
				this.x = x;
				return 42;
			}
		}
		class DerivedArrow extends Base {
			constructor(x) {
				const init = () => super(x);
				init();
				this.y = this.x + 1;
			}
		}
		class DerivedReturnPrimitive extends Base {
			constructor() {
				super(1);
				return 42;
			}
		}
		class DerivedReturnObj extends Base {
			constructor() {
				super(1);
				return { custom: true };
			}
		}
		const da = new DerivedArrow(10);
		const dro = new DerivedReturnObj();

		class DerivedDoubleSuper extends Base {
			constructor() {
				const init = () => super(1);
				init();
				init();
			}
		}
		class DerivedThisBeforeSuper extends Base {
			constructor() {
				const readThis = () => this;
				readThis();
			}
		}

		// 2. ++super[key] and super.x++ and super proto capture before ToPropertyKey
		const proto = { count: 5 };
		const child = Object.create(proto);
		Object.setPrototypeOf(proto, {
			getVal() { return 7; },
			x: 10,
		});
		const obj = {
			n: 1,
			testInc() {
				const a = ++super.x;
				const k = { toString() { Object.setPrototypeOf(obj, { x: 999 }); return "x"; } };
				const b = super[k];
				return [a, b, this.x];
			},
		};
		Object.setPrototypeOf(obj, { x: 10 });
		const superVals = obj.testInc();

		// 3. Static block var isolation & private method init before field initializer & static key order & anon class name
		let outerX = "outer";
		let privOrder = "";
		class WithPrivAndStatic {
			static {
				var outerX = "inner";
			}
			#m() { return "ok"; }
			field = (privOrder += this.#m());
			static sm() {}
		}
		const instPriv = new WithPrivAndStatic();
		const staticKeys = Object.getOwnPropertyNames(WithPrivAndStatic).slice(0, 3);
		const [AnonC = class {}] = [];

		// 4. Class inner name TDZ in extends and lexical TDZ in static block, while static field sees initialized inner binding
		const staticTDZ = isType(() => {
			class TDZExtends extends TDZExtends {}
		}, ReferenceError) && isType(() => {
			class StaticBlockTDZ {
				static { x; let x = 1; }
			}
		}, ReferenceError);
		class StaticSelf {
			static f = StaticSelf;
		}
		const staticSelfOk = StaticSelf.f === StaticSelf;

		// 5. Revoked proxy construct throws TypeError
		const { proxy, revoke } = Proxy.revocable(function() {}, {});
		revoke();
		const revokedConstructTypeErr = isType(() => new proxy(), TypeError);

		return JSON.stringify({
			daXY: [da.x, da.y],
			derivedPrimTypeErr: isType(() => new DerivedReturnPrimitive(), TypeError),
			derivedCustomObj: dro.custom === true,
			doubleSuperRef: isType(() => new DerivedDoubleSuper(), ReferenceError),
			thisBeforeSuperRef: isType(() => new DerivedThisBeforeSuper(), ReferenceError),
			superVals: superVals,
			outerX: outerX,
			privOrder: privOrder,
			instField: instPriv.field,
			staticKeys: staticKeys,
			anonName: AnonC.name,
			staticTDZ: staticTDZ && staticSelfOk,
			revokedConstructTypeErr: revokedConstructTypeErr,
		});
	})()`)
	want := `{"daXY":[10,11],"derivedPrimTypeErr":true,"derivedCustomObj":true,"doubleSuperRef":true,"thisBeforeSuperRef":true,"superVals":[11,10,11],"outerX":"outer","privOrder":"ok","instField":"ok","staticKeys":["length","name","prototype"],"anonName":"AnonC","staticTDZ":true,"revokedConstructTypeErr":true}`
	if got != want {
		t.Fatalf("Class/super/proxy mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave8B_ForAwaitOfAndAsyncFromSyncIterator(t *testing.T) {
	got := evalWave8BAsync(t, `
		const log = [];

		// 1. for-await-of break invokes AsyncIteratorClose with 0 args
		const syncIterBreak = {
			[Symbol.iterator]() {
				return {
					next() { return { value: 1, done: false }; },
					return(...args) {
						log.push("break_ret:" + args.length);
						return { value: undefined, done: true };
					},
				};
			},
		};
		for await (const x of syncIterBreak) {
			log.push("got:" + x);
			break;
		}

		// 2. for-await-of return: null does not throw
		for await (const x of {
			[Symbol.asyncIterator]() {
				return {
					next() { return Promise.resolve({ value: 2, done: false }); },
					return: null,
				};
			},
		}) {
			log.push("null_ret:" + x);
			break;
		}

		// 3. Abrupt throw in loop body wins over bad return() result
		const bodyErr = new Error("body-boom");
		let caughtAbrupt = "";
		try {
			for await (const x of {
				[Symbol.asyncIterator]() {
					return {
						next() { return Promise.resolve({ value: 3, done: false }); },
						return() { log.push("abrupt_ret_called"); return 123; },
					};
				},
			}) {
				throw bodyErr;
			}
		} catch (e) {
			caughtAbrupt = e.message;
		}

		// 4. Non-object return() on break throws TypeError
		let nonObjRetTypeErr = false;
		try {
			for await (const x of {
				[Symbol.asyncIterator]() {
					return {
						next() { return Promise.resolve({ value: 4, done: false }); },
						return() { return 42; },
					};
				},
			}) {
				break;
			}
		} catch (e) {
			nonObjRetTypeErr = e instanceof TypeError;
		}

		// 5. AsyncFromSyncIteratorPrototype delegation via yield* (.return and .throw without throw method)
		let syncClosedOnThrow = false;
		async function* genDeleg() {
			yield* {
				[Symbol.iterator]() {
					return {
						next() { return { value: "y1", done: false }; },
						return() { syncClosedOnThrow = true; return { value: "closed", done: true }; },
					};
				},
			};
		}
		const g = genDeleg();
		const step1 = await g.next();
		let throwTypeErr = false;
		try {
			await g.throw(new Error("ignored"));
		} catch (e) {
			throwTypeErr = e instanceof TypeError;
		}

		return JSON.stringify({
			log: log,
			caughtAbrupt: caughtAbrupt,
			nonObjRetTypeErr: nonObjRetTypeErr,
			step1Val: step1.value,
			syncClosedOnThrow: syncClosedOnThrow,
			throwTypeErr: throwTypeErr,
		});
	`)
	want := `{"log":["got:1","break_ret:0","null_ret:2","abrupt_ret_called"],"caughtAbrupt":"body-boom","nonObjRetTypeErr":true,"step1Val":"y1","syncClosedOnThrow":true,"throwTypeErr":true}`
	if got != want {
		t.Fatalf("for-await-of / AsyncFromSyncIterator mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave8B_ModeScriptGlobalDeclsAndForIn(t *testing.T) {
	got := evalWave8BScript(t, `
		var gv = 10;
		function gf() { return 20; }
		for (var gv of [undefined]) {}

		const dVar = Object.getOwnPropertyDescriptor(globalThis, "gv");
		const dFn = Object.getOwnPropertyDescriptor(globalThis, "gf");
		const isDelTypeErr = (k) => {
			try { return !delete globalThis[k]; } catch (e) { return e instanceof TypeError; }
		};
		const delVar = isDelTypeErr("gv");
		const delFn = isDelTypeErr("gf");

		const base = { a: 1, b: 2 };
		const sub = Object.create(base);
		Object.defineProperty(sub, "a", { value: 99, enumerable: false });
		sub.c = 3;
		const keys = [];
		for (const k in sub) keys.push(k);

		const arr = [];
		arr[2] = "two";
		arr.extra = "x";
		const arrKeys = [];
		for (const k in arr) arrKeys.push(k);

		JSON.stringify({
			gvUndef: gv === undefined && "gv" in globalThis,
			dVarCfg: dVar.configurable,
			dVarWrt: dVar.writable,
			dVarEnum: dVar.enumerable,
			dFnCfg: dFn.configurable,
			dFnVal: dFn.value() === 20,
			delVar: delVar,
			delFn: delFn,
			forInKeys: keys,
			arrKeys: arrKeys,
		});
	`)
	want := `{"gvUndef":true,"dVarCfg":false,"dVarWrt":true,"dVarEnum":true,"dFnCfg":false,"dFnVal":true,"delVar":true,"delFn":true,"forInKeys":["c","b"],"arrKeys":["2","extra"]}`
	if got != want {
		t.Fatalf("GlobalDecl/for-in mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}
