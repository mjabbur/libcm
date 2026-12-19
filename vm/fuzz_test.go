package vm_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

var (
	fuzzEvalBaseOnce sync.Once
	fuzzEvalBaseImg  *vm.BaseImage
	fuzzEvalBaseErr  error
)

func getFuzzEvalBaseImage() (*vm.BaseImage, error) {
	fuzzEvalBaseOnce.Do(func() {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 512 * 1024
		cfg.FuelLimit = 5000
		fuzzEvalBaseImg, fuzzEvalBaseErr = vm.BuildBaseImage(cfg)
	})
	return fuzzEvalBaseImg, fuzzEvalBaseErr
}

func FuzzEvalBounded(f *testing.F) {
	seeds := []struct {
		src  string
		mode uint8
	}{
		// Promises and microtask chains
		{`let out = 0;
Promise.resolve(1)
  .then(x => x + 2)
  .catch(() => 0)
  .finally(() => { out += 10; })
  .then(x => { out += x; });
Promise.all([Promise.resolve(1), Promise.resolve(2)]);
Promise.allSettled([Promise.resolve(1), Promise.reject(new Error("e"))]);
Promise.race([Promise.resolve("a"), new Promise(r => r("b"))]);
Promise.any([Promise.reject(1), Promise.resolve(2)]);
out;`, 0},
		// Async/await with try/catch/finally
		{`async function run(v) {
  try {
    const a = await Promise.resolve(v);
    if (a > 0) throw new Error("boom");
    return a;
  } catch (e) {
    return await Promise.resolve(e.message);
  } finally {
    await Promise.resolve(0);
  }
}
return await run(1);`, 1},
		// Generators and async generators
		{`function* gen(n) {
  try {
    for (let i = 0; i < n; i++) {
      yield i;
      yield* [i + 10];
    }
  } finally {
    // cleanup
  }
}
const g = gen(3);
[g.next().value, g.next().value, g.return(99).value];`, 0},
		{`async function* agen() {
  yield await Promise.resolve(1);
  yield await Promise.resolve(2);
}
let s = 0;
for await (const x of agen()) s += x;
return s;`, 1},
		// Proxy & Reflect
		{`const target = { a: 1, b: 2 };
const p = new Proxy(target, {
  get(t, k, r) { return Reflect.get(t, k, r); },
  set(t, k, v, r) { return Reflect.set(t, k, v, r); },
  has(t, k) { return Reflect.has(t, k); },
  ownKeys(t) { return Reflect.ownKeys(t); },
  deleteProperty(t, k) { return Reflect.deleteProperty(t, k); },
});
p.c = p.a + p.b;
"c" in p && Object.keys(p).length;`, 0},
		// TypedArray, ArrayBuffer, DataView
		{`const buf = new ArrayBuffer(32);
const u8 = new Uint8Array(buf);
for (let i = 0; i < u8.length; i++) u8[i] = i * 3;
const i32 = new Int32Array(buf, 4, 4);
const dv = new DataView(buf);
dv.setFloat64(8, 3.14159, true);
u8.subarray(2, 10).sort();
i32[0] + dv.getFloat64(8, true);`, 0},
		// RegExp matching, replace, split, sticky/global
		{`const r = /(\w+)-(\d+)/g;
const s = "foo-1 bar-22 baz-333";
const parts = s.replace(r, (m, a, b) => a.toUpperCase() + ":" + b);
const m = [...s.matchAll(r)].map(x => x[1]);
const y = /ab/y; y.lastIndex = 1; y.exec("xab");
parts.split(" ").concat(m).join(",");`, 0},
		// Map, Set, WeakMap, WeakSet, WeakRef
		{`const m = new Map([["a", 1], ["b", 2]]);
for (const [k, v] of m) {
  if (k === "a") m.set("c", v + 2);
}
const s = new Set([1, 2, 3, 2]);
s.delete(2);
const o = { k: 1 };
const wm = new WeakMap(); wm.set(o, [1, 2, 3]);
const wr = new WeakRef(o);
m.size + s.size + (wr.deref()?.k ?? 0);`, 0},
		// JSON parse & stringify with reviver, replacer, toJSON
		{`const obj = { a: 1, b: [true, null, "x"], toJSON() { return { wrapped: this.a }; } };
const raw = JSON.stringify({ x: obj, y: [1, 2, 3] }, (k, v) => k === "y" ? v.reverse() : v, 2);
JSON.parse(raw, (k, v) => typeof v === "number" ? v * 2 : v);`, 0},
		// Array.sort, splice, from, flatMap with mutation during callbacks
		{`const a = [5, 1, 4, 2, 3];
a.sort((x, y) => { if (a.length < 8) a.push(0); return x - y; });
a.splice(1, 2, 9, 8);
const b = Array.from({ length: 4 }, (_, i) => [i, i * 2]).flatMap(x => x);
a.length + b.length;`, 0},
		// Object.defineProperty, getters/setters, prototype chain, freeze
		{`const base = Object.create(null);
base.inherited = 10;
const o = Object.create(base);
let backing = 1;
Object.defineProperty(o, "x", {
  get() { return backing; },
  set(v) { backing = v * 2; },
  enumerable: true,
  configurable: true,
});
o.x = 7;
Object.freeze(o);
o.x + o.inherited;`, 0},
		// for-in with property deletion and addition
		{`const proto = { p1: 1, p2: 2 };
const obj = Object.create(proto);
obj.a = 1; obj.b = 2; obj.c = 3;
const keys = [];
for (const k in obj) {
  keys.push(k);
  if (k === "a") { delete obj.b; obj.d = 4; }
}
keys.join(",");`, 0},
		// Symbols, well-known symbols, eval/Function rejection paths
		{`const sym = Symbol("local");
const gsym = Symbol.for("global.key");
const iterable = {
  [sym]: 1,
  [Symbol.toPrimitive](hint) { return hint === "number" ? 42 : "str"; },
  *[Symbol.iterator]() { yield 10; yield 20; },
};
[...iterable, +iterable, Symbol.keyFor(gsym)];`, 0},
		// Error hierarchy, try/catch/finally, nested throws
		{`function f() {
  try {
    try {
      throw new TypeError("inner");
    } catch (e) {
      throw new RangeError(e.message + ":outer");
    } finally {
      const a = new AggregateError([new Error("1")], "agg");
      a.errors.length;
    }
  } catch (e2) {
    return e2.name + ":" + e2.message;
  }
}
f();`, 0},
		// Tight allocation / fuel exhaustion / GCZeal stress
		{`let arr = [];
for (let i = 0; i < 200; i++) {
  arr.push({ i, s: "item-" + i, nested: [i, i + 1] });
  if (arr.length > 20) arr = arr.slice(10);
}
arr.length;`, 0},
		// Module mode seed
		{`export const x = [1, 2, 3].map(n => n * 2); export default x.reduce((a, b) => a + b, 0);`, 2},
	}

	for _, s := range seeds {
		f.Add([]byte(s.src), s.mode)
	}

	f.Fuzz(func(t *testing.T, src []byte, modeSel uint8) {
		if len(src) > 16*1024 {
			src = src[:16*1024]
		}

		img, err := getFuzzEvalBaseImage()
		if err != nil {
			t.Fatalf("BuildBaseImage: %v", err)
		}

		cfg := libcm.DefaultConfig()
		targetMem := uint32(512 * 1024)
		if minMem := (img.ArenaBytes() + 32*1024 + 7) &^ 7; minMem > targetMem {
			targetMem = minMem
		}
		cfg.MemoryLimitBytes = targetMem
		cfg.FuelLimit = 5000
		cfg.DisablePanicRecovery = true

		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		v.SetGCZeal(7)

		opts := compiler.CompileOptions{
			Filename:       "fuzz_eval.js",
			MaxSourceBytes: 16 * 1024,
		}

		switch modeSel % 3 {
		case 0:
			opts.Mode = compiler.ModeScript
			_, err = v.Eval(string(src), opts)
		case 1:
			opts.Mode = compiler.ModeAsyncFunction
			_, _, err = v.RunAsync(string(src), opts)
		default:
			opts.Mode = compiler.ModeModule
			_, err = v.Eval(string(src), opts)
		}
		if errors.Is(err, libcm.ErrInternalPanic) {
			t.Fatalf("FuzzEvalBounded caught masked internal panic: %v", err)
		}
	})
}
