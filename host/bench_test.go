package host_test

import (
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func benchmarkPayload() any {
	items := make([]any, 16)
	for i := range items {
		items[i] = map[string]any{
			"id":     i,
			"name":   "item-name",
			"active": i%2 == 0,
			"score":  float64(i) * 1.25,
			"tags":   []string{"go", "vm", "arena"},
		}
	}
	return map[string]any{
		"ok":    true,
		"count": 16,
		"ratio": 0.75,
		"empty": nil,
		"title": "codemode-payload",
		"meta": host.OrderedObject{
			{Key: "version", Value: 3},
			{Key: "mode", Value: "async"},
			{Key: "nested", Value: map[string]any{"a": 1, "b": "two", "c": false}},
		},
		"items": items,
	}
}

func BenchmarkHost_GoToValue(b *testing.B) {
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	payload := benchmarkPayload()
	lim := host.DefaultConvertLimits()

	if _, err := host.GoToValue(v, payload, lim); err != nil {
		b.Fatalf("warmup GoToValue: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.ResetFuel(cfg.FuelLimit)
		val, err := host.GoToValue(v, payload, lim)
		if err != nil {
			b.Fatalf("GoToValue: %v", err)
		}
		_ = val
	}
}

func BenchmarkHost_ValueToGo(b *testing.B) {
	cfg := libcm.DefaultConfig()
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	val, err := v.Eval(`({
		ok: true,
		count: 16,
		ratio: 0.75,
		empty: null,
		title: "codemode-payload",
		meta: {
			version: 3,
			mode: "async",
			nested: { a: 1, b: "two", c: false }
		},
		items: Array.from({ length: 16 }, (_, i) => ({
			id: i,
			name: "item-name",
			active: i % 2 === 0,
			score: i * 1.25,
			tags: ["go", "vm", "arena"]
		}))
	})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		b.Fatalf("Eval: %v", err)
	}
	lim := host.DefaultConvertLimits()

	if _, err := host.ValueToGo(v, val, lim); err != nil {
		b.Fatalf("warmup ValueToGo: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := host.ValueToGo(v, val, lim)
		if err != nil {
			b.Fatalf("ValueToGo: %v", err)
		}
		_ = out
	}
}
