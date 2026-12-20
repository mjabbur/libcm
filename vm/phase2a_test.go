package vm

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestPhase2A_HashbangExecution(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	cases := []struct {
		name string
		src  string
		want string
	}{
		{"lf", "#!/usr/bin/env js\n40 + 2;", "42"},
		{"crlf", "#! comment\r\n'ok'", "ok"},
		{"cr", "#! comment\r7 * 6", "42"},
		{"u2028", "#! comment\u2028'ls'", "ls"},
		{"u2029", "#! comment\u2029'ps'", "ps"},
		{"eof_only", "#! no trailing newline", "undefined"},
	}
	for _, tc := range cases {
		res, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("%s: Eval failed: %v", tc.name, err)
		}
		if got := v.ToString(res); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// Module starting with hashbang.
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		return "", "", fmt.Errorf("unexpected import %q", spec)
	}
	vmMod, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := vmMod.Eval("#!/usr/bin/env js\nexport const ans = 99;\nglobalThis.ans = ans;\n", compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "hb.mjs"}); err != nil {
		t.Fatalf("module hashbang eval failed: %v", err)
	}
	g, err := vmMod.Eval("globalThis.ans", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !g.IsInt32() || g.AsInt32() != 99 {
		t.Fatalf("expected globalThis.ans=99, got %v (err=%v)", g, err)
	}
}

func TestPhase2A_SyntheticModules_JSON_Text_Bytes(t *testing.T) {
	pngBytes := string([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff})
	files := map[string]string{
		"/data.json":   `{"name":"libcm","nums":[1,2,3],"flag":true,"nil":null}`,
		"/bad.json":    `{ invalid json`,
		"/badutf8.txt": "\xef\xbb\xbf\xff\xff\xe2\x82",
		"/empty.bin":   ``,
		"/sample.png":  pngBytes,
		"/self.mjs":    `import raw from "./self.mjs" with { type: "text" }; globalThis.selfLen = raw.length;`,
		"/entry.mjs": `
			import badText from "./badutf8.txt" with { type: "text" };
            if (badText !== "\uFFFD\uFFFD\uFFFD") throw new Error("invalid UTF-8 text");
			import j1 from "./data.json" with { type: "json" };
			import { default as j2 } from "./data.json" with { type: "json" };
			import * as jns from "./data.json" with { type: "json" };
			import defer * as djns from "./data.json" with { type: "json" };
			import rawText from "./data.json" with { type: "text" };
			import rawBytes from "./data.json" with { type: "bytes" };
			import png from "./sample.png" with { type: "bytes" };
			import emptyBin from "./empty.bin" with { type: "bytes" };

			if (j1 !== j2 || jns.default !== j1) throw new Error("json idempotency failed");
			if (j1.name !== "libcm" || j1.nums.length !== 3 || j1.flag !== true || j1.nil !== null) {
				throw new Error("json content mismatch");
			}
			// JSON values must be mutable & extensible.
			j1.extra = "mutable";
			if (j2.extra !== "mutable") throw new Error("json mutability failed");

			// Deferred JSON namespace.
			if (djns[Symbol.toStringTag] !== "Deferred Module") throw new Error("deferred tag");
			if (djns.default !== j1) throw new Error("deferred json identity");

			// Same resolved file imported with type: "text" and type: "bytes".
			if (typeof rawText !== "string" || !rawText.startsWith('{"name":"libcm"')) {
				throw new Error("text import mismatch");
			}
			if (!(rawBytes instanceof Uint8Array) || !(rawBytes.buffer instanceof ArrayBuffer)) {
				throw new Error("bytes type mismatch");
			}
			if (rawBytes.buffer.immutable !== true || rawBytes.length !== rawText.length) {
				throw new Error("bytes immutable/len mismatch");
			}
			// Binary PNG bytes preserved losslessly.
			if (png.length !== 10 || png[0] !== 0x89 || png[1] !== 0x50 || png[8] !== 0x00 || png[9] !== 0xff) {
				throw new Error("png bytes mismatch");
			}
			if (emptyBin.length !== 0 || emptyBin.buffer.immutable !== true) {
				throw new Error("empty bytes mismatch");
			}
			let resizeThrew = false;
			try { png.buffer.resize(0); } catch (e) { resizeThrew = e instanceof TypeError; }
			let transferThrew = false;
			try { png.buffer.transfer(); } catch (e) { transferThrew = e instanceof TypeError; }
			if (!resizeThrew || !transferThrew) throw new Error("immutable buffer not enforced");

			const dynJ = await import("./data.json", { with: { type: "json" } });
			if (dynJ.default !== j1) throw new Error("dynamic json idempotency failed");
			const dynT = await import("./data.json", { with: { type: "text" } });
			if (dynT.default !== rawText) throw new Error("dynamic text mismatch");
			const dynB = await import("./sample.png", { with: { type: "bytes" } });
			if (dynB.default !== png) throw new Error("dynamic bytes idempotency failed");

			globalThis.phase2aSyntheticOK = true;
		`,
	}

	resolver := func(spec, ref string) (string, string, error) {
		key := spec
		if len(spec) >= 2 && spec[:2] == "./" {
			key = "/" + spec[2:]
		}
		if src, ok := files[key]; ok {
			return key, src, nil
		}
		return "", "", fmt.Errorf("not found: %s", spec)
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = resolver
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := v.Eval(files["/entry.mjs"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.mjs"}); err != nil {
		t.Fatalf("entry.mjs failed: %v", err)
	}
	okVal, err := v.Eval("globalThis.phase2aSyntheticOK", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !okVal.IsBool() || !okVal.AsBool() {
		t.Fatalf("expected phase2aSyntheticOK=true, got %v (err=%v)", okVal, err)
	}

	// Self-import as text (JS + text cache key separation).
	vSelf, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New self: %v", err)
	}
	if _, err := vSelf.Eval(files["/self.mjs"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/self.mjs"}); err != nil {
		t.Fatalf("self.mjs failed: %v", err)
	}
	selfLen, err := vSelf.Eval("globalThis.selfLen", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !selfLen.IsInt32() || int(selfLen.AsInt32()) != len(files["/self.mjs"]) {
		t.Fatalf("expected selfLen=%d, got %v (err=%v)", len(files["/self.mjs"]), selfLen, err)
	}

	// Invalid JSON fails with SyntaxError.
	vBad, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New bad: %v", err)
	}
	_, err = vBad.Eval(`import x from "./bad.json" with { type: "json" };`, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/bad_entry.mjs"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Name != "SyntaxError" {
		t.Fatalf("expected SyntaxError for invalid json module, got %v", err)
	}

	// Named import from JSON module fails with SyntaxError.
	vNamed, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New named: %v", err)
	}
	_, err = vNamed.Eval(`import { name } from "./data.json" with { type: "json" };`, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/named_entry.mjs"})
	if !errors.As(err, &re) || re.Name != "SyntaxError" {
		t.Fatalf("expected SyntaxError for named json import, got %v", err)
	}
}

func TestPhase2A_DynamicImportAttributesValidation(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		if spec == "./mod.json" {
			return "/mod.json", `{"ok": 123}`, nil
		}
		if spec == "./mod.js" {
			return "/mod.js", `export default 42;`, nil
		}
		return "", "", fmt.Errorf("missing %s", spec)
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}

	script := `
		const log = [];
		const sym = Symbol("s");
		const p = new Proxy({}, {
			ownKeys() {
				log.push("ownKeys");
				return [sym, "nonEnum", "type"];
			},
			getOwnPropertyDescriptor(_, k) {
				log.push("gopd:" + String(k));
				if (k === "nonEnum") return { configurable: true, enumerable: false, value: "x" };
				if (k === "type") return { configurable: true, enumerable: true, value: "json" };
				return undefined;
			},
			get(_, k) {
				log.push("get:" + String(k));
				return "json";
			},
		});

		const ns = await import("./mod.json", { with: p });
		if (ns.default.ok !== 123) throw new Error("proxy json failed");
		if (log.join(",") !== "ownKeys,gopd:nonEnum,gopd:type,get:type") {
			throw new Error("unexpected proxy trap order: " + log.join(","));
		}

		// Non-object options, non-object with, non-string attr value, unsupported attr key -> TypeError.
		for (const badOpts of [null, 1, "str", true, { with: null }, { with: 5 }, { with: { type: 1 } }, { with: { unknown: "x" } }]) {
			let err = null;
			try {
				await import("./mod.js", badOpts);
			} catch (e) {
				err = e;
			}
			if (!(err instanceof TypeError)) {
				throw new Error("expected TypeError for bad options, got " + err);
			}
		}

		// Abrupt completion in getter rejects promise with thrown value.
		const customErr = { tag: "boom" };
		let caught = null;
		try {
			await import("./mod.js", { get with() { throw customErr; } });
		} catch (e) {
			caught = e;
		}
		if (caught !== customErr) throw new Error("expected customErr");

		return "ok";
	`
	res, err := v.Eval(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("dynamic import validation failed: %v", err)
	}
	if v.ToString(res) != "ok" {
		t.Fatalf("expected ok, got %q", v.ToString(res))
	}
}

func TestPhase2A_SourcePhaseImportsAndAbstractModuleSource(t *testing.T) {
	files := map[string]string{
		"/regular.mjs":   `globalThis.regularEvaluated = true; export const v = 1;`,
		"/reexport1.mjs": `import source mod from "<custom-source>"; export { mod };`,
		"/reexport2.mjs": `import source mod from "<custom-source>"; export { mod };`,
		"/star.mjs":      `export * from "./reexport1.mjs"; export * from "./reexport2.mjs";`,
		"/entry.mjs": `
			import source s1 from "<custom-source>";
			import { mod as s2 } from "./reexport1.mjs";
			import * as ns from "./reexport1.mjs";
			import { mod as sStar } from "./star.mjs";

			if ("AbstractModuleSource" in globalThis) {
				throw new Error("AbstractModuleSource must not be on globalThis");
			}
			const AMS = globalThis.__AMS__;
			if (typeof AMS !== "function" || AMS.length !== 0 || AMS.name !== "AbstractModuleSource") {
				throw new Error("AbstractModuleSource metadata mismatch");
			}
			let ctorThrew = false;
			try { new AMS(); } catch (e) { ctorThrew = e instanceof TypeError; }
			let callThrew = false;
			try { AMS(); } catch (e) { callThrew = e instanceof TypeError; }
			if (!ctorThrew || !callThrew) throw new Error("AMS must throw TypeError on call/construct");

			if (!(s1 instanceof AMS)) throw new Error("s1 instanceof AMS");
			if (s1 !== s2 || ns.mod !== s1 || sStar !== s1) {
				throw new Error("source binding identity / re-export / export * failed");
			}
			if (Object.prototype.toString.call(s1) !== "[object TestModuleSource]") {
				throw new Error("unexpected toStringTag: " + Object.prototype.toString.call(s1));
			}
			const tagGet = Object.getOwnPropertyDescriptor(AMS.prototype, Symbol.toStringTag).get;
			if (tagGet.call({}) !== undefined || tagGet.call(42) !== undefined) {
				throw new Error("toStringTag getter must return undefined for non-ModuleSource");
			}

			const dynS = await import.source("<custom-source>");
			if (dynS !== s1) throw new Error("import.source identity mismatch");

			// Source-phase import of a regular JS module rejects with SyntaxError and does NOT evaluate it.
			let jsErr = null;
			try { await import.source("./regular.mjs"); } catch (e) { jsErr = e; }
			if (!(jsErr instanceof SyntaxError)) throw new Error("expected SyntaxError for JS module source, got " + jsErr);
			if (globalThis.regularEvaluated) throw new Error("regular.mjs must not have been evaluated");

			// Unresolvable specifier rejects with non-SyntaxError.
			let missingErr = null;
			try { await import.source("<missing>"); } catch (e) { missingErr = e; }
			if (!missingErr || missingErr instanceof SyntaxError) {
				throw new Error("expected non-SyntaxError for missing source, got " + missingErr);
			}

			globalThis.phase2aSourceOK = true;
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		key := spec
		if len(spec) >= 2 && spec[:2] == "./" {
			key = "/" + spec[2:]
		}
		if src, ok := files[key]; ok {
			return key, src, nil
		}
		return "", "", fmt.Errorf("missing %s", spec)
	}

	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := NewFromBase(img, cfg, WithModuleSourceResolver(func(v *VM, spec, _ string) (string, value.Value, bool, error) {
		if spec != "<custom-source>" {
			return "", value.Undefined(), false, nil
		}
		obj, err := v.NewModuleSource("TestModuleSource")
		if err != nil {
			return "", value.Undefined(), false, err
		}
		return "<custom-source>", obj, true, nil
	}))
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	ams := v.AbstractModuleSource()
	uAMS := v.PinVal(&ams)
	err = v.SetGlobal("__AMS__", ams)
	uAMS()
	if err != nil {
		t.Fatalf("SetGlobal __AMS__: %v", err)
	}

	if _, err := v.Eval(files["/entry.mjs"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.mjs"}); err != nil {
		t.Fatalf("entry.mjs failed: %v", err)
	}
	okVal, err := v.Eval("globalThis.phase2aSourceOK", compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || !okVal.IsBool() || !okVal.AsBool() {
		t.Fatalf("expected phase2aSourceOK=true, got %v (err=%v)", okVal, err)
	}

	// ResetFromBase must cleanly clear module cache & source resolver while preserving %AbstractModuleSource%.
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	if len(v.modules) != 0 || len(v.modList) != 0 || v.moduleSourceResolver != nil {
		t.Fatalf("ResetFromBase did not clear module/source state")
	}
	if !v.AbstractModuleSource().IsObject() {
		t.Fatalf("ResetFromBase lost AbstractModuleSource intrinsic")
	}
}

func TestPhase2A_SourceAttributeValidation(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) { return spec, "export default 1", nil }
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"invalid", "json", "text", "bytes"} {
		t.Run(typ, func(t *testing.T) {
			calls := 0
			v, err := NewFromBase(img, cfg, WithModuleSourceResolver(func(v *VM, spec, ref string) (string, value.Value, bool, error) {
				calls++
				obj, err := v.NewModuleSource("test")
				return spec, obj, true, err
			}))
			if err != nil {
				t.Fatal(err)
			}
			want := "SyntaxError"
			if typ == "invalid" {
				want = "TypeError"
			}
			_, err = v.Eval(fmt.Sprintf(`import source s from "x" with { type: %q };`, typ), compiler.CompileOptions{Mode: compiler.ModeModule})
			var re *RuntimeError
			if !errors.As(err, &re) || re.Name != want {
				t.Fatalf("static: wanted %s, got %v", want, err)
			}
			script := fmt.Sprintf(`try { await import.source("x", {with:{type:%q}}); return "success"; } catch(e) { return e.name; }`, typ)
			result, err := v.Eval(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
			if err != nil || v.ToString(result) != want {
				t.Fatalf("dynamic: %v %v", result, err)
			}
			if calls != 0 {
				t.Fatalf("source resolver called %d times", calls)
			}
		})
	}
}

func TestPhase2A_TextDecodingAndRawBytes(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		return spec, string([]byte{0xef, 0xbb, 0xbf, 'a', 0xff, 'b', 0xf0, 0x9f, 0x98, 0x80}), nil
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Eval(`import text from "data" with {type:"text"}; import bytes from "data" with {type:"bytes"};
 if (text !== "a\ufffdb😀") throw new Error("bad text: " + text);
 if (bytes.length !== 10 || bytes[0] !== 239 || bytes[1] !== 187 || bytes[2] !== 191 || bytes[4] !== 255 || bytes[6] !== 240) throw new Error("bad bytes");`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPhase2A_NestedStarAmbiguity(t *testing.T) {
	files := map[string]string{"a": `export const x = 1`, "b": `export const x = 2`, "c": `export * from "a"; export * from "b"`, "d": `export * from "c"; export * from "a"`}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		src, ok := files[spec]
		if !ok {
			return "", "", fmt.Errorf("missing %s", spec)
		}
		return spec, src, nil
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Eval(`import * as ns from "d"; if ("x" in ns) throw new Error("ambiguous export leaked");`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if err != nil {
		t.Fatal(err)
	}
	v, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Eval(`import {x} from "d";`, compiler.CompileOptions{Mode: compiler.ModeModule})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Name != "SyntaxError" {
		t.Fatalf("expected SyntaxError, got %v", err)
	}
}

func TestPhase2A_StaticUnsupportedAttribute(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) { return spec, `export default 1`, nil }
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Eval(`import x from "a" with {if:""};`, compiler.CompileOptions{Mode: compiler.ModeModule})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Name != "SyntaxError" {
		t.Fatalf("expected SyntaxError, got %v", err)
	}
}

func TestPhase2A_LargeDynamicAttributes(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 8 * 1024 * 1024
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	script := `
 const large = "x".repeat(60 * 1024); const attrs = {};
 for (let i = 0; i < 200; i++) attrs["key" + i] = large;
 let count = 0; const p = new Proxy(attrs, { get(t,k) { count++; return t[k]; } });
 try { await import("x", {with:p}); return "success"; } catch(e) { if (!(e instanceof TypeError) || count !== 200) return "bad"; }
 try { await import("x", {with:{type:large}}); return "success"; } catch(e) { return e.name; }`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, err := v.Eval(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 8*1024*1024 {
		t.Fatalf("dynamic attributes allocated %d Go heap bytes", allocated)
	}
	if err != nil || v.ToString(result) != "TypeError" {
		t.Fatalf("got %v, %v", result, err)
	}
}

func TestPhase2A_NestedSourceStarAmbiguity(t *testing.T) {
	files := map[string]string{"a": `import source x from "s1"; export {x}`, "b": `import source x from "s2"; export {x}`, "c": `export * from "a"; export * from "b"`, "d": `export * from "c"; export * from "a"`}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) {
		src, ok := files[spec]
		if !ok {
			return "", "", fmt.Errorf("missing %s", spec)
		}
		return spec, src, nil
	}
	img, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	makeVM := func() *VM {
		v, e := NewFromBase(img, cfg, WithModuleSourceResolver(func(v *VM, spec, ref string) (string, value.Value, bool, error) {
			obj, e := v.NewModuleSource("test")
			return spec, obj, true, e
		}))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	v := makeVM()
	_, err = v.Eval(`import * as ns from "d"; if ("x" in ns) throw new Error("ambiguous source export leaked");`, compiler.CompileOptions{Mode: compiler.ModeModule})
	if err != nil {
		t.Fatal(err)
	}
	v = makeVM()
	_, err = v.Eval(`import {x} from "d"`, compiler.CompileOptions{Mode: compiler.ModeModule})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Name != "SyntaxError" {
		t.Fatalf("expected SyntaxError, got %v", err)
	}
}

func TestPhase2A_StarResolutionPropagatesFuelError(t *testing.T) {
	files := map[string]string{"outer": `export * from "middle"`, "middle": `import defer * as x from "leaf"; export {x}`, "leaf": `export const y = 1`}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) { return spec, files[spec], nil }
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	root, err := v.loadModuleGraph("outer", "", compiler.ImportPhaseEval, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.fuelLimit = v.fuelUsed
	_, _, err = v.resolveExportBox(root, "x", make(map[resolveKey]bool))
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel, got %v", err)
	}
}

func TestPhase2A_StarResolutionPropagatesArenaError(t *testing.T) {
	files := map[string]string{"outer": `export * from "middle"`, "middle": `import defer * as x from "leaf"; export {x}`, "leaf": `export const y = 1`}
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 2 * 1024 * 1024
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) { return spec, files[spec], nil }
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	root, err := v.loadModuleGraph("outer", "", compiler.ImportPhaseEval, nil)
	if err != nil {
		t.Fatal(err)
	}
	var unpins []func()
	defer func() {
		for i := len(unpins) - 1; i >= 0; i-- {
			unpins[i]()
		}
	}()
	for _, n := range []int{16384, 1024, 128, 16} {
		chunk := strings.Repeat("x", n)
		for {
			off, e := v.allocString(chunk)
			if errors.Is(e, libcm.ErrOutOfMemory) {
				break
			}
			if e != nil {
				t.Fatal(e)
			}
			val := value.StringRef(off)
			unpins = append(unpins, v.PinVal(&val))
		}
	}
	_, _, err = v.resolveExportBox(root, "x", make(map[resolveKey]bool))
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory, got %v", err)
	}
}

func TestPhase2A_TextUTF8MaximalSubparts(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, want string }{
		{"\xff\xff", "\ufffd\ufffd"}, {"\xe2\x82", "\ufffd"}, {"\xf0\x9f\x98", "\ufffd"},
		{"\xc0\xaf", "\ufffd\ufffd"}, {"\xed\xa0\x80", "\ufffd\ufffd\ufffd"},
		{"\xef\xbb\xbf\xef\xbb\xbfA😀é", "\ufeffA😀é"}, {"\xe2\x82A", "\ufffdA"},
	} {
		got, err := v.decodeUTF8Text(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	_, err = v.decodeUTF8Text(strings.Repeat("\xff", int(v.arena.RemainingBytes()/2)+1))
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected out of memory, got %v", err)
	}
}

func TestPhase2A_AttributeKeyMovingGC(t *testing.T) {
	v, err := New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	v.SetGCZeal(1)
	opts, err := v.Eval(`({with: new Proxy({type: 'text'}, {get(t,k) { for (let i=0;i<100;i++) { let a = {x:i}; } return t[k]; }})})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	before := v.arena.GCCount()
	attrs, err := v.extractImportAttributes(opts)
	if err != nil || len(attrs) != 1 || attrs[0].Key != "type" || attrs[0].Value != "text" {
		t.Fatalf("attributes: %v, %v", attrs, err)
	}
	if v.arena.GCCount() <= before {
		t.Fatal("getter did not trigger GC")
	}
}

func TestPhase2A_LayeredDiamondFuel(t *testing.T) {
	files := map[string]string{"leaf": `export const x = 1`}
	prev := "leaf"
	for i := 0; i < 30; i++ {
		a, b, root := fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i), fmt.Sprintf("r%d", i)
		files[a] = fmt.Sprintf(`export * from %q`, prev)
		files[b] = files[a]
		files[root] = fmt.Sprintf(`export * from %q; export * from %q`, a, b)
		prev = root
	}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(spec, ref string) (string, string, error) { return spec, files[spec], nil }
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	root, err := v.loadModuleGraph(prev, "", compiler.ImportPhaseEval, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := v.fuelUsed
	v.fuelLimit = start + 200
	_, status, err := v.resolveExportBox(root, "missing", make(map[resolveKey]bool))
	if err != nil || status != exportUnresolved {
		t.Fatalf("resolution: %v %v", status, err)
	}
	used := v.fuelUsed - start
	if used > 200 || used < 90 {
		t.Fatalf("unexpected fuel %d", used)
	}
	v.fuelLimit = v.fuelUsed + 20
	_, _, err = v.resolveExportBox(root, "missing", make(map[resolveKey]bool))
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected out of fuel, got %v", err)
	}
}
