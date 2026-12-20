package compiler

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestDecoratorSyntax(t *testing.T) {
	for _, src := range []string{
		`@dec @ns.deep.dec(...args) @(a, b) class C {
			@dec [computed]() {} @dec get x() {} @dec set x(v) {}
			@dec accessor #x; @dec static accessor y = 3;
			@dec static #m() {} @dec static ['field'];
			static { const D = @C.#m class {}; }
		}`,
		`const C = @ns.dec class Named extends Parent { @(() => {}) accessor ['x']; };`,
		"class C { accessor\n x; static accessor/*\n*/y; accessor() {} }",
		`class C { accessor = 1; static accessor; accessor }`,
		`class C { accessor accessor; static accessor #accessor; accessor get; accessor set; }`,
		`class C { \u0061ccessor; static \u0061ccessor() {} }`,
		`@ns.yield class C { @ns.yield foo() {} }`,
	} {
		if _, err := Compile(src, CompileOptions{}); err != nil {
			t.Errorf("Compile(%q): %v", src, err)
		}
	}
	for _, src := range []string{
		`@sealed const x = 1;`, `@d class {}`, `class C { @d constructor() {} }`,
		`class C { @d static {} }`, `class C { @d ; }`, `class C { static @d x; }`,
		`@ns['d'] class C {}`, `@ns?.d class C {}`, `@d()() class C {}`,
		`@(d)() class C {}`, `@this.d class C {}`, `@d + foo class C {}`,
		`class C { accessor x() {} }`, `class C { accessor constructor; }`,
		`class C { static accessor prototype; }`, `class C { accessor #constructor; }`,
		`class C { accessor #x; get #x() {} }`, `class C { \u0061ccessor x; }`,
		`class C { @noSuch.#x m() {} }`, `if (true) @d class C {}`,
		`function* f() { @yield class C {} }`,
	} {
		if _, err := Compile(src, CompileOptions{}); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("Compile(%q): got %v, want SyntaxError", src, err)
		}
	}
}

func TestDecoratorExportSyntax(t *testing.T) {
	for _, tc := range []struct{ src, name, local string }{
		{`@dec export class C {}`, "C", "C"},
		{`export @dec class C {}`, "C", "C"},
		{`@dec export default class C {}`, "default", "C"},
		{`export default @dec class C {}`, "default", "C"},
		{`@dec export default class {}`, "default", "*default*"},
		{`export default @dec class {}`, "default", "*default*"},
	} {
		u, err := Compile(tc.src, CompileOptions{Mode: ModeModule})
		if err != nil {
			t.Errorf("Compile(%q): %v", tc.src, err)
			continue
		}
		exports := u.Module.Exports
		if len(exports) != 1 || exports[0].ExportName != tc.name || exports[0].LocalName != tc.local {
			t.Errorf("Compile(%q): unexpected exports: %+v", tc.src, exports)
		}
	}
	for _, src := range []string{
		`@d export @e class C {}`, `@d export default @e class {}`,
		`@d export default function f(){}`, `@d export const x = 1;`,
		`export @d default class {}`, `export default @d 1;`, `@await class C {}`,
	} {
		if _, err := Compile(src, CompileOptions{Mode: ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
			t.Errorf("Compile(%q): got %v, want SyntaxError", src, err)
		}
	}
}
