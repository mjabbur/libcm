package compiler

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func hasOpcode(fn *FuncProto, target Opcode) bool {
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := Opcode(code[pc])
		if op == target {
			return true
		}
		sz := op.InstSize()
		if sz <= 0 || pc+sz > len(code) {
			break
		}
		pc += sz
	}
	return false
}

func countOpcode(fn *FuncProto, target Opcode) int {
	n := 0
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := Opcode(code[pc])
		if op == target {
			n++
		}
		sz := op.InstSize()
		if sz <= 0 || pc+sz > len(code) {
			break
		}
		pc += sz
	}
	return n
}

func TestOnda3_ImportDeferStaticSyntax(t *testing.T) {
	unit, err := Compile(`import defer * as ns from "./dep.js"; export { ns };`, CompileOptions{Mode: ModeModule})
	if err != nil {
		t.Fatalf("Compile valid import defer failed: %v", err)
	}
	if unit.Module == nil || len(unit.Module.Imports) != 1 {
		t.Fatalf("expected 1 import entry, got %#v", unit.Module)
	}
	imp := unit.Module.Imports[0]
	if imp.Kind != ImportNamespace || !imp.IsDeferred || imp.LocalName != "ns" || imp.Specifier != "./dep.js" {
		t.Fatalf("unexpected ImportEntry: %#v", imp)
	}
	if len(unit.Module.Requests) != 1 || !unit.Module.Requests[0].IsDeferred || unit.Module.Requests[0].Specifier != "./dep.js" {
		t.Fatalf("unexpected ModuleRequests: %#v", unit.Module.Requests)
	}

	// `defer` as a normal default import identifier must still work.
	for _, src := range []string{
		`import defer from "./dep.js"; defer;`,
		`import defer, * as ns from "./dep.js"; defer; ns;`,
		`import defer, { a } from "./dep.js"; defer; a;`,
	} {
		u, err := Compile(src, CompileOptions{Mode: ModeModule})
		if err != nil {
			t.Fatalf("Compile default-named-defer %q failed: %v", src, err)
		}
		if u.Module == nil || len(u.Module.Imports) == 0 {
			t.Fatalf("expected imports for %q", src)
		}
		if u.Module.Imports[0].Kind != ImportNamed || u.Module.Imports[0].LocalName != "defer" || u.Module.Imports[0].IsDeferred {
			t.Fatalf("expected non-deferred default import named 'defer' for %q, got %#v", src, u.Module.Imports[0])
		}
	}

	// Invalid static forms must return ErrSyntax.
	invalid := []struct {
		src  string
		mode CompileMode
	}{
		{`import defer x from "./dep.js";`, ModeModule},
		{`import defer { a } from "./dep.js";`, ModeModule},
		{`import defer as ns from "./dep.js";`, ModeModule},
		{`import defer x, * as ns from "./dep.js";`, ModeModule},
		{`import x, defer * as ns from "./dep.js";`, ModeModule},
		{`export defer * as ns from "./dep.js";`, ModeModule},
		{`import defer * as ns from "./dep.js";`, ModeScript},
	}
	for _, tc := range invalid {
		if _, err := Compile(tc.src, CompileOptions{Mode: tc.mode}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q (mode=%v), got %v", tc.src, tc.mode, err)
		}
	}
}

func TestOnda3_ImportDeferDynamicSyntax(t *testing.T) {
	for _, mode := range []CompileMode{ModeScript, ModeModule} {
		unit, err := Compile(`import.defer("./dep.js");`, CompileOptions{Mode: mode})
		if err != nil {
			t.Fatalf("Compile import.defer in mode %v failed: %v", mode, err)
		}
		if !hasOpcode(unit.Main, OpImportDefer) {
			t.Fatalf("expected OpImportDefer in mode %v, disasm:\n%s", mode, Disassemble(unit))
		}
	}

	unitOpts, err := Compile(`import.defer("./dep.js", { with: {} });`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile import.defer with options failed: %v", err)
	}
	if !hasOpcode(unitOpts.Main, OpImportDefer) {
		t.Fatalf("expected OpImportDefer with options")
	}

	invalid := []string{
		`new import.defer("./dep.js");`,
		`new import.defer("./dep.js").x;`,
		`import.defer(...["./dep.js"]);`,
		`import.defer();`,
		`const f = import.defer;`,
		`import.other("./dep.js");`,
		`import.\u0064efer("./dep.js");`,
	}
	for _, src := range invalid {
		if _, err := Compile(src, CompileOptions{Mode: ModeModule}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for %q, got %v", src, err)
		}
	}
}

func TestOnda3_ForLetInitialReboxAndAsyncGenReturn(t *testing.T) {
	uFor, err := Compile(`for (let x = 0, _ = () => x; x < 1; x++) { () => x; }`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile for-let failed: %v", err)
	}
	if got := countOpcode(uFor.Main, OpReboxLocal); got != 2 {
		t.Fatalf("expected 2 OpReboxLocal (initial + per-iteration) in for-let, got %d:\n%s", got, Disassemble(uFor))
	}

	uImplicit, err := Compile(`async function* g() { return; }`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile async-gen implicit return failed: %v", err)
	}
	if hasOpcode(uImplicit.Main.ChildFuncs[0], OpAwait) {
		t.Fatalf("return; in async generator must not emit OpAwait")
	}

	uExplicit, err := Compile(`async function* g() { return undefined; }`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile async-gen explicit return failed: %v", err)
	}
	if !hasOpcode(uExplicit.Main.ChildFuncs[0], OpAwait) {
		t.Fatalf("return undefined; in async generator must emit OpAwait")
	}
}

func TestOnda3_CallPropEvalOrderAndGlobalLex(t *testing.T) {
	uCall, err := Compile(`o.bar.gar(foo());`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile member call failed: %v", err)
	}
	dis := Disassemble(uCall)
	if strings.Contains(dis, "CALL_METHOD") {
		t.Fatalf("member call with non-pure arg must evaluate GetProp before args (OpCallWithThis), got:\n%s", dis)
	}
	if !hasOpcode(uCall.Main, OpCallWithThis) {
		t.Fatalf("expected OpCallWithThis, got:\n%s", dis)
	}

	uPure, err := Compile(`const a = []; a.push(() => 1);`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile pure arrow method call failed: %v", err)
	}
	if !hasOpcode(uPure.Main, OpCallMethod) {
		t.Fatalf("expected pure arrow method call to keep OpCallMethod, got:\n%s", Disassemble(uPure))
	}

	uLex, err := Compile(`let undefined;`, CompileOptions{Mode: ModeScript})
	if err != nil {
		t.Fatalf("Compile script top-level let undefined failed: %v", err)
	}
	if len(uLex.Main.GlobalLex) != 1 || uLex.Main.GlobalLex[0] != "undefined" {
		t.Fatalf("expected GlobalLex=['undefined'], got %#v", uLex.Main.GlobalLex)
	}
}
