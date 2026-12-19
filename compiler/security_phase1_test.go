package compiler

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestSecurityPhase1_SEC01_ParserNestingAndSourceCap(t *testing.T) {
	cases := []struct {
		name string
		src  string
		mode CompileMode
	}{
		{"200k_parens", strings.Repeat("(", 200000) + "1" + strings.Repeat(")", 200000), ModeScript},
		{"nested_blocks", strings.Repeat("{", 600) + "1;" + strings.Repeat("}", 600), ModeScript},
		{"unary_bang", strings.Repeat("!", 600) + "1;", ModeScript},
		{"unary_tilde", strings.Repeat("~", 600) + "1;", ModeScript},
		{"unary_plus", strings.Repeat("+ ", 600) + "1;", ModeScript},
		{"unary_minus", strings.Repeat("- ", 600) + "1;", ModeScript},
		{"unary_typeof", strings.Repeat("typeof ", 600) + "x;", ModeScript},
		{"unary_void", strings.Repeat("void ", 600) + "0;", ModeScript},
		{"unary_delete", strings.Repeat("delete ", 600) + "a.b;", ModeScript},
		{"unary_await", strings.Repeat("await ", 600) + "1;", ModeAsyncFunction},
		{"right_assoc_exp", strings.Repeat("2 ** ", 600) + "2;", ModeScript},
		{"nested_new", strings.Repeat("new ", 600) + "F;", ModeScript},
		{"nested_array_destr", "const " + strings.Repeat("[", 600) + "a" + strings.Repeat("]", 600) + " = x;", ModeScript},
		{"nested_obj_destr", "const " + strings.Repeat("{a:", 600) + "x" + strings.Repeat("}", 600) + " = y;", ModeScript},
		{"nested_for_of_tdz_destr", "for (let " + strings.Repeat("[", 600) + "a" + strings.Repeat("]", 600) + " of xs) {}", ModeScript},
		{"nested_functions", strings.Repeat("function f(){", 600) + strings.Repeat("}", 600), ModeScript},
		{"nested_arrows", strings.Repeat("() => ", 600) + "1;", ModeScript},
		{"nested_classes", strings.Repeat("class extends ", 600) + "Object {}", ModeScript},
		{"nested_ts_types", "type T = " + strings.Repeat("Array<", 600) + "number" + strings.Repeat(">", 600) + ";", ModeScript},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(tc.src, CompileOptions{Mode: tc.mode})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("%s: expected ErrSyntax, got %v", tc.name, err)
			}
		})
	}

	// Flat expressions with many terms must still compile without hitting the nesting cap.
	flat := strings.Repeat("1 + ", 2000) + "1;"
	if _, err := Compile(flat, CompileOptions{Mode: ModeScript}); err != nil {
		t.Fatalf("flat expression should compile, got: %v", err)
	}

	// Source size cap via explicit MaxSourceBytes.
	bigSrc := "const x = '" + strings.Repeat("a", 2048) + "';"
	if _, err := Compile(bigSrc, CompileOptions{Mode: ModeScript, MaxSourceBytes: 1024}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for source exceeding MaxSourceBytes, got %v", err)
	}

	// Default 4 MiB source size cap.
	overDefault := strings.Repeat(" ", libcm.DefaultMaxSourceBytes+1)
	if _, err := Compile(overDefault, CompileOptions{Mode: ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for source exceeding DefaultMaxSourceBytes, got %v", err)
	}

	// Direct resolver tree depth cap (assignSlotsTree and resolveFuncTree).
	root := newFuncProto("<root>", nil)
	cur := root
	for i := 0; i <= maxNestingDepth+5; i++ {
		child := newFuncProto("c", cur)
		cur.ChildFuncs = append(cur.ChildFuncs, child)
		cur = child
	}
	var nextID uint32
	if err := assignSlotsTree(root, &nextID, 0); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("assignSlotsTree deep tree: expected ErrSyntax, got %v", err)
	}
	var rs resolveScratch
	if err := resolveFuncTree(root, &rs, 0); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("resolveFuncTree deep tree: expected ErrSyntax, got %v", err)
	}
}

func TestSecurityPhase1_SEC02_AddNameRefOverflow(t *testing.T) {
	// Straddle ref #65535/#65536 with an assignment `l = 2;`.
	var sb strings.Builder
	sb.Grow(65540 * 3)
	sb.WriteString("let l = 0;\n")
	for i := 0; i < 65535; i++ {
		sb.WriteString("l;")
	}
	sb.WriteString("l = 2;")

	_, err := Compile(sb.String(), CompileOptions{Mode: ModeScript})
	if !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for >65535 nameRefs, got %v", err)
	}
}

func TestSecurityPhase1_SEC21_CallArgcOverflow(t *testing.T) {
	args := strings.Repeat("1,", 65535) + "1" // 65536 arguments
	cases := []struct {
		name string
		src  string
	}{
		{"OpCall", "f(" + args + ");"},
		{"OpCallMethod", "o.m(" + args + ");"},
		{"OpCallWithThis", "o[k](" + args + ");"},
		{"OpNew", "new F(" + args + ");"},
		{"OpSuperCall", "class B extends A { constructor() { super(" + args + "); } }"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(tc.src, CompileOptions{Mode: ModeScript})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("%s: expected ErrSyntax for 65536 args, got %v", tc.name, err)
			}
		})
	}
}

func TestSecurityPhase1_SEC22_EmitUnwindToOverflow(t *testing.T) {
	// Test tryCount overflow directly (independent of SEC-01 nesting cap).
	var p parser
	p.fn = newFuncProto("<test>", nil)
	p.cfStack = make([]*cfEntry, 65538)
	p.cfStack[0] = &cfEntry{kind: cfLoop}
	for i := 1; i < len(p.cfStack); i++ {
		p.cfStack[i] = &cfEntry{kind: cfTry}
	}
	if _, _, err := p.emitUnwindTo(0, 1); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("emitUnwindTo tryCount overflow: expected ErrSyntax, got %v", err)
	}

	// Test outerStackPops overflow directly.
	p2 := parser{fn: newFuncProto("<test>", nil)}
	p2.cfStack = []*cfEntry{
		{kind: cfLoop},
		{kind: cfSwitch, stackSlots: 40000},
		{kind: cfSwitch, stackSlots: 30000},
		{kind: cfTry},
	}
	if _, _, err := p2.emitUnwindTo(0, 1); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("emitUnwindTo outerStackPops overflow: expected ErrSyntax, got %v", err)
	}
}

func TestSecurityPhase1_SEC23_DeclareVarLinearAndSemantics(t *testing.T) {
	// Deep nested blocks with many var declarations must compile cleanly and fast (O(1) map space).
	const depth = 150
	var sb strings.Builder
	for i := 0; i < depth; i++ {
		sb.WriteString("{")
	}
	for i := 0; i < 300; i++ {
		sb.WriteString("var v")
		sb.WriteString(strings.Repeat("x", i%5+1))
		sb.WriteByte('_')
		sb.WriteString(string(rune('a' + (i % 26))))
		sb.WriteString(string(rune('a' + ((i / 26) % 26))))
		sb.WriteString(" = 1;")
	}
	for i := 0; i < depth; i++ {
		sb.WriteString("}")
	}
	if _, err := Compile(sb.String(), CompileOptions{Mode: ModeScript}); err != nil {
		t.Fatalf("deep declareVar should compile cleanly, got %v", err)
	}

	// Exact JS var vs let/const/function redeclaration semantics.
	invalid := []string{
		`{ { var a = 1; } let a = 2; }`,
		`{ { var a = 1; } const a = 2; }`,
		`{ { var a = 1; } function a() {} }`,
		`{ let a = 1; { var a = 2; } }`,
		`{ const a = 1; { { var a = 2; } } }`,
		`for (let x of [1]) { var x = 2; }`,
		`function f() { { { var a = 1; } let a = 2; } }`,
	}
	for _, src := range invalid {
		if _, err := Compile(src, CompileOptions{Mode: ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q, got %v", src, err)
		}
	}

	valid := []string{
		`{ { var a = 1; } { let a = 2; } }`,
		`{ { var a = 1; } } { let a = 2; }`,
		`var a = 1; { let a = 2; }`,
		`for (var x of [1]) { let x = 2; }`,
		`function f() { { { var a = 1; } { let a = 2; } } }`,
		`{ { var a = 1; } { { var a = 2; } } { let a = 3; } }`,
	}
	for _, src := range valid {
		if _, err := Compile(src, CompileOptions{Mode: ModeScript}); err != nil {
			t.Fatalf("expected valid syntax for %q, got %v", src, err)
		}
	}
}

func TestSecurityPhase1_SEC38_TaggedTemplateOverflow(t *testing.T) {
	// 65536 substitutions (65537 segments, 65537 total args) -> must return ErrSyntax.
	src := "f`" + strings.Repeat("${0}", 65536) + "`;"
	if _, err := Compile(src, CompileOptions{Mode: ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for 65536 template substitutions, got %v", err)
	}
	// Boundary: 65535 substitutions -> totalArgs = 65536 > MaxUint16 -> ErrSyntax.
	srcBoundary := "f`" + strings.Repeat("${0}", 65535) + "`;"
	if _, err := Compile(srcBoundary, CompileOptions{Mode: ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("expected ErrSyntax for 65535 template substitutions (totalArgs=65536), got %v", err)
	}
}
