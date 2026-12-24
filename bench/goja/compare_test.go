package gojabench

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dop251/goja"
	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func newLibcmVM(b *testing.B) (*vm.VM, libcm.Config) {
	b.Helper()
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 16 * 1024 * 1024
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	return v, cfg
}

func BenchmarkColdStart_Eval(b *testing.B) {
	const src = "1 + 1"
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 16 * 1024 * 1024
	cfg.FuelLimit = 10_000_000

	b.Run("libcm", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			v, err := vm.New(cfg)
			if err != nil {
				b.Fatalf("vm.New: %v", err)
			}
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rt := goja.New()
			if _, err := rt.RunString(src); err != nil {
				b.Fatalf("RunString: %v", err)
			}
		}
	})
}

func BenchmarkArithmeticLoop_100k(b *testing.B) {
	const src = `
		var sum = 0;
		for (var i = 0; i < 100000; i++) {
			sum = (sum + i * 3) - (i >> 1);
		}
		sum;
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("arith.js", src, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkClosureLoop_100(b *testing.B) {
	const src = `
		(function() {
			const fns = [];
			for (let i = 0; i < 100; i++) {
				fns.push(() => i * 2);
			}
			let total = 0;
			for (let i = 0; i < fns.length; i++) {
				total += fns[i]();
			}
			return total;
		})();
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("closure.js", src, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkJSON_RoundTrip(b *testing.B) {
	const src = `
		(function() {
			const raw = '{"id":12345,"name":"codemode-task","tags":["go","vm","arena","gc"],"meta":{"ok":true,"count":42,"ratio":0.75,"nested":{"a":1,"b":2,"c":3,"d":4}},"items":[{"k":"x","v":10},{"k":"y","v":20},{"k":"z","v":30}]}';
			const parsed = JSON.parse(raw);
			return JSON.stringify(parsed);
		})();
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("json.js", src, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkRegExp_Match500(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&sb, "line-%d: item-%d:status_%d\n", i, i*7, i%5)
	}
	src := fmt.Sprintf(`
		(function() {
			const lines = %q.split("\n");
			const re = /item-(\d+):(\w+)/;
			let hits = 0;
			for (let i = 0; i < lines.length; i++) {
				const m = re.exec(lines[i]);
				if (m) hits += m[1].length;
			}
			return hits;
		})();
	`, sb.String())
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("regexp.js", src, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkObjectChurn_1k(b *testing.B) {
	const src = `
		(function() {
			let acc = 0;
			for (let i = 0; i < 1000; i++) {
				const obj = { id: i, tag: "k", val: i * 2 };
				acc += obj.val;
			}
			return acc;
		})();
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		if _, err := v.Eval(src, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			if _, err := v.Eval(src, opts); err != nil {
				b.Fatalf("Eval: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		prog, err := goja.Compile("churn.js", src, true)
		if err != nil {
			b.Fatalf("Compile: %v", err)
		}
		if _, err := rt.RunProgram(prog); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := rt.RunProgram(prog); err != nil {
				b.Fatalf("RunProgram: %v", err)
			}
		}
	})
}

func BenchmarkHostBridge_MapRoundTrip(b *testing.B) {
	payload := map[string]any{
		"id":    12345,
		"name":  "codemode-task",
		"ok":    true,
		"tags":  []any{"go", "vm", "arena", "gc"},
		"items": []any{map[string]any{"k": "a", "v": 10}, map[string]any{"k": "b", "v": 20}},
	}
	const src = `
		(function(input) {
			return {
				id: input.id,
				count: input.tags.length,
				total: input.items[0].v + input.items[1].v,
				ok: input.ok,
			};
		})
	`
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	limits := host.DefaultConvertLimits()

	b.Run("libcm", func(b *testing.B) {
		v, cfg := newLibcmVM(b)
		fnVal, err := v.Eval(src, opts)
		if err != nil {
			b.Fatalf("Eval fn: %v", err)
		}
		v.SetGlobal("__transform", fnVal)
		callSrc := `__transform(__input)`
		argVal, err := host.GoToValue(v, payload, limits)
		if err != nil {
			b.Fatalf("GoToValue: %v", err)
		}
		v.SetGlobal("__input", argVal)
		if _, err := v.Eval(callSrc, opts); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v.ResetFuel(cfg.FuelLimit)
			arg, err := host.GoToValue(v, payload, limits)
			if err != nil {
				b.Fatalf("GoToValue: %v", err)
			}
			v.SetGlobal("__input", arg)
			res, err := v.Eval(callSrc, opts)
			if err != nil {
				b.Fatalf("Eval: %v", err)
			}
			if _, err := host.ValueToGo(v, res, limits); err != nil {
				b.Fatalf("ValueToGo: %v", err)
			}
		}
	})

	b.Run("goja", func(b *testing.B) {
		rt := goja.New()
		fnVal, err := rt.RunString(src)
		if err != nil {
			b.Fatalf("RunString: %v", err)
		}
		fn, ok := goja.AssertFunction(fnVal)
		if !ok {
			b.Fatal("expected function")
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := fn(goja.Undefined(), rt.ToValue(payload))
			if err != nil {
				b.Fatalf("call: %v", err)
			}
			_ = res.Export()
		}
	})
}
