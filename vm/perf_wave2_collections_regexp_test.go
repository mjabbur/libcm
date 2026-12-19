package vm_test

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/internal/jsregexp"
	"github.com/mjabbur/libcm/vm"
)

func evalWaveB(t *testing.T, src string, cfg libcm.Config, gcZeal uint32) (string, uint64, error) {
	t.Helper()
	v, err := vm.New(cfg)
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if gcZeal > 0 {
		v.SetGCZeal(gcZeal)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		return "", v.FuelUsed(), err
	}
	return v.ToString(res), v.FuelUsed(), nil
}

func TestPerfWaveB_MapSetIndexSemanticsAndGCZeal(t *testing.T) {
	const src = `(() => {
		const m = new Map();
		const s = new Set();

		// Populate >= 8 entries to trigger lazy hash index build with diverse key types.
		const objs = [];
		const syms = [];
		for (let i = 0; i < 40; i++) {
			const k = "key_" + i;
			m.set(k, i);
			s.add(k);
			const o = { id: i };
			objs.push(o);
			m.set(o, "obj_" + i);
			s.add(o);
			const sym = Symbol("s_" + i);
			syms.push(sym);
			m.set(sym, "sym_" + i);
			s.add(sym);
		}

		// -0 / +0 / NaN / int32-vs-float / BigInt (small & >64-byte) / null / undefined / bools.
		m.set(-0, "negZero");
		s.add(-0);
		if (m.get(0) !== "negZero" || !m.has(0) || !s.has(0)) return "zero-mismatch";
		m.set(NaN, "nanVal");
		s.add(NaN);
		if (m.get(0 / 0) !== "nanVal" || !s.has(Number("abc"))) return "nan-mismatch";

		const floatOne = Math.sqrt(1); // float 1.0 vs int32 1
		m.set(1, "intOne");
		s.add(1);
		if (m.get(floatOne) !== "intOne" || !s.has(floatOne)) return "int-float-mismatch";
		m.set(floatOne, "updatedOne");
		if (m.get(1) !== "updatedOne") return "float-int-update-mismatch";

		const bigA = (1n << 600n) + 12345n;
		const bigB = (1n << 600n) + 12345n;
		const bigC = -(1n << 600n) - 12345n;
		m.set(bigA, "bigPos");
		m.set(bigC, "bigNeg");
		s.add(bigA);
		s.add(bigC);
		if (m.get(bigB) !== "bigPos" || m.get(bigC) !== "bigNeg" || !s.has(bigB)) return "bigint-mismatch";

		m.set(null, "nullV");
		m.set(undefined, "undefV");
		m.set(true, "trueV");
		m.set(false, "falseV");
		s.add(null); s.add(undefined); s.add(true); s.add(false);
		if (m.get(null) !== "nullV" || m.get(undefined) !== "undefV" || m.get(true) !== "trueV" || m.get(false) !== "falseV") {
			return "prim-mismatch";
		}

		// Verify all object/symbol/string lookups (survives GCZeal=1 compaction!).
		for (let i = 0; i < 40; i++) {
			if (m.get("key_" + i) !== i) return "str-get-" + i;
			if (m.get(objs[i]) !== "obj_" + i) return "obj-get-" + i;
			if (m.get(syms[i]) !== "sym_" + i) return "sym-get-" + i;
			if (!s.has("key_" + i) || !s.has(objs[i]) || !s.has(syms[i])) return "set-has-" + i;
		}

		// Check -0 normalized to +0 in keys/values.
		let sawPosZeroMap = false;
		for (const k of m.keys()) {
			if (k === 0) {
				if (!Object.is(k, 0)) return "map-neg-zero-key";
				sawPosZeroMap = true;
			}
		}
		let sawPosZeroSet = false;
		for (const v of s.values()) {
			if (v === 0) {
				if (!Object.is(v, 0)) return "set-neg-zero-val";
				sawPosZeroSet = true;
			}
		}
		if (!sawPosZeroMap || !sawPosZeroSet) return "zero-missing";

		// Delete + reinsert preserves ES262 insertion order and triggers tombstone rehash.
		const ord = new Map();
		const ordSet = new Set();
		for (let i = 0; i < 30; i++) {
			ord.set("a" + i, i);
			ordSet.add("a" + i);
		}
		for (let round = 0; round < 3; round++) {
			for (let i = 0; i < 20; i++) {
				if (!ord.delete("a" + i)) return "del-map-" + i;
				if (!ordSet.delete("a" + i)) return "del-set-" + i;
			}
			for (let i = 0; i < 20; i++) {
				ord.set("a" + i, i + 100 * (round + 1));
				ordSet.add("a" + i);
			}
		}
		const mapKeys = [...ord.keys()];
		const setVals = [...ordSet.values()];
		if (ord.size !== 30 || ordSet.size !== 30) return "ord-size";
		if (mapKeys[0] !== "a20" || mapKeys[9] !== "a29" || mapKeys[10] !== "a0" || mapKeys[29] !== "a19") {
			return "map-order:" + mapKeys.slice(0, 12).join(",");
		}
		if (setVals[0] !== "a20" || setVals[9] !== "a29" || setVals[10] !== "a0" || setVals[29] !== "a19") {
			return "set-order:" + setVals.slice(0, 12).join(",");
		}

		// Live mutation during for..of iteration.
		const liveM = new Map();
		for (let i = 0; i < 12; i++) liveM.set("k" + i, i);
		const visitedM = [];
		for (const [k, v] of liveM) {
			visitedM.push(k);
			if (k === "k2") {
				liveM.delete("k4");
				liveM.set("kNew", 99);
			}
		}
		if (visitedM.includes("k4") || !visitedM.includes("kNew") || liveM.size !== 12) {
			return "live-map:" + visitedM.join(",");
		}

		const liveS = new Set();
		for (let i = 0; i < 12; i++) liveS.add("s" + i);
		const visitedS = [];
		for (const v of liveS) {
			visitedS.push(v);
			if (v === "s2") {
				liveS.delete("s5");
				liveS.add("sNew");
			}
		}
		if (visitedS.includes("s5") || !visitedS.includes("sNew") || liveS.size !== 12) {
			return "live-set:" + visitedS.join(",");
		}

		// clear() invalidates index and allows clean repopulation.
		ord.clear();
		ordSet.clear();
		if (ord.size !== 0 || ord.has("a20") || ordSet.size !== 0 || ordSet.has("a20")) return "clear-failed";
		for (let i = 0; i < 15; i++) {
			ord.set("z" + i, i);
			ordSet.add("z" + i);
		}
		if (ord.size !== 15 || ord.get("z14") !== 14 || ordSet.size !== 15 || !ordSet.has("z14")) return "post-clear-failed";

		return "ok";
	})()`

	for _, zeal := range []uint32{0, 1} {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 50_000_000
		got, _, err := evalWaveB(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("zeal=%d unexpected error: %v", zeal, err)
		}
		if got != "ok" {
			t.Fatalf("zeal=%d got %q, want ok", zeal, got)
		}
	}
}

func TestPerfWaveB_MapSetDeterministicFuelParity(t *testing.T) {
	// Fuel used MUST be identical whether GC runs (clearing collIndex) or not!
	const src = `(() => {
		const m = new Map();
		const s = new Set();
		for (let i = 0; i < 150; i++) {
			const k = "k" + i;
			m.set(k, i);
			s.add(k);
		}
		let acc = 0;
		for (let i = 0; i < 150; i++) {
			acc += m.get("k" + i) + (s.has("k" + i) ? 1 : 0);
		}
		acc += m.has("missing") ? 1 : 0;
		acc += s.has("missing") ? 1 : 0;
		m.delete("k75");
		s.delete("k75");
		return acc + m.size + s.size;
	})()`

	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	got0, fuel0, err := evalWaveB(t, src, cfg, 0)
	if err != nil {
		t.Fatalf("zeal=0 err: %v", err)
	}
	got1, fuel1, err := evalWaveB(t, src, cfg, 1)
	if err != nil {
		t.Fatalf("zeal=1 err: %v", err)
	}
	if got0 != got1 {
		t.Fatalf("result mismatch: zeal=0 %q != zeal=1 %q", got0, got1)
	}
	if fuel0 != fuel1 {
		t.Fatalf("fuel parity violated across GC: zeal=0 fuel=%d != zeal=1 fuel=%d", fuel0, fuel1)
	}

	// Verify exact fuel exhaustion boundary still triggers ErrOutOfFuel.
	tight := libcm.DefaultConfig()
	tight.FuelLimit = fuel0 - 1
	_, _, err = evalWaveB(t, src, tight, 0)
	if !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("expected ErrOutOfFuel at fuelLimit=%d (exact=%d), got %v", tight.FuelLimit, fuel0, err)
	}
}

func TestPerfWaveB_RegExpFastPathsAndBailouts(t *testing.T) {
	const src = `(() => {
		// 1. Unmodified fast paths: test, exec, replace (global, non-global, sticky, gy, unicode, empty-match, astral).
		const reG = /\s+/g;
		if ("a  b\tc".replace(reG, "_") !== "a_b_c" || reG.lastIndex !== 0) return "replace-g";

		const reNoMatch = /zzz/g;
		reNoMatch.lastIndex = 5;
		if ("hello".replace(reNoMatch, "X") !== "hello" || reNoMatch.lastIndex !== 0) return "replace-nomatch-g";

		const reSingle = /o/;
		reSingle.lastIndex = 99;
		if ("foo bar".replace(reSingle, "0") !== "f0o bar" || reSingle.lastIndex !== 99) return "replace-single";

		const reY = /ab/y;
		reY.lastIndex = 2;
		if ("xxabxx".replace(reY, "Z") !== "xxZxx" || reY.lastIndex !== 4) return "replace-y-hit";
		reY.lastIndex = 1;
		if ("xxabxx".replace(reY, "Z") !== "xxabxx" || reY.lastIndex !== 0) return "replace-y-miss";

		const reGY = /ab/gy;
		if ("ababxab".replace(reGY, "Z") !== "ZZxab" || reGY.lastIndex !== 0) return "replace-gy";

		// Empty-match AdvanceStringIndex with astral characters (/u vs non-/u).
		const emoji = "\u{1F600}";
		const repU = emoji.replace(/(?:)/gu, "-");
		if (repU !== "-" + emoji + "-") return "empty-astral-u:" + repU.length;
		const repNoU = emoji.replace(/(?:)/g, "");
		if (repNoU !== emoji) return "empty-astral-wtf8-merge";

		// Named groups & optional unmatched captures in exec.
		const reNamed = /^(?<word>[a-z]+)(?:-(?<num>\d+))?$/;
		const m1 = reNamed.exec("abc-42");
		if (!m1 || m1[0] !== "abc-42" || m1[1] !== "abc" || m1[2] !== "42" || m1.groups.word !== "abc" || m1.groups.num !== "42" || m1.input !== "abc-42" || m1.index !== 0) {
			return "named-exec-1";
		}
		const m2 = reNamed.exec("xyz");
		if (!m2 || m2[2] !== undefined || m2.groups.num !== undefined || m2.input !== "xyz") {
			return "named-exec-2";
		}

		// 2. Bailout: overridden own exec on test and replace.
		const reOwnExec = /a/g;
		let ownExecCalls = 0;
		reOwnExec.exec = function(s) {
			ownExecCalls++;
			if (ownExecCalls === 1) {
				const r = ["a"];
				r.index = 0;
				r.input = s;
				return r;
			}
			return null;
		};
		if (!reOwnExec.test("bbb") || ownExecCalls !== 1) return "bail-own-exec-test";
		ownExecCalls = 0;
		if ("bbb".replace(reOwnExec, "X") !== "Xbb" || ownExecCalls !== 2) return "bail-own-exec-replace";

		// 3. Bailout: overridden RegExp.prototype.exec.
		const origExec = RegExp.prototype.exec;
		let protoExecCalls = 0;
		RegExp.prototype.exec = function(s) {
			protoExecCalls++;
			return origExec.call(this, s);
		};
		const pTest = /foo/.test("foo");
		const pRep = "foo foo".replace(/foo/g, "bar");
		RegExp.prototype.exec = origExec;
		if (!pTest || pRep !== "bar bar" || protoExecCalls < 3) return "bail-proto-exec:" + protoExecCalls;

		// 4. Bailout: overridden own flags / global / unicode.
		const reOwnFlags = /a/g;
		Object.defineProperty(reOwnFlags, "flags", { value: "" });
		if ("aaa".replace(reOwnFlags, "b") !== "baa") return "bail-own-flags";

		const reOwnGlobal = /a/g;
		Object.defineProperty(reOwnGlobal, "global", { value: false });
		if ("aaa".replace(reOwnGlobal, "b") !== "baa") return "bail-own-global";

		// 5. Bailout: overridden RegExp.prototype.flags getter.
		const origFlagsDesc = Object.getOwnPropertyDescriptor(RegExp.prototype, "flags");
		let flagsGetterCalls = 0;
		Object.defineProperty(RegExp.prototype, "flags", {
			configurable: true,
			get() {
				flagsGetterCalls++;
				return "";
			}
		});
		const pfRep = "aaa".replace(/a/g, "b");
		Object.defineProperty(RegExp.prototype, "flags", origFlagsDesc);
		if (pfRep !== "baa" || flagsGetterCalls !== 1) return "bail-proto-flags:" + pfRep + ":" + flagsGetterCalls;

		// 6. Bailout: non-writable lastIndex must throw TypeError on /g or /y.
		const reNonW = /a/g;
		Object.defineProperty(reNonW, "lastIndex", { writable: false, value: 0 });
		let threwNonWTest = false;
		try { reNonW.test("a"); } catch (e) { threwNonWTest = e instanceof TypeError; }
		let threwNonWRep = false;
		try { "a".replace(reNonW, "b"); } catch (e) { threwNonWRep = e instanceof TypeError; }
		if (!threwNonWTest || !threwNonWRep) return "bail-nonwritable-li";

		// 7. Bailout: getter/setter lastIndex & valueOf side effect on non-global test.
		const reObjLI = /a/;
		let voCalls = 0;
		reObjLI.lastIndex = { valueOf() { voCalls++; return 0; } };
		if (!reObjLI.test("a") || voCalls !== 1) return "bail-valueof-li:" + voCalls;

		// 8. Bailout: RegExp subclass (both with and without '$' in replacement).
		let subExecCalls = 0;
		class SubRE extends RegExp {
			exec(s) {
				subExecCalls++;
				const r = super.exec(s);
				if (r) r[0] = "A";
				return r;
			}
		}
		const sub = new SubRE("a", "g");
		if (!sub.test("a") || subExecCalls !== 1) return "bail-subclass-test";
		if ("aa".replace(sub, "[$&]") !== "[A][A]") return "bail-subclass-replace-dollar";
		subExecCalls = 0;
		if ("aa".replace(sub, "X") !== "XX" || subExecCalls !== 3) return "bail-subclass-replace-nodollar:" + subExecCalls;

		// 9. Bailout: Proxy wrapping RegExp.
		let proxyGets = 0;
		const px = new Proxy(/a/g, {
			get(t, p, r) {
				proxyGets++;
				const v = Reflect.get(t, p, t);
				return typeof v === "function" ? v.bind(t) : v;
			}
		});
		if (!RegExp.prototype.test.call(px, "a") || proxyGets === 0) return "bail-proxy";

		// 10. Bailout: '$' substitution patterns.
		if ("hello 123".replace(/(\w+)\s+(\d+)/, "$2:$1:$$:$&") !== "123:hello:$:hello 123") return "bail-dollar";

		// 11. Deep nested reentrancy (>2 deep) exercising reScratch lease + overflow fallback.
		const nested = "a1 b2".replace(/([a-z])(\d)/g, (m, ch, num) => {
			if (!/[a-z]/.test(ch)) return "bad1";
			return ch.replace(/([a-z])/, (c) => {
				return (c + num).replace(/(\w)(\d)/, (x, a, b) => {
					const inner = /(\d)/.exec(b);
					return a.toUpperCase() + ":" + (inner ? inner[1] : "?");
				});
			});
		});
		if (nested !== "A:1 B:2") return "nested-reentrancy:" + nested;

		// 12. Side effect in test(arg) ToString mutating re.exec before guard check.
		const reMut = /abc/;
		let mutHit = false;
		const argObj = {
			toString() {
				reMut.exec = () => { mutHit = true; return null; };
				return "abc";
			}
		};
		if (reMut.test(argObj) !== false || !mutHit) return "bail-tostring-mut";

		return "ok";
	})()`

	for _, zeal := range []uint32{0, 1} {
		cfg := libcm.DefaultConfig()
		cfg.FuelLimit = 50_000_000
		got, _, err := evalWaveB(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("zeal=%d unexpected error: %v", zeal, err)
		}
		if got != "ok" {
			t.Fatalf("zeal=%d got %q, want ok", zeal, got)
		}
	}
}

func TestPerfWaveB_JSRegExpFindIndexIntoZeroAllocs(t *testing.T) {
	prog, err := jsregexp.Compile(`^(\d{4}-\d{2}-\d{2}T[\d:]+Z)\s+\[(\w+)\]\s+svc=([\w-]+)\s+lat=(\d+)ms\s+msg=(\w+)$`, "")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	litProg, err := jsregexp.Compile(`\[WARN\]`, "")
	if err != nil {
		t.Fatalf("Compile lit: %v", err)
	}
	u16, _ := jsregexp.DecodeWTF8ToUTF16("2026-12-19T08:00:05Z [WARN] svc=worker-0 lat=27ms msg=retry_ok")
	var sc jsregexp.MatchScratch

	// Warm up scratch buffers once.
	caps, ok, err := prog.FindIndexInto(u16, 0, false, &sc, nil)
	if err != nil || !ok || len(caps) != 12 {
		t.Fatalf("warmup FindIndexInto: ok=%v len=%d err=%v", ok, len(caps), err)
	}
	capsLit, okLit, err := litProg.FindIndexInto(u16, 0, false, &sc, nil)
	if err != nil || !okLit || len(capsLit) != 2 {
		t.Fatalf("warmup lit FindIndexInto: ok=%v len=%d err=%v", okLit, len(capsLit), err)
	}

	allocs := testing.AllocsPerRun(200, func() {
		c, matched, fErr := prog.FindIndexInto(u16, 0, false, &sc, nil)
		if fErr != nil || !matched || len(c) != 12 {
			t.Fatalf("unexpected FindIndexInto result: matched=%v len=%d err=%v", matched, len(c), fErr)
		}
		cl, matchedL, fErrL := litProg.FindIndexInto(u16, 0, false, &sc, nil)
		if fErrL != nil || !matchedL || len(cl) != 2 {
			t.Fatalf("unexpected lit FindIndexInto result: matched=%v len=%d err=%v", matchedL, len(cl), fErrL)
		}
	})
	if allocs != 0 {
		t.Fatalf("FindIndexInto steady-state allocs = %v, want 0", allocs)
	}
}
