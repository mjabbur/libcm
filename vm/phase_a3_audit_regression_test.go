package vm_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestPhaseA3Audit_NewFromBaseWithESM(t *testing.T) {
	baseCfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(baseCfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, referrer string) (string, string, error) {
		switch spec {
		case "./math.js":
			return "math.js", `export let count = 10; export function inc() { count += 5; return count; }`, nil
		default:
			return "", "", fmt.Errorf("secret-internal-path: %s", spec)
		}
	}

	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	res, err := v.EvalJSON(`
		import { count, inc } from "./math.js";
		const before = count;
		const after = inc();
		return ({ before, after, live: count });
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.js"})
	if err != nil {
		t.Fatalf("EvalJSON static ESM on NewFromBase: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok || m["before"] != float64(10) || m["after"] != float64(15) || m["live"] != float64(15) {
		t.Fatalf("unexpected static ESM result: %#v", res)
	}
}

func TestPhaseA3Audit_AsyncFunctionESMUnderGCStress(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024 // tight arena to force GC during async+ESM startup
	cfg.ModuleResolver = func(spec, referrer string) (string, string, error) {
		if spec == "./dep.js" {
			return "dep.js", `
				export let x = 40;
				export function bump() { x += 2; return x; }
			`, nil
		}
		return "", "", fmt.Errorf("not found: %s", spec)
	}

	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// Pre-fill arena with garbage to make GC very likely during RunAsync startup.
	_, err = v.Eval(`
		let junk = [];
		for (let i = 0; i < 600; i++) junk.push({ s: "padding_" + i, n: i });
		junk = null;
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("prep garbage: %v", err)
	}

	src := `
		import { x, bump } from "./dep.js";
		function hoistedHelper() { return bump(); }
		const a = await Promise.resolve(x);
		const b = hoistedHelper();
		return a + ":" + b + ":" + x;
	`
	_, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "main.js"})
	if err != nil {
		t.Fatalf("RunAsync ESM under GC stress failed: %v", err)
	}
	goVal, _ := v.ValueToGo(val)
	if goVal != "40:42:42" {
		t.Fatalf("got %v, want 40:42:42", goVal)
	}
}

func TestPhaseA3Audit_DynamicImportFatalFuelNotCatchable(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000
	cfg.ModuleResolver = func(spec, referrer string) (string, string, error) {
		if spec == "./spin.js" {
			return "spin.js", `let i = 0; while (true) { i++; } export const x = i;`, nil
		}
		return "", "", fmt.Errorf("missing")
	}

	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	_, _, err = v.RunAsync(`
		try {
			await import("./spin.js");
			return "should-not-resolve";
		} catch (e) {
			return "caught:" + String(e);
		}
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.js"})
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel to propagate uncatchably, got %v", err)
	}
}

func TestPhaseA3Audit_ESMExportStarAmbiguityNamespaceAndRollback(t *testing.T) {
	shouldFailDep := true
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, referrer string) (string, string, error) {
		switch spec {
		case "./a.js":
			return "a.js", `export const dup = "from-a"; export const onlyA = 1; export default "def-a";`, nil
		case "./b.js":
			return "b.js", `export const dup = "from-b"; export const onlyB = 2; export default "def-b";`, nil
		case "./base.js":
			return "base.js", `export const shared = 99;`, nil
		case "./d1.js":
			return "d1.js", `export * from "./base.js";`, nil
		case "./d2.js":
			return "d2.js", `export * from "./base.js";`, nil
		case "./combo.js":
			return "combo.js", `
				export * from "./a.js";
				export * from "./b.js";
				export * from "./d1.js";
				export * from "./d2.js";
			`, nil
		case "./flaky_parent.js":
			return "flaky_parent.js", `import { v } from "./flaky_child.js"; export const res = v;`, nil
		case "./flaky_child.js":
			if shouldFailDep {
				return "", "", fmt.Errorf("INTERNAL_SECRET_DB_DSN=postgres://leak")
			}
			return "flaky_child.js", `export const v = "recovered";`, nil
		default:
			return "", "", fmt.Errorf("INTERNAL_SECRET_PATH=/etc/shadow")
		}
	}

	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	// 1. Export * ambiguity + diamond preservation + non-extensible namespace + sanitized error.
	_, val, err := v.RunAsync(`
		const ns = await import("./combo.js");
		const hasDup = ("dup" in ns);
		const keys = Object.keys(ns).join(",");
		const extensible = Object.isExtensible(ns);
		let addThrew = false;
		try {
			Object.defineProperty(ns, "extra", { value: 1 });
		} catch (e) {
			addThrew = e instanceof TypeError;
		}
		let errMsg = "";
		try {
			await import("./flaky_parent.js");
		} catch (e) {
			errMsg = String(e);
		}
		return { hasDup, keys, shared: ns.shared, extensible, addThrew, errMsg };
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.js"})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	goVal, _ := v.ValueToGo(val)
	m := goVal.(map[string]any)
	if m["hasDup"] != false {
		t.Fatalf("expected ambiguous export * 'dup' to be omitted, got hasDup=%v", m["hasDup"])
	}
	if m["keys"] != "onlyA,onlyB,shared" {
		t.Fatalf("expected keys 'onlyA,onlyB,shared', got %v", m["keys"])
	}
	if m["shared"] != float64(99) {
		t.Fatalf("expected diamond export 'shared' == 99, got %v", m["shared"])
	}
	if m["extensible"] != false || m["addThrew"] != true {
		t.Fatalf("expected non-extensible module namespace, got extensible=%v addThrew=%v", m["extensible"], m["addThrew"])
	}
	errMsg, _ := m["errMsg"].(string)
	if strings.Contains(errMsg, "INTERNAL_SECRET") || !strings.Contains(errMsg, "module resolution failed") {
		t.Fatalf("expected sanitized resolver error without secret leak, got %q", errMsg)
	}

	// 2. Retry flaky_parent.js after rollback — should succeed cleanly.
	shouldFailDep = false
	_, val2, err := v.RunAsync(`
		const ns = await import("./flaky_parent.js");
		return ns.res;
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry2.js"})
	if err != nil {
		t.Fatalf("retry after rollback failed: %v", err)
	}
	goVal2, _ := v.ValueToGo(val2)
	if goVal2 != "recovered" {
		t.Fatalf("expected 'recovered', got %v", goVal2)
	}
}

func TestPhaseA3Audit_ProxySpreadAssignIterIsArrayAndNewTarget(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	res, err := v.EvalJSON(`(() => {
		// 1. Proxy with for..of, [...p], Array.from(p), new WeakMap(p)
		const arrP = new Proxy([1, 2, 3], {
			get(t, k, r) {
				const val = Reflect.get(t, k, r);
				return k !== "length" && typeof val === "number" ? val * 10 : val;
			}
		});
		const spreadA = [...arrP];
		const forOfA = [];
		for (const x of arrP) forOfA.push(x);
		const fromA = Array.from(arrP);

		const k1 = {}, k2 = {};
		const entriesP = new Proxy([[k1, "one"], [k2, "two"]], {});
		const wm = new WeakMap(entriesP);
		const wmRes = wm.get(k1) + ":" + wm.get(k2);

		// 2. Proxy with {...p} and Object.assign({}, p) respecting enumerability
		const symE = Symbol("e");
		const symN = Symbol("n");
		const objP = new Proxy({ a: 1, [symE]: 2 }, {
			ownKeys() { return ["a", "hidden", symE, symN]; },
			getOwnPropertyDescriptor(t, k) {
				if (k === "hidden" || k === symN) return { value: 99, enumerable: false, configurable: true };
				return { value: t[k], enumerable: true, configurable: true };
			}
		});
		const spreadO = { ...objP };
		const assignO = Object.assign({}, objP);

		// 3. Array.isArray with nested Proxy and revoked Proxy
		const nestedArrP = new Proxy(new Proxy([], {}), {});
		const isArrNested = Array.isArray(nestedArrP);
		const { proxy: revArrP, revoke } = Proxy.revocable([], {});
		revoke();
		let isArrRevokedThrew = false;
		try {
			Array.isArray(revArrP);
		} catch (e) {
			isArrRevokedThrew = e instanceof TypeError;
		}

		// 4. Reflect.construct propagates newTarget.prototype getter/proxy error
		function Base() {}
		const badNewTarget = new Proxy(function() {}, {
			get(t, k) {
				if (k === "prototype") throw new RangeError("proto-boom");
				return Reflect.get(t, k);
			}
		});
		let ctorErr = "";
		try {
			Reflect.construct(Base, [], badNewTarget);
		} catch (e) {
			ctorErr = e.name + ":" + e.message;
		}
		let nativeCtorErr = "";
		try {
			Reflect.construct(Array, [], badNewTarget);
		} catch (e) {
			nativeCtorErr = e.name + ":" + e.message;
		}

		// 5. setElem on Proxy wrapping frozen object dispatches to Proxy trap & enforces ES262 §10.5.9 invariant
		const frozen = Object.freeze({ x: 1 });
		let setTrapCount = 0;
		const frozenP = new Proxy(frozen, {
			set(t, k, val) {
				setTrapCount++;
				return true;
			}
		});
		let setDiffThrew = false;
		try {
			frozenP["x"] = 2;
		} catch (e) {
			setDiffThrew = e instanceof TypeError;
		}
		frozenP["x"] = 1;

		return {
			spreadA,
			forOfA,
			fromA,
			wmRes,
			spreadOKeys: Object.keys(spreadO),
			spreadOSym: spreadO[symE],
			spreadONonEnumSym: symN in spreadO,
			assignOKeys: Object.keys(assignO),
			assignOSym: assignO[symE],
			isArrNested,
			isArrRevokedThrew,
			ctorErr,
			nativeCtorErr,
			setTrapCount,
			setDiffThrew
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	m := res.(map[string]any)
	if fmt.Sprint(m["spreadA"]) != "[10 20 30]" || fmt.Sprint(m["forOfA"]) != "[10 20 30]" || fmt.Sprint(m["fromA"]) != "[10 20 30]" {
		t.Fatalf("unexpected proxy array iteration: spread=%v forOf=%v from=%v", m["spreadA"], m["forOfA"], m["fromA"])
	}
	if m["wmRes"] != "one:two" {
		t.Fatalf("unexpected WeakMap(proxy): %v", m["wmRes"])
	}
	if fmt.Sprint(m["spreadOKeys"]) != "[a]" || m["spreadOSym"] != float64(2) || m["spreadONonEnumSym"] != false {
		t.Fatalf("unexpected proxy object spread: keys=%v sym=%v nonEnum=%v", m["spreadOKeys"], m["spreadOSym"], m["spreadONonEnumSym"])
	}
	if fmt.Sprint(m["assignOKeys"]) != "[a]" || m["assignOSym"] != float64(2) {
		t.Fatalf("unexpected Object.assign(proxy): keys=%v sym=%v", m["assignOKeys"], m["assignOSym"])
	}
	if m["isArrNested"] != true || m["isArrRevokedThrew"] != true {
		t.Fatalf("unexpected Array.isArray(proxy): nested=%v revokedThrew=%v", m["isArrNested"], m["isArrRevokedThrew"])
	}
	if m["ctorErr"] != "RangeError:proto-boom" || m["nativeCtorErr"] != "RangeError:proto-boom" {
		t.Fatalf("unexpected newTarget.prototype propagation: ctor=%v native=%v", m["ctorErr"], m["nativeCtorErr"])
	}
	if m["setTrapCount"] != float64(2) || m["setDiffThrew"] != true {
		t.Fatalf("unexpected Proxy(frozen) set invariant behavior: count=%v diffThrew=%v", m["setTrapCount"], m["setDiffThrew"])
	}
}

func TestPhaseA3Audit_ReflectDefinePropertyConcatAndToPrimitiveKey(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	res, err := v.EvalJSON(`(() => {
		// 1. Reflect.defineProperty throws on invalid ToPropertyDescriptor, returns false on refusal
		const frozen = Object.freeze({ a: 1 });
		const refusedFrozen = Reflect.defineProperty(frozen, "b", { value: 2 });
		let invalidGetThrew = false;
		try {
			Reflect.defineProperty(frozen, "b", { get: 42 });
		} catch (e) {
			invalidGetThrew = e instanceof TypeError;
		}
		let mixedDescThrew = false;
		try {
			Reflect.defineProperty({}, "b", { value: 1, get() { return 1; } });
		} catch (e) {
			mixedDescThrew = e instanceof TypeError;
		}
		let getterDescThrew = false;
		try {
			Reflect.defineProperty({}, "b", {
				get enumerable() { throw new RangeError("desc-boom"); }
			});
		} catch (e) {
			getterDescThrew = e instanceof RangeError;
		}

		// 2. Array.prototype.concat safe length clamping
		let concatInfThrew = false;
		try {
			[].concat({ [Symbol.isConcatSpreadable]: true, length: Infinity });
		} catch (e) {
			concatInfThrew = e instanceof RangeError;
		}
		let concatHugeThrew = false;
		try {
			[].concat({ [Symbol.isConcatSpreadable]: true, length: 1e12 });
		} catch (e) {
			concatHugeThrew = e instanceof RangeError;
		}

		// 3. Computed property key with Symbol.toPrimitive (string and Symbol)
		const sym = Symbol("k");
		const keyStr = { [Symbol.toPrimitive](hint) { return "p_" + hint; } };
		const keySym = { [Symbol.toPrimitive]() { return sym; } };
		const target = { p_string: "strVal", [sym]: "symVal" };
		const gotStr = target[keyStr];
		const gotSym = target[keySym];
		target[keyStr] = "updated";

		// 4. Proxy toStringNoAlloc does not return empty string
		const pStr = String(new Proxy([1, 2], {}));

		return {
			refusedFrozen,
			invalidGetThrew,
			mixedDescThrew,
			getterDescThrew,
			concatInfThrew,
			concatHugeThrew,
			gotStr,
			gotSym,
			updated: target.p_string,
			pStr
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	m := res.(map[string]any)
	if m["refusedFrozen"] != false || m["invalidGetThrew"] != true || m["mixedDescThrew"] != true || m["getterDescThrew"] != true {
		t.Fatalf("unexpected Reflect.defineProperty behavior: %#v", m)
	}
	if m["concatInfThrew"] != true || m["concatHugeThrew"] != true {
		t.Fatalf("unexpected concat clamp behavior: inf=%v huge=%v", m["concatInfThrew"], m["concatHugeThrew"])
	}
	if m["gotStr"] != "strVal" || m["gotSym"] != "symVal" || m["updated"] != "updated" {
		t.Fatalf("unexpected computed key toPrimitive behavior: gotStr=%v gotSym=%v updated=%v", m["gotStr"], m["gotSym"], m["updated"])
	}
	if m["pStr"] != "1,2" {
		t.Fatalf("unexpected String(new Proxy([1,2], {})): got %v, want 1,2", m["pStr"])
	}
}
