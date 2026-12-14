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

func newWave7AResolver(modules map[string]string) libcm.ModuleResolver {
	return func(specifier, referrer string) (string, string, error) {
		key := specifier
		if strings.HasPrefix(key, "./") {
			key = "/" + strings.TrimPrefix(key, "./")
		}
		src, ok := modules[key]
		if !ok {
			return "", "", fmt.Errorf("module not found: %s", specifier)
		}
		return key, src, nil
	}
}

func TestWave7ADefaultConfigFailClosed(t *testing.T) {
	if libcm.DefaultConfig().ModuleResolver != nil {
		t.Fatal("DefaultConfig().ModuleResolver must remain nil (fail-closed)")
	}
}

func TestWave7ATopLevelAwaitAndForAwait(t *testing.T) {
	modules := map[string]string{
		"/dep.js": `
			export const value = await Promise.resolve(21);
			async function* nums() {
				yield 10;
				yield 11;
			}
			let sum = 0;
			for await (const n of nums()) {
				sum += n;
			}
			export const loopSum = sum;
		`,
		"/entry.js": `
			import { value, loopSum } from "./dep.js";
			const extra = await Promise.resolve(value);
			globalThis.__tla = value + extra + loopSum;
		`,
	}

	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = newWave7AResolver(modules)
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	if err := v.Start(modules["/entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.js"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st, _, err := v.Step()
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if st != vm.StatusDone {
		t.Fatalf("expected StatusDone, got %v", st)
	}

	res, err := v.Eval("globalThis.__tla", compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "check.js"})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !res.IsNumber() || res.AsFloat64() != 63 {
		t.Fatalf("expected 63, got %v", res)
	}
}

func TestWave7ATopLevelAwaitSiblingOrderAndDynamicImport(t *testing.T) {
	modules := map[string]string{
		"/async_dep.js": `
			globalThis.__log.push("async:start");
			export const ready = await Promise.resolve("async-ok");
			globalThis.__log.push("async:end");
		`,
		"/sync_sibling.js": `
			globalThis.__log.push("sibling");
			export const sib = "sib-ok";
		`,
		"/entry.js": `
			globalThis.__log = globalThis.__log || [];
			import { ready } from "./async_dep.js";
			import { sib } from "./sync_sibling.js";
			globalThis.__log.push("entry:" + ready + ":" + sib);
			const ns = await import("./async_dep.js");
			globalThis.__log.push("dyn:" + ns.ready);
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = newWave7AResolver(modules)
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if _, err := v.Eval("globalThis.__log = [];", compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "init.js"}); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := v.Start(modules["/entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.js"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := v.Step(); err != nil {
		t.Fatalf("Step: %v", err)
	}
	res, err := v.Eval("globalThis.__log.join(',')", compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "check.js"})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	want := "async:start,sibling,async:end,entry:async-ok:sib-ok,dyn:async-ok"
	if got := v.ToString(res); got != want {
		t.Fatalf("execution order mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave7ATopLevelAwaitRejectionPropagation(t *testing.T) {
	modules := map[string]string{
		"/bad.js": `
			await Promise.reject(new RangeError("tla-boom"));
			export const x = 1;
		`,
		"/entry.js": `
			import { x } from "./bad.js";
			globalThis.__shouldNotRun = x;
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = newWave7AResolver(modules)
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.Start(modules["/entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.js"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, _, err = v.Step()
	if err == nil {
		t.Fatal("expected rejection error from TLA module")
	}
	var re *vm.RuntimeError
	if !errors.As(err, &re) || re.Name != "RangeError" || re.Message != "tla-boom" {
		t.Fatalf("expected RangeError(tla-boom), got %v", err)
	}
}

func TestWave7AAwaitIdentifierEarlyErrorsInModule(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"class_name_escaped_await", `var C = class aw\u0061it {};`},
		{"func_expr_escaped_await", `var f = function aw\u0061it() {};`},
		{"var_ident_await", `var await = 1;`},
		{"var_ident_escaped_await", `var \u0061wait = 1;`},
		{"await_inside_sync_func_in_module", `function f() { return await 1; }`},
		{"await_inside_class_field_in_module", `class C { x = await 1; }`},
		{"missing_semi_export_default", `export default null null;`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{
				Mode:     compiler.ModeModule,
				Filename: tc.name + ".mjs",
			})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected compile-time SyntaxError for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestWave7AIndirectCyclicReexportsAndNamespaceInternals(t *testing.T) {
	modules := map[string]string{
		"/a.js": `
			export { a } from "./b.js";
			export { c as b } from "./b.js";
			export const z = 99;
		`,
		"/b.js": `
			export { b as a } from "./a.js";
			export { z as c } from "./a.js";
		`,
		"/ns_mod.js": `
			export let live = 1;
			export function inc() { live += 1; }
		`,
		"/entry.js": `
			import { a, b } from "./a.js";
			import * as ns from "./ns_mod.js";
			const desc = Object.getOwnPropertyDescriptor(ns, "live");
			const defSame = Reflect.defineProperty(ns, "live", { value: 1, writable: true, enumerable: true, configurable: false });
			const defDiff = Reflect.defineProperty(ns, "live", { value: 2 });
			ns.inc();
			const descAfter = Object.getOwnPropertyDescriptor(ns, "live");
			globalThis.__res = JSON.stringify({
				a,
				b,
				val: desc.value,
				writable: desc.writable,
				enumerable: desc.enumerable,
				configurable: desc.configurable,
				hasOwn: Object.prototype.hasOwnProperty.call(ns, "live"),
				defSame,
				defDiff,
				valAfter: descAfter.value,
			});
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = newWave7AResolver(modules)
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.Start(modules["/entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.js"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := v.Step(); err != nil {
		t.Fatalf("Step: %v", err)
	}
	res, err := v.Eval("globalThis.__res", compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "check.js"})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	want := `{"a":99,"b":99,"val":1,"writable":true,"enumerable":true,"configurable":false,"hasOwn":true,"defSame":true,"defDiff":false,"valAfter":2}`
	if got := v.ToString(res); got != want {
		t.Fatalf("mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}
