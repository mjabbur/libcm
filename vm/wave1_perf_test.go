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
