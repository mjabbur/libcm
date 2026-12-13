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

func evalAsyncScript(t *testing.T, src string) string {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction, Filename: "test.js"})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	return v.ToString(res)
}

func TestWave6CPromiseAllKeyed(t *testing.T) {
	got := evalAsyncScript(t, `
		const sym = Symbol("k");
		const hiddenSym = Symbol("hidden");
		const input = {
			a: Promise.resolve(1),
			b: 2,
			c: new Promise((resolve) => Promise.resolve().then(() => resolve(3))),
		};
		input[sym] = Promise.resolve(4);
		Object.defineProperty(input, "hidden", { value: Promise.resolve(99), enumerable: false });
		Object.defineProperty(input, hiddenSym, { value: Promise.resolve(100), enumerable: false });

		const res = await Promise.allKeyed(input);
		const empty = await Promise.allKeyed({});
		const keys = Reflect.ownKeys(res);
		return JSON.stringify({
			protoNull: Object.getPrototypeOf(res) === null,
			emptyProtoNull: Object.getPrototypeOf(empty) === null,
			emptyLen: Reflect.ownKeys(empty).length,
			keyOrder: [keys[0], keys[1], keys[2], keys[3] === sym],
			vals: [res.a, res.b, res.c, res[sym]],
			hasHidden: Object.prototype.hasOwnProperty.call(res, "hidden"),
			hasHiddenSym: Object.prototype.hasOwnProperty.call(res, hiddenSym),
		});
	`)
	want := `{"protoNull":true,"emptyProtoNull":true,"emptyLen":0,"keyOrder":["a","b","c",true],"vals":[1,2,3,4],"hasHidden":false,"hasHiddenSym":false}`
	if got != want {
		t.Fatalf("Promise.allKeyed mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave6CPromiseAllKeyedErrorsAndProxy(t *testing.T) {
	got := evalAsyncScript(t, `
		const nonObjResults = [];
		for (const bad of [undefined, null, 42, "str", true, Symbol("s"), 10n]) {
			try {
				await Promise.allKeyed(bad);
				nonObjResults.push("ok");
			} catch (e) {
				nonObjResults.push(e instanceof TypeError ? "TypeError" : String(e));
			}
		}

		let rejErr = "";
		try {
			await Promise.allKeyed({ a: Promise.resolve(1), b: Promise.reject("boom") });
		} catch (e) {
			rejErr = String(e);
		}

		const proxy = new Proxy({ keep: Promise.resolve(7), skip: Promise.resolve(8) }, {
			getOwnPropertyDescriptor(target, prop) {
				if (prop === "skip") return undefined;
				return Reflect.getOwnPropertyDescriptor(target, prop);
			}
		});
		const proxyRes = await Promise.allKeyed(proxy);

		return JSON.stringify({
			allTypeErrors: nonObjResults.every((x) => x === "TypeError"),
			rejErr,
			proxyKeys: Reflect.ownKeys(proxyRes),
			proxyKeep: proxyRes.keep,
		});
	`)
	want := `{"allTypeErrors":true,"rejErr":"boom","proxyKeys":["keep"],"proxyKeep":7}`
	if got != want {
		t.Fatalf("Promise.allKeyed error/proxy mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave6CPromiseAllSettledKeyed(t *testing.T) {
	got := evalAsyncScript(t, `
		const sym = Symbol("s");
		const input = {
			ok: Promise.resolve(10),
			bad: Promise.reject("err"),
			double: {
				then(resolve, reject) {
					resolve("first");
					reject("second");
					resolve("third");
				}
			}
		};
		input[sym] = Promise.reject("sym-err");

		const res = await Promise.allSettledKeyed(input);
		return JSON.stringify({
			protoNull: Object.getPrototypeOf(res) === null,
			ok: res.ok,
			bad: res.bad,
			double: res.double,
			sym: res[sym],
		});
	`)
	want := `{"protoNull":true,"ok":{"status":"fulfilled","value":10},"bad":{"status":"rejected","reason":"err"},"double":{"status":"fulfilled","value":"first"},"sym":{"status":"rejected","reason":"sym-err"}}`
	if got != want {
		t.Fatalf("Promise.allSettledKeyed mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave6CDefaultConfigModuleResolverFailClosed(t *testing.T) {
	cfg := libcm.DefaultConfig()
	if cfg.ModuleResolver != nil {
		t.Fatalf("DefaultConfig().ModuleResolver must remain nil (fail-closed)")
	}
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	err = v.Start(`import { x } from "./a.js";`, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "entry.js"})
	if err == nil || !strings.Contains(err.Error(), "ModuleResolver") {
		t.Fatalf("expected fail-closed ModuleResolver error, got %v", err)
	}
}

func TestWave6CStaticESMFeatures(t *testing.T) {
	modules := map[string]string{
		"/entry.js": `
			import defFn from "./anon-fn.js";
			import defGen from "./anon-gen.js";
			import DefCls from "./anon-cls.js";
			import defParen from "./anon-paren.js";
			import { "kebab-key" as kVal } from "./str-names.js";
			import * as strNS from "./str-names.js";
			import * as starRe from "./unambig-re.js";
			import { count, bump } from "./live.js";
			import * as selfNS from "/entry.js";

			export const selfCheck = 42;
			const before = count;
			bump();
			const after = count;

			globalThis.__result = JSON.stringify({
				topThisUndef: this === undefined,
				fnName: defFn.name,
				fnVal: defFn(),
				genName: defGen.name,
				genVal: defGen().next().value,
				clsName: DefCls.name,
				parenName: defParen.name,
				kVal,
				nsStr: strNS["ns-alias"].val,
				unambigNS: starRe.shared.v,
				live: [before, after],
				selfVal: selfNS.selfCheck,
			});
		`,
		"/anon-fn.js": `
			export default function() { return 1; }
		`,
		"/anon-gen.js": `
			const hoistedCheck = typeof def;
			export default function*() { yield 2; }
			import def from "./anon-gen.js";
			if (hoistedCheck !== "function") throw new Error("not hoisted");
		`,
		"/anon-cls.js": `
			export default class {}
		`,
		"/anon-paren.js": `
			export default (function() { return 3; });
		`,
		"/leaf.js": `
			export const val = 99;
			export const v = 7;
		`,
		"/str-names.js": `
			const v = "hello";
			export { v as "kebab-key" };
			export * as "ns-alias" from "./leaf.js";
		`,
		"/unambig-a.js": `
			export * as shared from "./leaf.js";
		`,
		"/unambig-b.js": `
			export * as shared from "./leaf.js";
		`,
		"/unambig-re.js": `
			export * from "./unambig-a.js";
			export * from "./unambig-b.js";
		`,
		"/live.js": `
			export let count = 1;
			export function bump() { count += 1; }
		`,
	}

	cfg := libcm.DefaultConfig()
	cfg.ModuleResolver = func(specifier, referrer string) (string, string, error) {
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

	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.Start(modules["/entry.js"], compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "/entry.js"}); err != nil {
		t.Fatalf("Start module: %v", err)
	}
	if _, _, err := v.Step(); err != nil {
		t.Fatalf("Step module: %v", err)
	}
	res, err := v.Eval("globalThis.__result", compiler.CompileOptions{Mode: compiler.ModeScript, Filename: "check.js"})
	if err != nil {
		t.Fatalf("read __result: %v", err)
	}
	want := `{"topThisUndef":true,"fnName":"default","fnVal":1,"genName":"default","genVal":2,"clsName":"default","parenName":"default","kVal":"hello","nsStr":99,"unambigNS":7,"live":[1,2],"selfVal":42}`
	if got := v.ToString(res); got != want {
		t.Fatalf("static ESM mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestWave6CStaticESMEarlyErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"dup_top_function", `function f() {} function* f() {}`},
		{"dup_export_function", `export function f() {} export function* f() {}`},
		{"import_in_do_while", `do import x from "./a.js"; while (false);`},
		{"export_in_if", `if (false) export const x = 1;`},
		{"lone_surrogate_export", `const x = 1; export { x as "\uD83D" };`},
		{"lone_surrogate_import", `import { "\uDC00" as x } from "./a.js";`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeModule, Filename: "early.js"})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %s, got %v", tc.name, err)
			}
		})
	}
}
