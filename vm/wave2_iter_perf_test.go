package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func evalWave2(t *testing.T, src string, cfg libcm.Config, zeal uint32) (string, uint64, error) {
	t.Helper()
	return evalWaveB(t, src, cfg, zeal)
}

func TestWave2_BuiltinIteratorMonkeyPatchShadowSubclass(t *testing.T) {
	const src = `(() => {
		let checks = 0;

		// 1. Pristine Array, Map, Set iteration + destructuring.
		const a0 = [10, 20, 30];
		let s0 = 0;
		for (const x of a0) s0 += x;
		if (s0 === 60) checks++;

		const m0 = new Map([["a", 1], ["b", 2], ["c", 3]]);
		let msum = 0;
		for (const [k, v] of m0) msum += k.length + v;
		if (msum === 9) checks++;

		const set0 = new Set([4, 5, 6]);
		let ssum = 0;
		for (const x of set0) ssum += x;
		if (ssum === 15) checks++;

		// 2. Own-property [Symbol.iterator] shadowing on Array, Map, Set.
		const aOwn = [1, 2, 3];
		aOwn[Symbol.iterator] = function* () { yield 99; yield 100; };
		if ([...aOwn].join(",") === "99,100") checks++;

		const mOwn = new Map([["x", 1]]);
		mOwn[Symbol.iterator] = function* () { yield ["override", 42]; };
		const mOwnOut = [];
		for (const [k, v] of mOwn) mOwnOut.push(k + "=" + v);
		if (mOwnOut.join(",") === "override=42") checks++;

		const sOwn = new Set([1, 2]);
		sOwn[Symbol.iterator] = function* () { yield 77; };
		if ([...sOwn].join(",") === "77") checks++;

		// 3. Subclasses: Array, Map, Set.
		class MyArr extends Array {
			[Symbol.iterator]() {
				let i = this.length - 1;
				const self = this;
				return {
					next() {
						if (i < 0) return { value: undefined, done: true };
						return { value: self[i--] * 2, done: false };
					}
				};
			}
		}
		const ma = new MyArr(1, 2, 3);
		if ([...ma].join(",") === "6,4,2") checks++;

		class MyMap extends Map {
			* [Symbol.iterator]() {
				for (const k of this.keys()) yield [k, "sub"];
			}
		}
		const mm = new MyMap([["a", 1], ["b", 2]]);
		const mmOut = [];
		for (const [k, v] of mm) mmOut.push(k + ":" + v);
		if (mmOut.join(",") === "a:sub,b:sub") checks++;

		class MySet extends Set {
			* [Symbol.iterator]() {
				for (const v of super.values()) yield v + 10;
			}
		}
		const ms = new MySet([1, 2, 3]);
		if ([...ms].join(",") === "11,12,13") checks++;

		// 4. Prototype monkey-patching (data + accessor + delete) for Array, Map, Set.
		const origArrIter = Array.prototype[Symbol.iterator];
		const origMapIter = Map.prototype[Symbol.iterator];
		const origSetIter = Set.prototype[Symbol.iterator];

		Array.prototype[Symbol.iterator] = function* () { yield 500; };
		if ([...[1, 2]].join(",") === "500") checks++;
		let getterHits = 0;
		Object.defineProperty(Array.prototype, Symbol.iterator, {
			configurable: true,
			get() { getterHits++; return origArrIter; }
		});
		if ([...[7, 8]].join(",") === "7,8" && getterHits === 1) checks++;
		delete Array.prototype[Symbol.iterator];
		let arrDelThrew = false;
		try { for (const x of [1]) {} } catch (e) { arrDelThrew = e instanceof TypeError; }
		if (arrDelThrew) checks++;
		Object.defineProperty(Array.prototype, Symbol.iterator, {
			value: origArrIter, writable: true, configurable: true, enumerable: false
		});

		Map.prototype[Symbol.iterator] = function* () { yield ["patched", 9]; };
		if ([...new Map([["a", 1]])].map(p => p.join(":")).join(",") === "patched:9") checks++;
		let mapGetterHits = 0;
		Object.defineProperty(Map.prototype, Symbol.iterator, {
			configurable: true,
			get() { mapGetterHits++; return origMapIter; }
		});
		if ([...new Map([["k", 3]])].map(p => p.join(":")).join(",") === "k:3" && mapGetterHits === 1) checks++;
		delete Map.prototype[Symbol.iterator];
		let mapDelThrew = false;
		try { for (const x of new Map([["a", 1]])) {} } catch (e) { mapDelThrew = e instanceof TypeError; }
		if (mapDelThrew) checks++;
		Object.defineProperty(Map.prototype, Symbol.iterator, {
			value: origMapIter, writable: true, configurable: true, enumerable: false
		});

		Set.prototype[Symbol.iterator] = function* () { yield 888; };
		if ([...new Set([1, 2])].join(",") === "888") checks++;
		let setGetterHits = 0;
		Object.defineProperty(Set.prototype, Symbol.iterator, {
			configurable: true,
			get() { setGetterHits++; return origSetIter; }
		});
		if ([...new Set([4, 5])].join(",") === "4,5" && setGetterHits === 1) checks++;
		delete Set.prototype[Symbol.iterator];
		let setDelThrew = false;
		try { for (const x of new Set([1])) {} } catch (e) { setDelThrew = e instanceof TypeError; }
		if (setDelThrew) checks++;
		Object.defineProperty(Set.prototype, Symbol.iterator, {
			value: origSetIter, writable: true, configurable: true, enumerable: false
		});

		// 5. After restoration, fast path works identically.
		if ([...[1, 2, 3]].join(",") === "1,2,3") checks++;
		if ([...new Map([["z", 9]])][0].join(":") === "z:9") checks++;
		if ([...new Set([6, 7])].join(",") === "6,7") checks++;

		return checks;
	})()`

	for _, zeal := range []uint32{0, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWave2(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "21" {
			t.Fatalf("GCZeal=%d got %q checks, want 21", zeal, got)
		}
	}
}

func TestWave2_AbruptCloseMutationAndFreshPairArrays(t *testing.T) {
	const src = `(() => {
		let checks = 0;

		// 1. Abrupt break and throw MUST invoke iterator return().
		let returnCalls = 0;
		const customIterable = {
			[Symbol.iterator]() {
				let i = 0;
				return {
					next() { return { value: i++, done: false }; },
					return() { returnCalls++; return { value: undefined, done: true }; }
				};
			}
		};
		for (const x of customIterable) {
			if (x === 2) break;
		}
		if (returnCalls === 1) checks++;

		try {
			for (const x of customIterable) {
				if (x === 1) throw new Error("boom");
			}
		} catch (e) {
			if (e.message === "boom") checks++;
		}
		if (returnCalls === 2) checks++;

		// Destructuring partial consumption closes custom iterator via OpIterClose.
		const [d0, d1] = customIterable;
		if (d0 === 0 && d1 === 1 && returnCalls === 3) checks++;

		// 2. Yielded Map [k, v] and Set.entries() [v, v] pair arrays MUST be fresh mutable arrays.
		const m = new Map();
		for (let i = 0; i < 40; i++) m.set("k" + i, i);
		const retained = [];
		for (const pair of m) {
			pair[0] = "mut_" + pair[0];
			pair[1] = pair[1] * 10;
			pair.push("extra");
			retained.push(pair);
		}
		if (retained.length === 40 &&
			retained[0] !== retained[1] &&
			retained[0][0] === "mut_k0" && retained[0][1] === 0 && retained[0].length === 3 &&
			retained[39][0] === "mut_k39" && retained[39][1] === 390 && retained[39].length === 3) {
			checks++;
		}
		// Original map entries untouched.
		if (m.get("k0") === 0 && m.get("k39") === 39) checks++;

		const s = new Set([1, 2, 3, 4]);
		const setPairs = [];
		for (const p of s.entries()) {
			p[0] = -p[0];
			setPairs.push(p);
		}
		if (setPairs.length === 4 && setPairs[0] !== setPairs[3] && setPairs[0][0] === -1 && setPairs[3][1] === 4) {
			checks++;
		}

		// 3. Mutation during iteration (Map, Set, Array).
		const mm = new Map([["a", 1], ["b", 2], ["c", 3]]);
		const seenM = [];
		for (const [k, v] of mm) {
			seenM.push(k + "=" + v);
			if (k === "a") {
				mm.delete("b");
				mm.set("d", 4);
			}
		}
		if (seenM.join(",") === "a=1,c=3,d=4") checks++;

		const ss = new Set([10, 20, 30]);
		const seenS = [];
		for (const v of ss) {
			seenS.push(v);
			if (v === 10) {
				ss.delete(20);
				ss.add(40);
			}
		}
		if (seenS.join(",") === "10,30,40") checks++;

		const arr = [1, 2, 3];
		const seenA = [];
		for (const v of arr) {
			seenA.push(v);
			if (v === 1) arr.push(4);
		}
		if (seenA.join(",") === "1,2,3,4") checks++;

		return checks;
	})()`

	for _, zeal := range []uint32{0, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWave2(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "10" {
			t.Fatalf("GCZeal=%d got %q checks, want 10", zeal, got)
		}
	}
}

func TestWave2_IterStateGetFallbackAfterPropTableRehashAndGCZeal(t *testing.T) {
	const src = `(() => {
		let checks = 0;

		// Force iterator object's own PropTable to grow/rehash (4 -> 8 -> 16 -> 32)
		// mid-iteration so canonical slots move and IterStateGet must use fallback path.
		const arr = [10, 20, 30, 40, 50];
		const it = arr[Symbol.iterator]();
		if (it.next().value === 10) checks++;

		for (let i = 0; i < 24; i++) {
			it["extra_" + i] = i * 3;
		}
		// Delete some own properties to further perturb probe chains.
		for (let i = 0; i < 12; i += 2) {
			delete it["extra_" + i];
		}

		const rest = [];
		for (const v of it) rest.push(v);
		if (rest.join(",") === "20,30,40,50" && it.extra_23 === 69) checks++;

		// Same stress on Map iterator with destructuring.
		const m = new Map();
		for (let i = 0; i < 30; i++) m.set("k" + i, i);
		const mit = m[Symbol.iterator]();
		const first = mit.next().value;
		if (first[0] === "k0" && first[1] === 0) checks++;
		for (let i = 0; i < 20; i++) mit["p" + i] = i;
		let sum = 0;
		for (const [k, v] of mit) sum += v;
		if (sum === (29 * 30) / 2) checks++;

		// Same stress on Set iterator.
		const s = new Set([1, 2, 3, 4, 5, 6]);
		const sit = s[Symbol.iterator]();
		if (sit.next().value === 1) checks++;
		for (let i = 0; i < 20; i++) sit["q" + i] = i;
		let ssum = 0;
		for (const v of sit) ssum += v;
		if (ssum === 20) checks++;

		return checks;
	})()`

	for _, zeal := range []uint32{0, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWave2(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "6" {
			t.Fatalf("GCZeal=%d got %q checks, want 6", zeal, got)
		}
	}
}

func TestWave2_CollHashIdxCollisionsTombstonesGCZealAndFuelDeterminism(t *testing.T) {
	const src = `(() => {
		const m = new Map();
		const s = new Set();

		// Populate beyond collIndexMinEntries and trigger multiple rehashes.
		for (let i = 0; i < 250; i++) {
			const k = "key_" + i;
			m.set(k, i);
			s.add(k);
		}
		// Special SameValueZero keys: -0/+0, NaN, symbols, objects.
		const sym1 = Symbol("a");
		const sym2 = Symbol("a");
		const o1 = { id: 1 };
		const o2 = { id: 2 };
		m.set(-0, "zero");
		m.set(NaN, "nan");
		m.set(sym1, "s1");
		m.set(o1, "o1");
		s.add(-0);
		s.add(NaN);
		s.add(sym1);
		s.add(o1);

		// Heavy delete/reinsert tombstone churn + allocations to trigger GC & collIdxFree reuse.
		for (let round = 0; round < 3; round++) {
			for (let i = 0; i < 200; i += 2) {
				const k = "key_" + i;
				m.delete(k);
				s.delete(k);
			}
			// Allocate garbage to induce GC cycles.
			let tmp = [];
			for (let g = 0; g < 120; g++) tmp.push({ g, txt: "pad_" + g + "_" + round });
			for (let i = 0; i < 200; i += 2) {
				const k = "key_" + i;
				m.set(k, i + round * 1000);
				s.add(k);
			}
		}

		let ok = 0;
		if (m.get(+0) === "zero" && m.get(NaN) === "nan" && m.get(sym1) === "s1" && !m.has(sym2)) ok++;
		if (m.get(o1) === "o1" && !m.has(o2)) ok++;
		if (s.has(+0) && s.has(NaN) && s.has(sym1) && !s.has(sym2) && s.has(o1) && !s.has(o2)) ok++;
		if (m.size === 254 && s.size === 254) ok++;

		let sum = 0;
		for (const [k, v] of m) {
			if (typeof v === "number" && s.has(k)) sum += v;
		}
		// Even keys 0..198 have value i + 2000 (100 keys), odd keys 1..199 + 200..249 have value i.
		let expect = 0;
		for (let i = 0; i < 250; i++) expect += (i < 200 && i % 2 === 0) ? (i + 2000) : i;
		if (sum === expect) ok++;

		return ok;
	})()`

	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 4 * 1024 * 1024

	got0, fuel0, err := evalWave2(t, src, cfg, 0)
	if err != nil {
		t.Fatalf("GCZeal=0 error: %v", err)
	}
	if got0 != "5" {
		t.Fatalf("GCZeal=0 got %q, want 5", got0)
	}

	got7, fuel7, err := evalWave2(t, src, cfg, 7)
	if err != nil {
		t.Fatalf("GCZeal=7 error: %v", err)
	}
	if got7 != "5" {
		t.Fatalf("GCZeal=7 got %q, want 5", got7)
	}
	if fuel0 != fuel7 {
		t.Fatalf("fuel mismatch across GC cadence: zeal0=%d zeal7=%d", fuel0, fuel7)
	}

	// Verify BaseImage + ResetFromBase preserves iterator fast-path native IDs and clears collIdxFree cleanly.
	baseImg, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(baseImg, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	for iter := 0; iter < 3; iter++ {
		if iter > 0 {
			if err := v.ResetFromBase(baseImg, cfg); err != nil {
				t.Fatalf("ResetFromBase #%d: %v", iter, err)
			}
		}
		res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("Eval #%d: %v", iter, err)
		}
		if v.ToString(res) != "5" {
			t.Fatalf("Eval #%d got %q, want 5", iter, v.ToString(res))
		}
		if v.FuelUsed() != fuel0 {
			t.Fatalf("Eval #%d fuel mismatch: got %d, want %d", iter, v.FuelUsed(), fuel0)
		}
	}
}
