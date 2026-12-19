package vm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func evalWave3B(t *testing.T, v *VM, src string) string {
	t.Helper()
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	if v.nestingDepth != 0 {
		t.Fatalf("nestingDepth leaked: got %d, want 0", v.nestingDepth)
	}
	return v.ToString(val)
}

func TestWave3B_ArrayCallbacks_MidLoopGC_Zeal1And7(t *testing.T) {
	const src = `(() => {
		const ctx = { tag: "CTX", mul: 3 };
		const arr = [];
		for (let i = 0; i < 40; i++) {
			arr.push({ id: i, name: "item_" + i, ok: (i % 2) === 0 });
		}
		// Force heap churn inside callbacks so moving GC relocates thisVal, res, cb, cbThis, el, acc, and closure consts/uvs.
		const churn = (n) => {
			let s = "";
			for (let k = 0; k < 6; k++) {
				s += "x" + (n + k);
			}
			return s.length;
		};
		let capturedBias = 7;
		const filtered = arr.filter(function(el, idx, self) {
			const c = churn(idx);
			return el.ok && this.tag === "CTX" && self.length === 40 && c > 0;
		}, ctx);
		const mapped = filtered.map((el, idx) => {
			const c = churn(idx + el.id);
			capturedBias += 1;
			return { k: el.name + ":" + ctx.tag, v: el.id * ctx.mul + (c > 0 ? 1 : 0) };
		});
		const total = mapped.reduce((acc, item, idx, self) => {
			churn(idx);
			return { sum: acc.sum + item.v + item.k.length, cnt: acc.cnt + 1, len: self.length };
		}, { sum: 0, cnt: 0, len: 0 });
		const rightConcat = mapped.slice(0, 5).reduceRight((acc, item) => acc + "|" + item.k, "R");
		const noInitSum = [10, 20, 30, 40].reduce((a, b) => {
			churn(a + b);
			return a + b;
		});
		const noInitRight = ["a", "b", "c"].reduceRight((a, b) => {
			churn(a.length);
			return a + "-" + b;
		});
		return [
			filtered.length,
			mapped.length,
			total.sum,
			total.cnt,
			total.len,
			capturedBias,
			noInitSum,
			noInitRight,
			rightConcat.startsWith("R|item_8:CTX")
		].join(",");
	})()`

	for _, zeal := range []uint32{0, 7, 1} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 256 * 1024 // tight arena to force real compactions even at zeal=0
		cfg.FuelLimit = 50_000_000
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New(zeal=%d): %v", zeal, err)
		}
		if zeal > 0 {
			v.SetGCZeal(zeal)
		}
		epochBefore := v.gcEpoch
		got := evalWave3B(t, v, src)
		want := "20,20,1375,20,20,27,100,c-b-a,true"
		if got != want {
			t.Fatalf("zeal=%d: got %q, want %q", zeal, got, want)
		}
		if zeal > 0 && v.gcEpoch == epochBefore {
			t.Fatalf("zeal=%d: expected GC to run during callbacks", zeal)
		}
	}
}

func TestWave3B_ArrayCallbacks_SrcMutations(t *testing.T) {
	const src = `(() => {
		// 1. Shrink length mid-map & mid-filter & mid-reduce.
		const a1 = [1, 2, 3, 4, 5];
		const m1 = a1.map((x, i, s) => {
			if (i === 1) s.length = 2;
			return x * 10;
		});

		// 2. Delete future element + install getter on Array.prototype.
		const origDesc = Object.getOwnPropertyDescriptor(Array.prototype, "2");
		let protoGetterHits = 0;
		let m2, f2, r2;
		try {
			const a2 = [10, 20, 30, 40];
			m2 = a2.map((x, i, s) => {
				if (i === 0) {
					delete s[2];
					Object.defineProperty(Array.prototype, "2", {
						configurable: true,
						get() { protoGetterHits++; return 300; }
					});
				}
				return x + 1;
			});
			const a3 = [1, 2, 3, 4];
			f2 = a3.filter((x, i, s) => {
				if (i === 0) delete s[2];
				return x >= 2;
			});
			const a4 = [1, 2, 3, 4];
			r2 = a4.reduce((acc, x, i, s) => {
				if (i === 0) delete s[2];
				return acc + x;
			}, 0);
		} finally {
			if (origDesc) {
				Object.defineProperty(Array.prototype, "2", origDesc);
			} else {
				delete Array.prototype[2];
			}
		}

		// 3. Object.defineProperty on src mid-loop (transitions to propTable) + freeze src.
		const a5 = [5, 6, 7, 8];
		let getterHits = 0;
		const m5 = a5.map((x, i, s) => {
			if (i === 0) {
				Object.defineProperty(s, 2, {
					enumerable: true,
					configurable: true,
					get() { getterHits++; return 70; }
				});
			}
			if (i === 1) Object.freeze(s);
			return x;
		});

		// 4. Reduce with no initial value where index 0 is a getter triggering GC/allocs and leading holes exist.
		const a6 = [];
		a6.length = 4;
		Object.defineProperty(a6, 1, {
			enumerable: true,
			configurable: true,
			get() {
				const tmp = { z: "alloc_" + 1 };
				return tmp.z.length;
			}
		});
		a6[3] = 100;
		const r6 = a6.reduce((acc, x) => acc + x);

		return [
			m1.length, (2 in m1), m1[0], m1[1],
			m2.join(":"), protoGetterHits,
			f2.join(":"), r2,
			m5.join(":"), getterHits,
			r6
		].join("|");
	})()`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := evalWave3B(t, v, src)
	// m1: length 5 (preserved), index 2 is hole (false), [10, 20, <3 holes>]
	// m2: [11, 21, 301, 41], protoGetterHits: 1 (map) + 1 (filter) + 1 (reduce) = 3
	// f2: [2, 300, 4]
	// r2: 1 + 2 + 300 + 4 = 307
	// m5: [5, 6, 70, 8], getterHits: 1
	// r6: "alloc_1".length (7) + 100 = 107
	want := "5|false|10|20|11:21:301:41|3|2:300:4|307|5:6:70:8|1|107"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWave3B_ArrayCallbacks_ArrowLexicalThisNewTarget_TDZ_MissingArgs_Fallbacks(t *testing.T) {
	const src = `(() => {
		// 1. Arrow lexical this & new.target inside regular constructor.
		function Box(factor) {
			this.factor = factor;
			this.out = [1, 2, 3].map((x) => x * this.factor + (new.target === Box ? 1 : 0));
			this.sum = [1, 2, 3].reduce((acc, x) => acc + x * this.factor + (new.target === Box ? 10 : 0), 0);
		}
		const b = new Box(2);

		// 2. Derived class constructor arrow with boxed 'this' (must fall back safely and see super() this).
		class Base {
			constructor(v) { this.v = v; }
		}
		class Sub extends Base {
			constructor(v) {
				const fn = (x) => {
					if (x === 1) super(v);
					return this.v + x;
				};
				const mapped = [1, 2].map(fn);
				this.mapped = mapped;
			}
		}
		const sub = new Sub(10);

		// 3. Missing args (paramCount > 3 for map/filter, > 4 for reduce) + zero-arg + >8 locals fallback.
		const missMap = [7, 8].map((a, b, c, d, e) => (d === undefined && e === undefined ? a + b + c.length : -1));
		const missRed = [1, 2].reduce((a, b, c, d, e) => (e === undefined ? a + b + c + d.length : -1), 10);
		const zeroArg = [1, 2, 3].map(() => 9);
		const manyLocals = [1, 2].map((x) => {
			let l1 = x + 1, l2 = l1 + 1, l3 = l2 + 1, l4 = l3 + 1;
			let l5 = l4 + 1, l6 = l5 + 1, l7 = l6 + 1, l8 = l7 + 1, l9 = l8 + 1;
			return l9;
		});

		// 4. Extra locals with let/const TDZ (both valid & ReferenceError before init).
		const tdzOk = [3, 4].map((x) => {
			const y = x * 2;
			let z = y + 1;
			return z;
		});
		let tdzErr = "";
		try {
			[1].map((x) => {
				const r = beforeInit + x;
				const beforeInit = 5;
				return r;
			});
		} catch (e) {
			tdzErr = e.name;
		}
		let tdzRedErr = "";
		try {
			[1, 2].reduce((acc, x) => {
				const r = bad + acc + x;
				let bad = 1;
				return r;
			}, 0);
		} catch (e) {
			tdzRedErr = e.name;
		}

		// 5. Nested map/filter/reduce + try/catch throwing callbacks.
		const nested = [[1, 2, 3], [4, 5, 6]]
			.map((row) => row.filter((v) => v % 2 === 1).reduce((a, b) => a + b, 0))
			.reduce((a, b) => a + b, 0);
		let caught = "";
		try {
			[1, 2, 3].filter((x) => {
				if (x === 2) throw new TypeError("boom");
				return true;
			});
		} catch (e) {
			caught = e.name + ":" + e.message;
		}

		// 6. Bound functions, Proxy callable, native functions, custom Symbol.species (subclass & frozen).
		function addWithCtx(prefix, el, idx) {
			return this.base + prefix + el + idx;
		}
		const boundRes = [10, 20].map(addWithCtx.bind({ base: 100 }, 5));
		const proxyFn = new Proxy((a, b) => a + b, {
			apply(target, thisArg, argList) {
				return target(argList[0], argList[1]) + 1;
			}
		});
		const proxyRes = [1, 2, 3].reduce(proxyFn, 0);
		const nativeRes = ["1", "2", "3"].map(Number).filter(Boolean);

		class SubArr extends Array {}
		const sa = new SubArr(1, 2, 3);
		const saMapped = sa.map((x) => x * 2);

		const frozenSpecies = [1, 2];
		frozenSpecies.constructor = {
			[Symbol.species]: function() { return Object.freeze([]); }
		};
		let frozenErr = "";
		try {
			frozenSpecies.map((x) => x);
		} catch (e) {
			frozenErr = e.name;
		}

		let emptyRedErr = "";
		try {
			[].reduce((a, b) => a + b);
		} catch (e) {
			emptyRedErr = e.name;
		}

		return [
			b.out.join(","), b.sum,
			sub.mapped.join(","),
			missMap.join(","), missRed, zeroArg.join(","), manyLocals.join(","),
			tdzOk.join(","), tdzErr, tdzRedErr,
			nested, caught,
			boundRes.join(","), proxyRes, nativeRes.join(","),
			(saMapped instanceof SubArr), saMapped.join(","),
			frozenErr, emptyRedErr
		].join("|");
	})()`

	for _, zeal := range []uint32{0, 7} {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 50_000_000
		v, err := New(cfg)
		if err != nil {
			t.Fatalf("New(zeal=%d): %v", zeal, err)
		}
		if zeal > 0 {
			v.SetGCZeal(zeal)
		}
		got := evalWave3B(t, v, src)
		// b.out = [3,5,7], b.sum = (2+10)+(4+10)+(6+10) = 42
		// sub.mapped = [11,12]
		// missMap = [7+0+2=9, 8+1+2=11]
		// missRed = iter0: 10+1+0+2=13; iter1: 13+2+1+2=18
		// zeroArg = [9,9,9], manyLocals = [10,11]
		// tdzOk = [7,9], tdzErr = ReferenceError, tdzRedErr = ReferenceError
		// nested = (1+3) + (5) = 9, caught = TypeError:boom
		// boundRes = [100+5+10+0=115, 100+5+20+1=126]
		// proxyRes = (((0+1+1)+2+1)+3+1) = 9
		// nativeRes = [1,2,3]
		// saMapped instanceof SubArr = true, [2,4,6]
		// frozenErr = TypeError, emptyRedErr = TypeError
		want := "3,5,7|42|11,12|9,11|18|9,9,9|10,11|7,9|ReferenceError|ReferenceError|9|TypeError:boom|115,126|9|1,2,3|true|2,4,6|TypeError|TypeError"
		if got != want {
			t.Fatalf("zeal=%d:\n got: %q\nwant: %q", zeal, got, want)
		}
	}
}

func TestWave3B_MaxCallDepth_SimpleCallback(t *testing.T) {
	const src = `(() => {
		const f = (x) => [x].map(f);
		try {
			f(1);
			return "no-error";
		} catch (e) {
			return e.name;
		}
	})()`

	cfg := libcm.DefaultConfig()
	cfg.MaxCallDepth = 24
	cfg.FuelLimit = 5_000_000
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := evalWave3B(t, v, src); got != "RangeError" {
		t.Fatalf("got %q, want RangeError", got)
	}
}

func TestWave3B_FuelAndStepDeterminism_ResetFromBase_And_ConcurrentRace(t *testing.T) {
	const src = `(() => {
		const rows = [];
		for (let i = 0; i < 60; i++) {
			rows.push({ id: i, group: i % 4, score: (i * 17) % 100, active: (i % 3) !== 0, label: "r_" + i });
		}
		return rows
			.filter(r => r.active && r.score >= 25)
			.map(r => ({ id: r.id, weighted: r.score * (r.group + 1), tag: r.label }))
			.reduce((acc, item) => acc + item.weighted + item.tag.length, 0);
	})()`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	base, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	unit, err := compiler.Compile(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	runCompiled := func(vmInst *VM) (string, uint64, uint32, error) {
		if err := vmInst.StartCompiled(unit); err != nil {
			return "", 0, 0, err
		}
		st, val, err := vmInst.Step()
		if err != nil {
			return "", 0, 0, err
		}
		if st != StatusDone {
			return "", 0, 0, fmt.Errorf("unexpected status %v", st)
		}
		return vmInst.ToString(val), vmInst.FuelUsed(), vmInst.stepCount, nil
	}

	v, err := NewFromBase(base, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	res1, fuel1, steps1, err := runCompiled(v)
	if err != nil {
		t.Fatalf("runCompiled 1: %v", err)
	}

	for iter := 0; iter < 3; iter++ {
		if err := v.ResetFromBase(base, cfg); err != nil {
			t.Fatalf("ResetFromBase %d: %v", iter, err)
		}
		resN, fuelN, stepsN, err := runCompiled(v)
		if err != nil {
			t.Fatalf("runCompiled %d: %v", iter, err)
		}
		if resN != res1 {
			t.Fatalf("iter %d result mismatch: got %q, want %q", iter, resN, res1)
		}
		if fuelN != fuel1 || stepsN != steps1 {
			t.Fatalf("iter %d determinism mismatch: fuel=%d/%d steps=%d/%d", iter, fuelN, fuel1, stepsN, steps1)
		}
	}

	// Concurrent execution sharing the same immutable *compiler.CompiledUnit under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vg, err := NewFromBase(base, cfg)
			if err != nil {
				errCh <- err
				return
			}
			for k := 0; k < 5; k++ {
				if err := vg.ResetFromBase(base, cfg); err != nil {
					errCh <- err
					return
				}
				resG, fuelG, stepsG, err := runCompiled(vg)
				if err != nil {
					errCh <- err
					return
				}
				if resG != res1 || fuelG != fuel1 || stepsG != steps1 {
					errCh <- fmt.Errorf("mismatch: got (%q,%d,%d), want (%q,%d,%d)", resG, fuelG, stepsG, res1, fuel1, steps1)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent runCompiled error: %v", err)
	}
}
