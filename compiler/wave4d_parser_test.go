package compiler_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWave4D_AwaitAndStaticBlockSyntax(t *testing.T) {
	valid := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"var_await", `var await = 0; await = 1;`, compiler.ModeScript},
		{"class_decl_await", `class await {}`, compiler.ModeScript},
		{"class_expr_await", `var C = class await {};`, compiler.ModeScript},
		{"class_expr_await_escaped", `var C = class aw\u0061it {};`, compiler.ModeScript},
		{"async_decl_await", `async function await() { return 1; }`, compiler.ModeScript},
		{"gen_param_await", `function* foo(await) { yield await; }`, compiler.ModeScript},
		{"label_await", `await: 1;`, compiler.ModeScript},
		{"for_of_await", `for (const await of [1, 2]) {}`, compiler.ModeScript},
		{"arrow_await_param", `(await => await)(42);`, compiler.ModeScript},
		{"static_block_nested_fn_await", `class C { static { (function await(await) {}); } }`, compiler.ModeScript},
		{"class_field_await_ref", `const await = 5; class C { x = await; }`, compiler.ModeScript},
		{"exp_paren_unary", `(-3) ** 2; (++x) ** 2;`, compiler.ModeScript},
		{"delete_super", `class B { m() { delete super.x; delete super[0]; } }`, compiler.ModeScript},
		{"numeric_prop_names", `class C { get 0b10() { return 1; } get 0.0000001() { return 2; } get 0b11n() { return 3; } }`, compiler.ModeScript},
	}

	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
			if err != nil {
				t.Fatalf("expected valid compile for %q, got: %v", tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}

	syntaxErrs := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"async_arrow_await_param", `async await => 1;`, compiler.ModeScript},
		{"async_fn_expr_await", `(async function await() {});`, compiler.ModeScript},
		{"async_gen_expr_await", `(async function* await() {});`, compiler.ModeScript},
		{"static_block_arrow_await_param", `class C { static { (await => 0); } }`, compiler.ModeScript},
		{"static_block_arrow_default_await", `class C { static { ((x = await) => 0); } }`, compiler.ModeScript},
		{"static_block_await_expr", `class C { static { await 1; } }`, compiler.ModeScript},
		{"static_block_return", `class C { static { return 1; } }`, compiler.ModeScript},
		{"static_block_arguments", `class C { static { arguments; } }`, compiler.ModeScript},
		{"exp_bitnot_lhs", `~3 ** 2;`, compiler.ModeScript},
		{"exp_neg_lhs", `-3 ** 2;`, compiler.ModeScript},
		{"exp_not_lhs", `!x ** 2;`, compiler.ModeScript},
		{"exp_typeof_lhs", `typeof x ** 2;`, compiler.ModeScript},
		{"exp_void_lhs", `void x ** 2;`, compiler.ModeScript},
		{"exp_delete_lhs", `delete x.y ** 2;`, compiler.ModeScript},
		{"exp_await_lhs", `async function f(x) { return await x ** 2; }`, compiler.ModeScript},
		{"with_assign", `with = 1;`, compiler.ModeScript},
	}

	for _, tc := range syntaxErrs {
		t.Run("syntax_err/"+tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
			if err == nil || !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %q, got: %v", tc.src, err)
			}
		})
	}
}
