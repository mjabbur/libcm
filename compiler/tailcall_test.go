package compiler_test

import (
	"slices"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestProperTailCallCodegen(t *testing.T) {
	const (
		call     = compiler.OpTailCall
		method   = compiler.OpTailCallMethod
		spread   = compiler.OpTailCallSpread
		withThis = compiler.OpTailCallWithThis
	)
	for _, tc := range []struct {
		name, src string
		want      []compiler.Opcode
	}{
		{"direct, nested argument and comma", `function h() { return f(), (g(f())); }`, []compiler.Opcode{call}},
		{"conditional branches", `function h() { return f() ? a.m(1) : a[k](); }`, []compiler.Opcode{method, withThis}},
		{"logical precedence", `function h() { return f() || g() && h(); }`, []compiler.Opcode{call}},
		{"coalesce", `function h() { return f() ?? g(); }`, []compiler.Opcode{call}},
		{"call chain", `function h() { return f()(); }`, []compiler.Opcode{call}},
		{"optional call", `function h() { return a.m?.(); }`, []compiler.Opcode{spread}},
		{"spread", `function h() { return a.m(...args); }`, []compiler.Opcode{spread}},
		{"tagged templates", "const h = x => x ? tag`a` : obj[k]`b`;", []compiler.Opcode{call, withThis}},
		{"super methods", `class C extends B { m(x) { return x ? super.m(x) : super[k](x); } }`, []compiler.Opcode{withThis, withThis}},
		{"if, loops, label, switch, block", `function h() {
			outer: for (;;) { do { while (x) { if (y) { switch (z) { default: return f(); } } } } while (y); }
		}`, []compiler.Opcode{call}},
		{"for-in", `function h() { for (const key in obj) return f(key); }`, []compiler.Opcode{call}},
		{"catch without finally", `function h() { try { return f(); } catch { return g(); } }`, []compiler.Opcode{call}},
		{"finally overrides completion", `function h() { try { return f(); } catch { return g(); } finally { return h(); } }`, []compiler.Opcode{call}},
		{"outer try still blocks inner finally", `function h() { try { try {} finally { return f(); } } catch {} }`, nil},
		{"nested function independent of outer try", `function h() { try { return () => f(); } finally {} }`, []compiler.Opcode{call}},
		{"nested function independent of catch fixup", `function h() { try {} catch { return a(() => f()); } finally {} }`, []compiler.Opcode{call}},
		{"for-of needs IteratorClose", `function h() { for (const x of xs) return f(x); }`, nil},
		{"for-await", `async function h() { for await (const x of xs) return f(x); }`, nil},
		{"using needs disposal", `function h() { using x = resource; { return f(); } }`, nil},
		{"using scope already exited", `function h() { { using x = resource; } return f(); }`, []compiler.Opcode{call}},
		{"await using", `async function h() { await using x = resource; return f(); }`, nil},
		{"async and generators", `async function h() { return f(); } const a = async () => f(); function* g() { return f(); } async function* ag() { return f(); }`, nil},
		{"constructors and super calls", `class C extends B { constructor() { super(); return f(); } }`, nil},
		{"not result-preserving", `function h() { f(); return x ? new F(f()) : (y = f()) + f().x; }`, nil},
		{"top-level script", `f();`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkTailOpcodes(t, tc.src, compiler.ModeScript, tc.want)
		})
	}
	checkTailOpcodes(t, `export const x = f();`, compiler.ModeModule, nil)
	checkTailOpcodes(t, `return f();`, compiler.ModeAsyncFunction, nil)
}

func checkTailOpcodes(t *testing.T, src string, mode compiler.CompileMode, want []compiler.Opcode) {
	t.Helper()
	u, err := compiler.Compile(src, compiler.CompileOptions{Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	var got []compiler.Opcode
	var walk func(*compiler.FuncProto)
	walk = func(fn *compiler.FuncProto) {
		for pc := 0; pc < len(fn.Code); {
			op := compiler.Opcode(fn.Code[pc])
			switch op {
			case compiler.OpTailCall, compiler.OpTailCallMethod, compiler.OpTailCallSpread, compiler.OpTailCallWithThis:
				got = append(got, op)
			}
			pc += op.InstSize()
		}
		for _, child := range fn.ChildFuncs {
			walk(child)
		}
	}
	walk(u.Main)
	if !slices.Equal(got, want) {
		t.Fatalf("tail opcodes %v, want %v\n%s", got, want, compiler.Disassemble(u))
	}
}
