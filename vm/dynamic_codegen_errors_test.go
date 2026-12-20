package vm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestDynamicCodegenErrorIdentity(t *testing.T) {
	cases := []struct{ source, name string }{
		{`eval("1")`, "eval"},
		{`eval?.("1")`, "eval"},
		{`(0, eval)("1")`, "eval"},
		{`Function("return 1")`, "Function"},
		{`new Function("return 1")`, "Function"},
		{`const F = Function; F("return 1")`, "Function"},
		{`Object.getPrototypeOf(function*(){}).constructor("return 1")`, "GeneratorFunction"},
		{`Object.getPrototypeOf(async function*(){}).constructor("return 1")`, "AsyncGeneratorFunction"},
		{`Object.getPrototypeOf(async function(){}).constructor("return 1")`, "AsyncFunction"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := vm.New(libcm.DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			_, err = v.Eval(tc.source, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrUnsupportedSyntax) || !strings.Contains(err.Error(), "dynamic code evaluation ('"+tc.name+"') is not supported") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
