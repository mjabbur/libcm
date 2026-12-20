package compiler_test

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestFunctionCutListUsesLexicalScope(t *testing.T) {
	for _, src := range []string{
		`function f(Function) { return Function(); }`,
		`function f(Function) { return new Function(); }`,
		`function f(Function) { return Function?.(); }`,
		"function f(Function) { return Function`x`; }",
		`function f() { return Function(); function Function() {} }`,
		`function f() { return () => Function(); const Function = () => 1; }`,
		`{ Function(); let Function = () => 1; }`,
	} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
	// Dynamic code is rejected by the runtime stubs if actually invoked, not
	// by source spelling: dead code and locally shadowed constructors compile.
	for _, src := range []string{
		`Function()`, `new Function()`, `eval("1")`,
		`if (false) eval("1"); if (false) new Function();`,
	} {
		if _, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
}
