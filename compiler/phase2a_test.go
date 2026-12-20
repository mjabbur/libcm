package compiler

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestPhase2A_HashbangSyntax(t *testing.T) {
	valid := []struct {
		name string
		src  string
		mode CompileMode
	}{
		{"script_lf", "#!/usr/bin/env node\nconst x = 1;\n", ModeScript},
		{"module_lf", "#!/usr/bin/env node\nexport const x = 1;\n", ModeModule},
		{"eof_no_newline", "#! only a hashbang", ModeScript},
		{"empty_hashbang_eof", "#!", ModeScript},
		{"crlf", "#! comment\r\nconst x = 2;", ModeScript},
		{"cr_only", "#! comment\rconst x = 3;", ModeScript},
		{"line_sep_u2028", "#! comment\u2028const x = 4;", ModeScript},
		{"para_sep_u2029", "#! comment\u2029const x = 5;", ModeScript},
		{"hashbang_with_use_strict", "#!\"use strict\"\nconst x = 6;", ModeScript},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if _, err := Compile(tc.src, CompileOptions{Mode: tc.mode}); err != nil {
				t.Fatalf("expected valid hashbang %q to compile, got %v", tc.src, err)
			}
		})
	}

	invalid := []struct {
		name string
		src  string
		mode CompileMode
	}{
		{"leading_space", " #!\nconst x = 1;", ModeScript},
		{"leading_tab", "\t#!\nconst x = 1;", ModeScript},
		{"leading_newline", "\n#!\nconst x = 1;", ModeScript},
		{"leading_bom", "\uFEFF#!\nconst x = 1;", ModeScript},
		{"leading_line_comment", "// comment\n#!\n", ModeScript},
		{"leading_block_comment", "/* comment */#!\n", ModeScript},
		{"second_hashbang", "#!\n#!\n", ModeScript},
		{"inside_block", "{ #!\n }", ModeScript},
		{"inside_function", "function f() { #!\n }", ModeScript},
		{"multiline_comment_close", "#!/*\n*/", ModeScript},
		{"escaped_hash", `\u0023!`, ModeScript},
		{"escaped_bang", `#\u0021`, ModeScript},
		{"after_directive", `"use strict";` + "\n#!\n", ModeScript},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := Compile(tc.src, CompileOptions{Mode: tc.mode})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %q, got %v", tc.src, err)
			}
		})
	}
}

func TestPhase2A_ImportAttributesSyntax(t *testing.T) {
	src := `
		import a from "./a.json" with { type: "json" };
		import "./b.json" with { if: "", "z": "1", "a": "2", };
		import defer * as ns from "./c.json"
		with
		{
			type: 'json',
		};
		export * from "./d.json" with { type: "json" };
		export * as e from "./e.json" with {};
		export { default as f } from "./f.json" with { type: "json" };
		a; ns;
	`
	unit, err := Compile(src, CompileOptions{Mode: ModeModule})
	if err != nil {
		t.Fatalf("Compile import attributes failed: %v", err)
	}
	if unit.Module == nil || len(unit.Module.Requests) != 6 {
		t.Fatalf("expected 6 module requests, got %#v", unit.Module)
	}
	// Request 0: type: "json"
	if len(unit.Module.Requests[0].Attributes) != 1 || unit.Module.Requests[0].Attributes[0] != (ImportAttribute{Key: "type", Value: "json"}) {
		t.Fatalf("unexpected req[0] attrs: %#v", unit.Module.Requests[0].Attributes)
	}
	// Request 1: canonically sorted by Key: a, if, z
	wantAttrs1 := []ImportAttribute{
		{Key: "a", Value: "2"},
		{Key: "if", Value: ""},
		{Key: "z", Value: "1"},
	}
	if len(unit.Module.Requests[1].Attributes) != 3 {
		t.Fatalf("unexpected req[1] attrs: %#v", unit.Module.Requests[1].Attributes)
	}
	for i, w := range wantAttrs1 {
		if unit.Module.Requests[1].Attributes[i] != w {
			t.Fatalf("req[1].Attributes[%d] = %#v, want %#v", i, unit.Module.Requests[1].Attributes[i], w)
		}
	}
	// Request 2: deferred with newline before `with`
	if unit.Module.Requests[2].Phase != ImportPhaseDefer || !unit.Module.Requests[2].IsDeferred {
		t.Fatalf("expected req[2] to be deferred, got %#v", unit.Module.Requests[2])
	}

	invalid := []string{
		`import x from "./a.json" with { type: "json", "typ\u0065": "text" };`,
		`import "./a.json" with { a: "1", a: "2" };`,
		`export * from "./a.json" with { type: "json", 'typ\u0065': '' };`,
		`import x from "./a.json" with { type: 123 };`,
		`import x from "./a.json" with { type: true };`,
		`import x from "./a.json" with { [k]: "v" };`,
		`import x from "./a.json" with { type };`,
	}
	for _, bad := range invalid {
		if _, err := Compile(bad, CompileOptions{Mode: ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q, got %v", bad, err)
		}
	}
}

func TestPhase2A_SourcePhaseImportSyntax(t *testing.T) {
	// Static `import source` forms
	validStatic := []struct {
		src       string
		wantKind  ImportKind
		wantLocal string
		wantPhase ImportPhase
	}{
		{`import source x from "<mod>"; x;`, ImportSource, "x", ImportPhaseSource},
		{`import source source from "<mod>"; source;`, ImportSource, "source", ImportPhaseSource},
		{`import source from from "<mod>"; from;`, ImportSource, "from", ImportPhaseSource},
		{"import\n\u2028\u2029source\n\u2028\u2029y from '<mod>' with {}; y;", ImportSource, "y", ImportPhaseSource},
		{`import source from "./dep.js"; source;`, ImportNamed, "source", ImportPhaseEval},
		{`import source, { a } from "./dep.js"; source; a;`, ImportNamed, "source", ImportPhaseEval},
		{`import source, * as ns from "./dep.js"; source; ns;`, ImportNamed, "source", ImportPhaseEval},
	}
	for _, tc := range validStatic {
		u, err := Compile(tc.src, CompileOptions{Mode: ModeModule})
		if err != nil {
			t.Fatalf("Compile %q failed: %v", tc.src, err)
		}
		if u.Module == nil || len(u.Module.Imports) == 0 || len(u.Module.Requests) != 1 {
			t.Fatalf("unexpected module meta for %q: %#v", tc.src, u.Module)
		}
		if u.Module.Imports[0].Kind != tc.wantKind || u.Module.Imports[0].LocalName != tc.wantLocal {
			t.Fatalf("for %q got import %#v, want kind=%v local=%q", tc.src, u.Module.Imports[0], tc.wantKind, tc.wantLocal)
		}
		if u.Module.Requests[0].Phase != tc.wantPhase {
			t.Fatalf("for %q got phase=%v, want %v", tc.src, u.Module.Requests[0].Phase, tc.wantPhase)
		}
	}

	// Dynamic `import.source(...)`
	for _, mode := range []CompileMode{ModeScript, ModeAsyncFunction, ModeModule} {
		u, err := Compile(`import.source("<mod>");`, CompileOptions{Mode: mode})
		if err != nil {
			t.Fatalf("Compile import.source in mode %v failed: %v", mode, err)
		}
		if !hasOpcode(u.Main, OpImportSource) {
			t.Fatalf("expected OpImportSource in mode %v", mode)
		}
	}
	if _, err := Compile(`import.source("<mod>", { with: {} });`, CompileOptions{Mode: ModeScript}); err != nil {
		t.Fatalf("Compile import.source with 2nd arg failed: %v", err)
	}

	invalid := []struct {
		src  string
		mode CompileMode
	}{
		{`import source * as ns from "<mod>";`, ModeModule},
		{`import source { a } from "<mod>";`, ModeModule},
		{`import source x, { a } from "<mod>";`, ModeModule},
		{`import \u0073ource x from "<mod>";`, ModeModule},
		{`import source x from "<mod>";`, ModeScript},
		{`import.source();`, ModeScript},
		{`import.source(...["<mod>"]);`, ModeScript},
		{`new import.source("<mod>");`, ModeScript},
		{`new import.source("<mod>").prop;`, ModeScript},
		{`typeof import.source;`, ModeScript},
		{`typeof import.source.UNKNOWN;`, ModeScript},
		{`import.UNKNOWN("<mod>");`, ModeScript},
		{`import.source("<mod>") = 1;`, ModeScript},
		{`(import.source("<mod>")) = 1;`, ModeScript},
	}
	for _, tc := range invalid {
		if _, err := Compile(tc.src, CompileOptions{Mode: tc.mode}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q (mode %v), got %v", tc.src, tc.mode, err)
		}
	}
}
