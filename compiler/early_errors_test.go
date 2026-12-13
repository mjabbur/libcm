package compiler_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWave2BEarlyErrorsRejected(t *testing.T) {
	cases := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		// 1. Strict-mode eval / arguments bindings & assignments
		{"var_eval", `var eval = 1;`, compiler.ModeScript},
		{"let_arguments", `let arguments = 1;`, compiler.ModeScript},
		{"const_eval", `const eval = 1;`, compiler.ModeScript},
		{"func_decl_eval", `function eval() {}`, compiler.ModeScript},
		{"func_expr_arguments", `(function arguments() {})`, compiler.ModeScript},
		{"async_func_expr_eval", `(async function eval() {})`, compiler.ModeScript},
		{"class_decl_eval", `class eval {}`, compiler.ModeScript},
		{"class_expr_arguments", `(class arguments {})`, compiler.ModeScript},
		{"param_eval", `function f(eval) {}`, compiler.ModeScript},
		{"arrow_param_arguments", `arguments => 1`, compiler.ModeScript},
		{"catch_eval", `try {} catch (eval) {}`, compiler.ModeScript},
		{"assign_eval", `eval = 1;`, compiler.ModeScript},
		{"assign_arguments_compound", `arguments += 1;`, compiler.ModeScript},
		{"update_prefix_eval", `++eval;`, compiler.ModeScript},
		{"update_postfix_arguments", `arguments--;`, compiler.ModeScript},
		{"destr_array_eval", `[eval] = [1];`, compiler.ModeScript},
		{"destr_obj_shorthand_arguments", `({arguments} = {});`, compiler.ModeScript},
		{"for_in_eval", `for (eval in {}) {}`, compiler.ModeScript},

		// 2. Duplicate parameter names & rest/accessor parameter early errors
		{"dup_param_func", `function f(a, a) {}`, compiler.ModeScript},
		{"dup_param_arrow", `(a, a) => a`, compiler.ModeScript},
		{"dup_param_destr", `function f(a, {a}) {}`, compiler.ModeScript},
		{"arrow_body_shadows_param", `(a) => { let a = 1; }`, compiler.ModeScript},
		{"rest_trailing_comma_param", `function f(...a,) {}`, compiler.ModeScript},
		{"rest_default_destr_param", `function f(...[a] = []) {}`, compiler.ModeScript},
		{"rest_trailing_comma_array", `let [...a,] = [];`, compiler.ModeScript},
		{"rest_trailing_comma_obj", `let {...a,} = {};`, compiler.ModeScript},
		{"rest_nested_obj", `let {...{a}} = {};`, compiler.ModeScript},
		{"getter_with_param", `({ get x(a) {} })`, compiler.ModeScript},
		{"setter_zero_params", `({ set x() {} })`, compiler.ModeScript},
		{"setter_two_params", `({ set x(a, b) {} })`, compiler.ModeScript},
		{"setter_rest_param", `({ set x(...a) {} })`, compiler.ModeScript},
		{"use_strict_with_default_param", `function f(a = 1) { "use strict"; }`, compiler.ModeScript},
		{"use_strict_with_rest_param", `function f(...a) { "use strict"; }`, compiler.ModeScript},
		{"use_strict_with_destr_param", `([a]) => { "use strict"; }`, compiler.ModeScript},
		{"use_strict_with_ctor_destr_param", `class C { constructor({a}) { "use strict"; } }`, compiler.ModeScript},

		// 3. Duplicate lexical declarations & block var-crossing
		{"dup_let", `let x = 1; let x = 2;`, compiler.ModeScript},
		{"dup_const", `const x = 1; const x = 2;`, compiler.ModeScript},
		{"dup_block_func", `{ function f() {} function f() {} }`, compiler.ModeScript},
		{"var_inside_let_block", `{ let x = 1; { var x = 2; } }`, compiler.ModeScript},
		{"let_after_nested_var", `{ { var x = 1; } let x = 2; }`, compiler.ModeScript},
		{"catch_param_redeclared_let", `try {} catch (e) { let e = 1; }`, compiler.ModeScript},

		// 4. Invalid LHS assignments & updates
		{"assign_literal", `5 = x;`, compiler.ModeScript},
		{"update_expr", `++(a + b);`, compiler.ModeScript},
		{"assign_opt_chain", `a?.b = 1;`, compiler.ModeScript},
		{"assign_new_target", `function f() { new.target = 1; }`, compiler.ModeScript},

		// 5. super misuse
		{"super_call_top_level", `super();`, compiler.ModeScript},
		{"super_call_base_ctor", `class A { constructor() { super(); } }`, compiler.ModeScript},
		{"super_call_method", `class B extends A { m() { super(); } }`, compiler.ModeScript},
		{"super_prop_top_level", `super.x;`, compiler.ModeScript},
		{"super_prop_nested_fn", `class B extends A { m() { function g() { return super.x; } } }`, compiler.ModeScript},
		{"super_opt_chain", `class B extends A { m() { return super?.x; } }`, compiler.ModeScript},

		// 6. new.target misuse
		{"new_target_top_level", `new.target;`, compiler.ModeScript},
		{"new_invalid_meta", `function f() { return new.other; }`, compiler.ModeScript},

		// 7. Control flow misuse (return, break, continue)
		{"return_script_top_level", `return 1;`, compiler.ModeScript},
		{"break_top_level", `break;`, compiler.ModeScript},
		{"continue_top_level", `continue;`, compiler.ModeScript},
		{"continue_non_loop_label", `a: { continue a; }`, compiler.ModeScript},
		{"break_reserved_label", `while (true) { break static; }`, compiler.ModeScript},

		// 8. Strict-mode reserved words
		{"strict_rw_implements", `let implements = 1;`, compiler.ModeScript},
		{"strict_rw_interface_var", `var interface = 1;`, compiler.ModeScript},
		{"strict_rw_package", `const package = 1;`, compiler.ModeScript},
		{"strict_rw_private", `function f(private) {}`, compiler.ModeScript},
		{"strict_rw_protected", `protected = 1;`, compiler.ModeScript},
		{"strict_rw_public", `let x = public;`, compiler.ModeScript},
		{"strict_rw_static", `static: for (;;) break static;`, compiler.ModeScript},
		{"strict_rw_arrow_param", `private => private`, compiler.ModeScript},

		// 9. Single-statement declaration restrictions
		{"if_let", `if (true) let x = 1;`, compiler.ModeScript},
		{"if_const", `if (true) const x = 1;`, compiler.ModeScript},
		{"if_class", `if (true) class C {}`, compiler.ModeScript},
		{"if_func", `if (true) function f() {}`, compiler.ModeScript},
		{"if_async_func", `if (true) async function f() {}`, compiler.ModeScript},
		{"else_let", `if (true) {} else let x = 1;`, compiler.ModeScript},
		{"while_func", `while (false) function f() {}`, compiler.ModeScript},
		{"do_class", `do class C {} while (false);`, compiler.ModeScript},
		{"for_let_body", `for (;;) let x = 1;`, compiler.ModeScript},
		{"label_func", `a: function f() {}`, compiler.ModeScript},
		{"label_let", `a: let x = 1;`, compiler.ModeScript},

		// 10. Class body / constructor / field initializer early errors
		{"class_dup_ctor", `class C { constructor() {} constructor() {} }`, compiler.ModeScript},
		{"class_get_ctor", `class C { get constructor() {} }`, compiler.ModeScript},
		{"class_set_ctor", `class C { set constructor(v) {} }`, compiler.ModeScript},
		{"class_gen_ctor", `class C { *constructor() {} }`, compiler.ModeScript},
		{"class_async_ctor", `class C { async constructor() {} }`, compiler.ModeScript},
		{"class_field_ctor", `class C { constructor = 1; }`, compiler.ModeScript},
		{"class_static_prototype_method", `class C { static prototype() {} }`, compiler.ModeScript},
		{"class_static_prototype_field", `class C { static prototype = 1; }`, compiler.ModeScript},
		{"class_private_constructor", `class C { #constructor = 1; }`, compiler.ModeScript},
		{"class_getter_param", `class C { get x(a) {} }`, compiler.ModeScript},
		{"class_setter_zero_params", `class C { set x() {} }`, compiler.ModeScript},
		{"class_field_arguments", `class C { x = arguments; }`, compiler.ModeScript},
		{"class_field_arrow_arguments", `class C { x = () => arguments; }`, compiler.ModeScript},
		{"class_field_super_call", `class B extends A { x = super(); }`, compiler.ModeScript},

		// Bonus: await / yield in formal parameters or outside async
		{"await_outside_async", `function f() { await 1; }`, compiler.ModeScript},
		{"await_in_async_params", `async function f(a = await 1) {}`, compiler.ModeScript},
		{"yield_in_gen_params", `function* g(a = yield 1) {}`, compiler.ModeScript},

		// Wave 3D: Escaped class keywords, static constructor field, private delete, numeric separators, octals, tagged template opt-chain, new import
		{"class_escaped_async_field_no_asi", `class C { a\u0073ync value() {} }`, compiler.ModeScript},
		{"class_escaped_async_gen_no_asi", `class C { \u0061sync* m() {} }`, compiler.ModeScript},
		{"class_escaped_static_no_asi", `class C { \u0073tatic m() {} }`, compiler.ModeScript},
		{"class_static_field_constructor", `class C { static constructor; }`, compiler.ModeScript},
		{"class_delete_private_field", `class C { #x; m() { delete this.#x; } }`, compiler.ModeScript},
		{"class_delete_paren_private_field", `class C { #x; x = delete (this.#x); }`, compiler.ModeScript},
		{"bigint_bin_leading_sep", `0b_1n;`, compiler.ModeScript},
		{"number_double_sep", `1__2;`, compiler.ModeScript},
		{"number_leading_zero_sep", `0_1;`, compiler.ModeScript},
		{"number_strict_octal", `var y = 010;`, compiler.ModeScript},
		{"template_legacy_octal_00", "`\\00`;", compiler.ModeScript},
		{"tagged_template_opt_chain", "a?.b`hello`;", compiler.ModeScript},
		{"new_dynamic_import", `new import('./a.js');`, compiler.ModeScript},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
			if err == nil {
				t.Fatalf("expected compile-time SyntaxError for %q, got nil", tc.src)
			}
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected libcm.ErrSyntax for %q, got %T: %v", tc.src, err, err)
			}
		})
	}
}

func TestWave2BValidSyntaxAccepted(t *testing.T) {
	cases := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"dynamic_import_in_func", `function f(x) { return import(x); }`, compiler.ModeScript},
		{"dynamic_import_stmt_in_block", `{ import("./a.js"); }`, compiler.ModeScript},
		{"new_target_in_func", `function f() { return new.target; }`, compiler.ModeScript},
		{"new_target_in_arrow_inside_func", `function f() { return () => new.target; }`, compiler.ModeScript},
		{"var_same_name_as_param", `function f(x) { var x = 2; return x; }`, compiler.ModeScript},
		{"func_same_name_as_param", `function f(x) { function x() {} return x; }`, compiler.ModeScript},
		{"strict_rw_as_prop_name", `const o = { static: 1, private: 2, interface: 3 }; o.public;`, compiler.ModeScript},
		{"class_field_nested_func_arguments", `class C { x = function() { return arguments.length; }; }`, compiler.ModeScript},
		{"class_static_constructor_method", `class C { static constructor() {} }`, compiler.ModeScript},
		{"class_static_accessor_constructor", `class C { static get constructor() { return 1; } }`, compiler.ModeScript},
		{"if_var_allowed", `if (true) var x = 1;`, compiler.ModeScript},
		{"if_block_let_allowed", `if (true) { let x = 1; }`, compiler.ModeScript},
		{"use_strict_simple_params", `function f(a, b) { "use strict"; return a + b; }`, compiler.ModeScript},
		{"async_nested_arrow_await_in_param", `async function f(a = async () => await 1) { return a; }`, compiler.ModeScript},
		{"return_in_async_mode", `return 42;`, compiler.ModeAsyncFunction},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
			if err != nil {
				t.Fatalf("expected valid compile for %q, got error: %v", tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}
