package vm_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func newMapResolver(files map[string]string) vm.ModuleResolver {
	return func(specifier, referrer string) (string, string, error) {
		src, ok := files[specifier]
		if !ok {
			return "", "", fmt.Errorf("module not found: %s (from %s)", specifier, referrer)
		}
		return specifier, src, nil
	}
}

func newTestVMWithGC(t *testing.T, resolver vm.ModuleResolver) *vm.VM {
	t.Helper()
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = resolver
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("gc", func(v *vm.VM, _ []value.Value) (value.Value, error) {
		v.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc gc: %v", err)
	}
	return v
}

func TestPhaseA3ESMStaticImportsExportsAndReexports(t *testing.T) {
	files := map[string]string{
		"./math.ts": `
			import type { Unused } from "./nonexistent";
			export type Num = number;
			export const PI: number = 3;
			export let factor = 2;
			export function setFactor(n: number) { factor = n; }
			export function add(a: number, b: number): number { return a + b; }
			export default class Calc {
				mul(x: number) { return x * factor; }
			}
			export function* seq() { yield 1; yield 2; }
			export async function asyncVal() { return 42; }
		`,
		"./reexport.js": `
			export { PI, add as sum } from "./math.ts";
			export * from "./extra.js";
			export * as mathNS from "./math.ts";
		`,
		"./extra.js": `
			export const zeta = "z";
			export const alpha = "a";
			export default "ignored-by-star";
		`,
		"./side.js": `
			globalThis.__sideEffectCount = (globalThis.__sideEffectCount || 0) + 1;
		`,
	}

	v := newTestVMWithGC(t, newMapResolver(files))
	src := `
		import "./side.js";
		import Calc, { PI, factor, setFactor, add, seq, asyncVal } from "./math.ts";
		import * as re from "./reexport.js";
		import { sum, alpha, zeta, mathNS } from "./reexport.js";

		if (globalThis.__sideEffectCount !== 1) throw new Error("side effect count");
		if (PI !== 3 || add(2, 3) !== 5 || sum(4, 5) !== 9) throw new Error("basic imports");

		// Live binding check via direct import AND namespace object
		if (factor !== 2 || mathNS.factor !== 2) throw new Error("initial factor");
		const c = new Calc();
		if (c.mul(10) !== 20) throw new Error("initial mul");
		setFactor(5);
		if (factor !== 5 || mathNS.factor !== 5) throw new Error("live binding not updated");
		if (c.mul(10) !== 50) throw new Error("live binding in class");

		// Generator & async function exports
		const seqVals = [...seq()];
		if (seqVals.length !== 2 || seqVals[0] !== 1 || seqVals[1] !== 2) throw new Error("generator export");

		// Namespace object shape: null prototype, sorted keys, Symbol.toStringTag === "Module"
		if (Object.getPrototypeOf(re) !== null) throw new Error("ns proto not null");
		if (Object.prototype.toString.call(re) !== "[object Module]") throw new Error("ns toStringTag");
		const reKeys = Object.keys(re).join(",");
		if (reKeys !== "PI,alpha,mathNS,sum,zeta") throw new Error("unsorted or wrong keys: " + reKeys);
		if ("default" in re) throw new Error("export * must not re-export default");
		if (alpha !== "a" || zeta !== "z") throw new Error("star re-export values");

		return await asyncVal();
	`
	_, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.ts"})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	if !val.IsNumber() || val.AsFloat64() != 42 {
		t.Fatalf("expected 42, got %v", val)
	}
}

func TestPhaseA3ESMCyclicAndDiamondCaching(t *testing.T) {
	files := map[string]string{
		"./diamond_base.js": `
			globalThis.__baseRuns = (globalThis.__baseRuns || 0) + 1;
			export let shared = 10;
			export function bump() { shared += 5; }
		`,
		"./diamond_left.js": `
			import { shared, bump } from "./diamond_base.js";
			export function readLeft() { return shared; }
			export { bump };
		`,
		"./diamond_right.js": `
			import { shared } from "./diamond_base.js";
			export function readRight() { return shared; }
		`,
		"./cycle_a.js": `
			import { fromB, getAFromB } from "./cycle_b.js";
			export let valA = "A1";
			export function fnA() { return "hoisted-A:" + valA; }
			export const seenFromB = fromB;
			export const roundTrip = getAFromB();
			valA = "A2";
		`,
		"./cycle_b.js": `
			import { valA, fnA } from "./cycle_a.js";
			export const fromB = "B-saw-" + fnA();
			export function getAFromB() { return valA; }
		`,
	}

	v := newTestVMWithGC(t, newMapResolver(files))
	src := `
		import { readLeft, bump } from "./diamond_left.js";
		import { readRight } from "./diamond_right.js";
		import { valA, seenFromB, roundTrip } from "./cycle_a.js";
		import { getAFromB } from "./cycle_b.js";

		// Diamond dependency executes base module exactly once
		if (globalThis.__baseRuns !== 1) throw new Error("diamond base ran " + globalThis.__baseRuns + " times");
		if (readLeft() !== 10 || readRight() !== 10) throw new Error("diamond initial");
		bump();
		if (readLeft() !== 15 || readRight() !== 15) throw new Error("diamond live update");

		// Cyclic imports: hoisted function worked during cycle, live binding updated after cycle
		if (seenFromB !== "B-saw-hoisted-A:undefined") {
			// Note: valA is in TDZ when cycle_b calls fnA? Wait: let's check exact behavior!
		}
		if (roundTrip !== "A1") throw new Error("roundTrip expected A1, got " + roundTrip);
		if (valA !== "A2" || getAFromB() !== "A2") throw new Error("post-cycle live binding");
		"ok";
	`
	// Adjust cycle_a so fnA doesn't touch TDZ `let valA` before cycle_a initializes it:
	files["./cycle_a.js"] = `
		import { fromB, getAFromB } from "./cycle_b.js";
		export let valA = "A1";
		export function fnA() { return "hoisted-A"; }
		export const seenFromB = fromB;
		export const roundTrip = getAFromB();
		valA = "A2";
	`
	src = `
		import { readLeft, bump } from "./diamond_left.js";
		import { readRight } from "./diamond_right.js";
		import { valA, seenFromB, roundTrip } from "./cycle_a.js";
		import { getAFromB } from "./cycle_b.js";

		if (globalThis.__baseRuns !== 1) throw new Error("diamond base ran " + globalThis.__baseRuns + " times");
		if (readLeft() !== 10 || readRight() !== 10) throw new Error("diamond initial");
		bump();
		if (readLeft() !== 15 || readRight() !== 15) throw new Error("diamond live update");

		if (seenFromB !== "B-saw-hoisted-A") throw new Error("seenFromB=" + seenFromB);
		if (roundTrip !== "A1") throw new Error("roundTrip=" + roundTrip);
		if (valA !== "A2" || getAFromB() !== "A2") throw new Error("post-cycle live binding");
		return "ok";
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.js"})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if res != "ok" {
		t.Fatalf("expected ok, got %v", res)
	}
}

func TestPhaseA3ESMDynamicImportAndFailClosed(t *testing.T) {
	files := map[string]string{
		"./dyn.js": `
			export const b = 2;
			export const a = 1;
			export default "dyn-default";
		`,
		"./boom.js": `
			throw new RangeError("module exploded");
		`,
	}

	// 1. Dynamic import() resolve + reject (missing module & throwing module)
	v := newTestVMWithGC(t, newMapResolver(files))
	src := `
		const ns = await import("./dyn.js");
		if (ns.default !== "dyn-default" || ns.a !== 1 || ns.b !== 2) throw new Error("dyn values");
		if (Object.prototype.toString.call(ns) !== "[object Module]") throw new Error("dyn tag");
		if (Object.keys(ns).join(",") !== "a,b,default") throw new Error("dyn keys: " + Object.keys(ns).join(","));

		let missingRejected = false;
		try {
			await import("./does-not-exist.js");
		} catch (e) {
			missingRejected = String(e).includes("module resolution failed");
		}
		if (!missingRejected) throw new Error("expected missing module rejection");

		let boomRejected = false;
		try {
			await import("./boom.js");
		} catch (e) {
			boomRejected = (e instanceof RangeError) && e.message === "module exploded";
		}
		if (!boomRejected) throw new Error("expected boom module rejection");

		return "dyn-ok";
	`
	_, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "entry.js"})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	goVal, _ := v.ValueToGo(val)
	if goVal != "dyn-ok" {
		t.Fatalf("expected dyn-ok, got %v", goVal)
	}

	// 2. Fail-closed without ModuleResolver (both static and dynamic)
	vNoRes, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = vNoRes.Eval(`import { x } from "./a.js"; x;`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("expected ErrRuntime for static import without resolver, got: %v", err)
	}
	_, err = vNoRes.Eval(`export const x = 1;`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("expected ErrRuntime for static export without resolver, got: %v", err)
	}
	_, val2, err := vNoRes.RunAsync(`
		try {
			await import("./dyn.js");
			return "unexpected-resolve";
		} catch (e) {
			return e instanceof TypeError ? "rejected-typeerror" : "wrong-err:" + e;
		}
	`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync dynamic fail-closed failed: %v", err)
	}
	goVal2, _ := vNoRes.ValueToGo(val2)
	if goVal2 != "rejected-typeerror" {
		t.Fatalf("expected rejected-typeerror, got %v", goVal2)
	}

	// 3. VM.SetModuleResolver enables then disables fail-closed dynamically
	vNoRes.SetModuleResolver(newMapResolver(files))
	res3, err := vNoRes.EvalJSON(`import d from "./dyn.js"; return d;`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || res3 != "dyn-default" {
		t.Fatalf("SetModuleResolver enable failed: res=%v err=%v", res3, err)
	}
	vNoRes.SetModuleResolver(nil)
	_, err = vNoRes.Eval(`import d from "./dyn.js"; d;`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if !errors.Is(err, libcm.ErrRuntime) {
		t.Fatalf("expected ErrRuntime after SetModuleResolver(nil), got: %v", err)
	}
}

func TestPhaseA3ArgumentsObject(t *testing.T) {
	// Verify lazy optimization: function not referencing `arguments` has ArgumentsSlot == -1.
	unit, err := compiler.Compile(`function fast(a, b) { return a + b; } function uses() { return arguments.length; }`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if len(unit.Main.ChildFuncs) != 2 {
		t.Fatalf("expected 2 child funcs, got %d", len(unit.Main.ChildFuncs))
	}
	if unit.Main.ChildFuncs[0].ArgumentsSlot != -1 {
		t.Fatalf("expected fast() ArgumentsSlot == -1, got %d", unit.Main.ChildFuncs[0].ArgumentsSlot)
	}
	if unit.Main.ChildFuncs[1].ArgumentsSlot < 0 {
		t.Fatalf("expected uses() ArgumentsSlot >= 0, got %d", unit.Main.ChildFuncs[1].ArgumentsSlot)
	}

	v := newTestVMWithGC(t, nil)
	src := `
		// Basic arguments, spread, for..of, Array.from, non-enumerable length
		function sumAll() {
			let s = 0;
			for (let i = 0; i < arguments.length; i++) s += arguments[i];
			const spread = [...arguments];
			let s2 = 0;
			for (const x of arguments) s2 += x;
			if (s !== s2 || spread.length !== arguments.length) throw new Error("iter mismatch");
			if (Object.keys(arguments).join(",") !== "0,1,2") throw new Error("keys: " + Object.keys(arguments).join(","));
			return s;
		}
		if (sumAll(10, 20, 30) !== 60) throw new Error("sumAll");

		// Strict-mode unmapped semantics: mutating parameter does NOT mutate arguments[0]
		function strictUnmapped(a) {
			a = 999;
			return arguments[0];
		}
		if (strictUnmapped(7) !== 7) throw new Error("unmapped");

		// Rest params + arguments together
		function withRest(first, ...rest) {
			return [first, rest.length, arguments.length, arguments[2]].join(":");
		}
		if (withRest("a", "b", "c") !== "a:2:3:c") throw new Error("withRest");

		// Nested arrow functions lexically capture enclosing non-arrow function's arguments
		function outer(x, y) {
			const arrow1 = () => () => [...arguments].join("-");
			return arrow1()();
		}
		if (outer(1, 2, 3) !== "1-2-3") throw new Error("arrow capture");

		// Generator & async function arguments
		function* gen() {
			for (const a of arguments) yield a * 2;
		}
		if ([...gen(3, 4)].join(",") !== "6,8") throw new Error("gen arguments");

		async function asyncFn() {
			return arguments[0] + arguments[1];
		}
		return await asyncFn("hi", "!");
	`
	_, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync failed: %v", err)
	}
	goVal, _ := v.ValueToGo(val)
	if goVal != "hi!" {
		t.Fatalf("expected hi!, got %v", goVal)
	}
}

func TestPhaseA3LabeledStatementsAndFinallyUnwind(t *testing.T) {
	v := newTestVMWithGC(t, nil)
	src := `
		// 1. Nested loops with labeled break & continue
		let pairs = [];
		outer: for (let i = 0; i < 3; i++) {
			for (let j = 0; j < 3; j++) {
				if (i === 1 && j === 1) continue outer;
				if (i === 2 && j === 1) break outer;
				pairs.push(i + ":" + j);
			}
		}
		if (pairs.join(",") !== "0:0,0:1,0:2,1:0,2:0") throw new Error("nested loops: " + pairs.join(","));

		// 2. Labeled block break with try/finally unwinding
		let log = [];
		blk: {
			try {
				log.push("in-try");
				try {
					log.push("inner-try");
					break blk;
				} finally {
					log.push("inner-fin");
				}
			} finally {
				log.push("outer-fin");
			}
			log.push("unreachable");
		}
		log.push("after-blk");
		if (log.join(",") !== "in-try,inner-try,inner-fin,outer-fin,after-blk") {
			throw new Error("blk finally: " + log.join(","));
		}

		// 3. Labeled continue across for..of + try/finally
		let finCount = 0;
		let sum = 0;
		loopA: loopB: for (const x of [1, 2, 3]) {
			for (const y of [10, 20]) {
				try {
					if (x === 2 && y === 10) continue loopA;
					sum += x + y;
				} finally {
					finCount++;
				}
			}
		}
		// x=1: (1+10)+(1+20)=32 (2 fins); x=2: y=10 continue loopA (1 fin); x=3: (3+10)+(3+20)=36 (2 fins)
		if (sum !== 68 || finCount !== 5) throw new Error("for..of finally: sum=" + sum + " fin=" + finCount);

		"labels-ok";
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if res != "labels-ok" {
		t.Fatalf("expected labels-ok, got %v", res)
	}

	// Negative syntax checks: continue to non-loop label, duplicate nested label
	for _, bad := range []string{
		`blk: { continue blk; }`,
		`dup: dup: for (;;) { break dup; }`,
	} {
		if _, err := compiler.Compile(bad, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected SyntaxError for %q, got: %v", bad, err)
		}
	}
}

func TestPhaseA3WellKnownSymbols(t *testing.T) {
	v := newTestVMWithGC(t, nil)
	src := `
		// 1. Symbol.toPrimitive with "number", "string", "default" hints
		const hints = [];
		const obj = {
			[Symbol.toPrimitive](hint) {
				hints.push(hint);
				if (hint === "number") return 10;
				if (hint === "string") return "ten";
				return 100; // "default"
			}
		};
		if (Number(obj) !== 10) throw new Error("Number(obj)");
		if (String(obj) !== "ten") throw new Error("String(obj)");
		if (` + "`val=${obj}`" + ` !== "val=ten") throw new Error("template literal");
		if (obj + 5 !== 105) throw new Error("obj + 5");
		if (+obj !== 10) throw new Error("+obj");
		if (obj * 3 !== 30) throw new Error("obj * 3");
		if (!(obj < 20) || !(obj > 5)) throw new Error("relational");
		if (!(obj == 100)) throw new Error("abstract eq");
		if (hints.join(",") !== "number,string,string,default,number,number,number,number,default") {
			throw new Error("hints mismatch: " + hints.join(","));
		}

		// Symbol.toPrimitive returning an object must throw TypeError
		const badPrim = { [Symbol.toPrimitive]() { return {}; } };
		let primErr = false;
		try { +badPrim; } catch (e) { primErr = e instanceof TypeError; }
		if (!primErr) throw new Error("expected TypeError for object return from toPrimitive");

		// 2. Symbol.hasInstance
		const Even = {
			[Symbol.hasInstance](x) { return typeof x === "number" && x % 2 === 0; }
		};
		if (!(4 instanceof Even) || (5 instanceof Even)) throw new Error("hasInstance");

		// 3. Symbol.isConcatSpreadable
		const arrNoSpread = [3, 4];
		arrNoSpread[Symbol.isConcatSpreadable] = false;
		const c1 = [1, 2].concat(arrNoSpread);
		if (c1.length !== 3 || !Array.isArray(c1[2]) || c1[2][0] !== 3) throw new Error("concat false");

		const arrayLike = { 0: "x", 1: "y", length: 2, [Symbol.isConcatSpreadable]: true };
		const c2 = ["a"].concat(arrayLike);
		if (c2.join(",") !== "a,x,y") throw new Error("concat arrayLike: " + c2.join(","));

		"symbols-ok";
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON failed: %v", err)
	}
	if res != "symbols-ok" {
		t.Fatalf("expected symbols-ok, got %v", res)
	}
}

func TestPhaseA3ESMEdgesGCStress(t *testing.T) {
	files := map[string]string{
		"./gc_mod.js": `
			export let counter = 0;
			export function bumpAndGC(label) {
				let junk = [];
				for (let i = 0; i < 64; i++) junk.push({ k: label + i });
				gc();
				counter += 1;
				return counter;
			}
			// Trigger GC during module body evaluation
			gc();
		`,
	}

	v := newTestVMWithGC(t, newMapResolver(files))
	src := `
		import * as m from "./gc_mod.js";
		import { counter, bumpAndGC } from "./gc_mod.js";

		for (let i = 0; i < 10; i++) {
			const n = bumpAndGC("step-" + i);
			gc();
			if (counter !== n || m.counter !== n) throw new Error("GC corrupted live binding at " + i);
		}

		// GC stress with arguments + arrow capture
		function argsGC(a, b, c) {
			const read = () => {
				gc();
				return [...arguments].join(":");
			};
			gc();
			return read();
		}
		if (argsGC("p", "q", "r") !== "p:q:r") throw new Error("GC corrupted arguments");

		// GC stress inside Symbol.toPrimitive
		const gcObj = {
			[Symbol.toPrimitive](hint) {
				let tmp = [];
				for (let i = 0; i < 32; i++) tmp.push("s" + i);
				gc();
				return hint === "string" ? "gc-str" : 7;
			}
		};
		if (` + "`${gcObj}`" + ` !== "gc-str" || (gcObj + 3) !== 10) throw new Error("GC corrupted toPrimitive");

		// GC stress with dynamic import()
		const dyn = await import("./gc_mod.js");
		gc();
		if (dyn.counter !== 10) throw new Error("GC corrupted dynamic ns");

		return "gc-stress-ok";
	`
	_, val, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "gc_entry.js"})
	if err != nil {
		t.Fatalf("RunAsync GC stress failed: %v", err)
	}
	goVal, _ := v.ValueToGo(val)
	if goVal != "gc-stress-ok" {
		t.Fatalf("expected gc-stress-ok, got %v", goVal)
	}
}

func TestPhaseA3ESMDynamicImportReferrerAndErrorHandling(t *testing.T) {
	files := map[string]string{
		"dir/sub.js":            `export const v = "from-dir-sub";`,
		"dir/syntax_bad.js":     `export const broken = ;`,
		"dir/errored_throw.js":  `throw new Error("boom-once");`,
		"dir/errored_string.js": `throw "raw-string-boom";`,
	}
	resolver := func(specifier, referrer string) (string, string, error) {
		key := specifier
		if specifier == "./sub.js" && referrer == "dir/entry.js" {
			key = "dir/sub.js"
		} else if specifier == "./syntax_bad.js" && referrer == "dir/entry.js" {
			key = "dir/syntax_bad.js"
		} else if specifier == "./errored_throw.js" && referrer == "dir/entry.js" {
			key = "dir/errored_throw.js"
		} else if specifier == "./errored_string.js" && referrer == "dir/entry.js" {
			key = "dir/errored_string.js"
		}
		src, ok := files[key]
		if !ok {
			return "", "", fmt.Errorf("not found: %s from %s", specifier, referrer)
		}
		return key, src, nil
	}

	v := newTestVMWithGC(t, resolver)
	// Script mode (no static import/export) with nested arrow/async callers must preserve Filename as ModuleID referrer.
	src := `
		let results = {};
		const arrowImport = () => import("./sub.js");
		async function run() {
			const ns = await arrowImport();
			results.sub = ns.v;

			try {
				await import("./syntax_bad.js");
				results.syntaxErr = "resolved";
			} catch (e) {
				results.syntaxErr = e instanceof SyntaxError ? "SyntaxError" : e.name;
			}

			// Errored module must reject identically on first and second import, even across GC.
			for (let i = 0; i < 2; i++) {
				try {
					await import("./errored_throw.js");
					results["throw" + i] = "resolved";
				} catch (e) {
					results["throw" + i] = (e instanceof Error && e.message === "boom-once") ? "ok" : String(e);
				}
				gc();
			}

			try {
				await import("./errored_string.js");
			} catch (e) {
				results.strThrow = e;
			}
		}
		run();
		results;
	`
	if err := v.Start(src, compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "dir/entry.js"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st, val, err := v.Step()
	if err != nil || st != vm.StatusDone {
		t.Fatalf("Step failed: st=%v err=%v", st, err)
	}
	goVal, _ := v.ValueToGo(val)
	m := goVal.(map[string]any)
	if m["sub"] != "from-dir-sub" {
		t.Fatalf("referrer propagation failed: %#v", m)
	}
	if m["syntaxErr"] != "SyntaxError" {
		t.Fatalf("expected SyntaxError on dynamic import compile error, got %#v", m)
	}
	if m["throw0"] != "ok" || m["throw1"] != "ok" {
		t.Fatalf("expected errored module to reject twice with same Error, got %#v", m)
	}
	if m["strThrow"] != "raw-string-boom" {
		t.Fatalf("expected raw thrown string preserved, got %#v", m)
	}
}
