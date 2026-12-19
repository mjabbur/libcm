package vm

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

func TestWaveC_JSONKeyCacheAndSinglePassStringify(t *testing.T) {
	cfg := libcm.DefaultConfig()
	for _, zeal := range []uint32{0, 7} {
		v, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if zeal > 0 {
			v.SetGCZeal(zeal)
		}
		res, err := v.Eval(`
			const payload = '{"":0,"id":1,"name":"alice","active":true,"very_long_property_key_exceeding_32_bytes_1234567890":"long","10":"ten","2":"two"}';
			let out = "";
			for (let i = 0; i < 8; i++) {
				const obj = JSON.parse(payload);
				out = JSON.stringify(obj);
			}
			const plain = JSON.stringify({ b: 2, a: 1, c: "hi", d: null, e: false });
			const withAcc = JSON.stringify({ get x() { return 9; }, y: 3 });
			out + "|" + plain + "|" + withAcc;
		`, compiler.CompileOptions{})
		if err != nil {
			t.Fatalf("zeal=%d: Eval failed: %v", zeal, err)
		}
		want := `{"2":"two","10":"ten","":0,"id":1,"name":"alice","active":true,"very_long_property_key_exceeding_32_bytes_1234567890":"long"}|{"b":2,"a":1,"c":"hi","d":null,"e":false}|{"x":9,"y":3}`
		got := v.Arena().ReadString(res.RefOffset())
		if got != want {
			t.Fatalf("zeal=%d:\n got: %s\nwant: %s", zeal, got, want)
		}
	}
}

func TestWaveC_JSONKeyCacheFuelParity(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v1, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1.Eval(`JSON.parse('{"alpha":1,"beta":2,"":3}')`, compiler.CompileOptions{}); err != nil {
		t.Fatal(err)
	}
	f1 := v1.FuelUsed()

	// Second call hits persistent jsonKeys cache and must still charge fuel identically.
	v2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v2.Eval(`JSON.parse('{"alpha":1,"beta":2,"":3}'); JSON.parse('{"alpha":1,"beta":2,"":3}');`, compiler.CompileOptions{}); err != nil {
		t.Fatal(err)
	}
	if v2.FuelUsed() <= f1 {
		t.Fatalf("expected second JSON.parse to charge fuel: first=%d two=%d", f1, v2.FuelUsed())
	}
}

func TestWaveC_LazyRegExpScratchReset(t *testing.T) {
	cfg := libcm.DefaultConfig()
	base, err := BuildBaseImage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewFromBase(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if v.reScratch != nil || v.jsonKeys != nil {
		t.Fatalf("expected lazy nil reScratch/jsonKeys on cold VM")
	}
	if err := v.ResetFromBase(base, cfg); err != nil {
		t.Fatal(err)
	}
	res, err := v.Eval(`"a1b2c3".replace(/(\d)/g, "[$1]")`, compiler.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Arena().ReadString(res.RefOffset()); got != "a[1]b[2]c[3]" {
		t.Fatalf("got %q, want a[1]b[2]c[3]", got)
	}
	if v.reScratch == nil {
		t.Fatalf("expected reScratch to be lazily initialized after RegExp use")
	}
	if err := v.ResetFromBase(base, cfg); err != nil {
		t.Fatal(err)
	}
	res2, err := v.Eval(`"x9y8".replace(/(\d)/g, "($1)")`, compiler.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Arena().ReadString(res2.RefOffset()); got != "x(9)y(8)" {
		t.Fatalf("got %q, want x(9)y(8)", got)
	}
}

func TestArrayPrimitiveReceiverBoxingPinGrowth(t *testing.T) {
	cfg := libcm.DefaultConfig()
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	src := `
		Boolean.prototype[0] = "ok";
		Boolean.prototype.length = 1;
		Number.prototype[0] = 7;
		Number.prototype.length = 1;
		const m1 = Array.prototype.map.call(false, function(v, i, o) { return (o instanceof Boolean) && v === "ok" && i === 0; });
		const m2 = Array.prototype.map.call(42, function(v, i, o) { return (o instanceof Number) && v === 7; });
		const f1 = Array.prototype.filter.call(false, function(v, i, o) { return o instanceof Boolean; });
		const r1 = Array.prototype.reduce.call(false, function(acc, v, i, o) { return acc + ((o instanceof Boolean) ? 1 : 0); }, 0);
		const r2 = Array.prototype.reduceRight.call(42, function(acc, v, i, o) { return acc + ((o instanceof Number) ? 1 : 0); }, 0);
		m1[0] && m2[0] && f1.length === 1 && f1[0] === "ok" && r1 === 1 && r2 === 1;
	`
	res, err := v.Eval(src, compiler.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsBool() || !res.AsBool() {
		t.Fatalf("expected primitive receiver boxing to succeed for map/filter/reduce/reduceRight, got %v", res)
	}
}
