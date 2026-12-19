package vm

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func evalPhase4B(t *testing.T, src string, cfg libcm.Config) (any, error) {
	t.Helper()
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	return v.EvalJSON(src, compiler.CompileOptions{})
}

func TestPhase4B_SEC27_StringSplitNonASCII(t *testing.T) {
	// ES262 correctness on astral + lone surrogates + limit.
	res, err := evalPhase4B(t, `
		const a = "😀,é,\uD83D,z,".split(",");
		const b = "\u{1F600}x\u{1F600}".split("\uD83D");
		const c = "é,é,é".split(",", 2);
		JSON.stringify({
			aLen: a.length,
			aLast: a[a.length - 1],
			bLen: b.length,
			b1Code: b[1].charCodeAt(0),
			cLen: c.length,
			c0: c[0],
		});
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"aLen":5,"aLast":"","bLen":3,"b1Code":56832,"cLen":2,"c0":"é"}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}

	// Fuel metering on large non-ASCII split.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 20_000
	_, err = evalPhase4B(t, `
		const s = "é,".repeat(15000);
		s.split(",");
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on huge non-ASCII split, got %v", err)
	}
}

func TestPhase4B_SEC28_RegExpCompileCapAndCacheBound(t *testing.T) {
	// 1. Pattern exceeding 64 KiB cap throws catchable SyntaxError.
	res, err := evalPhase4B(t, `
		(() => {
			let s = "a".repeat(32768);
			s = s + s + "a"; // 65537 bytes > 64 KiB
			try {
				new RegExp(s);
				return "no-error";
			} catch (e) {
				return e.name;
			}
		})();
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != "SyntaxError" {
		t.Fatalf("expected SyntaxError for oversized pattern, got %v", res)
	}

	// 2. Cache byte bound holds under many unique large regexes, and compilation charges fuel.
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 2 * 1024 * 1024 // byteLimit = 512 KiB
	v, err := New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	_, err = v.EvalJSON(`
		const base = "a".repeat(2000);
		for (let i = 0; i < 40; i++) {
			new RegExp(base + i).test("x");
		}
		true;
	`, compiler.CompileOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.regexCacheBytes > v.regexCacheByteLimit() {
		t.Fatalf("regexCacheBytes %d exceeds limit %d", v.regexCacheBytes, v.regexCacheByteLimit())
	}
	if len(v.regexCache) > maxRegexCacheEntries {
		t.Fatalf("regexCache entries %d exceeds max %d", len(v.regexCache), maxRegexCacheEntries)
	}

	// 3. Compilation fuel exhaustion on tight budget.
	tight := libcm.DefaultConfig()
	tight.FuelLimit = 5_000
	_, err = evalPhase4B(t, `
		const base = "a".repeat(4000);
		for (let i = 0; i < 50; i++) {
			new RegExp(base + i);
		}
	`, tight)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel compiling large regexes, got %v", err)
	}
}

func TestPhase4B_SEC29_RegExpExecInputFuel(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 10_000
	_, err := evalPhase4B(t, `
		const big = "a".repeat(30000);
		const re = /z/y;
		for (let i = 0; i < 1000; i++) {
			re.lastIndex = 29999;
			re.exec(big);
		}
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on repeated exec over huge string, got %v", err)
	}
}

func TestPhase4B_SEC31_StringRawBoundedAndMetered(t *testing.T) {
	// ES262 correctness including surrogate pair merging across segment/sub boundary.
	res, err := evalPhase4B(t, `
		const r = String.raw({ raw: ["\uD83D", "X"] }, "\uDE00");
		JSON.stringify({ cp: r.codePointAt(0), len: r.length, tail: r[2] });
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"cp":128512,"len":3,"tail":"X"}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}

	// Fuel exhaustion on huge raw.length.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 15_000
	_, err = evalPhase4B(t, `
		String.raw({ raw: { length: 100000 } });
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on huge String.raw, got %v", err)
	}

	// Output byte cap triggers ErrOutOfMemory instead of Go-heap OOM.
	oomCfg := libcm.DefaultConfig()
	oomCfg.MemoryLimitBytes = 512 * 1024
	_, err = evalPhase4B(t, `
		const chunk = "A".repeat(40000);
		const raw = [];
		for (let i = 0; i < 30; i++) raw.push(chunk);
		String.raw({ raw });
	`, oomCfg)
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected ErrOutOfMemory on oversized String.raw, got %v", err)
	}
}

func TestPhase4B_SEC32_MapSetLinearScanFuel(t *testing.T) {
	// Correctness sanity.
	res, err := evalPhase4B(t, `
		const m = new Map([[1, "a"], [2, "b"]]);
		m.delete(1);
		const s = new Set([1, 2, 3]);
		s.delete(2);
		JSON.stringify({ mSize: m.size, m2: m.get(2), sSize: s.size, sHas2: s.has(2), sHas3: s.has(3) });
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != `{"mSize":1,"m2":"b","sSize":2,"sHas2":false,"sHas3":true}` {
		t.Fatalf("unexpected Map/Set result: %v", res)
	}

	// Map linear scan fuel exhaustion.
	cfgMap := libcm.DefaultConfig()
	cfgMap.FuelLimit = 25_000
	_, err = evalPhase4B(t, `
		const m = new Map();
		for (let i = 0; i < 1200; i++) m.set(i, i);
		for (let i = 0; i < 2000; i++) m.has(-1);
	`, cfgMap)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on Map linear scans, got %v", err)
	}

	// Set linear scan fuel exhaustion.
	cfgSet := libcm.DefaultConfig()
	cfgSet.FuelLimit = 25_000
	_, err = evalPhase4B(t, `
		const s = new Set();
		for (let i = 0; i < 1200; i++) s.add(i);
		for (let i = 0; i < 2000; i++) s.has(-1);
	`, cfgSet)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on Set linear scans, got %v", err)
	}
}

func TestPhase4B_SEC33_TypedArraySortAndToSorted(t *testing.T) {
	// ES262 numeric order: -Inf < neg < -0 < +0 < pos < +Inf < NaN, plus integer & BigInt types,
	// toSorted immutability, and custom comparator stability.
	res, err := evalPhase4B(t, `
		const f = new Float64Array([NaN, 0, -0, 3.5, -Infinity, Infinity, -1.25, NaN]);
		const fSorted = f.toSorted();
		const origFirstIsNaN = Number.isNaN(f[0]);
		const fOrder = [
			fSorted[0] === -Infinity,
			fSorted[1] === -1.25,
			Object.is(fSorted[2], -0),
			Object.is(fSorted[3], 0),
			fSorted[4] === 3.5,
			fSorted[5] === Infinity,
			Number.isNaN(fSorted[6]),
			Number.isNaN(fSorted[7]),
		];
		const u8 = new Uint8Array([200, 3, 255, 0, 12]);
		u8.sort();
		const i8 = new Int8Array([127, -128, 0, -1, 1]);
		i8.sort();
		const bi = new BigInt64Array([5n, -10n, 0n, 9007199254740993n, -9007199254740993n]);
		bi.sort();
		// Custom comparator on BigInt64Array with allocations to stress GC pinning.
		const biCustom = new BigInt64Array([3n, 1n, 2n, 4n]);
		biCustom.sort((a, b) => {
			const tmp = { x: String(a) + String(b) };
			return a < b ? 1 : a > b ? -1 : 0;
		});
		JSON.stringify({
			origFirstIsNaN,
			fOrder,
			u8: Array.from(u8),
			i8: Array.from(i8),
			bi: Array.from(bi, String),
			biCustom: Array.from(biCustom, String),
		});
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"origFirstIsNaN":true,"fOrder":[true,true,true,true,true,true,true,true],"u8":[0,3,12,200,255],"i8":[-128,-1,0,1,127],"bi":["-9007199254740993","-10","0","5","9007199254740993"],"biCustom":["4","3","2","1"]}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}

	// Fuel exhaustion on large default TypedArray.sort (even on all-zero buffer with tight budget,
	// and on unsorted data with O(n log n) comparisons).
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 5_000
	_, err = evalPhase4B(t, `
		const a = new Uint8Array(120000);
		a.sort();
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on large TypedArray.sort, got %v", err)
	}

	// Fuel exhaustion on large default TypedArray.toSorted.
	_, err = evalPhase4B(t, `
		const a = new Uint8Array(120000);
		a.toSorted();
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on large TypedArray.toSorted, got %v", err)
	}
}

func TestPhase4B_SEC40_ArraySortMetered(t *testing.T) {
	// Correctness and stability with default and custom comparator (including GC allocations).
	res, err := evalPhase4B(t, `
		const a = [10, 2, 1, undefined, "20", "3"];
		const sorted = a.toSorted();
		const objs = [{k: 2, id: 1}, {k: 1, id: 2}, {k: 2, id: 3}, {k: 1, id: 4}];
		objs.sort((x, y) => {
			const scratch = [x.id, y.id].join(":");
			return x.k - y.k;
		});
		JSON.stringify({
			sorted: sorted.map(v => v === undefined ? "undef" : String(v)),
			ids: objs.map(o => o.id),
		});
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"sorted":["1","10","2","20","3","undef"],"ids":[2,4,1,3]}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}

	// Default comparator over long strings with shared prefix must exhaust fuel promptly.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 20_000
	_, err = evalPhase4B(t, `
		const prefix = "a".repeat(20000);
		const arr = [];
		for (let i = 0; i < 60; i++) arr.push(prefix + String(60 - i));
		arr.sort();
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel on Array.sort with long strings, got %v", err)
	}
}

func TestPhase4B_SEC43_RepeatAndReplaceUTF16(t *testing.T) {
	res, err := evalPhase4B(t, `
		const rep2 = "\uDC00A\uD800".repeat(2);
		const rep3 = "\uDC00AB\uD800".repeat(3);
		const rHi = "\u{1F600}".replace("\uD83D", "X");
		const rLo = "\u{1F600}".replace("\uDE00", "Y");
		const rAll = "\u{1F600}\u{1F600}".replaceAll("\uD83D", "X");
		const cbOffsets = [];
		const rCbEmpty = "\u{1F600}".replaceAll("", (_, off) => { cbOffsets.push(off); return "|"; });
		const rCbLo = "\u{1F600}".replace("\uDE00", (m, off) => off + ":" + m.charCodeAt(0).toString(16));
		JSON.stringify({
			rep2Len: rep2.length,
			rep2CPs: [rep2.charCodeAt(0), rep2.charCodeAt(1), rep2.codePointAt(2), rep2.charCodeAt(4), rep2.charCodeAt(5)],
			rep3Len: rep3.length,
			rHiCodes: [rHi.charCodeAt(0), rHi.charCodeAt(1)],
			rLoCodes: [rLo.charCodeAt(0), rLo.charCodeAt(1)],
			rAllLen: rAll.length,
			cbOffsets,
			rCbEmptyLen: rCbEmpty.length,
			rCbLoCodes: [rCbLo.charCodeAt(0), rCbLo.slice(1)],
		});
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"rep2Len":6,"rep2CPs":[56320,65,65536,65,55296],"rep3Len":12,"rHiCodes":[88,56832],"rLoCodes":[55357,89],"rAllLen":4,"cbOffsets":[0,1,2],"rCbEmptyLen":5,"rCbLoCodes":[55357,"1:de00"]}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}
}

func TestPhase4B_SEC44_RegExpBacktrackErrorCatchable(t *testing.T) {
	// 1. Deterministic greedy loop /(?:,x)*/ on 20000 reps succeeds.
	res, err := evalPhase4B(t, `
		/(?:,x)*/.test(",x".repeat(20000));
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != true {
		t.Fatalf("expected true for /(?:,x)*/.test(20000 reps), got %v", res)
	}

	// 2. Capturing loop exceeding maxBacktrackFrames throws catchable RangeError (not uncatchable ErrOutOfFuel).
	res, err = evalPhase4B(t, `
		(() => {
			try {
				/(,x)*/.test(",x".repeat(20000));
				return "no-error";
			} catch (e) {
				return e.name;
			}
		})();
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("expected catchable RangeError, got fatal error: %v", err)
	}
	if res != "RangeError" {
		t.Fatalf("expected RangeError, got %v", res)
	}

	// 3. Genuine ReDoS still aborts with uncatchable ErrOutOfFuel.
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 10_000
	_, err = evalPhase4B(t, `
		try {
			/(a+)+$/.test("a".repeat(30) + "b");
		} catch (e) {
			"caught";
		}
	`, cfg)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected uncatchable ErrOutOfFuel on ReDoS, got %v", err)
	}
}

func TestPhase4B_SEC46_LocaleCompareNormBound(t *testing.T) {
	// Normal NFD equivalence works.
	res, err := evalPhase4B(t, `"\u00E9".localeCompare("e\u0301")`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != float64(0) {
		t.Fatalf("expected 0 for NFC/NFD equivalent localeCompare, got %v", res)
	}

	// Bounded NFD normalization rejects expansion exceeding MaxOutputBytes with RangeError.
	cfg := libcm.DefaultConfig()
	cfg.MaxOutputBytes = 4096
	// U+1F82 (Greek alpha with psili, varia, ypogegrammeni) decomposes to 4 runes in NFD (~8-12 bytes).
	res, err = evalPhase4B(t, `
		(() => {
			const s = "\u1F82".repeat(1200);
			try {
				s.localeCompare("a");
				return "no-error";
			} catch (e) {
				return e.name;
			}
		})();
	`, cfg)
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if res != "RangeError" {
		t.Fatalf("expected RangeError when localeCompare NFD exceeds MaxOutputBytes, got %v", res)
	}
}

func TestPhase4B_SEC48_LargeArrayLenIteration(t *testing.T) {
	res, err := evalPhase4B(t, `
		const a = [];
		a[0] = "first";
		a.length = 2147483648; // 2^31 (would wrap negative as int32)
		let forOfFirst = "none";
		for (const x of a) {
			forOfFirst = x;
			break;
		}
		const k0 = a.keys().next();
		const e0 = a.entries().next();
		const desc = Object.getOwnPropertyDescriptor(a, "length");
		JSON.stringify({
			forOfFirst,
			k0Val: k0.value,
			k0Done: k0.done,
			e0Val: e0.value,
			e0Done: e0.done,
			descLen: desc.value,
		});
	`, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := `{"forOfFirst":"first","k0Val":0,"k0Done":false,"e0Val":[0,"first"],"e0Done":false,"descLen":2147483648}`
	if res != want {
		t.Fatalf("got %v, want %s", res, want)
	}
}
