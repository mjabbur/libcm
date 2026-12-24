package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave1_OpAddSlowArenaConcatAndGCZeal(t *testing.T) {
	const src = `(() => {
		// 1. Verify bit-identical FNV-1a hashes via Object/Map/Set lookups against literals.
		const m = new Map();
		const s = new Set();
		const obj = {};
		for (let i = 0; i < 60; i++) {
			const k1 = "key_" + i;
			const k2 = i + "_val";
			const k3 = "pre_" + ("mid_" + i);
			m.set(k1, i);
			s.add(k2);
			obj[k3] = i * 2;
		}
		let checks = 0;
		if (m.get("key_0") === 0 && m.get("key_59") === 59) checks++;
		if (s.has("0_val") && s.has("59_val")) checks++;
		if (obj["pre_mid_0"] === 0 && obj["pre_mid_59"] === 118) checks++;

		// 2. Surrogate-pair boundary merge (high + low => supplementary plane code point).
		const merged = "\uD83D" + "\uDE00";
		if (merged === "\u{1F600}" && merged.length === 2 && merged.codePointAt(0) === 0x1F600) checks++;
		const wrapped = "A\uD83D" + "\uDE00B";
		if (wrapped === "A\u{1F600}B" && wrapped.codePointAt(1) === 0x1F600) checks++;

		// 3. int32 edges, float64, -0, NaN, Infinity, empty strings.
		if (("x" + 0) === "x0" && ("x" + (-0)) === "x0") checks++;
		if (("n=" + 2147483647) === "n=2147483647" && ("n=" + (-2147483648)) === "n=-2147483648") checks++;
		if ((2147483647 + "=n") === "2147483647=n" && ((-2147483648) + "=n") === "-2147483648=n") checks++;
		if (("f=" + 1.5) === "f=1.5" && ("f=" + 2147483648) === "f=2147483648" && ("f=" + NaN) === "f=NaN" && ("f=" + Infinity) === "f=Infinity") checks++;
		if (("" + "abc") === "abc" && ("abc" + "") === "abc" && ("" + 42) === "42" && (42 + "") === "42") checks++;

		// 4. Object toPrimitive and Symbol TypeError.
		const custom = { valueOf() { return 7; } };
		if (("v=" + custom) === "v=7" && (custom + "=v") === "7=v") checks++;
		let symThrew = false;
		try { "x" + Symbol("s"); } catch (e) { symThrew = e instanceof TypeError; }
		if (symThrew) checks++;

		return checks;
	})()`

	for _, zeal := range []uint32{0, 1, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWaveB(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "12" {
			t.Fatalf("GCZeal=%d got %q, want 12", zeal, got)
		}
	}
}

func TestWave1_UTF16DecodeCacheGCAndResetFromBase(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 4 * 1024 * 1024
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Repeated test/exec/replace on the same string + large string > 16384 units.
	const src1 = `(() => {
		const s = "  2026-12-19 [WARN] svc=worker-1 lat=25ms  ";
		const re1 = /\[WARN\]/;
		const re2 = /svc=([\w-]+)/;
		const re3 = /\s+/g;
		let ok = 0;
		for (let i = 0; i < 5; i++) {
			if (re1.test(s) && re2.exec(s)[1] === "worker-1" && s.replace(re3, "_") === "_2026-12-19_[WARN]_svc=worker-1_lat=25ms_") {
				ok++;
			}
		}
		// Large string > 16384 UTF-16 code units bypasses cache safely.
		const big = "a".repeat(20000) + "NEEDLE" + "b".repeat(100);
		if (/NEEDLE/.test(big) && big.replace(/NEEDLE/, "X").length === 20101) ok++;
		return ok;
	})()`
	res, err := v.Eval(src1, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("src1: %v", err)
	}
	if v.ToString(res) != "6" {
		t.Fatalf("src1 got %q, want 6", v.ToString(res))
	}

	// Trigger explicit GC so gcEpoch advances and offsets may be reused after compaction.
	v.CollectGC()

	const src2 = `(() => {
		const s = "different_string_after_gc_12345";
		return /after_gc_(\d+)/.exec(s)[1] + ":" + s.replace(/\d+/g, "X");
	})()`
	res, err = v.Eval(src2, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("src2: %v", err)
	}
	if v.ToString(res) != "12345:different_string_after_gc_X" {
		t.Fatalf("src2 got %q", v.ToString(res))
	}

	// ResetFromBase must clear the UTF-16 cache so reused base offsets never serve stale UTF-16.
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	const src3 = `(() => {
		const s = "fresh_after_reset_999";
		return /999/.test(s) && s.replace(/999/, "OK") === "fresh_after_reset_OK";
	})()`
	res, err = v.Eval(src3, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("src3: %v", err)
	}
	if v.ToString(res) != "true" {
		t.Fatalf("src3 got %q, want true", v.ToString(res))
	}
}

func TestWave1_StringReplaceFastDispatchAndMonkeyPatchFallbacks(t *testing.T) {
	const src = `(() => {
		let ok = 0;

		// 1. Unmodified fast dispatch (replace & replaceAll & sticky).
		if ("a   b\tc".replace(/\s+/g, "_") === "a_b_c") ok++;
		if ("foo bar foo".replace(/foo/, "baz") === "baz bar foo") ok++;
		if ("x1y22z333".replaceAll(/\d+/g, "#") === "x#y#z#") ok++;
		const reY = /ab/y;
		reY.lastIndex = 2;
		if ("xxabxx".replace(reY, "Z") === "xxZxx" && reY.lastIndex === 4) ok++;

		// 2. $ substitutions and functional replacers remain spec-compliant.
		if ("foo=42".replace(/(\w+)=(\d+)/, "$2:$1") === "42:foo") ok++;
		if ("a1b2".replace(/\d/g, (m) => String(Number(m) * 10)) === "a10b20") ok++;

		// 3. Own [Symbol.replace] on RegExp instance must override fast path.
		const customRe = /abc/g;
		customRe[Symbol.replace] = function(s, r) { return "OWN:" + s + ":" + r; };
		if ("abc".replace(customRe, "X") === "OWN:abc:X") ok++;

		// 4. Own [Symbol.replace] = undefined falls back to string search.
		const disabledRe = /abc/;
		disabledRe[Symbol.replace] = undefined;
		if ("/abc/!".replace(disabledRe, "OK") === "OK!") ok++;

		// 5. Own exec override must be respected.
		const execRe = /abc/;
		let execCalled = 0;
		execRe.exec = function(s) {
			execCalled++;
			return RegExp.prototype.exec.call(this, s);
		};
		if ("zabc".replace(execRe, "X") === "zX" && execCalled === 1) ok++;

		// 6. Object receiver with side-effectful toString mutating Symbol.replace:
		// Per spec, Symbol.replace is looked up BEFORE ToString(thisVal),
		// while ToString(thisVal) happens BEFORE exec.
		const sideRe = /foo/;
		let order = "";
		const recv = {
			toString() {
				order += "T";
				sideRe.exec = function(s) {
					order += "E";
					return RegExp.prototype.exec.call(this, s);
				};
				return "foo";
			}
		};
		if (String.prototype.replace.call(recv, sideRe, "bar") === "bar" && order === "TE") ok++;

		// 7. Monkey-patched RegExp.prototype[Symbol.replace] must override fast path.
		const origSymReplace = RegExp.prototype[Symbol.replace];
		try {
			RegExp.prototype[Symbol.replace] = function(s, r) { return "PROTO:" + s + ":" + r; };
			if ("abc".replace(/abc/, "X") === "PROTO:abc:X") ok++;

			delete RegExp.prototype[Symbol.replace];
			if ("/abc/!".replace(/abc/, "DEL") === "DEL!") ok++;
		} finally {
			RegExp.prototype[Symbol.replace] = origSymReplace;
		}

		// 8. After restoring RegExp.prototype[Symbol.replace], fast path works again.
		if ("a  b".replace(/\s+/g, "-") === "a-b") ok++;

		return ok;
	})()`

	for _, zeal := range []uint32{0, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWaveB(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "13" {
			t.Fatalf("GCZeal=%d got %q, want 13", zeal, got)
		}
	}
}

func TestWave1_StringMatchFastDispatchAndMonkeyPatchFallbacks(t *testing.T) {
	const src = `(() => {
		let ok = 0;

		// 1. Unmodified global /g match with multiple matches, single match, and no match.
		const m1 = "a1 b22 c333".match(/\d+/g);
		if (Array.isArray(m1) && m1.join(",") === "1,22,333") ok++;

		const reLog = /\[WARN\]\s+svc=([\w-]+)\s+lat=(\d+)ms/g;
		reLog.lastIndex = 99;
		const m2 = "2026-12-19T08:00:05Z [WARN] svc=worker-0 lat=27ms msg=retry_ok".match(reLog);
		if (Array.isArray(m2) && m2.length === 1 && m2[0] === "[WARN] svc=worker-0 lat=27ms" && reLog.lastIndex === 0) ok++;

		if ("no match here".match(reLog) === null && reLog.lastIndex === 0) ok++;

		// 2. Non-global match returns full match array with captures, index, input.
		const m3 = "svc=worker-7 lat=42ms".match(/svc=([\w-]+)\s+lat=(\d+)ms/);
		if (m3 && m3[0] === "svc=worker-7 lat=42ms" && m3[1] === "worker-7" && m3[2] === "42" && m3.index === 0) ok++;

		// 3. Global + sticky /gy and zero-width /g and Unicode /gu surrogate advancement.
		const mGY = "ab12ab34".match(/ab\d+/gy);
		if (Array.isArray(mGY) && mGY.join(",") === "ab12,ab34") ok++;

		const mZero = "ab".match(/a*/g);
		if (Array.isArray(mZero) && mZero.length === 3 && mZero[0] === "a" && mZero[1] === "" && mZero[2] === "") ok++;

		const mUni = "A\u{1F600}B".match(/(?:)/gu);
		if (Array.isArray(mUni) && mUni.length === 4) ok++;

		// 4. Full-string match reuses input cleanly.
		const mFull = "exact".match(/exact/g);
		if (Array.isArray(mFull) && mFull.length === 1 && mFull[0] === "exact") ok++;

		// 5. Own [Symbol.match] override on RegExp instance.
		const ownRe = /abc/g;
		ownRe[Symbol.match] = function(s) { return ["OWN:" + s]; };
		if ("abc".match(ownRe)[0] === "OWN:abc") ok++;

		// 6. Own [Symbol.match] = undefined falls back to RegExp(String(rx)).
		const disRe = /abc/;
		disRe[Symbol.match] = undefined;
		const mDis = "x/abc/y".match(disRe);
		if (mDis && mDis[0] === "/abc/") ok++;

		// 7. Own exec override must be respected.
		const execRe = /abc/g;
		let execCalls = 0;
		execRe.exec = function(s) {
			execCalls++;
			return RegExp.prototype.exec.call(this, s);
		};
		const mExec = "zabc".match(execRe);
		if (Array.isArray(mExec) && mExec[0] === "abc" && execCalls === 2) ok++;

		// 8. Side-effectful receiver toString mutating exec before execution.
		const sideRe = /foo/g;
		let order = "";
		const recv = {
			toString() {
				order += "T";
				sideRe.exec = function(s) {
					order += "E";
					return RegExp.prototype.exec.call(this, s);
				};
				return "foo";
			}
		};
		const mSide = String.prototype.match.call(recv, sideRe);
		if (Array.isArray(mSide) && mSide[0] === "foo" && order === "TEE") ok++;

		// 9. Monkey-patched and deleted RegExp.prototype[Symbol.match].
		const origSymMatch = RegExp.prototype[Symbol.match];
		try {
			RegExp.prototype[Symbol.match] = function(s) { return ["PROTO:" + s]; };
			if ("abc".match(/abc/g)[0] === "PROTO:abc") ok++;

			delete RegExp.prototype[Symbol.match];
			let delThrew = false;
			try { "x/abc/y".match(/abc/); } catch (e) { delThrew = e instanceof TypeError; }
			if (delThrew) ok++;
		} finally {
			RegExp.prototype[Symbol.match] = origSymMatch;
		}

		// 10. Restored fast path + direct re[Symbol.match](s).
		const mRest = "x1y2".match(/\d/g);
		const mDir = (/\d/g)[Symbol.match]("p9q8");
		if (mRest.join(",") === "1,2" && mDir.join(",") === "9,8") ok++;

		return ok;
	})()`

	for _, zeal := range []uint32{0, 1, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		got, _, err := evalWaveB(t, src, cfg, zeal)
		if err != nil {
			t.Fatalf("GCZeal=%d unexpected error: %v", zeal, err)
		}
		if got != "15" {
			t.Fatalf("GCZeal=%d got %q, want 15", zeal, got)
		}
	}

	// Verify vm.NewDirect produces identical execution results.
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 4 * 1024 * 1024
	vd, err := vm.NewDirect(cfg)
	if err != nil {
		t.Fatalf("NewDirect: %v", err)
	}
	res, err := vd.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("NewDirect Eval: %v", err)
	}
	if vd.ToString(res) != "15" {
		t.Fatalf("NewDirect got %q, want 15", vd.ToString(res))
	}
}
