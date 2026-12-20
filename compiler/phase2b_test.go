package compiler_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func phase2BCompile(t *testing.T, src string, mode compiler.CompileMode) *compiler.CompiledUnit {
	t.Helper()
	u, err := compiler.Compile(src, compiler.CompileOptions{Mode: mode})
	if err != nil {
		t.Fatalf("Compile(%q): %v", src, err)
	}
	return u
}

func phase2BOpcodes(fn *compiler.FuncProto) []compiler.Opcode {
	var ops []compiler.Opcode
	for pc := 0; pc < len(fn.Code); {
		op := compiler.Opcode(fn.Code[pc])
		ops = append(ops, op)
		pc += op.InstSize()
	}
	return ops
}

func TestPhase2BContextualUsingCodegen(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		mode      compiler.CompileMode
		want      int
	}{
		{"identifier forms", `let using = [0]; ({ using }); using[0] = 1; for (using of []) {} for (using [0] of []) {}`, compiler.ModeScript, 0},
		{"line terminator after using", "{ using/*\n*/x = null; }", compiler.ModeScript, 0},
		{"await expression", `const using = p; await using;`, compiler.ModeAsyncFunction, 0},
		{"line terminator after await", "await/*\n*/using; x = null;", compiler.ModeAsyncFunction, 0},
		{"line terminator after await using", "await using\nx = null;", compiler.ModeAsyncFunction, 0},
		{"using as binding name", `{ using using = null; }`, compiler.ModeScript, 1},
		{"await using with comments", `await /*a*/ using /*b*/ x = null, y = x;`, compiler.ModeAsyncFunction, 2},
		{"of as classic loop binding", `for (using of = null; false;) {}`, compiler.ModeScript, 1},
		{"of as async loop binding", `for await (await using of of []) {}`, compiler.ModeAsyncFunction, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := phase2BCompile(t, tc.src, tc.mode)
			got := 0
			for _, op := range phase2BOpcodes(u.Main) {
				if op == compiler.OpAddDisposableResource {
					got++
				}
			}
			if got != tc.want {
				t.Fatalf("resource registrations = %d, want %d\n%s", got, tc.want, compiler.Disassemble(u))
			}
		})
	}
}

func TestPhase2BUsingEarlyErrors(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		mode      compiler.CompileMode
	}{
		{"script top level", `using x = null;`, compiler.ModeScript},
		{"for-in", `for (using x in {}) {}`, compiler.ModeScript},
		{"async for-in", `for (await using x in {}) {}`, compiler.ModeModule},
		{"destructuring", `{ using {x} = {}; }`, compiler.ModeScript},
		{"loop destructuring", `for (using x = null, [y] = [];;) {}`, compiler.ModeScript},
		{"missing initializer", `{ using x = null, y; }`, compiler.ModeScript},
		{"missing classic for initializer", `for (using x;;) {}`, compiler.ModeScript},
		{"let binding", `{ await using let = null; }`, compiler.ModeModule},
		{"non-block statement", `while (false) using x = null;`, compiler.ModeScript},
		{"sync function in module", `function f() { await using x = null; }`, compiler.ModeModule},
		{"static block in async function", `class C { static { await using x = null; } }`, compiler.ModeAsyncFunction},
		{"direct switch declaration", `switch (0) { case 0: using x = null; }`, compiler.ModeScript},
		{"direct async switch declaration", `switch (0) { default: await using x = null; }`, compiler.ModeModule},
		{"same-scope redeclaration", `{ using x = null; let x; }`, compiler.ModeScript},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode}); !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("Compile(%q) = %v, want SyntaxError", tc.src, err)
			}
		})
	}
}

func TestPhase2BUsingScopeAndDisposalCodegen(t *testing.T) {
	// Registration must precede evaluation of the next initializer. A nested
	// scope gets its own cleanup and captures its own const binding.
	sync := phase2BCompile(t, `{
		using x = open(), y = open();
		{ using x = y; capture(() => { x = null; }); }
	}`, compiler.ModeScript)
	var cleanup []compiler.Opcode
	for _, op := range phase2BOpcodes(sync.Main) {
		switch op {
		case compiler.OpCall, compiler.OpAddDisposableResource, compiler.OpDisposeResources, compiler.OpAwait:
			cleanup = append(cleanup, op)
		}
	}
	want := []compiler.Opcode{
		compiler.OpCall, compiler.OpAddDisposableResource,
		compiler.OpCall, compiler.OpAddDisposableResource,
		compiler.OpAddDisposableResource, compiler.OpCall,
		compiler.OpDisposeResources, compiler.OpDisposeResources,
	}
	if !slices.Equal(cleanup, want) {
		t.Fatalf("wrong registration/cleanup order\n%s", compiler.Disassemble(sync))
	}
	if len(sync.Main.ChildFuncs) != 1 || !slices.Contains(phase2BOpcodes(sync.Main.ChildFuncs[0]), compiler.OpSetConstUpvalue) {
		t.Fatalf("captured resource should remain a const binding\n%s", compiler.Disassemble(sync))
	}

	for _, src := range []string{`export {}; using x = null;`, `export {}; await using x = null;`} {
		u := phase2BCompile(t, src, compiler.ModeModule)
		isAsync := src == `export {}; await using x = null;`
		ops := phase2BOpcodes(u.Main)
		if u.Module == nil || u.Module.HasTLA != isAsync ||
			slices.Contains(ops, compiler.OpDisposeResources) == isAsync ||
			slices.Contains(ops, compiler.OpBeginDisposeAsync) != isAsync ||
			slices.Contains(ops, compiler.OpDisposeNext) != isAsync ||
			slices.Contains(ops, compiler.OpAwait) != isAsync {
			t.Fatalf("wrong module cleanup or TLA metadata for %q\n%s", src, compiler.Disassemble(u))
		}
	}
}

func TestPhase2BAwaitUsingInClassFieldArrows(t *testing.T) {
	for _, src := range []string{
		`class C { f = async () => { await using x = null; }; }`,
		`class C { static f = async () => { await using x = null; }; }`,
		`class C extends B { f = async () => { await using x = super.resource; }; }`,
		`class C { f = async () => { for await (await using x of []) {} }; }`,
	} {
		u := phase2BCompile(t, src, compiler.ModeModule)
		if u.Module.HasTLA {
			t.Errorf("%q: nested await incorrectly marks module as having top-level await", src)
		}
	}
	for _, src := range []string{
		`class C { f = await using x = null; }`,
		`class C { static f = await using x = null; }`,
		`class C { f = () => { await using x = null; }; }`,
		`class C { static f = () => { await using x = null; }; }`,
		`class C { static { await using x = null; } }`,
		`class C { f = () => { for await (const x of []) {} }; }`,
		`class C { static { for await (const x of []) {} } }`,
		`class C { f = async () => { await using x = null; return arguments; }; }`,
		`class C extends B { f = async () => { await using x = null; super(); }; }`,
	} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("Compile(%q): got %v, want SyntaxError", src, err)
		}
	}
}
