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

func runScriptBenchmark(b *testing.B, src, want string) {
	b.Helper()
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	// Warm compile cache and validate expected result.
	res, err := v.Eval(src, opts)
	if err != nil {
		b.Fatalf("warmup Eval: %v", err)
	}
	if got := v.ToString(res); got != want {
		b.Fatalf("warmup result = %q, want %q", got, want)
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

func BenchmarkVM_ObjectPropLoop(b *testing.B) {
	const src = `(() => {
		let acc = 0;
		for (let i = 0; i < 200; i++) {
			const obj = {
				id: i,
				name: "item-" + (i & 15),
				kind: "node",
				region: "us-east",
				active: (i & 1) === 0,
				count: i * 3,
				weight: (i % 7) + 1,
				tag: "v1"
			};
			obj.count += obj.weight;
			obj.tag = obj.name;
			obj.active = !obj.active;
			acc += obj.id + obj.count + obj.weight + obj.tag.length + obj.region.length + (obj.active ? 1 : 0);
		}
		return acc;
	})()`
	runScriptBenchmark(b, src, "83960")
}

func BenchmarkVM_ArrayPipeline(b *testing.B) {
	const src = `(() => {
		const rows = [];
		for (let i = 0; i < 100; i++) {
			rows.push({
				id: i,
				group: i % 4,
				score: (i * 17) % 100,
				active: (i % 3) !== 0,
				label: "rec_" + i
			});
		}
		return rows
			.filter(r => r.active && r.score >= 25)
			.map(r => ({ id: r.id, weighted: r.score * (r.group + 1), tag: r.label }))
			.reduce((acc, item) => acc + item.weighted + item.tag.length, 0);
	})()`
	runScriptBenchmark(b, src, "8364")
}

func BenchmarkVM_StringAndRegExp(b *testing.B) {
	const src = `(() => {
		const lines = [];
		for (let i = 0; i < 50; i++) {
			lines.push("  2026-12-19T08:00:" + (i < 10 ? "0" + i : i) + "Z [WARN] svc=worker-" + (i % 5) + " lat=" + (12 + i * 3) + "ms msg=retry_ok  ");
		}
		const reLine = /^(\d{4}-\d{2}-\d{2}T[\d:]+Z)\s+\[(\w+)\]\s+svc=([\w-]+)\s+lat=(\d+)ms\s+msg=(\w+)$/;
		const reWarn = /\[WARN\]/;
		const reSpaces = /\s+/g;
		let total = 0;
		for (let i = 0; i < lines.length; i++) {
			const trimmed = lines[i].trim();
			if (!reWarn.test(trimmed)) continue;
			const m = reLine.exec(trimmed);
			if (m) {
				const parts = m[3].split("-");
				const cleaned = trimmed.replace(reSpaces, "_");
				total += Number(m[4]) + parts.length + cleaned.length;
			}
		}
		return total;
	})()`
	runScriptBenchmark(b, src, "7495")
}

func BenchmarkVM_PromiseMicrotasks(b *testing.B) {
	const src = `(() => {
		async function step(n) {
			const a = await Promise.resolve(n + 1);
			const b = await Promise.resolve(a * 2);
			return b;
		}
		async function run() {
			const tasks = [];
			for (let i = 0; i < 20; i++) {
				tasks.push(step(i));
			}
			const vals = await Promise.all(tasks);
			let sum = 0;
			for (let i = 0; i < vals.length; i++) {
				sum += vals[i];
			}
			return sum;
		}
		globalThis.__benchPromiseSum = -1;
		run().then(v => { globalThis.__benchPromiseSum = v; });
		return 0;
	})()`
	cfg := libcm.DefaultConfig()
	cfg.FuelLimit = 100_000_000
	v, err := vm.New(cfg)
	if err != nil {
		b.Fatalf("vm.New: %v", err)
	}
	opts := compiler.CompileOptions{Mode: compiler.ModeScript}
	// Warm compile cache and validate that microtasks drained to completion.
	if _, err := v.Eval(src, opts); err != nil {
		b.Fatalf("warmup Eval: %v", err)
	}
	if pending := v.PendingMicrotaskCount(); pending != 0 {
		b.Fatalf("warmup PendingMicrotaskCount = %d, want 0", pending)
	}
	res, err := v.Eval("globalThis.__benchPromiseSum", opts)
	if err != nil {
		b.Fatalf("warmup check Eval: %v", err)
	}
	if got := v.ToString(res); got != "420" {
		b.Fatalf("warmup promise sum = %q, want %q", got, "420")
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

func BenchmarkVM_MapSetLookup(b *testing.B) {
	const src = `(() => {
		const m = new Map();
		const s = new Set();
		for (let i = 0; i < 200; i++) {
			const k = "k" + i;
			m.set(k, i * 3);
			s.add(k);
		}
		let sum = 0;
		for (let i = 0; i < 200; i++) {
			const k = "k" + i;
			if (s.has(k) && m.has(k)) {
				sum += m.get(k);
			}
		}
		for (const [k, v] of m) {
			if (s.has(k)) {
				sum += v & 7;
			}
		}
		for (const k of s) {
			sum += k.length;
		}
		return sum;
	})()`
	runScriptBenchmark(b, src, "61090")
}
