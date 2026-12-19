package vm_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestPerfWave2_JSONPreallocReducesGCCount(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	v.SetGCZeal(0)
	if v.Arena().GCCount() != 0 {
		t.Fatalf("fresh NewFromBase GCCount = %d, want 0", v.Arena().GCCount())
	}

	// Build a medium ~40 KB JSON payload (200 objects with 6 keys each).
	var sb strings.Builder
	sb.WriteString(`{"items":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb,
			`{"id":%d,"name":"user_%d","active":%t,"score":%.2f,"tags":["a","b","c"],"meta":{"tier":%d,"note":"hello, [world] {ok}"}}`,
			i, i, i%2 == 0, float64(i)*1.25, i%5,
		)
	}
	sb.WriteString(`]}`)

	src := fmt.Sprintf(`
		const data = JSON.parse(%q);
		let sum = 0;
		for (let i = 0; i < data.items.length; i++) {
			const it = data.items[i];
			if (it.active) sum += it.id + it.tags.length + it.meta.tier;
		}
		data.items.length + ":" + sum;
	`, sb.String())

	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	got := v.Arena().ReadString(res.RefOffset())
	if !strings.HasPrefix(got, "200:") {
		t.Fatalf("unexpected result %q", got)
	}
	// With count-aware preallocation and 128 KiB dynamic headroom, a ~40 KB
	// payload should trigger at most 1 GC (typically 0).
	if gc := v.Arena().GCCount(); gc > 1 {
		t.Fatalf("expected GCCount <= 1 on medium JSON payload, got %d (used=%d)", gc, v.Arena().UsedBytes())
	}
}

func TestPerfWave2_JSONParseEdgeCases(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	src := `
		// 1. Duplicate keys preserve first insertion order and last value.
		const dup = JSON.parse('{"a":1,"b":2,"a":3,"c":4,"b":5}');
		if (Object.keys(dup).join(",") !== "a,b,c") throw new Error("dup keys order: " + Object.keys(dup).join(","));
		if (dup.a !== 3 || dup.b !== 5 || dup.c !== 4) throw new Error("dup values mismatch");

		// 2. Strings containing delimiter characters ({, }, [, ], commas, escaped quotes and backslashes).
		const tricky = JSON.parse('{"k1":"a,b,{c},[d]","k2":"quote:\\"comma,brace}","k3":"backslash:\\\\","k4":[{},[],{"x":"\\\\\\""}]}');
		if (tricky.k1 !== 'a,b,{c},[d]') throw new Error("k1 mismatch");
		if (tricky.k2 !== 'quote:"comma,brace}') throw new Error("k2 mismatch");
		if (tricky.k3 !== 'backslash:\\') throw new Error("k3 mismatch");
		if (tricky.k4.length !== 3 || tricky.k4[2].x !== '\\"') throw new Error("k4 mismatch");

		// 3. Escaped unicode & surrogate pairs.
		const esc = JSON.parse('{"s":"line1\\nline2\\t\\u0041\\uD83D\\uDE00"}');
		if (esc.s !== "line1\nline2\tA😀") throw new Error("esc mismatch: " + esc.s);

		// 4. Reviver transforming and deleting properties.
		const revived = JSON.parse('{"a":1,"b":2,"nested":{"c":3,"drop":4},"arr":[10,20,30]}', (k, val) => {
			if (k === "drop") return undefined;
			if (typeof val === "number") return val * 10;
			return val;
		});
		if (revived.a !== 10 || revived.b !== 20 || revived.nested.c !== 30) throw new Error("reviver transform failed");
		if ("drop" in revived.nested) throw new Error("reviver delete failed");
		if (revived.arr.join(",") !== "100,200,300") throw new Error("reviver array failed");

		// 5. Malformed JSON still throws SyntaxError (including mismatched delimiters).
		let errs = 0;
		for (const bad of ['[1, 2}', '{"a": 1,]', '{"a": 1,}', '[1, 2,', '{"unterminated']) {
			try {
				JSON.parse(bad);
			} catch (e) {
				if (e.name === "SyntaxError") errs++;
			}
		}
		if (errs !== 5) throw new Error("expected 5 SyntaxErrors, got " + errs);
		"ok";
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if got := v.Arena().ReadString(res.RefOffset()); got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

func TestPerfWave2_JSONParseOOMAndForcedGC(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}

	// Subtest 1: Hard OOM cap is strictly enforced on oversized JSON.
	t.Run("OOMCap", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = img.ArenaBytes() + 24*1024
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		var sb strings.Builder
		sb.WriteByte('[')
		for i := 0; i < 4000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"k":"val_%04d"}`, i)
		}
		sb.WriteByte(']')
		_, err = v.Eval(fmt.Sprintf(`JSON.parse(%q)`, sb.String()), compiler.CompileOptions{Mode: compiler.ModeScript})
		if !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("expected ErrOutOfMemory, got %v", err)
		}
	})

	// Subtest 2: Duplicate-key fallback under tight limit does not spuriously OOM.
	t.Run("DuplicateKeyTightLimit", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = img.ArenaBytes() + 64*1024
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		var sb strings.Builder
		sb.WriteByte('{')
		for i := 0; i < 600; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"same":%d`, i)
		}
		sb.WriteByte('}')
		res, err := v.Eval(fmt.Sprintf(`JSON.parse(%q).same`, sb.String()), compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("unexpected error on duplicate-key tight limit: %v", err)
		}
		if !res.IsNumber() || res.AsFloat64() != 599 {
			t.Fatalf("got %v, want 599", res)
		}
	})

	// Subtest 3: Repeated JSON.parse under tight arena forcing multiple GCs mid-parse.
	t.Run("ForcedGCStress", func(t *testing.T) {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = img.ArenaBytes() + 48*1024
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			t.Fatalf("NewFromBase: %v", err)
		}
		src := `
			const payload = JSON.stringify({
				list: [
					{ id: 1, name: "alpha", nested: { ok: true, arr: [1, 2, 3, 4, 5] } },
					{ id: 2, name: "beta", nested: { ok: false, arr: [6, 7, 8, 9, 10] } },
					{ id: 3, name: "gamma", nested: { ok: true, arr: [11, 12, 13, 14, 15] } }
				]
			});
			let total = 0;
			for (let i = 0; i < 40; i++) {
				const p = JSON.parse(payload);
				total += p.list[0].nested.arr[4] + p.list[2].id;
			}
			total;
		`
		res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("ForcedGCStress Eval: %v", err)
		}
		if !res.IsNumber() || res.AsFloat64() != 320 {
			t.Fatalf("got %v, want 320", res)
		}
		if v.Arena().GCCount() == 0 {
			t.Fatalf("expected >= 1 GC during tight-limit JSON stress")
		}
	})
}

func TestPerfWave2_DirtyBaseCardTableSoundness(t *testing.T) {
	img, err := vm.BuildBaseImage(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = img.ArenaBytes() + 64*1024
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Mutate sealed base-image objects (globalThis, Object.prototype, Array.prototype),
	// delete properties on base objects, allocate garbage, and force multiple GCs.
	src := `
		globalThis.keptObj = { msg: "alive-after-gc", nums: [10, 20, 30] };
		Object.prototype.customBaseProp = { tag: "proto-alive" };
		globalThis.tempBaseProp = { drop: "me" };
		delete globalThis.tempBaseProp;

		let acc = 0;
		for (let i = 0; i < 200; i++) {
			const trash = { s: "garbage_" + i, a: [i, i + 1, i + 2] };
			acc += trash.a[0];
		}
		const check1 = globalThis.keptObj.msg + ":" + globalThis.keptObj.nums.join(",");
		const check2 = ({}).customBaseProp.tag;
		delete Object.prototype.customBaseProp;
		check1 + "|" + check2 + "|" + acc;
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	// Force an explicit GC and verify the returned string and kept globals survive intact.
	v.CollectGC()
	got, err := v.Eval(`globalThis.keptObj.msg + ":" + globalThis.keptObj.nums[2]`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("post-GC Eval: %v", err)
	}
	if s := v.Arena().ReadString(got.RefOffset()); s != "alive-after-gc:30" {
		t.Fatalf("post-GC global corrupted: got %q", s)
	}
	_ = res
	if v.Arena().GCCount() < 2 {
		t.Fatalf("expected >= 2 GCs, got %d", v.Arena().GCCount())
	}

	// Verify PropTableCapForCount invariants.
	for _, tc := range []struct {
		n    uint32
		want uint32
	}{
		{0, 0}, {1, 2}, {2, 4}, {3, 4}, {4, 8}, {6, 8}, {7, 16}, {12, 16}, {13, 32},
	} {
		if got := arena.PropTableCapForCount(tc.n); got != tc.want {
			t.Fatalf("PropTableCapForCount(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}
