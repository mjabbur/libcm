package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestInheritedGlobalBindings(t *testing.T) {
	cases := []string{
		`if (toString !== Object.prototype.toString) throw new Error('missing inherited toString');`,
		`let n = 0; let p = {get inheritedBinding() { return 4; }, set inheritedBinding(v) { n = v; }}; Object.setPrototypeOf(globalThis, p); if (inheritedBinding !== 4) throw new Error('getter'); inheritedBinding = 7; if (n !== 7) throw new Error('setter');`,
		`let p = {inheritedBinding: 4}; Object.setPrototypeOf(globalThis, p); inheritedBinding = (delete p.inheritedBinding, 5); if (globalThis.inheritedBinding !== 5) throw new Error('resolved binding');`,
		`let calls = 0; let p = new Proxy({xBinding: 9}, {has(t,k) { calls++; return k in t; }}); Object.setPrototypeOf(globalThis, p); if (xBinding !== 9 || calls !== 1) throw new Error('proxy');`,
	}
	for _, src := range cases {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
}
