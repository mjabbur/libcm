package compiler_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestUsingSyntax(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		mode compiler.CompileMode
		ok   bool
	}{
		{"identifier", `let using = 0; using = 1; using
			other; using.a; using(); for (using of y) {} for (using in y) {} for (using = 0;;) break;`, compiler.ModeScript, true},
		{"property names", `function using() {} const o = { using() {} }; class C { using() {} }`, compiler.ModeScript, true},
		{"element assignment", `using[a] = x;`, compiler.ModeScript, true},
		{"newlines", "{ using/*\n*/x; } async function f() { await\nusing; await using/*\n*/x; }", compiler.ModeScript, true},
		{"multiple", `{ using a = x, b = y; }`, compiler.ModeScript, true},
		{"module", `using a = x; await using b = y; export { a, b };`, compiler.ModeModule, true},
		{"async mode", `await using a = x;`, compiler.ModeAsyncFunction, true},
		{"async forms", `async function* g() { await using a = x; } const f = async () => { await using a = x; };
			class C { async *g() { await using a = x; } async f() { await using a = x; } }`, compiler.ModeScript, true},
		{"static", `class C { static { using a = x; const f = async () => { await using a = x; }; } }`, compiler.ModeScript, true},
		{"loop binding of", `for (using of = null;;) break; async function f() { for (await using of of []) {} }`, compiler.ModeScript, true},
		{"switch block", `switch (0) { case 0: { using a = x; break; } default: { using a = y; } }`, compiler.ModeScript, true},
		{"script", `using a = x;`, compiler.ModeScript, false},
		{"script await", `{ await using a = x; }`, compiler.ModeScript, false},
		{"sync", `function f() { await using a = x; }`, compiler.ModeModule, false},
		{"static await", `class C { static { await using a = x; } }`, compiler.ModeModule, false},
		{"switch direct", `switch (0) { case 0: using a = x; }`, compiler.ModeModule, false},
		{"default direct", `switch (0) { default: await using a = x; }`, compiler.ModeModule, false},
		{"single statement", `if (true) using a = x;`, compiler.ModeScript, false},
		{"label", `label: using a = x;`, compiler.ModeModule, false},
		{"object pattern", `{ using {a} = x; }`, compiler.ModeScript, false},
		{"array pattern", `{ using a = x, [b] = y; }`, compiler.ModeScript, false},
		{"missing init", `{ using a; }`, compiler.ModeScript, false},
		{"missing second init", `{ using a = null, b; }`, compiler.ModeScript, false},
		{"for in", `for (using a in x) {}`, compiler.ModeScript, false},
		{"async for in", `for (await using a in x) {}`, compiler.ModeModule, false},
		{"let", `{ using let = x; }`, compiler.ModeScript, false},
		{"eval", `{ using eval = x; }`, compiler.ModeScript, false},
		{"arguments", `{ using arguments = x; }`, compiler.ModeScript, false},
		{"await binding", `async function f() { using await = x; }`, compiler.ModeScript, false},
		{"yield binding", `function* f() { using yield = x; }`, compiler.ModeScript, false},
		{"duplicate", `{ using a = x; const a = y; }`, compiler.ModeScript, false},
		{"var before", `{ if (true) { var a; } using a = x; }`, compiler.ModeScript, false},
		{"var after", `{ using a = x; if (true) { var a; } }`, compiler.ModeScript, false},
		{"parameter", `function f(a = null) { using a = x; }`, compiler.ModeScript, false},
		{"catch parameter", `try {} catch (a) { using a = x; }`, compiler.ModeScript, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
			if (tc.ok && err != nil) || (!tc.ok && !errors.Is(err, libcm.ErrSyntax)) {
				t.Fatalf("Compile(%q) = %v; want success: %t (otherwise SyntaxError)", tc.src, err, tc.ok)
			}
		})
	}
}
