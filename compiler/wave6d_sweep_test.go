package compiler_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWave6D_ScriptRejectsImportAndExportAsEarlySyntaxError(t *testing.T) {
	syntaxErrs := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"export_var", `export var x;`, compiler.ModeScript},
		{"export_var_init", `export var x = 1;`, compiler.ModeScript},
		{"export_let", `export let x = 1;`, compiler.ModeScript},
		{"export_const", `export const x = 1;`, compiler.ModeScript},
		{"export_function", `export function f() {}`, compiler.ModeScript},
		{"export_async_function", `export async function f() {}`, compiler.ModeScript},
		{"export_class", `export class C {}`, compiler.ModeScript},
		{"export_default_expr", `export default 42;`, compiler.ModeScript},
		{"export_default_fn", `export default function () {}`, compiler.ModeScript},
		{"export_default_class", `export default class {}`, compiler.ModeScript},
		{"export_named_list", `var x = 1; export { x };`, compiler.ModeScript},
		{"export_reexport_named", `export { x } from "./a.js";`, compiler.ModeScript},
		{"export_star", `export * from "./a.js";`, compiler.ModeScript},
		{"export_star_ns", `export * as ns from "./a.js";`, compiler.ModeScript},
		{"export_in_async_mode", `export const x = 1;`, compiler.ModeAsyncFunction},
		{"import_side_effect", `import "./a.js";`, compiler.ModeScript},
		{"import_default", `import x from "./a.js";`, compiler.ModeScript},
		{"import_named", `import { a } from "./a.js";`, compiler.ModeScript},
		{"import_namespace", `import * as ns from "./a.js";`, compiler.ModeScript},
		{"import_empty_named", `import {} from "./a.js";`, compiler.ModeScript},
		{"import_type_named_default", `import type from "./a.js";`, compiler.ModeScript},
		{"import_meta_in_script", `import.meta;`, compiler.ModeScript},
		{"export_type_malformed", `export type;`, compiler.ModeScript},
		{"export_interface_malformed", `export interface;`, compiler.ModeScript},
	}

	for _, tc := range syntaxErrs {
		tc := tc
		t.Run("syntax_err/"+tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode, Filename: tc.name + ".js"})
			if err == nil {
				t.Fatalf("expected ErrSyntax for %s (%q), got nil", tc.name, tc.src)
			}
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %s (%q), got: %v", tc.name, tc.src, err)
			}
		})
	}

	valid := []struct {
		name string
		src  string
		mode compiler.CompileMode
	}{
		{"dynamic_import_in_script", `import("./a.js");`, compiler.ModeScript},
		{"ts_import_type_erasure_in_script", `import type { Foo } from "./types"; const x = 1; x;`, compiler.ModeScript},
		{"ts_export_type_erasure_in_script", `export type Num = number; export interface Cfg { id: string; } const y = 2; y;`, compiler.ModeScript},
		{"esm_export_in_module", `export var x = 1; export default function () { return x; }`, compiler.ModeModule},
		{"esm_import_in_module", `import { a } from "./a.js"; export { a };`, compiler.ModeModule},
	}

	for _, tc := range valid {
		tc := tc
		t.Run("valid/"+tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode, Filename: tc.name + ".js"})
			if err != nil {
				t.Fatalf("expected valid compile for %s (%q), got: %v", tc.name, tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}
