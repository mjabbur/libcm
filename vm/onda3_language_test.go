package vm

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestOnda3_AsyncGeneratorReturnAndYieldStar(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
	var results = {};

	// 1. AsyncGenerator.prototype.return promise unwrapping in suspendedStart & suspendedYield
	(async () => {
		async function* g1() { throw new Error("must not resume"); }
		const it1 = g1();
		const r1 = await it1.return(Promise.resolve("unwrapped-start"));
		const r1b = await it1.next();
		results.startPromise = r1.value === "unwrapped-start" && r1.done === true && r1b.done === true;

		async function* g2() { yield 1; throw new Error("must not resume"); }
		const it2 = g2();
		const y2 = await it2.next();
		const r2 = await it2.return(Promise.resolve("unwrapped-yield"));
		results.yieldPromise = y2.value === 1 && r2.value === "unwrapped-yield" && r2.done === true;

		// 2. Broken promise in suspendedStart, completed, and suspendedYield try/catch
		const broken = Promise.resolve(42);
		Object.defineProperty(broken, "constructor", {
			get() { throw new Error("broken promise"); }
		});
		try {
			await g1().return(broken);
			results.startBroken = false;
		} catch (e) {
			results.startBroken = e.message === "broken promise";
		}

		const itComp = (async function*() {})();
		await itComp.next();
		try {
			await itComp.return(broken);
			results.completedBroken = false;
		} catch (e) {
			results.completedBroken = e.message === "broken promise";
		}

		let caughtErr = null;
		const itCatch = (async function*() {
			try { yield; return "bad"; } catch (e) { caughtErr = e; return 99; }
		})();
		await itCatch.next();
		const rCatch = await itCatch.return(broken);
		results.yieldBrokenCatch = caughtErr !== null && caughtErr.message === "broken promise" && rCatch.value === 99 && rCatch.done === true;

		// 3. yield* must not unwrap promises from manually implemented async iterators
		const innerP = Promise.resolve("inner");
		const manualIter = {
			[Symbol.asyncIterator]() { return this; },
			next() { return { done: false, value: innerP }; }
		};
		const itManual = (async function*() { yield* manualIter; })();
		const rManual = await itManual.next();
		results.notUnwrapped = rManual.value === innerP && rManual.done === false;

		// 4. yield* missing return awaits received value
		const itNoRet = (async function*() {
			yield* {
				[Symbol.asyncIterator]() { return this; },
				next() { return { value: 1, done: false }; }
			};
		})();
		await itNoRet.next();
		const rNoRet = await itNoRet.return(Promise.resolve(2).then(() => 3));
		results.missingReturnAwaited = rNoRet.value === 3 && rNoRet.done === true;

		// 5. return; vs return undefined; microtask ticks
		const ticks = [];
		Promise.resolve(0)
			.then(() => ticks.push("tick1"))
			.then(() => ticks.push("tick2"));
		await Promise.all([
			(async function*() {})().next().then(() => ticks.push("g1")),
			(async function*() { return; })().next().then(() => ticks.push("g2")),
			(async function*() { return undefined; })().next().then(() => ticks.push("g3")),
		]);
		results.returnTicks = ticks.join(",");
	})();
	`
	if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	gotAny, err := v.EvalJSON(`results`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	m, ok := gotAny.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %T", gotAny)
	}
	for _, k := range []string{"startPromise", "yieldPromise", "startBroken", "completedBroken", "yieldBrokenCatch", "notUnwrapped", "missingReturnAwaited"} {
		if m[k] != true {
			t.Fatalf("expected %s === true, got %#v (all=%#v)", k, m[k], m)
		}
	}
	if m["returnTicks"] != "tick1,g1,g2,tick2,g3" {
		t.Fatalf("expected returnTicks='tick1,g1,g2,tick2,g3', got %#v", m["returnTicks"])
	}
}

func TestOnda3_LanguageSemanticsWave1(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	src := `
	// for (let ...) initial per-iteration lexical scope open
	var probeBefore, probeTest, probeIncr, probeBody;
	var run = true;
	for (
		let x = 'outside', _ = probeBefore = function() { return x; };
		run && (x = 'inside', probeTest = function() { return x; });
		probeIncr = function() { return x; }
	) probeBody = function() { return x; }, run = false;

	// Member call evaluates base/prop before arguments
	var fooCalled = false;
	function foo() { fooCalled = true; }
	var o = {};
	var callOrderOk = false;
	try {
		o.bar.gar(foo());
	} catch (e) {
		callOrderOk = (e instanceof TypeError) && !fooCalled;
	}

	// yield* passes explicit undefined (1 arg) on initial next
	var nextArgsLen = -1, nextArg0 = "sentinel";
	function* genYieldStar() {
		yield* {
			[Symbol.iterator]() {
				return {
					next() {
						nextArgsLen = arguments.length;
						nextArg0 = arguments[0];
						return { done: true };
					}
				};
			}
		};
	}
	genYieldStar().next(9876);

	({
		before: probeBefore(),
		test: probeTest(),
		body: probeBody(),
		incr: probeIncr(),
		callOrderOk,
		nextArgsLen,
		nextArg0IsUndef: nextArg0 === undefined,
	});
	`
	got, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	m := got.(map[string]any)
	if m["before"] != "outside" || m["test"] != "inside" || m["body"] != "inside" || m["incr"] != "inside" {
		t.Fatalf("unexpected for-let probes: %#v", m)
	}
	if m["callOrderOk"] != true {
		t.Fatalf("expected callOrderOk=true, got %#v", m)
	}
	if m["nextArgsLen"] != float64(1) || m["nextArg0IsUndef"] != true {
		t.Fatalf("unexpected yield* next args: %#v", m)
	}
}

func TestOnda3_ImportDeferHelpersAndFailClosed(t *testing.T) {
	// 1. Fail-closed when ModuleResolver is nil.
	vNoRes, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = vNoRes.Eval(`import defer * as ns from "./a.js";`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if err == nil || !strings.Contains(err.Error(), "ModuleResolver") {
		t.Fatalf("expected ModuleResolver fail-closed error, got %v", err)
	}
	pVal, err := vNoRes.opImportCall(value.Undefined(), value.Undefined(), "", compiler.ImportPhaseDefer)
	if err != nil {
		t.Fatalf("opImportDefer returned unexpected Go error: %v", err)
	}
	pid, ok := vNoRes.getPromiseID(pVal)
	if !ok {
		t.Fatalf("expected promise from opImportDefer")
	}
	if pr := vNoRes.promiseAt(pid); pr.state != promiseRejected {
		t.Fatalf("expected rejected promise when ModuleResolver is nil, got state=%v", pr.state)
	}

	// 2. Deferred evaluation skips dep body until accessed, evaluates TLA transitive deps eagerly,
	//    ignores Symbol / "then" / [[Set]], and shares identity across imports.
	files := map[string]string{
		"entry.js": `
			import defer * as d1 from "./sync.js";
			import defer * as d2 from "./sync.js";
			import * as e1 from "./sync.js";
			import defer * as dtla from "./wrap_tla.js";
			globalThis.entryLog = [...globalThis.log];
			globalThis.sameDeferred = (d1 === d2);
			globalThis.distinctFromEager = (d1 !== e1);
			globalThis.tagDeferred = d1[Symbol.toStringTag];
			globalThis.tagEager = e1[Symbol.toStringTag];
			globalThis.d1 = d1;
			globalThis.dtla = dtla;
		`,
		"sync.js": `
			globalThis.log.push("sync");
			export let x = 42;
			export const then = () => "exported-then";
		`,
		"wrap_tla.js": `
			import "./tla.js";
			globalThis.log.push("wrap_tla");
			export const y = 7;
		`,
		"tla.js": `
			globalThis.log.push("tla-start");
			await Promise.resolve(0);
			globalThis.log.push("tla-end");
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		name := strings.TrimPrefix(specifier, "./")
		src, ok := files[name]
		if !ok {
			return "", "", errors.New("not found: " + specifier)
		}
		return name, src, nil
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := v.Eval(`globalThis.log = [];`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("init log: %v", err)
	}
	if _, err := v.Eval(files["entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "entry.js"}); err != nil {
		t.Fatalf("eval entry.js: %v", err)
	}

	// Verify entryLog ran tla-start, tla-end, and sync (because e1 also imported sync eagerly),
	// while wrap_tla (deferred, no TLA of its own) has NOT executed yet!
	resAny, err := v.EvalJSON(`({
		entryLog: globalThis.entryLog,
		sameDeferred: globalThis.sameDeferred,
		distinctFromEager: globalThis.distinctFromEager,
		tagDeferred: globalThis.tagDeferred,
		tagEager: globalThis.tagEager,
	})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	res := resAny.(map[string]any)
	if res["sameDeferred"] != true || res["distinctFromEager"] != true {
		t.Fatalf("unexpected deferred namespace identity: %#v", res)
	}
	if res["tagDeferred"] != "Deferred Module" || res["tagEager"] != "Module" {
		t.Fatalf("unexpected toStringTag: %#v", res)
	}

	// Test package-internal deferred namespace helpers directly on dtla (which is still unevaluated).
	dtlaVal, err := v.Eval(`globalThis.dtla`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("get dtla: %v", err)
	}
	mod, isDef := v.findModuleNamespaceEx(dtlaVal.RefOffset())
	if mod == nil || !isDef {
		t.Fatalf("expected deferred moduleRecord for dtla")
	}
	// Accessing "then" or Symbol on deferred namespace must NOT evaluate wrap_tla.js.
	thenAtom, _ := v.internString("then")
	thenVal, err := v.moduleNsGet(mod, isDef, thenAtom, dtlaVal)
	if err != nil || !thenVal.IsUndefined() {
		t.Fatalf("expected undefined for deferred 'then', got %v, err=%v", thenVal, err)
	}
	hasThen, err := v.moduleNsHasProperty(mod, isDef, thenAtom)
	if err != nil || hasThen {
		t.Fatalf("expected false for 'then' in deferred ns, got %v, err=%v", hasThen, err)
	}
	if setOk, err := v.moduleNsSetProperty(mod, isDef, thenAtom, value.Int32(1)); err != nil || setOk {
		t.Fatalf("expected false for [[Set]] on deferred ns, got %v, err=%v", setOk, err)
	}
	if mod.state == modStateEvaluated {
		t.Fatalf("wrap_tla.js must still be unevaluated after symbol/then/set operations")
	}
	// Accessing "y" triggers evaluation of wrap_tla.js!
	yAtom, _ := v.internString("y")
	yVal, err := v.moduleNsGet(mod, isDef, yAtom, dtlaVal)
	if err != nil || !yVal.IsInt32() || yVal.AsInt32() != 7 {
		t.Fatalf("expected y=7 after deferred eval, got %v, err=%v", yVal, err)
	}
	if mod.state != modStateEvaluated {
		t.Fatalf("expected wrap_tla.js to be modStateEvaluated after accessing 'y'")
	}

	// Test checkGlobalLexDecls rejects non-configurable global properties like "undefined".
	if err := v.checkGlobalLexDecls([]string{"undefined"}); err == nil {
		t.Fatalf("expected SyntaxError for checkGlobalLexDecls(['undefined'])")
	}
	if err := v.checkGlobalLexDecls([]string{"nonExistentGlobalBinding"}); err != nil {
		t.Fatalf("unexpected error for non-restricted global: %v", err)
	}
	_ = arena.NullOffset
}

func TestOnda3_SeamIntegrationEndToEnd(t *testing.T) {
	files := map[string]string{
		"main.js": `
			import defer * as dns from "./mod.js";
			import * as ens from "./mod.js";
			globalThis.seam = {};
			globalThis.seam.beforeKeys = Object.keys(dns);
			globalThis.seam.thenVal = dns.then;
			globalThis.seam.thenIn = ("then" in dns);
			globalThis.seam.symIn = (Symbol.iterator in dns);
			globalThis.seam.distinct = (dns !== ens);
			globalThis.seam.tagDef = dns[Symbol.toStringTag];
			globalThis.seam.tagEager = ens[Symbol.toStringTag];
			globalThis.seam.xVal = dns.x;
			globalThis.seam.protoGet = Object.create(dns).x;

			let freezeThrew = false;
			try { Object.freeze(dns); } catch (e) { freezeThrew = e instanceof TypeError; }
			globalThis.seam.freezeThrew = freezeThrew;
			globalThis.seam.isFrozen = Object.isFrozen(dns);

			const dynDef = await import.defer("./dyn.js");
			globalThis.seam.dynBefore = [...globalThis.dynLog];
			globalThis.seam.dynVal = dynDef.v;
			globalThis.seam.dynAfter = [...globalThis.dynLog];
		`,
		"mod.js": `
			export const x = 123;
			export const then = () => "not-thenable";
		`,
		"dyn.js": `
			globalThis.dynLog.push("dyn-eval");
			export const v = 456;
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		name := strings.TrimPrefix(specifier, "./")
		src, ok := files[name]
		if !ok {
			return "", "", errors.New("not found: " + specifier)
		}
		return name, src, nil
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := v.Eval(`globalThis.dynLog = [];`, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("init dynLog: %v", err)
	}
	if _, err := v.Eval(files["main.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "main.js"}); err != nil {
		t.Fatalf("eval main.js: %v", err)
	}
	seamAny, err := v.EvalJSON(`globalThis.seam`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON seam: %v", err)
	}
	sm := seamAny.(map[string]any)
	if sm["thenVal"] != nil || sm["thenIn"] != false || sm["symIn"] != false {
		t.Fatalf("deferred ns should treat 'then' and Symbols as symbol-like: %#v", sm)
	}
	if sm["distinct"] != true || sm["tagDef"] != "Deferred Module" || sm["tagEager"] != "Module" {
		t.Fatalf("unexpected ns identity/tag: %#v", sm)
	}
	if sm["xVal"] != float64(123) || sm["protoGet"] != float64(123) {
		t.Fatalf("unexpected ns export read: %#v", sm)
	}
	if sm["freezeThrew"] != true || sm["isFrozen"] != false {
		t.Fatalf("unexpected Object.freeze(ns) behavior: %#v", sm)
	}
	if sm["dynVal"] != float64(456) {
		t.Fatalf("unexpected import.defer result: %#v", sm)
	}
	dynBefore := sm["dynBefore"].([]any)
	dynAfter := sm["dynAfter"].([]any)
	if len(dynBefore) != 0 || len(dynAfter) != 1 || dynAfter[0] != "dyn-eval" {
		t.Fatalf("unexpected dynLog before=%v after=%v", dynBefore, dynAfter)
	}

	// Script global restricted lexical check (`let undefined;` -> SyntaxError)
	if _, err := v.Eval(`let undefined;`, compiler.CompileOptions{Mode: compiler.ModeScript}); err == nil || !strings.Contains(err.Error(), "SyntaxError") {
		t.Fatalf("expected SyntaxError for 'let undefined;', got %v", err)
	}

	// Global accessor typeof, generator prototype, catch scope, for-in delete, primitive PutValue
	scriptRes, err := v.EvalJSON(`(() => {
		let getterCount = 0;
		Object.defineProperty(globalThis, "__onda3_y", {
			get() { getterCount++; return 1; },
			configurable: true,
		});
		const typeofY = typeof __onda3_y;
		delete globalThis.__onda3_y;

		function* g() {}
		const desc = Object.getOwnPropertyDescriptor(g, "prototype");
		const protoOk = desc && desc.writable === true && desc.enumerable === false && desc.configurable === false;
		const GenProto = Object.getPrototypeOf(g).prototype;
		g.prototype = null;
		const defaultProtoOk = Object.getPrototypeOf(g()) === GenProto;

		let probeParam, probeBlock;
		let cx = "outside";
		try { throw []; } catch ([_ = probeParam = () => cx]) {
			probeBlock = () => cx;
			let cx = "inside";
		}

		const delObj = Object.create(null);
		delObj.a = 1; delObj.b = 2; delObj.c = 3;
		let accum = "";
		for (const k in delObj) {
			delete delObj.b;
			accum += k + delObj[k];
		}

		let primSetCount = 0;
		const origProto = Object.getPrototypeOf(Number.prototype);
		Object.setPrototypeOf(Number.prototype, new Proxy({}, { set() { primSetCount++; return true; } }));
		0..__onda3_test = 1;
		Object.setPrototypeOf(Number.prototype, origProto);

		return {
			typeofY, getterCount, protoOk, defaultProtoOk,
			catchParam: probeParam(), catchBlock: probeBlock(),
			accum, primSetCount,
		};
	})()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("scriptRes EvalJSON failed: %v", err)
	}
	rm := scriptRes.(map[string]any)
	if rm["typeofY"] != "number" || rm["getterCount"] != float64(1) {
		t.Fatalf("unexpected typeof global accessor: %#v", rm)
	}
	if rm["protoOk"] != true || rm["defaultProtoOk"] != true {
		t.Fatalf("unexpected generator prototype: %#v", rm)
	}
	if rm["catchParam"] != "outside" || rm["catchBlock"] != "inside" {
		t.Fatalf("unexpected catch block lexical scope: %#v", rm)
	}
	if rm["accum"] != "a1c3" {
		t.Fatalf("unexpected for-in delete result: %#v", rm)
	}
	if rm["primSetCount"] != float64(1) {
		t.Fatalf("unexpected primitive PutValue proxy count: %#v", rm)
	}
}

func TestOnda3_DeferredNamespaceKeyPinningAcrossGC(t *testing.T) {
	// Ensure dynamic property keys (and defineProperty valField) survive GC
	// triggered during ensureDeferredNamespaceEvaluation in all 5 moduleNs* paths.
	mkMod := func(valExpr string) string {
		return `
			let acc = 0;
			for (let i = 0; i < 600; i++) {
				const tmp = { s: "gc_junk_" + i + "_abcdef", arr: [i, i + 1, i + 2] };
				acc += tmp.arr[0];
			}
			gc();
			export const dynExported = ` + valExpr + `;
		`
	}
	files := map[string]string{
		"m_get.js":  mkMod(`acc > 0 ? 101 : 0`),
		"m_has.js":  mkMod(`acc > 0 ? 102 : 0`),
		"m_gopd.js": mkMod(`acc > 0 ? 103 : 0`),
		"m_del.js":  mkMod(`acc > 0 ? 104 : 0`),
		"m_def.js":  mkMod(`"val_" + "105"`),
		"entry.js": `
			import defer * as nsGet from "./m_get.js";
			import defer * as nsHas from "./m_has.js";
			import defer * as nsGopd from "./m_gopd.js";
			import defer * as nsDel from "./m_del.js";
			import defer * as nsDef from "./m_def.js";

			// Create dead allocations first so k1..k5 / dynVal relocate when gc() compacts.
			for (let i = 0; i < 200; i++) {
				void ("pre_junk_" + i + "_" + "x".repeat(32));
			}
			const k1 = "dyn" + "Exported";
			const k2 = ["dyn", "Exported"].join("");
			const k3 = "dynExp" + "orted";
			const k4 = "dynEx" + "ported";
			const k5 = "dyn" + "Exp" + "orted";
			const dynVal = "val" + "_105";

			globalThis.pinRes = {
				got: nsGet[k1],
				has: k2 in nsHas,
				gopdVal: Object.getOwnPropertyDescriptor(nsGopd, k3).value,
				delOk: (() => {
					"use strict";
					try { delete nsDel[k4]; return false; } catch (e) { return e instanceof TypeError; }
				})(),
				defMatchOk: (() => {
					const ok = Reflect.defineProperty(nsDef, k5, {
						value: dynVal,
						writable: true,
						enumerable: true,
						configurable: false,
					});
					return ok && nsDef[k5] === "val_105";
				})(),
			};
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		name := strings.TrimPrefix(specifier, "./")
		src, ok := files[name]
		if !ok {
			return "", "", errors.New("not found: " + specifier)
		}
		return name, src, nil
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	gcCalls := 0
	if err := v.RegisterHostFunc("gc", func(vm *VM, args []value.Value) (value.Value, error) {
		gcCalls++
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc gc: %v", err)
	}
	if _, err := v.Eval(files["entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "entry.js"}); err != nil {
		t.Fatalf("eval entry.js: %v", err)
	}
	if gcCalls != 5 {
		t.Fatalf("expected 5 explicit GC runs across deferred evaluations, got %d", gcCalls)
	}
	resAny, err := v.EvalJSON(`globalThis.pinRes`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	res := resAny.(map[string]any)
	if res["got"] != float64(101) {
		t.Fatalf("expected got=101, got %#v", res)
	}
	if res["has"] != true {
		t.Fatalf("expected has=true, got %#v", res)
	}
	if res["gopdVal"] != float64(103) {
		t.Fatalf("expected gopdVal=103, got %#v", res)
	}
	if res["delOk"] != true {
		t.Fatalf("expected delOk=true, got %#v", res)
	}
	if res["defMatchOk"] != true {
		t.Fatalf("expected defMatchOk=true, got %#v", res)
	}
}
