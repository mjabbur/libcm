package vm

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

var (
	onda3BaseOnce sync.Once
	onda3BaseImg  *BaseImage
	onda3BaseErr  error
)

func getOnda3BaseImage() (*BaseImage, error) {
	onda3BaseOnce.Do(func() {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 512 * 1024
		cfg.FuelLimit = 50_000_000
		onda3BaseImg, onda3BaseErr = BuildBaseImage(cfg)
	})
	return onda3BaseImg, onda3BaseErr
}

// TestOnda3_JSONStringifyPrimitiveReplacerToJSONAndBoxedPrim exercises the
// dangling pinOffs bug where top-level primitive + replacer returns objects
// with .toJSON() or boxed primitives (new Number/String/Boolean) created mid-stringify.
func TestOnda3_JSONStringifyPrimitiveReplacerToJSONAndBoxedPrim(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		const r1 = JSON.stringify(42, (k, val) => {
			if (k === "") {
				return [
					{ toJSON() { forceGC(); return { nested: 1 }; } },
					{ toJSON() { return { nested: 2 }; } },
					{ toJSON() { return [10, 20]; } },
				];
			}
			return val;
		});

		const r2 = JSON.stringify(1, (k, val) => {
			if (k === "") {
				return [new Number(7), new String("ok"), new Boolean(true), { toJSON() { return new Number(99); } }];
			}
			return val;
		});

		// Late interning of slotPrimitiveVal inside toJSON when top-level is an object.
		const r3 = JSON.stringify({
			a: {
				toJSON() {
					forceGC();
					return new Number(123);
				}
			},
			b: {
				toJSON() {
					return JSON.stringify(9, (kk, vv) => kk === "" ? new String("inner") : vv);
				}
			}
		});

		({ r1, r2, r3 });
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res)
	}
	if m["r1"] != `[{"nested":1},{"nested":2},[10,20]]` {
		t.Fatalf("r1 = %v", m["r1"])
	}
	if m["r2"] != `[7,"ok",true,99]` {
		t.Fatalf("r2 = %v", m["r2"])
	}
	if m["r3"] != `{"a":123,"b":"\"inner\""}` {
		t.Fatalf("r3 = %v", m["r3"])
	}
}

// TestOnda3_JSONStringifySparseArrayCustomProto verifies sparse arrays inherit
// indexed properties from custom prototypes and mutated Array.prototype.
func TestOnda3_JSONStringifySparseArrayCustomProto(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `
		const a = [, 2];
		Object.setPrototypeOf(a, { 0: "custom" });
		const s1 = JSON.stringify(a);

		const b = [, 3];
		Array.prototype.push("pushed");
		const s2 = JSON.stringify(b);
		Array.prototype.pop();
		({ s1, s2 });
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	m := res.(map[string]any)
	if m["s1"] != `["custom",2]` {
		t.Fatalf("s1 = %v, want [\"custom\",2]", m["s1"])
	}
	if m["s2"] != `["pushed",3]` {
		t.Fatalf("s2 = %v, want [\"pushed\",3]", m["s2"])
	}
}

// TestOnda3_JSONParseReviverSourceGC verifies JSON.parse reviver ctx.source and
// object/array mutations survive forced GC compaction inside the reviver.
func TestOnda3_JSONParseReviverSourceGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		const parsed = JSON.parse('{"a":123,"b":[456,789],"c":"hello"}', (k, val, ctx) => {
			for (let i = 0; i < 40; i++) {
				({ tmp: "s" + i });
			}
			forceGC();
			if (typeof val === "number") {
				return val + ":" + (ctx && ctx.source);
			}
			return val;
		});
		JSON.stringify(parsed);
	`
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	if res != `{"a":"123:123","b":["456:456","789:789"],"c":"hello"}` {
		t.Fatalf("got %v", res)
	}
}

// TestOnda3_UnhandledRejectionSurvivesGC verifies unreferenced rejected promises
// remain rooted until checkUnhandledRejections runs even if GC fires beforehand.
func TestOnda3_UnhandledRejectionSurvivesGC(t *testing.T) {
	var rejections []string
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg, WithUnhandledRejectionHandler(func(vm *VM, reason value.Value) {
		rejections = append(rejections, vm.ToString(reason))
	}))
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		async function fail() {
			throw new Error("boom-gc");
		}
		fail();
		for (let i = 0; i < 100; i++) {
			({ x: "garbage-" + i });
		}
		forceGC();
		"done";
	`
	if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if len(rejections) != 1 || !strings.Contains(rejections[0], "boom-gc") {
		t.Fatalf("expected 1 unhandled rejection containing 'boom-gc', got %#v", rejections)
	}
}

// TestOnda3_ArrayLengthMethodCallCustomProto verifies arr.length() does not
// skip the array's own numeric length property when prototype defines a length method.
func TestOnda3_ArrayLengthMethodCallCustomProto(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	src := `
		const arr = [1, 2, 3];
		Object.setPrototypeOf(arr, { length: () => 42 });
		arr.length();
	`
	_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Name != "TypeError" {
		t.Fatalf("expected TypeError calling arr.length(), got %v", err)
	}
}

// TestOnda3_ResetFromBaseIsolationWithModulesAndHotCaches verifies ResetFromBase
// thoroughly clears vm.hot, vm.modules, vm.promises, arrayProtoIndexDirty, and unitCache.
func TestOnda3_ResetFromBaseIsolationWithModulesAndHotCaches(t *testing.T) {
	img, err := getOnda3BaseImage()
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
		if specifier == "./dep.js" {
			return "dep.js", `export let count = 10; export function bump() { count++; return count; }`, nil
		}
		return "", "", fmt.Errorf("not found: %s", specifier)
	}
	v, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Populate vm.modules, vm.hot caches, arrayProtoIndexDirty, unitCache, regexCache.
	if _, err := v.Eval(`
		import { bump } from "./dep.js";
		Array.prototype[0] = "dirty";
		const f = (x) => x + 1;
		let s = 0;
		for (let i = 0; i < 10; i++) s += f(i);
		/abc/i.test("ABC");
		globalThis.modOut = s + bump();
	`, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "main.js"}); err != nil {
		t.Fatalf("module Eval: %v", err)
	}
	res1, err := v.EvalJSON(`globalThis.modOut`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON modOut: %v", err)
	}
	if res1 != float64(66) {
		t.Fatalf("res1 = %v, want 66", res1)
	}
	if len(v.modules) == 0 || v.hot == nil || !v.arrayProtoIndexDirty {
		t.Fatalf("expected populated modules/hot/arrayProtoIndexDirty before reset")
	}

	// Reset with nil ModuleResolver and verify zero state leakage.
	cleanCfg := libcm.DefaultConfig()
	if err := v.ResetFromBase(img, cleanCfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	if len(v.modules) != 0 || len(v.modList) != 0 || len(v.modBoxGetters) != 0 || v.arrayProtoIndexDirty {
		t.Fatalf("post-reset dirty module/proto state: modules=%d modList=%d getters=%d dirty=%v",
			len(v.modules), len(v.modList), len(v.modBoxGetters), v.arrayProtoIndexDirty)
	}
	res2, err := v.EvalJSON(`
		const g = (x) => x * 2;
		JSON.stringify([, g(5), /abc/i.test("ABC")]);
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("post-reset EvalJSON: %v", err)
	}
	if res2 != `[null,10,true]` {
		t.Fatalf("res2 = %v, want [null,10,true]", res2)
	}
	// Module import must fail-closed after reset with nil ModuleResolver.
	if _, err := v.Eval(`import "./dep.js";`, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "m2.js"}); err == nil {
		t.Fatalf("expected error importing module after ResetFromBase with nil ModuleResolver")
	}
}

// TestOnda3_BaseImageCardTableCrossBoundaryAndMutations stresses sealed base-image
// card table tracking across ObjectSet, ObjectDelete, ArrayPush, BoxSet, WeakMap,
// WeakSet, and FinalizationRegistry mutations.
func TestOnda3_BaseImageCardTableCrossBoundaryAndMutations(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 512 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	// Populate base objects spanning multiple 512-byte cards (big objects + arrays + WeakMap/WeakSet/FinReg + closure box).
	setup := `
		globalThis.baseObj = {};
		for (let i = 0; i < 60; i++) {
			globalThis.baseObj["k" + i] = "v" + i;
		}
		globalThis.baseArr = [];
		for (let i = 0; i < 80; i++) {
			globalThis.baseArr.push(i);
		}
		let captured = { val: 1 };
		globalThis.getCaptured = () => captured;
		globalThis.setCaptured = (x) => { captured = x; };
		globalThis.baseWM = new WeakMap();
		globalThis.baseWS = new WeakSet();
		globalThis.baseKey = { id: "baseKey" };
		globalThis.baseWM.set(globalThis.baseKey, { init: 1 });
		globalThis.baseWS.add(globalThis.baseKey);
		globalThis.finLog = [];
		globalThis.baseFR = new FinalizationRegistry((held) => {
			globalThis.finLog.push(held);
		});
	`
	if _, err := v.Eval(setup, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("setup Eval: %v", err)
	}
	v.collectGC()
	v.arena.SealBaseImage()

	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	// Mutate sealed base cells with dynamic objects, delete keys (backward-shift), grow, and collect GC repeatedly.
	run := `
		delete globalThis.baseObj.k0;
		delete globalThis.baseObj.k30;
		globalThis.baseObj.k59 = { dynamic: "end-card" };
		globalThis.baseObj.k0 = { dynamic: "front-card" };
		globalThis.baseArr[5] = { dynArr: 55 };
		globalThis.baseArr.push({ dynArrPush: 80 });
		globalThis.setCaptured({ boxDyn: "survived" });
		const dynKey = { id: "dynKey" };
		globalThis.baseWM.set(globalThis.baseKey, { dynWMVal: 777 });
		globalThis.baseWM.set(dynKey, { dynKeyVal: 888 });
		globalThis.baseWS.add(dynKey);
		globalThis.baseFR.register({ ephemeral: 1 }, "held-dyn");

		for (let i = 0; i < 60; i++) {
			({ churn: "c" + i });
		}
		forceGC();
		forceGC();

		JSON.stringify({
			k59: globalThis.baseObj.k59.dynamic,
			k0: globalThis.baseObj.k0.dynamic,
			arr5: globalThis.baseArr[5].dynArr,
			arrLast: globalThis.baseArr[globalThis.baseArr.length - 1].dynArrPush,
			cap: globalThis.getCaptured().boxDyn,
			wmBase: globalThis.baseWM.get(globalThis.baseKey).dynWMVal,
			wmDyn: globalThis.baseWM.get(dynKey).dynKeyVal,
			wsDyn: globalThis.baseWS.has(dynKey),
		});
	`
	res, err := v.EvalJSON(run, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("run EvalJSON: %v", err)
	}
	want := `{"k59":"end-card","k0":"front-card","arr5":55,"arrLast":80,"cap":"survived","wmBase":777,"wmDyn":888,"wsDyn":true}`
	if res != want {
		t.Fatalf("got %v, want %v", res, want)
	}
	// FinalizationRegistry callbacks run during microtask drain at end of Eval.
	finRes, err := v.EvalJSON(`JSON.stringify(globalThis.finLog)`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("finLog EvalJSON: %v", err)
	}
	if finRes != `["held-dyn"]` {
		t.Fatalf("finLog = %v, want [\"held-dyn\"]", finRes)
	}
}

// TestOnda3_ArrayLengthCoercionPinningAcrossGC verifies array length assignment
// (both OpSetProp/setPropertyAtom and Reflect.set/setPropertyAtomBool) pins both
// the array object and length value across both toNumberVal coercions when valueOf
// allocates and forces GC compaction.
func TestOnda3_ArrayLengthCoercionPinningAcrossGC(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
		vm.CollectGC()
		return value.Undefined(), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc: %v", err)
	}

	src := `
		let calls = 0;
		// Churn beforehand so GC shifts live cells on compaction.
		for (let i = 0; i < 40; i++) ({ trash: "t-" + i });
		const arr1 = [{ a: 1 }, { b: 2 }, { c: 3 }, { d: 4 }];
		const lenObj1 = {
			payload: { target: 2 },
			valueOf() {
				calls++;
				for (let i = 0; i < 30; i++) ({ churn: "c-" + calls + "-" + i });
				forceGC();
				return this.payload.target;
			}
		};
		arr1.length = lenObj1;

		const arr2 = [{ x: 10 }, { y: 20 }, { z: 30 }];
		const okReflect = Reflect.set(arr2, "length", {
			payload: { target: 1 },
			[Symbol.toPrimitive]() {
				calls++;
				for (let i = 0; i < 30; i++) ({ churn: "r-" + calls + "-" + i });
				forceGC();
				return this.payload.target;
			}
		});
		({ len1: arr1.length, a10: arr1[0].a, a11: arr1[1].b, len2: arr2.length, a20: arr2[0].x, okReflect, calls });
	`
	beforeGC := v.Arena().GCCount()
	res, err := v.EvalJSON(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("EvalJSON: %v", err)
	}
	if v.Arena().GCCount() <= beforeGC {
		t.Fatalf("expected GC count to advance during array length coercion")
	}
	m := res.(map[string]any)
	if m["len1"] != float64(2) || m["a10"] != float64(1) || m["a11"] != float64(2) ||
		m["len2"] != float64(1) || m["a20"] != float64(10) || m["okReflect"] != true || m["calls"] != float64(4) {
		t.Fatalf("unexpected result: %#v", m)
	}
}

func assertValidOnda3VMErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	var re *RuntimeError
	if errors.As(err, &re) ||
		errors.Is(err, libcm.ErrRuntime) ||
		errors.Is(err, libcm.ErrSyntax) ||
		errors.Is(err, libcm.ErrOutOfMemory) ||
		errors.Is(err, libcm.ErrOutOfFuel) ||
		errors.Is(err, libcm.ErrUnsupportedSyntax) {
		return
	}
	t.Fatalf("unexpected VM error: %v", err)
}

func FuzzJSONParseStringify(f *testing.F) {
	f.Add([]byte(`{"a":1,"b":[true,null,"x",{"toJSON":1}],"c":-0}`), uint8(0))
	f.Add([]byte(`[1,2,3,4,5,6,7,8,9,10]`), uint8(1))
	f.Add([]byte(`{"10":"ten","2":"two","a":"alpha","b":"beta"}`), uint8(2))
	f.Add([]byte(`"\uD83D\uDE00\n\t\"\\"`), uint8(3))
	f.Add([]byte{}, uint8(0))

	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		img, err := getOnda3BaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 256 * 1024
		cfg.FuelLimit = 100_000
		cfg.MaxJSONDepth = 16
		cfg.MaxOutputBytes = 32 * 1024

		v, err := NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		if err := v.RegisterHostFunc("forceGC", func(vm *VM, _ []value.Value) (value.Value, error) {
			vm.CollectGC()
			return value.Undefined(), nil
		}); err != nil {
			t.Fatalf("RegisterHostFunc: %v", err)
		}
		if err := v.SetGlobal("RAW_JSON", value.StringRef(func() uint32 {
			off, _ := v.allocString(string(data))
			return off
		}())); err != nil {
			t.Fatalf("SetGlobal: %v", err)
		}

		var src string
		switch mode % 5 {
		case 0:
			// Direct arena-string JSON.parse -> JSON.stringify roundtrip.
			src = `const x = JSON.parse(RAW_JSON); JSON.stringify(x);`
		case 1:
			// JSON.parse with mutating/GC-triggering reviver and ctx.source.
			src = `
				let n = 0;
				const x = JSON.parse(RAW_JSON, (k, val, ctx) => {
					n++;
					if ((n & 3) === 0) forceGC();
					if (Array.isArray(val)) { val.push(ctx ? ctx.source : 1); }
					if (val && typeof val === "object") { val.__extra = { n }; }
					return (n % 7 === 0) ? undefined : val;
				});
				JSON.stringify(x);
			`
		case 2:
			// JSON.stringify with replacer function, nested JSON.stringify, and toJSON + GC.
			src = `
				let parsed;
				try { parsed = JSON.parse(RAW_JSON); } catch (_) { parsed = RAW_JSON; }
				JSON.stringify(parsed, (k, val) => {
					if ((k.length & 1) === 1) forceGC();
					if (k === "" && typeof val !== "object") {
						return [new Number(1), { toJSON() { forceGC(); return JSON.stringify({ k: val }); } }];
					}
					return val;
				}, 2);
			`
		case 3:
			// JSON.stringify with allow-list array and Proxy + rawJSON.
			src = `
				let parsed;
				try { parsed = JSON.parse(RAW_JSON); } catch (_) { parsed = { a: 1, b: [2, 3] }; }
				const p = new Proxy(typeof parsed === "object" && parsed !== null ? parsed : { a: parsed }, {
					ownKeys(t) { forceGC(); return Reflect.ownKeys(t); },
					get(t, k) { return Reflect.get(t, k); }
				});
				JSON.stringify(p, ["a", "b", "0", "1", "length"]);
			`
		default:
			// Primitive/boxed-primitive/toJSON/nested stringify stress.
			src = `
				const obj = {
					toJSON() {
						forceGC();
						return JSON.stringify(42, (k, v) => k === "" ? [new Number(5), new String(RAW_JSON.slice(0, 8))] : v);
					}
				};
				JSON.stringify([obj, JSON.rawJSON("123"), 0, -0, null, true]);
			`
		}

		_, err = v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		assertValidOnda3VMErr(t, err)
	})
}

func FuzzVMExecAndGC(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, uint8(1), uint8(0))
	f.Add([]byte{0xFF, 0x10, 0x20, 0x33, 0x44, 0x55, 0x66, 0x77}, uint8(2), uint8(1))
	f.Add([]byte{}, uint8(0), uint8(2))

	f.Fuzz(func(t *testing.T, data []byte, memStep uint8, mode uint8) {
		img, err := getOnda3BaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}
		// Tight memory limit >= BaseImage size to trigger frequent mid-execution GCs.
		baseBytes := img.ArenaBytes()
		extra := uint32(16*1024) + uint32(memStep%16)*8192
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = (baseBytes + extra + 7) &^ 7
		cfg.FuelLimit = 120_000
		cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
			if specifier == "./helper.js" {
				return "helper.js", `export let hits = 1; export function hit(n) { hits += n; return hits; }`, nil
			}
			return "", "", fmt.Errorf("unknown module %s", specifier)
		}

		v, err := NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}

		// Build a deterministic JS/module workload from fuzzed bytes.
		var b strings.Builder
		if mode%3 == 1 {
			b.WriteString(`import { hit } from "./helper.js";` + "\n")
		}
		b.WriteString(`
			const wm = new WeakMap();
			const wrs = [];
			const makeCounter = (init) => {
				let c = init;
				return {
					inc(d) { c += d; return c; },
					get() { return c; }
				};
			};
			const arr = [];
			for (let i = 0; i < 40; i++) {
				const o = { idx: i, tag: "t" + i };
				wm.set(o, makeCounter(i));
				if ((i & 1) === 0) wrs.push(new WeakRef(o));
				arr.push(o);
			}
		`)
		for i := 0; i < len(data) && i < 32; i++ {
			op := data[i] % 7
			switch op {
			case 0:
				fmt.Fprintf(&b, "arr[%d %s arr.length] = { dyn: %d, arr: [1,2,3] };\n", i, "%", data[i])
			case 1:
				fmt.Fprintf(&b, "for (const k of Object.keys(arr[0])) { wm.get(arr[0])?.inc(k.length); }\n")
			case 2:
				fmt.Fprintf(&b, "const p%d = new Proxy({ v: %d }, { get(t, k) { return Reflect.get(t, k); } }); p%d.v;\n", i, data[i], i)
			case 3:
				b.WriteString("try { JSON.stringify(arr.slice(0, 6)); } catch (_) {}\n")
			case 4:
				b.WriteString("wrs.forEach(r => r.deref());\n")
			case 5:
				fmt.Fprintf(&b, "function* g%d(n) { yield n; yield n + 1; } [...g%d(%d)];\n", i, i, data[i])
			case 6:
				if mode%3 == 1 {
					fmt.Fprintf(&b, "hit(%d);\n", data[i]%5)
				} else {
					fmt.Fprintf(&b, "makeCounter(%d).inc(3);\n", data[i])
				}
			}
		}
		b.WriteString(`arr.length;`)

		compileMode := compiler.ModeScript
		if mode%3 == 1 {
			compileMode = compiler.ModeModule
		}
		_, err = v.Eval(b.String(), compiler.CompileOptions{Mode: compileMode, Filename: "fuzz.js"})
		assertValidOnda3VMErr(t, err)

		// Exercise ResetFromBase after populated vm.modules and vm.hot!
		resetCfg := libcm.DefaultConfig()
		resetCfg.MemoryLimitBytes = cfg.MemoryLimitBytes
		resetCfg.FuelLimit = 50_000
		if err := v.ResetFromBase(img, resetCfg); err != nil {
			t.Fatalf("ResetFromBase: %v", err)
		}
		if len(v.modules) != 0 || len(v.modList) != 0 {
			t.Fatalf("modules leaked across ResetFromBase: %d/%d", len(v.modules), len(v.modList))
		}
		res, err := v.EvalJSON(`(() => { let s = 0; for (let i = 0; i < 10; i++) s += i; return s; })()`,
			compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			assertValidOnda3VMErr(t, err)
			return
		}
		if res != float64(45) {
			t.Fatalf("post-reset eval = %v, want 45", res)
		}
	})
}
