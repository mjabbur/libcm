package compiler_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWave5D_DuplicateProtoInObjectLiteral(t *testing.T) {
	syntaxErrs := []struct {
		name string
		src  string
	}{
		{"ident_ident", `({ __proto__: null, __proto__: {} });`},
		{"ident_single_quote", `({ __proto__: null, other: 1, '__proto__': null });`},
		{"double_quote_escaped", `({ "__proto__": 1, \u005f_proto__: 2 });`},
		{"nested_dup", `({ a: { __proto__: null, __proto__: null } });`},
	}
	for _, tc := range syntaxErrs {
		t.Run("syntax_err/"+tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %s (%q), got: %v", tc.name, tc.src, err)
			}
		})
	}

	valid := []struct {
		name string
		src  string
	}{
		{"computed_dup", `({ __proto__: null, ['__proto__']: 1, ['__proto__']: 2 });`},
		{"shorthand_and_colon", `const __proto__ = 1; ({ __proto__: null, __proto__ });`},
		{"method_and_colon", `({ __proto__: null, __proto__() {} });`},
		{"getter_setter_and_colon", `({ __proto__: null, get __proto__() {}, set __proto__(v) {} });`},
		{"nested_single", `({ __proto__: null, a: { __proto__: null } });`},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("expected valid compile for %s (%q), got: %v", tc.name, tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}

func TestWave5D_ConstAssignmentEmitsRuntimeOp(t *testing.T) {
	cases := []struct {
		name string
		src  string
		op   string
	}{
		{"simple_local", `const c = 1; c = 2;`, "SET_CONST_LOCAL"},
		{"destr_array", `const c = 1; [c] = [2];`, "SET_CONST_LOCAL"},
		{"destr_obj", `const c = 1; ({ c } = { c: 2 });`, "SET_CONST_LOCAL"},
		{"for_of_target", `const c = 1; for (c of [2]) {}`, "SET_CONST_LOCAL"},
		{"closure_upvalue", `const c = 1; const f = () => { [c] = [2]; };`, "SET_CONST_UPVALUE"},
		{"named_fn_expr", `const f = function g() { g = 1; };`, "SET_CONST_UPVALUE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("expected compile to succeed for %s, got: %v", tc.name, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
			dis := compiler.Disassemble(unit)
			if !strings.Contains(dis, tc.op) {
				t.Fatalf("expected %s in disassembly for %s, got:\n%s", tc.op, tc.name, dis)
			}
		})
	}
}

func TestWave5D_ParserAndRegExpEarlyErrors(t *testing.T) {
	syntaxErrs := []struct {
		name string
		src  string
	}{
		{"new_target_top_arrow", `() => { new.target; };`},
		{"for_async_of", `var async; for (async of [1]) {}`},
		{"regexp_quantified_lookbehind", `/.(?<!.)?/;`},
		{"regexp_quantified_pos_lookbehind", `/(?<=a)+/;`},
		{"regexp_unicode_quantified_lookahead", `/(?=a)+/u;`},
		{"regexp_mod_add_remove", `/(?i-i:a)/;`},
		{"regexp_mod_dup", `/(?ii:a)/;`},
		{"regexp_mod_no_colon", `/(?ms-i)/;`},
		{"regexp_mod_invalid_flag", `/(?a:b)/;`},
		{"regexp_mod_both_empty", `/(?-:a)/;`},
	}
	for _, tc := range syntaxErrs {
		t.Run("syntax_err/"+tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %s (%q), got: %v", tc.name, tc.src, err)
			}
		})
	}

	unsupported := []struct {
		name string
		src  string
	}{
		{"regexp_lookbehind", `/(?<!a)b/;`},
		{"regexp_lookahead", `/(?=a)b/;`},
	}
	for _, tc := range unsupported {
		t.Run("unsupported/"+tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
				t.Fatalf("expected ErrUnsupportedSyntax for %s (%q), got: %v", tc.name, tc.src, err)
			}
		})
	}

	valid := []struct {
		name string
		src  string
	}{
		{"for_of_member_lhs", `const o = {}; for (o.x of [1, 2]) {}`},
		{"asi_multiline_ps", "''/*\u2029*/''"},
		{"comment_single_ls", "// comment\u2028const x = 1;"},
		{"zwnbsp_whitespace", "/a/\uFEFF;"},
		{"regexp_valid_mod", `/(?i:a)/;`},
		{"new_target_nested_fn_arrow", `function f() { return () => new.target; }`},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("expected valid compile for %s (%q), got: %v", tc.name, tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}
