package vm_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func BenchmarkVM_LocalArithmetic(b *testing.B) {
	src := `
		let sum = 0;
		for (let i = 0; i < 1000; i++) {
			sum = (sum + i * 3) - (i >> 1);
		}
		sum;
	`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	// Warm compile cache.
	if _, err := v.Eval(src, opts); err != nil {
		b.Fatalf("warmup Eval: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.ResetFuel(cfg.FuelLimit)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("Eval: %v", err)
		}
	}
}

func BenchmarkVM_CapturedLoop(b *testing.B) {
	src := `
		const fns = [];
		for (let i = 0; i < 100; i++) {
			fns.push(() => i * 2);
		}
		let total = 0;
		for (let i = 0; i < fns.length; i++) {
			total += fns[i]();
		}
		total;
	`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	if _, err := v.Eval(src, opts); err != nil {
		b.Fatalf("warmup Eval: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.ResetFuel(cfg.FuelLimit)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("Eval: %v", err)
		}
	}
}

func BenchmarkVM_JSONParseAndStringify(b *testing.B) {
	src := `
		const raw = '{"id":12345,"name":"codemode-task","tags":["go","vm","arena","gc"],"meta":{"ok":true,"count":42,"ratio":0.75,"nested":{"a":1,"b":2,"c":3,"d":4}},"items":[{"k":"x","v":10},{"k":"y","v":20},{"k":"z","v":30}]}';
		const parsed = JSON.parse(raw);
		JSON.stringify(parsed);
	`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	if _, err := v.Eval(src, opts); err != nil {
		b.Fatalf("warmup Eval: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.ResetFuel(cfg.FuelLimit)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("Eval: %v", err)
		}
	}
}

func BenchmarkVM_ColdStart_New(b *testing.B) {
	cfg := libcm.DefaultConfig()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := vm.New(cfg)
		if err != nil {
			b.Fatalf("vm.New: %v", err)
		}
		_ = v
	}
}

func BenchmarkVM_ColdStart_NewFromBase(b *testing.B) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		b.Fatalf("BuildBaseImage: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := vm.NewFromBase(img, cfg)
		if err != nil {
			b.Fatalf("NewFromBase: %v", err)
		}
		_ = v
	}
}
