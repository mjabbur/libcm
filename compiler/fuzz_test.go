package compiler_test

import (
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func FuzzCompile(f *testing.F) {
	seeds := []struct {
		src  string
		mode uint8
	}{
		// Destructuring (array, object, nested, defaults, rest)
		{`const { a: [b = 1, ...c], d = { e: 2 } } = { a: [10, 20, 30] }; let [x, , y = b] = c;`, 0},
		// Classes, inheritance, private fields, getters/setters, static blocks
		{`class Base { #x = 1; static { this.v = 2; } get x() { return this.#x; } }
class Sub extends Base { constructor(v) { super(); this.y = v; } m(a = 1, ...r) { return super.x + a + r.length; } }`, 0},
		// Async/await and top-level await
		{`async function f(p) { try { return await p; } catch (e) { return e; } finally { await 0; } }`, 0},
		{`const res = await Promise.resolve(42); return res + 1;`, 1},
		// Generators and async generators
		{`function* g(n) { for (let i = 0; i < n; i++) { yield i; yield* [i, i + 1]; } }
async function* ag(xs) { for await (const x of xs) { yield await x; } }`, 0},
		// Tagged templates and nested template expressions
		{"function tag(s, ...v) { return s.raw.join('') + v.join(','); }\ntag`a\\n${`b${1+2}`}c\\u{1F600}`;", 0},
		// Optional chaining & nullish coalescing
		{`const v = a?.b?.[0]?.(1, 2) ?? (c?.d || 3);`, 0},
		// Deeply nested parens/brackets/braces (depth limit & stack safety)
		{`((((((((((((((((((((1))))))))))))))))))))`, 0},
		{`[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[1]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]`, 0},
		{`{{{{{{{{{{{{{{{{{{{{let x = 1;}}}}}}}}}}}}}}}}}}}}`, 0},
		// RegExp literals, division ambiguity, character classes, flags
		{`const r = /a\/b[c/d](?:e|f)+(?<g>\d{1,3})/gimsu; const d = (10 / 2) / 5;`, 0},
		{`function f() { return /foo\/bar/y.test("foo/bar"); }`, 0},
		// TypeScript types, generics, interfaces, enums, satisfies, as, decorators, access modifiers
		{`interface Box<T extends Record<string, unknown>> { readonly val?: T; }
type Pair<A, B = number> = [A, B] | { a: A; b: B };
enum Color { Red = 1, Green = "G" }
const enum Flags { A = 1 << 0, B = 1 << 1 }
function dec(t: any, k?: any) { return t; }
@dec
class Svc<T> implements Box<Record<string, T>> {
  public readonly val?: Record<string, T>;
  private count: number = 0;
  constructor(private readonly name: string) {}
  get<K extends keyof T>(k: K): T[K] { return (this.val as any)[k] satisfies any; }
}
const fn = <T,>(x: T): T => x!;`, 0},
		// ESM imports, exports, re-exports, import.meta, defer
		{`import def, { a as b, c } from "./mod.js";
import * as ns from "./ns.js";
import defer * as lazy from "./lazy.js";
export const x = def ?? b;
export default function main() { return [c, ns, lazy, import.meta.url]; }
export { a } from "./other.js";`, 2},
		// Labeled statements, switch, for-of/for-in, try/catch/finally, arrow edges
		{`outer: for (let i = 0; i < 3; i++) {
  switch (i) {
    case 0: continue outer;
    default: break outer;
  }
}`, 0},
		// Unicode escapes, surrogate pairs, BigInt-like/numeric separators, weird whitespace
		{"const \\u0061 = 1_000_000.5e-2; const s = \"\\uD800\\uDC00\\x00\";", 0},
		// Malformed UTF-8 and truncated tokens
		{"\xff\xfe\xfd const x = 'unterminated", 0},
		{"/* unterminated comment \x80\x81", 1},
		{"export { \xc0\xaf } from", 2},
		{"", 0},
	}

	for _, s := range seeds {
		f.Add([]byte(s.src), s.mode)
	}

	f.Fuzz(func(t *testing.T, data []byte, modeSel uint8) {
		// Cap input length above MaxSourceBytes so both accepted and rejected
		// source-size paths are exercised without multi-MB allocations.
		if len(data) > 32*1024 {
			data = data[:32*1024]
		}

		var mode compiler.CompileMode
		switch modeSel % 3 {
		case 0:
			mode = compiler.ModeScript
		case 1:
			mode = compiler.ModeAsyncFunction
		default:
			mode = compiler.ModeModule
		}

		unit, err := compiler.Compile(string(data), compiler.CompileOptions{
			Mode:           mode,
			Filename:       "fuzz.ts",
			MaxSourceBytes: 16 * 1024,
		})
		if err == nil && unit != nil {
			// Exercise disassembler on every successfully compiled unit as well.
			_ = compiler.Disassemble(unit)
		}
	})
}
