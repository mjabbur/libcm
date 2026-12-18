package compiler_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/internal/oracle"
)

func assertNoUnresolvedNames(t *testing.T, fn *compiler.FuncProto) {
	t.Helper()
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := compiler.Opcode(code[pc])
		switch op {
		case compiler.OpGetName, compiler.OpGetNameSoft, compiler.OpSetName, compiler.OpInitName:
			t.Fatalf("unresolved placeholder opcode %s in func %q at pc=%04x", op, fn.Name, pc)
		}
		sz := op.InstSize()
		if pc+sz > len(code) {
			t.Fatalf("truncated instruction %s in func %q at pc=%04x", op, fn.Name, pc)
		}
		pc += sz
	}
	for _, child := range fn.ChildFuncs {
		assertNoUnresolvedNames(t, child)
	}
}

func containsOpcode(fn *compiler.FuncProto, target compiler.Opcode) bool {
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := compiler.Opcode(code[pc])
		if op == target {
			return true
		}
		pc += op.InstSize()
	}
	for _, child := range fn.ChildFuncs {
		if containsOpcode(child, target) {
			return true
		}
	}
	return false
}

func TestCorpusCompilation(t *testing.T) {
	corpusDir := filepath.Join("..", "internal", "oracle", "testdata", "corpus")
	cases, err := oracle.LoadCorpus(corpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if len(cases) < 16 {
		t.Fatalf("expected at least 16 corpus cases, got %d", len(cases))
	}

	positiveCount := 0
	negativeCount := 0
	for _, tc := range cases {
		tc := tc
		t.Run(tc.ID, func(t *testing.T) {
			mode := compiler.ModeScript
			if tc.ID == "16_fail_closed_runtime_import_export" {
				mode = compiler.ModeModule
			}
			opts := compiler.CompileOptions{
				Mode:     mode,
				Filename: tc.ID,
			}
			unit, err := compiler.Compile(tc.Source, opts)
			if tc.Expect.Kind == oracle.ExpectValue || tc.Expect.ErrorKind == oracle.ErrorRuntime {
				positiveCount++
				if err != nil {
					t.Fatalf("expected clean compile for %s, got error: %v", tc.ID, err)
				}
				if unit == nil || unit.Main == nil || len(unit.Main.Code) == 0 {
					t.Fatalf("expected non-empty compiled bytecode for %s", tc.ID)
				}
				assertNoUnresolvedNames(t, unit.Main)

				// Determinism check: compiling twice yields identical disassembly.
				unit2, err := compiler.Compile(tc.Source, opts)
				if err != nil {
					t.Fatalf("second compile failed: %v", err)
				}
				d1 := compiler.Disassemble(unit)
				d2 := compiler.Disassemble(unit2)
				if d1 != d2 {
					t.Fatalf("non-deterministic disassembly for %s", tc.ID)
				}
				if d1 == "" {
					t.Fatalf("empty disassembly for %s", tc.ID)
				}
			} else {
				negativeCount++
				if err == nil {
					t.Fatalf("expected fail-closed error for %s, got nil", tc.ID)
				}
				if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
					t.Fatalf("expected ErrUnsupportedSyntax for %s, got: %v", tc.ID, err)
				}
			}
		})
	}
	if positiveCount == 0 || negativeCount == 0 {
		t.Fatalf("unexpected corpus split: positive=%d negative=%d", positiveCount, negativeCount)
	}
}

func TestFailClosedRejections(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"eval_call", `eval("1 + 1")`},
		{"eval_opt_call", `eval?.("1 + 1")`},
		{"new_function", `new Function("a", "return a")(1)`},
		{"function_call", `Function("return 1")()`},
		{"function_opt_call", `Function?.("return 1")()`},
		{"with_stmt", `with ({ a: 1 }) { a; }`},
		{"using_decl", `using res = getResource();`},
		{"await_using_decl", `async function f() { await using res = getResource(); }`},
		{"decorator", `@sealed const x = 1;`},
		{"ts_namespace", `namespace Foo { export const x = 1; }`},
		{"ts_enum", `enum Color { Red, Green }`},
		{"regex_pos_lookbehind", `const r = /(?<=foo)bar/;`},
		{"regex_neg_lookbehind", `const r = /(?<!foo)bar/;`},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err == nil {
				t.Fatalf("expected ErrUnsupportedSyntax for %q, got nil", tc.src)
			}
			if !errors.Is(err, libcm.ErrUnsupportedSyntax) {
				t.Fatalf("expected ErrUnsupportedSyntax for %q, got: %v", tc.src, err)
			}
		})
	}

	supportedRegExp := []struct {
		name string
		src  string
	}{
		{"regex_pos_lookahead", `const r = /foo(?=bar)/;`},
		{"regex_neg_lookahead", `const r = /foo(?!bar)/;`},
		{"regex_backref", `const r = /([a-z]+)\1/;`},
		{"regex_named_backref", `const r = /(?<w>[a-z]+)\k<w>/;`},
	}
	for _, tc := range supportedRegExp {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("expected clean compile for %q, got: %v", tc.src, err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}

func TestTypeScriptErasureEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "relational_vs_generic_call",
			src: `
				const a = 1, b = 2, c = 3, d = 4;
				const cmp: boolean = a < b && c > d;
				const fn = <T>(x: T): T => x;
				const res = fn<string>("ok");
				const nested = fn<Record<string, Array<number>>>({ a: [1, 2] });
				const deep = fn<Map<string, Set<Array<number>>>>(new Map<string, Set<Array<number>>>());
				({ cmp, res, nested, deep });
			`,
		},
		{
			name: "as_const_and_satisfies",
			src: `
				type Pair = readonly [string, number];
				const p = ["x", 42] as const satisfies Pair;
				const n = (p[1] as number) + 1;
				n;
			`,
		},
		{
			name: "interfaces_types_declare_import_export_type",
			src: `
				import type { Foo, Bar } from "./types";
				export type { Foo };
				export interface PublicCfg {
					readonly id: string;
					tags?: string[];
					[key: string]: unknown;
				}
				declare const HOST_ENV: string;
				type Maybe<T> = T extends null | undefined ? never : T;
				type FnType = <T>(x: T, ...rest: number[]) => Maybe<T>;
				const run: FnType = <T>(x: T): Maybe<T> => x as Maybe<T>;
				run<string>("hello")!;
			`,
		},
		{
			name: "generic_async_arrow_and_destructured_typed_params",
			src: `
				const f = async <T extends { id: number }>({ id }: T, label?: string): Promise<string> => {
					const v = await Promise.resolve(id);
					return (label ?? "item") + ":" + v;
				};
				f({ id: 7 });
			`,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}
			assertNoUnresolvedNames(t, unit.Main)
		})
	}
}

func TestClosuresMultiLevelUpvalues(t *testing.T) {
	src := `
		function outer(a) {
			let b = a + 1;
			function mid(c) {
				function inner(d) {
					return a + b + c + d;
				}
				return inner;
			}
			return mid;
		}
		outer(1)(2)(3);
	`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	assertNoUnresolvedNames(t, unit.Main)

	if len(unit.Main.ChildFuncs) != 1 {
		t.Fatalf("expected 1 child func (outer), got %d", len(unit.Main.ChildFuncs))
	}
	outerFn := unit.Main.ChildFuncs[0]
	if outerFn.Name != "outer" {
		t.Fatalf("expected outer, got %q", outerFn.Name)
	}
	if len(outerFn.ChildFuncs) != 1 {
		t.Fatalf("expected 1 child func in outer (mid), got %d", len(outerFn.ChildFuncs))
	}
	midFn := outerFn.ChildFuncs[0]
	if len(midFn.Upvalues) != 2 {
		t.Fatalf("expected mid to capture 2 upvalues (a, b), got %d: %+v", len(midFn.Upvalues), midFn.Upvalues)
	}
	for _, uv := range midFn.Upvalues {
		if !uv.IsLocal {
			t.Fatalf("expected mid upvalue %q to capture outer's local (IsLocal=true), got false", uv.Name)
		}
	}
	if len(midFn.ChildFuncs) != 1 {
		t.Fatalf("expected 1 child func in mid (inner), got %d", len(midFn.ChildFuncs))
	}
	innerFn := midFn.ChildFuncs[0]
	if len(innerFn.Upvalues) != 3 {
		t.Fatalf("expected inner to capture 3 upvalues (a, b, c), got %d: %+v", len(innerFn.Upvalues), innerFn.Upvalues)
	}
	uvByName := make(map[string]compiler.UpvalueDesc)
	for _, uv := range innerFn.Upvalues {
		uvByName[uv.Name] = uv
	}
	if uvByName["a"].IsLocal || uvByName["b"].IsLocal {
		t.Fatalf("expected inner upvalues a and b to forward from mid (IsLocal=false), got %+v", innerFn.Upvalues)
	}
	if !uvByName["c"].IsLocal {
		t.Fatalf("expected inner upvalue c to capture mid's local (IsLocal=true), got %+v", uvByName["c"])
	}

	// Verify outer marked its captured locals
	capturedCount := 0
	for _, c := range outerFn.CapturedLocals {
		if c {
			capturedCount++
		}
	}
	if capturedCount != 2 {
		t.Fatalf("expected outer to have 2 CapturedLocals, got %d (%v)", capturedCount, outerFn.CapturedLocals)
	}
}

func TestConstReassignmentAndBlockShadowing(t *testing.T) {
	t.Run("direct_const_reassign", func(t *testing.T) {
		unit, err := compiler.Compile(`const x = 1; x = 2;`, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("expected compile to succeed (const reassignment throws TypeError at runtime), got: %v", err)
		}
		dis := compiler.Disassemble(unit)
		if !strings.Contains(dis, "SET_CONST_LOCAL") {
			t.Fatalf("expected SET_CONST_LOCAL in disassembly, got:\n%s", dis)
		}
	})

	t.Run("closure_const_reassign", func(t *testing.T) {
		unit, err := compiler.Compile(`const x = 1; const f = () => { x = 2; };`, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("expected compile to succeed (closure const reassignment throws TypeError at runtime), got: %v", err)
		}
		dis := compiler.Disassemble(unit)
		if !strings.Contains(dis, "SET_CONST_UPVALUE") {
			t.Fatalf("expected SET_CONST_UPVALUE in disassembly, got:\n%s", dis)
		}
	})

	t.Run("let_block_shadowing", func(t *testing.T) {
		src := `
			const x = 1;
			{
				let x = 2;
				x = 3;
			}
			x;
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("expected block shadowing of const with let to succeed, got: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
	})

	t.Run("duplicate_let_same_scope", func(t *testing.T) {
		_, err := compiler.Compile(`let a = 1; let a = 2;`, compiler.CompileOptions{Mode: compiler.ModeScript})
		if !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for duplicate let in same scope, got: %v", err)
		}
	})
}

func TestControlFlowAndSyntaxErrors(t *testing.T) {
	syntaxErrCases := []struct {
		name string
		src  string
	}{
		{"break_outside_loop", `break;`},
		{"continue_outside_loop", `continue;`},
		{"return_outside_func_script", `return 1;`},
		{"const_missing_init", `const x;`},
		{"try_without_catch_or_finally", `try { 1; }`},
		{"unterminated_string", `const s = "abc`},
		{"invalid_lhs_assign", `(1 + 2) = 3;`},
	}
	for _, tc := range syntaxErrCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("expected ErrSyntax for %s, got: %v", tc.name, err)
			}
		})
	}
}

func TestAsyncFunctionModeAndGenerators(t *testing.T) {
	t.Run("async_codemode_top_level_await_and_return", func(t *testing.T) {
		src := `
			const data = await tools.read("README.md");
			return { len: data.length };
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
		if err != nil {
			t.Fatalf("compile ModeAsyncFunction failed: %v", err)
		}
		if !unit.Main.IsAsync {
			t.Fatalf("expected Main.IsAsync == true in ModeAsyncFunction")
		}
		if !containsOpcode(unit.Main, compiler.OpAwait) {
			t.Fatalf("expected OpAwait in compiled bytecode")
		}
		assertNoUnresolvedNames(t, unit.Main)
	})

	t.Run("generator_yield_and_yield_star", func(t *testing.T) {
		src := `
			function* sub() { yield 2; yield 3; }
			function* main() { yield 1; yield* sub(); return 4; }
			main();
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile generator failed: %v", err)
		}
		if !containsOpcode(unit.Main, compiler.OpYield) || !containsOpcode(unit.Main, compiler.OpYieldStar) {
			t.Fatalf("expected OpYield and OpYieldStar in generator bytecode")
		}
		assertNoUnresolvedNames(t, unit.Main)
	})

	t.Run("switch_do_while_for_in_spread_call", func(t *testing.T) {
		src := `
			function run(obj, ...args) {
				let acc = 0;
				for (const k in obj) {
					switch (k) {
						case "a": acc += 1; break;
						default: acc += 2;
					}
				}
				do {
					acc--;
				} while (acc > 0);
				return Math.max(...args, acc);
			}
			run({ a: 1, b: 2 }, 10, 20);
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		if !containsOpcode(unit.Main, compiler.OpForInInit) || !containsOpcode(unit.Main, compiler.OpCallSpread) {
			t.Fatalf("expected OpForInInit and OpCallSpread")
		}
		assertNoUnresolvedNames(t, unit.Main)
	})
}

func TestGoldenDisassembly(t *testing.T) {
	src := `const add = (a: number, b: number): number => a + b; add(2, 3);`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	got := compiler.Disassemble(unit)
	want := strings.TrimLeft(`
func 0 <script> (params=0, locals=2, upvalues=0)
  code:
    0000: PUSH_UNDEF        
    0001: INIT_LOCAL         0
    0004: NEW_CLOSURE        func#0 (<arrow>)
    0007: INIT_LOCAL         1
    000a: GET_LOCAL          1
    000d: PUSH_INT32         2
    0012: PUSH_INT32         3
    0017: CALL               2
    001a: SET_LOCAL          0
    001d: POP               
    001e: GET_LOCAL          0
    0021: RETURN            

func 0.0 <arrow> (params=2, locals=2, upvalues=0) [arrow]
  code:
    0000: GET_LOCAL          0
    0003: GET_LOCAL          1
    0006: ADD               
    0007: RETURN            
`, "\n")
	if got != want {
		t.Fatalf("golden disassembly mismatch:\n--- GOT ---\n%s--- WANT ---\n%s", got, want)
	}
}

func opcodesOf(fn *compiler.FuncProto) []compiler.Opcode {
	var ops []compiler.Opcode
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := compiler.Opcode(code[pc])
		ops = append(ops, op)
		pc += op.InstSize()
	}
	return ops
}

func hasOpcodeSubseq(ops []compiler.Opcode, seq ...compiler.Opcode) bool {
	if len(seq) == 0 {
		return true
	}
	for i := 0; i <= len(ops)-len(seq); i++ {
		match := true
		for j := range seq {
			if ops[i+j] != seq[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestControlFlowUnwinding(t *testing.T) {
	t.Run("continue_in_switch_inside_for_of", func(t *testing.T) {
		src := `
			function f(xs) {
				for (const x of xs) {
					switch (x) {
						case 1: continue;
					}
				}
			}
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main.ChildFuncs[0])
		// `continue` inside switch must pop switch discriminant before OpJump.
		if !hasOpcodeSubseq(ops, compiler.OpPop, compiler.OpJump) {
			t.Fatalf("expected OpPop before OpJump for continue inside switch, got ops=%v\n%s", ops, compiler.Disassemble(unit))
		}
	})

	t.Run("labeled_break_outer_from_nested_for_of", func(t *testing.T) {
		src := `
			function f(xs, ys) {
				outer: for (const x of xs) {
					for (const y of ys) {
						break outer;
					}
				}
			}
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main.ChildFuncs[0])
		// `break outer` must unwind inner for..of try/finally via OpUnwindJump before OpJump.
		if !hasOpcodeSubseq(ops, compiler.OpUnwindJump, compiler.OpJump) {
			t.Fatalf("expected OpUnwindJump before OpJump for labeled break outer, got ops=%v\n%s", ops, compiler.Disassemble(unit))
		}
	})

	t.Run("break_inside_try_catch", func(t *testing.T) {
		src := `
			function f(xs) {
				for (const x of xs) {
					try {
						break;
					} catch (e) {}
				}
			}
		`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main.ChildFuncs[0])
		if !hasOpcodeSubseq(ops, compiler.OpPopTry, compiler.OpJump) {
			t.Fatalf("expected OpPopTry before OpJump for break inside try/catch, got ops=%v\n%s", ops, compiler.Disassemble(unit))
		}
	})
}

func TestMethodCallReceiverPreservation(t *testing.T) {
	t.Run("spread_method_call", func(t *testing.T) {
		src := `arr.push(...items);`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main)
		if !hasOpcodeSubseq(ops, compiler.OpDup, compiler.OpGetProp, compiler.OpSwap, compiler.OpNewArray) {
			t.Fatalf("expected DUP, GET_PROP, SWAP, NEW_ARRAY for arr.push(...items), got:\n%s", compiler.Disassemble(unit))
		}
		dis := compiler.Disassemble(unit)
		if !strings.Contains(dis, "CALL_SPREAD") {
			t.Fatalf("expected CALL_SPREAD in disassembly:\n%s", dis)
		}
		// Only the initial $result = undefined uses PUSH_UNDEF; call must not emit PUSH_UNDEF.
		if strings.Count(dis, "PUSH_UNDEF") != 1 {
			t.Fatalf("expected exactly 1 PUSH_UNDEF ($result init), got:\n%s", dis)
		}
	})

	t.Run("optional_method_call_a_opt_b", func(t *testing.T) {
		src := `a?.b(1);`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main)
		if !hasOpcodeSubseq(ops, compiler.OpDup, compiler.OpJumpIfNullish, compiler.OpPushInt32, compiler.OpCallMethod) {
			t.Fatalf("expected DUP, JUMP_IF_NULLISH, PUSH_INT32, CALL_METHOD for a?.b(1), got:\n%s", compiler.Disassemble(unit))
		}
	})

	t.Run("optional_method_call_a_b_opt", func(t *testing.T) {
		src := `a.b?.(1);`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		ops := opcodesOf(unit.Main)
		if !hasOpcodeSubseq(ops, compiler.OpDup, compiler.OpGetProp, compiler.OpDup, compiler.OpJumpIfNotNullish) {
			t.Fatalf("expected DUP, GET_PROP, DUP, JUMP_IF_NOT_NULLISH for a.b?.(1), got:\n%s", compiler.Disassemble(unit))
		}
		dis := compiler.Disassemble(unit)
		if !strings.Contains(dis, "CALL_SPREAD") {
			t.Fatalf("expected CALL_SPREAD preserving receiver for a.b?.(1):\n%s", dis)
		}
		// Only $result init and short-circuit nullish fallback emit PUSH_UNDEF.
		if strings.Count(dis, "PUSH_UNDEF") != 2 {
			t.Fatalf("expected 2 PUSH_UNDEF ($result + opt fallback), got:\n%s", dis)
		}
	})

	t.Run("elem_spread_method_call", func(t *testing.T) {
		src := `obj[k](...items);`
		unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
		dis := compiler.Disassemble(unit)
		if !strings.Contains(dis, "CALL_SPREAD") || strings.Count(dis, "PUSH_UNDEF") != 1 {
			t.Fatalf("expected CALL_SPREAD without extra PUSH_UNDEF for obj[k](...items):\n%s", dis)
		}
	})

	t.Run("optional_chain_invalid_lhs_and_delete", func(t *testing.T) {
		if _, err := compiler.Compile(`a?.b = 1;`, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for a?.b = 1, got: %v", err)
		}
		if _, err := compiler.Compile(`a?.b++;`, compiler.CompileOptions{Mode: compiler.ModeScript}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("expected ErrSyntax for a?.b++, got: %v", err)
		}
		unit, err := compiler.Compile(`delete a?.b;`, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("delete a?.b compile failed: %v", err)
		}
		assertNoUnresolvedNames(t, unit.Main)
	})
}

func TestFunctionDeclarationHoisting(t *testing.T) {
	src := `
		main();
		function main() {
			return 42;
		}
	`
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	assertNoUnresolvedNames(t, unit.Main)
	dis := compiler.Disassemble(unit)
	initPos := strings.Index(dis, "NEW_CLOSURE")
	callPos := strings.Index(dis, "CALL ")
	if initPos < 0 || callPos < 0 || initPos > callPos {
		t.Fatalf("expected NEW_CLOSURE before CALL in hoisted function script:\n%s", dis)
	}
	ops := opcodesOf(unit.Main)
	if !hasOpcodeSubseq(ops, compiler.OpNewClosure, compiler.OpDeclareGlobal, compiler.OpGetGlobal, compiler.OpCall) {
		t.Fatalf("expected hoisted NEW_CLOSURE + DECLARE_GLOBAL before GET_GLOBAL + CALL in ModeScript, got ops=%v\n%s", ops, dis)
	}

	asyncUnit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("async compile failed: %v", err)
	}
	assertNoUnresolvedNames(t, asyncUnit.Main)
	asyncOps := opcodesOf(asyncUnit.Main)
	if !hasOpcodeSubseq(asyncOps, compiler.OpNewClosure, compiler.OpInitLocal, compiler.OpGetLocal, compiler.OpCall) {
		t.Fatalf("expected hoisted NEW_CLOSURE + INIT_LOCAL before GET_LOCAL + CALL in ModeAsyncFunction, got ops=%v", asyncOps)
	}
}

func TestUpdateExprNumericCoercion(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"ident_postfix", `let x = "5"; x++;`},
		{"ident_prefix", `let x = "5"; ++x;`},
		{"prop_postfix", `const o = { x: "5" }; o.x++;`},
		{"elem_postfix", `const a = ["5"]; a[0]++;`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}
			assertNoUnresolvedNames(t, unit.Main)
			ops := opcodesOf(unit.Main)
			if !hasOpcodeSubseq(ops, compiler.OpToNumeric) {
				t.Fatalf("expected OpToNumeric coercion in %s, got ops=%v", tc.name, ops)
			}
		})
	}
}

func TestLexerUnicodeIdentifierEscapes(t *testing.T) {
	t.Run("valid_tokens", func(t *testing.T) {
		lex := compiler.NewLexer(`\u0061 b\u0063 \u{10400} \u{000064} \u2118 a\u200C\u200D #\u0069f c\u0061se if`)
		want := []struct {
			kind    compiler.TokenKind
			lit     string
			escaped bool
		}{
			{compiler.TokIdent, "a", true},
			{compiler.TokIdent, "bc", true},
			{compiler.TokIdent, "\U00010400", true},
			{compiler.TokIdent, "d", true},
			{compiler.TokIdent, "\u2118", true},
			{compiler.TokIdent, "a\u200C\u200D", true},
			{compiler.TokPrivateIdent, "#if", true},
			{compiler.TokIdent, "case", true},
			{compiler.TokIf, "if", false},
		}
		for i, w := range want {
			tok, err := lex.Next()
			if err != nil {
				t.Fatalf("token %d: unexpected error: %v", i, err)
			}
			if tok.Kind != w.kind || tok.Lit != w.lit || tok.Escaped != w.escaped {
				t.Fatalf("token %d: got (%v, %q, escaped=%v), want (%v, %q, escaped=%v)",
					i, tok.Kind, tok.Lit, tok.Escaped, w.kind, w.lit, w.escaped)
			}
		}
	})

	t.Run("invalid_escapes", func(t *testing.T) {
		cases := []string{
			`\u0030`,
			`\u0020`,
			`\u2E2F`,
			`a\u0020`,
			`a\u2E2F`,
			`\u123`,
			`\u{}`,
			`\u{110000}`,
			`\u{123`,
			`\x41`,
			`#\u0030`,
			`#\u{110000}`,
			`123\u0061`,
		}
		for _, src := range cases {
			lex := compiler.NewLexer(src)
			if _, err := lex.Next(); !errors.Is(err, libcm.ErrSyntax) {
				t.Fatalf("input %q: expected ErrSyntax, got %v", src, err)
			}
		}
	})
}

func TestCompilerUnicodeIdentifierEscapes(t *testing.T) {
	t.Run("valid_identifiers_and_property_names", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
			mode compiler.CompileMode
		}{
			{"escaped_vars", `var \u0061 = 1; var \u{62} = \u0061; var $\u{30} = 2;`, compiler.ModeScript},
			{"member_prop", `const obj = { case: 42 }; obj.c\u0061se;`, compiler.ModeScript},
			{"obj_literal_prop_and_method", `const o = { c\u0061se: 1, \u0069f() { return 2; } };`, compiler.ModeScript},
			{"destructuring_prop", `const { c\u0061se: x } = { case: 42 };`, compiler.ModeScript},
			{"class_method_and_private", `class C { c\u0061se() { return this.#\u0069f; } #\u0069f = 7; }`, compiler.ModeScript},
			{"module_import_export_names", `import { \u0069f as x } from "./a.js"; export { x as c\u0061se };`, compiler.ModeModule},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				unit, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode})
				if err != nil {
					t.Fatalf("compile failed: %v", err)
				}
				assertNoUnresolvedNames(t, unit.Main)
			})
		}
	})

	t.Run("rejected_escaped_keywords", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
			mode compiler.CompileMode
		}{
			{"escaped_if_stmt", `\u0069f (true) {}`, compiler.ModeScript},
			{"escaped_var_binding", `var \u0069f = 1;`, compiler.ModeScript},
			{"escaped_false_ref", `f\u0061lse = 0;`, compiler.ModeScript},
			{"escaped_shorthand_obj", `const o = { i\u0066 };`, compiler.ModeScript},
			{"escaped_arrow_dstr", `const f = ({ i\u0066 }) => {};`, compiler.ModeScript},
			{"escaped_label", `\u0069f: for (;;) break;`, compiler.ModeScript},
			{"escaped_async_decl", `\u0061sync function f() {}`, compiler.ModeScript},
			{"escaped_for_of", `for (const x \u006ff [1]) {}`, compiler.ModeScript},
			{"escaped_export_from", `export {} \u0066rom "./a.js";`, compiler.ModeScript},
			{"escaped_export_local", `export { \u0069f };`, compiler.ModeScript},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				if _, err := compiler.Compile(tc.src, compiler.CompileOptions{Mode: tc.mode}); !errors.Is(err, libcm.ErrSyntax) {
					t.Fatalf("expected ErrSyntax for %q, got %v", tc.src, err)
				}
			})
		}
	})
}
