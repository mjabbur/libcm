package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func TestWave2_JSONStringifyKeyCacheGCAndEscapes(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	v, err := vm.NewDirect(cfg)
	if err != nil {
		t.Fatalf("NewDirect: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	setup := `(() => {
		globalThis.objs = [];
		const bs = String.fromCharCode(92);
		const key = 'k' + String.fromCharCode(8) + String.fromCharCode(12) + String.fromCharCode(13) + String.fromCharCode(10) + String.fromCharCode(9);
		const obj = {};
		obj[key] = 'v';
		globalThis.esc = JSON.stringify(obj);
		const want = '{"k' + bs + 'b' + bs + 'f' + bs + 'r' + bs + 'n' + bs + 't":"v"}';
		if (esc !== want) throw new Error('escape mismatch: ' + esc);
		for (let i = 0; i < 40; i++) objs.push({ alpha: i, beta: 'b' + i, gamma: (i % 3) === 0, delta: { nested: i * 2, tag: 'k' + i } });
		return JSON.stringify(objs).length;
	})()`
	if _, err := v.Eval(setup, opts); err != nil {
		t.Fatalf("setup Eval: %v", err)
	}
	firstVal, err := v.Eval(`JSON.stringify(objs)`, opts)
	if err != nil {
		t.Fatalf("first stringify: %v", err)
	}
	first := v.ToString(firstVal)
	v.CollectGC()
	secondVal, err := v.Eval(`JSON.stringify(objs)`, opts)
	if err != nil {
		t.Fatalf("second stringify: %v", err)
	}
	if second := v.ToString(secondVal); second != first {
		t.Fatalf("stringify changed across GC")
	}
	check, err := v.Eval(`JSON.parse(JSON.stringify(objs)).length === 40 && JSON.stringify(JSON.parse(esc)) === esc`, opts)
	if err != nil {
		t.Fatalf("roundtrip check: %v", err)
	}
	if !check.IsBool() || !check.AsBool() {
		t.Fatalf("JSON roundtrip check failed: %v", v.ToString(check))
	}
}

func TestWave2_LiteralPlanPrefixColdBuildAndGCZeal(t *testing.T) {
	const src = `(() => {
		const a = [];
		for (let i = 0; i < 1000; i++) a.push({ id: i, name: "item_" + i, active: (i & 1) === 0, score: i * 1.5, group: i % 7, tag: "v1" });
		let ok = 0;
		if (a.length === 1000 && a[0].name === "item_0" && a[999].name === "item_999" && a[999].active === false && a[998].group === 4 && a[999].score === 1498.5) ok++;
		const b = [];
		for (let i = -3; i <= 3; i++) b.push({ n: "v" + i });
		for (let i = 9998; i < 10002; i++) b.push({ n: "v" + i });
		if (b[0].n === "v-3" && b[3].n === "v0" && b[6].n === "v3" && b[7].n === "v9998" && b[10].n === "v10001") ok++;
		const m = new Map();
		for (let i = 0; i < 1000; i++) m.set("item_" + i, i);
		if (m.get("item_0") === 0 && m.get("item_999") === 999) ok++;
		return ok;
	})()`
	for _, zeal := range []uint32{0, 1, 7} {
		cfg := libcm.DefaultConfig()
		cfg.MemoryLimitBytes = 4 * 1024 * 1024
		cfg.FuelLimit = 50_000_000
		v, err := vm.NewDirect(cfg)
		if err != nil {
			t.Fatalf("NewDirect: %v", err)
		}
		v.SetGCZeal(zeal)
		res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
		if err != nil {
			t.Fatalf("GCZeal=%d Eval: %v", zeal, err)
		}
		if got := v.ToString(res); got != "3" {
			t.Fatalf("GCZeal=%d got %q, want 3", zeal, got)
		}
	}
}

func TestWave2_RegExpMatchRespectsPrototypeExecOverride(t *testing.T) {
	const src = `(() => {
		let ok = 0;
		const origExec = RegExp.prototype.exec;
		let calls = 0;
		try {
			RegExp.prototype.exec = function(s) { calls++; return origExec.call(this, s); };
			const m1 = "a1b2".match(/[0-9]/g);
			if (Array.isArray(m1) && m1.join(",") === "1,2" && calls > 0) ok++;
			calls = 0;
			const m2 = (/[0-9]+/g)[Symbol.match]("x12y345");
			if (Array.isArray(m2) && m2.join(",") === "12,345" && calls > 0) ok++;
		} finally {
			RegExp.prototype.exec = origExec;
		}
		const m3 = "a1b2".match(/[0-9]/g);
		if (Array.isArray(m3) && m3.join(",") === "1,2") ok++;
		return ok;
	})()`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 50_000_000
	v, err := vm.NewDirect(cfg)
	if err != nil {
		t.Fatalf("NewDirect: %v", err)
	}
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if got := v.ToString(res); got != "3" {
		t.Fatalf("got %q, want 3", got)
	}
}
