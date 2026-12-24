package libops_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/vm"
)

type stubGitRunner struct {
	out string
}

func (s stubGitRunner) RunGit(_ context.Context, _ string, _ []string) (string, string, error) {
	return s.out, "", nil
}

type stubRWRunner struct {
	out string
}

func (s stubRWRunner) RunRipwire(_ context.Context, _ string, _ []string) (string, string, error) {
	return s.out, "", nil
}

func buildLibopsBaseImage(t testing.TB) (*vm.BaseImage, *libops.BaseSlots) {
	t.Helper()
	var slots *libops.BaseSlots
	img, err := vm.BuildBaseImageWithInit(libcm.DefaultConfig(), func(v *vm.VM) error {
		var err error
		slots, err = libops.PrepareBaseImage(v)
		return err
	})
	if err != nil {
		t.Fatalf("BuildBaseImageWithInit(PrepareBaseImage): %v", err)
	}
	if slots.SlotCount() != 45 {
		t.Fatalf("expected 45 libops host slots, got %d", slots.SlotCount())
	}
	return img, slots
}

func TestLibops_PrepareBaseImageAndBindSlotsParity(t *testing.T) {
	ws, _ := setupWorkspace(t)
	img, slots := buildLibopsBaseImage(t)

	cfg := libops.DefaultConfig(ws)
	cfg.GitRunner = stubGitRunner{out: "## main\n M src/engine.go\n"}
	cfg.RipwireRunner = stubRWRunner{out: "<map><f p=\"src/engine.go\"/></map>"}

	// Legacy Bind VM
	vLegacy, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	legacyRT, err := libops.Bind(vLegacy, cfg)
	if err != nil {
		t.Fatalf("libops.Bind: %v", err)
	}

	defer legacyRT.Close()

	// Pooled BaseImage + BindSlots VM
	vSlots, err := vm.NewFromBase(img, libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.NewFromBase: %v", err)
	}
	beforeUsed := vSlots.Arena().UsedBytes()
	beforeSteps := vSlots.StepCount()
	slotsRT, err := libops.BindSlots(vSlots, slots, cfg)
	if err != nil {
		t.Fatalf("libops.BindSlots: %v", err)
	}
	defer slotsRT.Close()
	if got := vSlots.Arena().UsedBytes(); got != beforeUsed {
		t.Fatalf("BindSlots allocated arena bytes: before=%d after=%d", beforeUsed, got)
	}
	if got := vSlots.StepCount(); got != beforeSteps {
		t.Fatalf("BindSlots executed JS steps: before=%d after=%d", beforeSteps, got)
	}

	script := `
		const files = lib.glob("**/*.go");
		const read = lib.read("src/engine.go", { startLine: 1, endLine: 3 });
		const toc = lib.toc("docs/SPEC.md");
		const hits = lib.grepSummary("TODO", { path: "src" });
		const cnt = lib.grepCount("TODO", { path: "src" });
		const slices = lib.slices([{ path: "src/engine.go", start: 1, end: 2 }]);
		const picked = lib.pick(slices, ["path", "start", "end"]);
		const groupedKey = lib.groupBy(picked, "start");
		const groupedFn = lib.groupBy([1, 2, 3, 4], x => x % 2 === 0 ? "even" : "odd");
		const deduped = lib.dedupe([1, 2, 1, 3, 2], x => x);
		const batched = lib.batch([1, 2, 3], (x, i) => x + i);
		const scannedMeta = lib.scanFiles("**/*.go");
		const scannedCB = lib.scanFiles("**/*.go", (src, p) => src.includes("TODO") ? p : null);
		const gitSt = lib.git.status(".");
		const rwOr = lib.rw.orient(".");
		const staged = lib.batchReplace("**/*.go", "TODO", "DONE");
		return lib.compact({
			files,
			read,
			toc,
			hits,
			cnt,
			groupedKey,
			groupedFn,
			deduped,
			batched,
			scannedMeta,
			scannedCB,
			gitBranch: gitSt.branch,
			rwEmpty: rwOr === "",
			stagedFiles: staged.filesChanged,
			trunc: lib.truncate("abcdef", 4),
			headTail: lib.headTail("a\nb\nc\nd", { head: 1, tail: 1 }),
			numbered: lib.numberLines("a\nb")
		});
	`

	vSlots.SetProfileMode(vm.ProfileDetailed)
	st1, res1, err := vLegacy.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st1 != vm.StatusDone {
		t.Fatalf("legacy RunAsync: status=%v err=%v", st1, err)
	}
	st2, res2, err := vSlots.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st2 != vm.StatusDone {
		t.Fatalf("slots RunAsync: status=%v err=%v", st2, err)
	}

	got1, err := host.ValueToGo(vLegacy, res1, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo legacy: %v", err)
	}
	got2, err := host.ValueToGo(vSlots, res2, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo slots: %v", err)
	}
	if !reflect.DeepEqual(got1, got2) {
		t.Fatalf("parity mismatch:\nlegacy=%#v\nslots =%#v", got1, got2)
	}

	// Verify profiler attributes lib.* host slot names cleanly.
	prof := vSlots.ProfileSnapshot(10, 50)
	seen := map[string]bool{}
	for _, hc := range prof.HostCalls {
		seen[hc.Name] = true
	}
	for _, want := range []string{"lib.glob", "lib.read", "lib.grepSummary", "lib.git.status", "lib.rw.orient"} {
		if !seen[want] {
			t.Fatalf("expected profiler to record %q, got %+v", want, prof.HostCalls)
		}
	}

	// Verify ResetFromBase clears all slots fail-closed (ErrUnboundHostSlot).
	if err := vSlots.ResetFromBase(img, libcm.DefaultConfig()); err != nil {
		t.Fatalf("ResetFromBase: %v", err)
	}
	_, _, err = vSlots.RunAsync(`return lib.glob("**/*.go");`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if !errors.Is(err, vm.ErrUnboundHostSlot) {
		t.Fatalf("expected vm.ErrUnboundHostSlot after ResetFromBase without BindSlots, got %v", err)
	}
}

func TestLibops_ScanFilesDeclarativeFastPath(t *testing.T) {
	ws, outside := setupWorkspace(t)
	v := newBoundVM(t, libops.DefaultConfig(ws))

	// 1. String literal pattern (case-sensitive by default)
	res := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go", { pattern: "TODO" })`))
	if numOf(t, res["scanned"]) < 2 || numOf(t, res["matched"]) < 1 || numOf(t, res["totalMatches"]) < 1 {
		t.Fatalf("unexpected declarative scanFiles result: %#v", res)
	}
	results := asSlice(t, res["results"])
	first := asMap(t, results[0])
	if first["path"] == "" || numOf(t, first["count"]) < 1 || len(asSlice(t, first["matches"])) < 1 {
		t.Fatalf("unexpected declarative file result: %#v", first)
	}

	// 2. Case-insensitive string pattern
	resCI := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go", { pattern: "todo", caseSensitive: false })`))
	if numOf(t, resCI["totalMatches"]) != numOf(t, res["totalMatches"]) {
		t.Fatalf("caseSensitive:false mismatch: got=%v want=%v", resCI["totalMatches"], res["totalMatches"])
	}
	resCS := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go", { pattern: "todo" })`))
	if numOf(t, resCS["matched"]) != 0 {
		t.Fatalf("expected case-sensitive lowercase 'todo' to match 0 files, got %#v", resCS)
	}

	// 3. RegExp pattern + maxMatches cap
	resRx := asMap(t, evalScript(t, v, `lib.scanFiles("**/*", { pattern: /func\s+\w+/i, maxMatches: 1 })`))
	if numOf(t, resRx["totalMatches"]) != 1 || !resRx["truncated"].(bool) {
		t.Fatalf("expected maxMatches:1 truncation, got %#v", resRx)
	}

	// 4. Sandbox escape still fails closed
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles("../outside/*", { pattern: "secret" })`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles([`+jsQuote(filepath.Join(outside, "secret.txt"))+`], { pattern: "secret" })`), "escapes workspace", "sandbox")

	// 5. JS callback mode remains intact
	resCB := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go", (src, p) => src.includes("TODO") ? p : null)`))
	if numOf(t, resCB["matched"]) != numOf(t, res["matched"]) {
		t.Fatalf("callback mode mismatch: cb=%#v decl=%#v", resCB, res)
	}
}

func TestLibops_PooledSlotsConcurrentWorkspaceIsolationRace(t *testing.T) {
	base := t.TempDir()
	wsA := filepath.Join(base, "wsA")
	wsB := filepath.Join(base, "wsB")
	if err := os.MkdirAll(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "id.txt"), []byte("TENANT_A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "id.txt"), []byte("TENANT_B"), 0o644); err != nil {
		t.Fatal(err)
	}

	img, slots := buildLibopsBaseImage(t)
	unit, err := compiler.Compile(`return lib.read("id.txt");`, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			ws, want := wsA, "TENANT_A"
			if gid%2 == 1 {
				ws, want = wsB, "TENANT_B"
			}
			cfg := libcm.DefaultConfig()
			v, err := vm.NewFromBase(img, cfg)
			if err != nil {
				errCh <- err
				return
			}
			for i := 0; i < 30; i++ {
				if i > 0 {
					if err := v.ResetFromBase(img, cfg); err != nil {
						errCh <- err
						return
					}
				}
				rt, err := libops.BindSlots(v, slots, libops.DefaultConfig(ws))
				if err != nil {
					errCh <- err
					return
				}
				if err := v.StartCompiled(unit); err != nil {
					rt.Close()
					errCh <- err
					return
				}
				st, res, err := v.Step()
				rt.Close()
				if err != nil || st != vm.StatusDone {
					errCh <- fmt.Errorf("g%d i%d: status=%v err=%v", gid, i, st, err)
					return
				}
				if got := v.ToString(res); got != want {
					errCh <- fmt.Errorf("workspace leak: got %q want %q", got, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func BenchmarkLibops_AgentPipeline_PooledSlots(b *testing.B) {
	base := b.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "docs"), 0o755); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		p := filepath.Join(ws, "src", fmt.Sprintf("mod%d.go", i))
		content := fmt.Sprintf("package mod\n// TODO: check %d\nfunc F%d() int { return %d }\n", i, i, i)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "docs", "GUIDE.md"), []byte("# Guide\n## Setup\nSteps.\n## API\nEndpoints.\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	script := `
		const files = lib.glob("**/*.go");
		const toc = lib.toc("docs/GUIDE.md");
		const hits = lib.grepSummary("TODO", { path: "src" });
		const slices = lib.slices(hits.files.slice(0, 3).map(f => ({ path: f.path, start: 1, end: 3 })));
		const picked = lib.pick(slices, ["path", "start", "end"]);
		const grouped = lib.groupBy(picked, "start");
		return lib.compact({ files: files.length, toc: toc.length, hits: hits.totalMatches, grouped });
	`

	img, slots := buildLibopsBaseImage(b)
	unit, err := compiler.Compile(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		b.Fatal(err)
	}
	vmCfg := libcm.DefaultConfig()
	opCfg := libops.DefaultConfig(ws)
	v, err := vm.NewFromBase(img, vmCfg)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.ResetFromBase(img, vmCfg); err != nil {
			b.Fatal(err)
		}
		rt, err := libops.BindSlots(v, slots, opCfg)
		if err != nil {
			b.Fatal(err)
		}
		if err := v.StartCompiled(unit); err != nil {
			rt.Close()
			b.Fatal(err)
		}
		status, _, err := v.Step()
		rt.Close()
		if err != nil || status != vm.StatusDone {
			b.Fatalf("pipeline failed: status=%v err=%v", status, err)
		}
	}
}
