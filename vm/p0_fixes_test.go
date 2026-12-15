package vm_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func TestP02_LargeJSONFilterMapStringifyNoCorruption(t *testing.T) {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 64 * 1024 * 1024
	cfg.MaxOutputBytes = 8 * 1024 * 1024
	cfg.FuelLimit = 500_000_000

	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}

	// Build a ~603 KiB JSON payload of objects to trigger GC compaction during parse/filter/map/stringify.
	var sb strings.Builder
	sb.WriteString(`{"items":[`)
	pad := strings.Repeat("x", 180)
	for i := 0; i < 2000; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb,
			`{"id":%d,"name":"user_%d","active":true,"score":%.2f,"pad":"%s","tags":["a","b","c"]}`,
			i, i, float64(i)*1.5, pad,
		)
	}
	sb.WriteString(`]}`)
	raw := sb.String()
	t.Logf("payload bytes = %d", len(raw))

	// Script allocates inside filter callback to force GC compaction while filter holds el.
	src := fmt.Sprintf(`
		// Create dead garbage before parsing so parsed objects sit at high offsets and move on GC compaction.
		let junk = [];
		for (let j = 0; j < 2000; j++) {
			junk.push({ a: j, b: "dead_payload_" + j });
		}
		const data = JSON.parse(%q);
		junk = null;
		const filtered = data.items.filter((item) => {
			// Allocate transient strings/objects to provoke GC compaction during filter.
			let s = item.pad;
			for (let k = 0; k < 20; k++) {
				s = item.name + ":" + k + ":" + item.pad;
			}
			return item.active && s.length > 0;
		});
		const mapped = filtered.map((item) => ({
			id: item.id,
			name: item.name,
			score: item.score,
			tagCount: item.tags ? item.tags.length : -1,
		}));
		const out = JSON.stringify(mapped);
		const check = JSON.parse(out);
		let bad = [];
		for (let i = 0; i < check.length; i++) {
			const it = check[i];
			if (it === null || typeof it !== "object" || typeof it.id !== "number" || it.id !== i || it.tagCount !== 3) {
				bad.push(i + ":" + JSON.stringify(it));
				if (bad.length >= 5) break;
			}
		}
		bad.length === 0 ? "ok:" + check.length : "BAD:" + bad.join(" | ");
	`, raw)

	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	got := v.Arena().ReadString(res.RefOffset())
	t.Logf("result=%q gcCount=%d used=%d", got, v.Arena().GCCount(), v.Arena().UsedBytes())
	if got != "ok:2000" {
		t.Fatalf("corrupted output: %s", got)
	}
}

func TestP02_FilterAndFindWithGCCompaction(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase: %v", err)
	}
	// Register a helper that forces GC compaction by allocating garbage or calling CollectGC.
	src := `
		let junk = [];
		for (let i = 0; i < 500; i++) junk.push({ a: i, s: "junk_" + i + "_".repeat(200) });
		const arr = [];
		for (let i = 0; i < 50; i++) arr.push({ id: i, tag: "item_" + i });
		junk = null;
		const filtered = arr.filter((el, idx) => {
			if (idx === 17) {
				// Force GC compaction right while filter holds el.
				for (let k = 0; k < 400; k++) {
					const tmp = { x: k, s: "g".repeat(2000) };
				}
			}
			return true;
		});
		let junk2 = [];
		for (let i = 0; i < 500; i++) junk2.push({ a: i, s: "junk2_" + i + "_".repeat(200) });
		const arr2 = [];
		for (let i = 0; i < 50; i++) arr2.push({ id: i, tag: "find_" + i });
		junk2 = null;
		const found = arr2.find((el, idx) => {
			if (idx === 17) {
				for (let k = 0; k < 400; k++) {
					const tmp = { x: k, s: "h".repeat(2000) };
				}
				return true;
			}
			return false;
		});
		JSON.stringify([filtered[17], found]);
	`
	res, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	got := v.Arena().ReadString(res.RefOffset())
	want := `[{"id":17,"tag":"item_17"},{"id":17,"tag":"find_17"}]`
	t.Logf("result = %s (gcCount=%d)", got, v.Arena().GCCount())
	if got != want {
		t.Fatalf("CORRUPTED filter/find result: got %s, want %s", got, want)
	}
}

func TestP1_BaseImageNativesImmutabilityAndReuse(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := vm.BuildBaseImage(cfg)
	if err != nil {
		t.Fatalf("BuildBaseImage: %v", err)
	}
	v1, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase v1: %v", err)
	}
	v2, err := vm.NewFromBase(img, cfg)
	if err != nil {
		t.Fatalf("NewFromBase v2: %v", err)
	}
	if err := v1.RegisterHostFunc("hostFn", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		return value.Int32(101), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc v1: %v", err)
	}
	if err := v2.RegisterHostFunc("hostFn", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		return value.Int32(202), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc v2: %v", err)
	}
	r1, err := v1.Eval(`hostFn()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || int(r1.AsFloat64()) != 101 {
		t.Fatalf("v1 hostFn = %v, err=%v; want 101", r1, err)
	}
	r2, err := v2.Eval(`hostFn()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || int(r2.AsFloat64()) != 202 {
		t.Fatalf("v2 hostFn = %v, err=%v; want 202", r2, err)
	}
	// Reset v1 and register a new host function; ensure no cross-talk and BaseImage stays clean.
	if err := v1.ResetFromBase(img, cfg); err != nil {
		t.Fatalf("ResetFromBase v1: %v", err)
	}
	if err := v1.RegisterHostFunc("hostFn", func(_ *vm.VM, _ []value.Value) (value.Value, error) {
		return value.Int32(303), nil
	}); err != nil {
		t.Fatalf("RegisterHostFunc v1 after reset: %v", err)
	}
	r1b, err := v1.Eval(`hostFn()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || int(r1b.AsFloat64()) != 303 {
		t.Fatalf("v1 after reset hostFn = %v, err=%v; want 303", r1b, err)
	}
	r2b, err := v2.Eval(`hostFn()`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil || int(r2b.AsFloat64()) != 202 {
		t.Fatalf("v2 after v1 reset hostFn = %v, err=%v; want 202", r2b, err)
	}
}
