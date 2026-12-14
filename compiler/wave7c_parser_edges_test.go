package compiler_test

import (
	"errors"
	"math"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func TestWave7C_TemplateLiteralDivisionAndRegExpInArrowParams(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"nosub_div", "var f = (a = `8` / 2) => a;"},
		{"template_tail_div", "var f = (a = `8${\"\"}` / 2) => a;"},
		{"multi_param_div", "var f = (a = `8` / 2, b = `9` / 3) => a + b;"},
		{"chained_div", "var f = (a = `8` /2/ 2) => a;"},
		{"regexp_rparen_in_template", "var f = (a = `${/[)]/.source}`) => a;"},
		{"regexp_arrow_in_template", "var f = (a = `${1}${/=>/.source}`) => a;"},
		{"regexp_rbrace_in_template", "var f = (a = `${/}/.source}` / 2) => a;"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
				t.Fatalf("expected %q to compile, got %v", tc.src, err)
			}
		})
	}
}

func TestWave7C_YieldFollowedByTemplateMiddleAndTail(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"yield_template_middle", "function* g() { return `1${ yield }3${ 4 }5`; }"},
		{"yield_template_tail", "function* g() { return `1${ yield }`; }"},
		{"yield_nested_template", "function* g() { return `a${ `b${ yield }c` }d`; }"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
				t.Fatalf("expected %q to compile, got %v", tc.src, err)
			}
		})
	}
}

func TestWave7C_ComputedPropertyNamesClassAwait(t *testing.T) {
	moduleSrc := `
let C = class {
  get [await 9]() { return 9; }
  set [await 9](v) { return 9; }
  static get [await 9]() { return 9; }
  static set [await 9](v) { return 9; }
  [await 10] = 10;
};
`
	if _, err := compiler.Compile(moduleSrc, compiler.CompileOptions{Mode: compiler.ModeModule}); err != nil {
		t.Fatalf("module class computed await property names failed: %v", err)
	}

	asyncFnSrc := `
async function f() {
  let C = class {
    get [await 9]() { return 9; }
    set [await 9](v) {}
    [await 10]() { return 10; }
  };
  return C;
}
`
	if _, err := compiler.Compile(asyncFnSrc, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("async function class computed await property names failed: %v", err)
	}
}

func TestWave7C_ClassFieldGetSetFollowedByGeneratorASI(t *testing.T) {
	valid := []string{
		"class A {\n  set\n  *a(x) {}\n}",
		"class A {\n  get\n  *a() {}\n}",
		"class A {\n  static set\n  *a(x) {}\n}",
	}
	for _, src := range valid {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("expected %q to compile, got %v", src, err)
		}
	}

	invalid := []string{
		"class A { set *a(x) {} }",
		"class A { get *a() {} }",
	}
	for _, src := range invalid {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q, got %v", src, err)
		}
	}
}

func TestWave7C_ForAwaitAsyncLHSAndAsyncOfArrow(t *testing.T) {
	valid := []string{
		"let async; async function fn() { for await (async of [7]); }",
		"for (async of => {}; i < 10; ++i) {}",
	}
	for _, src := range valid {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("expected %q to compile, got %v", src, err)
		}
	}

	if _, err := compiler.Compile("for (async of [7]);", compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for `for (async of [7]);`, got %v", err)
	}
}

func TestWave7C_ImportMeta(t *testing.T) {
	if _, err := compiler.Compile("const m = import.meta; import(import.meta); new import.meta();", compiler.CompileOptions{Mode: compiler.ModeModule}); err != nil {
		t.Fatalf("expected import.meta in module to compile, got %v", err)
	}
	for _, tc := range []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"script_import_meta", "import.meta;", compiler.ModeScript},
		{"unknown_import_prop", "import.other;", compiler.ModeModule},
		{"new_dynamic_import", "new import('./a.js');", compiler.ModeModule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode}); !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %q, got %v", tc.src, err)
			}
		})
	}
}

func TestWave7C_GlobalFuncRedeclaredWithVar(t *testing.T) {
	if _, err := compiler.Compile("function f() {} var f;", compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
		t.Fatalf("expected global function + var redeclaration in script to compile, got %v", err)
	}
	if _, err := compiler.Compile("function f() {} var f;", compiler.CompileOptions{Mode: compiler.ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for top-level function + var in module, got %v", err)
	}
}

func TestWave7C_NumericLiteralOverflow(t *testing.T) {
	for _, src := range []string{"1.797693134862315808e+308;", "1E+309;", "0x10000000000000000;"} {
		u, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("expected %q to compile, got %v", src, err)
		}
		if len(u.Main.Consts) == 0 {
			t.Fatalf("expected constant for %q", src)
		}
		if src != "0x10000000000000000;" {
			if c := u.Main.Consts[0]; c.Kind != compiler.ConstFloat64 || !math.IsInf(c.Float64, 1) {
				t.Fatalf("expected +Inf constant for %q, got %+v", src, c)
			}
		} else {
			if c := u.Main.Consts[0]; c.Kind != compiler.ConstFloat64 || value.FormatNumber(c.Float64) == "0" {
				t.Fatalf("expected positive float64 constant for %q, got %+v", src, c)
			}
		}
	}
}

func TestWave7C_RegExpLineTerminatorsBackspaceAndModifiers(t *testing.T) {
	// U+2028 (LS) and U+2029 (PS) are forbidden inside RegExp literals.
	for _, src := range []string{"/a\u2028b/;", "/a\u2029b/;", "/\\\u2028/;", "/\\\u2029/;"} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for line terminator in RegExp %q, got %v", src, err)
		}
	}

	// [\b] inside character class and ES2025 empty-remove modifiers (?i-:...)
	for _, src := range []string{`/[\b]/;`, `/[^\[\b\]]+/;`, `/(?i-:abc)/;`, `/(?m-:^a$)/;`, `/(?s-:a.b)/;`} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("expected %q to compile, got %v", src, err)
		}
	}
}
