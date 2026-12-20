package libops_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/vm"
)

func bindRuntime(t *testing.T, cfg libops.Config) (*vm.VM, *libops.Runtime) {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	rt, err := libops.Bind(v, cfg)
	if err != nil {
		t.Fatalf("libops.Bind: %v", err)
	}
	t.Cleanup(func() { rt.Close() })
	return v, rt
}

func evalCatch(t *testing.T, v *vm.VM, expr string) string {
	t.Helper()
	src := `let __m = ""; try { ` + expr + `; __m = "__NO_THROW__"; } catch (e) { __m = String((e && e.message) || e); } __m`
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	gv, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo: %v", err)
	}
	s, _ := gv.(string)
	if s == "__NO_THROW__" {
		t.Fatalf("expected expression to throw: %s", expr)
	}
	return s
}

func assertContainsAny(t *testing.T, got string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if strings.Contains(got, s) {
			return
		}
	}
	t.Fatalf("expected %q to contain one of %q", got, subs)
}

func numOf(t *testing.T, x any) int {
	t.Helper()
	f, ok := x.(float64)
	if !ok {
		t.Fatalf("expected number, got %T (%v)", x, x)
	}
	return int(f)
}

func asMap(t *testing.T, x any) map[string]any {
	t.Helper()
	m, ok := x.(map[string]any)
	if !ok {
		t.Fatalf("expected object, got %T", x)
	}
	return m
}

func asSlice(t *testing.T, x any) []any {
	t.Helper()
	s, ok := x.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", x)
	}
	return s
}

func TestTextHelper(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	// Raw string without outer double-escaping.
	raw := evalScript(t, v, `lib.text("line1\nline2")`).(string)
	if raw != "line1\nline2" {
		t.Fatalf("raw text mismatch: %q", raw)
	}

	// Slice blocks format.
	blocks := evalScript(t, v, `lib.text([{path:"a.go",start:1,end:2,text:"x\ny"},{path:"b.go",start:3,end:4,text:"z"}])`).(string)
	want := "--- a.go:1-2 ---\nx\ny\n\n--- b.go:3-4 ---\nz"
	if blocks != want {
		t.Fatalf("slice blocks mismatch:\n got %q\nwant %q", blocks, want)
	}

	// Object JSON fallback without HTML escaping.
	obj := evalScript(t, v, `lib.text({a:1, html:"<b>&</b>"})`).(string)
	if !strings.Contains(obj, `"a": 1`) || !strings.Contains(obj, `<b>&</b>`) {
		t.Fatalf("json fallback mismatch: %q", obj)
	}
	if strings.Contains(obj, `\u003c`) {
		t.Fatalf("json fallback HTML-escaped: %q", obj)
	}

	// Generic array fallback remains valid JSON.
	arr := evalScript(t, v, `lib.text([1,2])`).(string)
	if !strings.Contains(arr, "[\n  1") {
		t.Fatalf("array fallback mismatch: %q", arr)
	}

	// MaxOutputBytes clamp.
	v2, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, MaxOutputBytes: 5})
	clamped := evalScript(t, v2, `lib.text("abcdefghij")`).(string)
	if clamped != "abcde" {
		t.Fatalf("expected clamp to 5 bytes, got %q", clamped)
	}
}

func TestGrepCountAndMultiGrep(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	res := asMap(t, evalScript(t, v, `lib.grepCount("TODO")`))
	if numOf(t, res["count"]) != 2 || numOf(t, res["files"]) != 2 || res["truncated"].(bool) {
		t.Fatalf("grepCount unexpected: %#v", res)
	}
	if res["query"].(string) != "TODO" {
		t.Fatalf("grepCount query mismatch: %#v", res)
	}

	// (dir, query, opts?) form.
	dirForm := asMap(t, evalScript(t, v, `lib.grepCount("src","TODO")`))
	if numOf(t, dirForm["count"]) != 2 || numOf(t, dirForm["files"]) != 2 {
		t.Fatalf("grepCount dir form unexpected: %#v", dirForm)
	}

	// RegExp query.
	reForm := asMap(t, evalScript(t, v, `lib.grepCount(/TODO/)`))
	if numOf(t, reForm["count"]) != 2 {
		t.Fatalf("grepCount regex unexpected: %#v", reForm)
	}

	// perFile breakdown.
	per := asMap(t, evalScript(t, v, `lib.grepCount("TODO",{perFile:true})`))
	files := asSlice(t, per["files"])
	if len(files) != 2 {
		t.Fatalf("expected 2 perFile entries, got %#v", files)
	}
	first := asMap(t, files[0])
	if first["path"].(string) != "src/engine.go" || numOf(t, first["count"]) != 1 {
		t.Fatalf("perFile first entry mismatch: %#v", first)
	}

	// maxMatches truncation.
	trunc := asMap(t, evalScript(t, v, `lib.grepCount("TODO",{maxMatches:1})`))
	if numOf(t, trunc["count"]) != 1 || !trunc["truncated"].(bool) {
		t.Fatalf("maxMatches truncation mismatch: %#v", trunc)
	}

	// multiGrep order preservation.
	multi := asSlice(t, evalScript(t, v, `lib.multiGrep(["TODO", /engine/])`))
	if len(multi) != 2 {
		t.Fatalf("multiGrep length mismatch: %#v", multi)
	}
	m0 := asMap(t, multi[0])
	m1 := asMap(t, multi[1])
	if numOf(t, m0["totalMatches"]) != 2 || m0["query"].(string) != "TODO" {
		t.Fatalf("multiGrep[0] mismatch: %#v", m0)
	}
	if numOf(t, m1["totalMatches"]) < 1 || m1["query"].(string) != "engine" {
		t.Fatalf("multiGrep[1] mismatch: %#v", m1)
	}

	// Empty queries array.
	empty := asSlice(t, evalScript(t, v, `lib.multiGrep([])`))
	if len(empty) != 0 {
		t.Fatalf("expected empty multiGrep result, got %#v", empty)
	}

	// Invalid regex must surface as an error.
	msg := evalCatch(t, v, `lib.grepCount("[", {isRegex:true})`)
	if msg == "" {
		t.Fatal("expected invalid regex error")
	}
	msg2 := evalCatch(t, v, `lib.multiGrep(["[", "x"], {isRegex:true})`)
	if msg2 == "" {
		t.Fatal("expected invalid regex error from multiGrep")
	}
}

func TestScanFiles(t *testing.T) {
	ws, outside := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	res := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go")`))
	files := asSlice(t, res["files"])
	paths := map[string]bool{}
	for _, f := range files {
		m := asMap(t, f)
		paths[m["path"].(string)] = true
		if numOf(t, m["bytes"]) <= 0 {
			t.Fatalf("expected bytes > 0 for %v", m["path"])
		}
		if numOf(t, m["lines"]) <= 0 {
			t.Fatalf("expected lines > 0 for %v", m["path"])
		}
	}
	if !paths["src/engine.go"] || !paths["src/util.go"] {
		t.Fatalf("expected go files, got %#v", paths)
	}
	if numOf(t, res["totalFiles"]) != len(files) || res["truncated"].(bool) {
		t.Fatalf("scanFiles metadata mismatch: %#v", res)
	}

	// previewLines
	prev := asMap(t, evalScript(t, v, `lib.scanFiles("src/engine.go",{previewLines:2})`))
	pf := asSlice(t, prev["files"])
	if len(pf) != 1 {
		t.Fatalf("preview scan mismatch: %#v", prev)
	}
	pm := asMap(t, pf[0])
	preview := pm["preview"].(string)
	if !strings.Contains(preview, "package engine") || strings.Contains(preview, "TODO") {
		t.Fatalf("preview content mismatch: %q", preview)
	}

	// path array input
	arr := asMap(t, evalScript(t, v, `lib.scanFiles(["src/util.go","docs/SPEC.md"])`))
	af := asSlice(t, arr["files"])
	if len(af) != 2 {
		t.Fatalf("path-array scan mismatch: %#v", arr)
	}
	if asMap(t, af[0])["path"].(string) != "docs/SPEC.md" || asMap(t, af[1])["path"].(string) != "src/util.go" {
		t.Fatalf("expected sorted paths, got %#v", af)
	}

	// binary NUL skip
	bin := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.dat")`))
	if numOf(t, bin["totalFiles"]) != 0 || len(asSlice(t, bin["files"])) != 0 {
		t.Fatalf("expected binary skip, got %#v", bin)
	}

	// maxFiles cap
	capped := asMap(t, evalScript(t, v, `lib.scanFiles("**/*",{maxFiles:1})`))
	if numOf(t, capped["totalFiles"]) != 1 || !capped["truncated"].(bool) {
		t.Fatalf("maxFiles cap mismatch: %#v", capped)
	}

	// maxBytes skip
	vSmall, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, MaxBytes: 16})
	big := asMap(t, evalScript(t, vSmall, `lib.scanFiles("src/engine.go")`))
	if numOf(t, big["totalFiles"]) != 0 {
		t.Fatalf("expected file exceeding MaxBytes to be skipped, got %#v", big)
	}

	// sandbox escapes
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles(["../outside/secret.txt"])`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles(["escape_dir/secret.txt"])`), "escapes workspace", "symlink")
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles([`+jsQuote(filepath.Join(outside, "secret.txt"))+`])`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles("../outside/*")`), "escapes workspace", "sandbox")
}

func TestScanFilesCallback(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	// Callback form: (src, file) => val, collects non-null/non-undefined.
	cb := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.go", (src, file) => src.includes("TODO") ? file : null)`))
	if numOf(t, cb["scanned"]) != 2 || numOf(t, cb["matched"]) != 2 || cb["truncated"].(bool) {
		t.Fatalf("scanFiles callback metadata mismatch: %#v", cb)
	}
	if !reflect.DeepEqual(asSlice(t, cb["results"]), []any{"src/engine.go", "src/util.go"}) {
		t.Fatalf("scanFiles callback results mismatch: %#v", cb["results"])
	}

	// Falsy non-null/non-undefined results (0, false, "") are retained; undefined is skipped.
	falsy := asMap(t, evalScript(t, v, `lib.scanFiles("src/*.go", (src, file) => file.endsWith("engine.go") ? 0 : undefined)`))
	if numOf(t, falsy["scanned"]) != 2 || numOf(t, falsy["matched"]) != 1 || !reflect.DeepEqual(asSlice(t, falsy["results"]), []any{float64(0)}) {
		t.Fatalf("scanFiles callback falsy handling mismatch: %#v", falsy)
	}

	// cwd + limit options.
	limited := asMap(t, evalScript(t, v, `lib.scanFiles("*.go", (src, file) => ({ file, len: src.length }), { cwd: "src", limit: 1 })`))
	if numOf(t, limited["scanned"]) != 1 || numOf(t, limited["matched"]) != 1 || !limited["truncated"].(bool) {
		t.Fatalf("scanFiles callback cwd/limit mismatch: %#v", limited)
	}
	r0 := asMap(t, asSlice(t, limited["results"])[0])
	if r0["file"].(string) != "src/engine.go" || numOf(t, r0["len"]) <= 0 {
		t.Fatalf("scanFiles callback cwd entry mismatch: %#v", r0)
	}

	// Binary and oversized files are skipped without invoking callback.
	bin := asMap(t, evalScript(t, v, `lib.scanFiles("**/*.dat", (src, file) => file)`))
	if numOf(t, bin["scanned"]) != 0 || numOf(t, bin["matched"]) != 0 {
		t.Fatalf("scanFiles callback binary skip mismatch: %#v", bin)
	}
	vSmall, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, MaxBytes: 16})
	big := asMap(t, evalScript(t, vSmall, `lib.scanFiles("src/engine.go", (src, file) => file)`))
	if numOf(t, big["scanned"]) != 0 || numOf(t, big["matched"]) != 0 {
		t.Fatalf("scanFiles callback maxBytes skip mismatch: %#v", big)
	}

	// Sandbox escapes fail closed.
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles("*.go", (s, f) => f, { cwd: "../outside" })`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.scanFiles("../outside/*", (s, f) => f)`), "escapes workspace", "sandbox")
}

func jsQuote(s string) string {
	// Minimal JS string literal quoting for test paths.
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestBatchReplaceDryRun(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, rt := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: false})

	res := asMap(t, evalScript(t, v, `lib.batchReplace("src/*.go","TODO","DONE")`))
	if numOf(t, res["filesChanged"]) != 2 || numOf(t, res["replacements"]) != 2 {
		t.Fatalf("batchReplace counts mismatch: %#v", res)
	}
	if res["applied"].(bool) {
		t.Fatal("batchReplace must not apply by default")
	}
	diff := res["diff"].(string)
	if !strings.Contains(diff, "--- a/src/engine.go") ||
		!strings.Contains(diff, "+++ b/src/engine.go") ||
		!strings.Contains(diff, "// DONE: optimize loop") ||
		!strings.Contains(diff, "-") || !strings.Contains(diff, "+") {
		t.Fatalf("unexpected unified diff:\n%s", diff)
	}

	// Disk untouched in dry-run mode.
	disk, err := os.ReadFile(filepath.Join(ws, "src", "engine.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(disk), "TODO") {
		t.Fatal("dry-run batchReplace mutated disk")
	}

	paths := rt.StagedPaths()
	want := []string{"src/engine.go", "src/util.go"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("StagedPaths mismatch: got %v want %v", paths, want)
	}
	if !strings.Contains(rt.StagedDiff(), "--- a/src/engine.go") {
		t.Fatalf("StagedDiff missing engine diff: %q", rt.StagedDiff())
	}

	// StagedPaths returns a copy.
	paths[0] = "mutated"
	if got := rt.StagedPaths(); !reflect.DeepEqual(got, want) {
		t.Fatalf("StagedPaths not defensive copy: %v", got)
	}

	rt.DiscardStaged()
	if len(rt.StagedPaths()) != 0 || rt.StagedDiff() != "" {
		t.Fatalf("DiscardStaged did not clear: %v %q", rt.StagedPaths(), rt.StagedDiff())
	}
}

func TestBatchReplaceFailClosed(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, rt := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: false})
	orig, _ := os.ReadFile(filepath.Join(ws, "src", "engine.go"))

	msg := evalCatch(t, v, `lib.batchReplace("src/*.go","TODO","DONE",{apply:true})`)
	if !strings.Contains(msg, "disabled") {
		t.Fatalf("expected ErrDisabled message, got %q", msg)
	}
	if len(rt.StagedPaths()) != 0 {
		t.Fatalf("apply:true must fail before staging, got %v", rt.StagedPaths())
	}
	after, _ := os.ReadFile(filepath.Join(ws, "src", "engine.go"))
	if string(after) != string(orig) {
		t.Fatal("apply:true with AllowWrite=false modified disk")
	}

	// Stage dry-run then attempt direct CommitStaged.
	evalScript(t, v, `lib.batchReplace("src/*.go","TODO","DONE")`)
	if len(rt.StagedPaths()) != 2 {
		t.Fatalf("expected 2 staged paths, got %v", rt.StagedPaths())
	}
	err := rt.CommitStaged()
	if err == nil || !errors.Is(err, libops.ErrDisabled) {
		t.Fatalf("expected ErrDisabled from CommitStaged, got %v", err)
	}
	after2, _ := os.ReadFile(filepath.Join(ws, "src", "engine.go"))
	if string(after2) != string(orig) {
		t.Fatal("CommitStaged with AllowWrite=false modified disk")
	}
	if len(rt.StagedPaths()) != 2 {
		t.Fatalf("failed commit should preserve staging, got %v", rt.StagedPaths())
	}
	rt.DiscardStaged()
}

func TestBatchReplaceCommitAllowWrite(t *testing.T) {
	t.Run("applyTrueCommitsAtomically", func(t *testing.T) {
		ws, _ := setupWorkspace(t)
		v, rt := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: true})
		utilPath := filepath.Join(ws, "src", "util.go")
		if err := os.Chmod(utilPath, 0o600); err != nil {
			t.Fatal(err)
		}

		res := asMap(t, evalScript(t, v, `lib.batchReplace("src/*.go","TODO","DONE",{apply:true})`))
		if !res["applied"].(bool) || numOf(t, res["filesChanged"]) != 2 {
			t.Fatalf("expected applied commit, got %#v", res)
		}
		disk, _ := os.ReadFile(utilPath)
		if !strings.Contains(string(disk), "DONE") || strings.Contains(string(disk), "TODO") {
			t.Fatalf("disk not updated: %q", disk)
		}
		info, err := os.Stat(utilPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode not preserved: got %o want 600", info.Mode().Perm())
		}
		if len(rt.StagedPaths()) != 0 {
			t.Fatalf("staging not cleared after commit: %v", rt.StagedPaths())
		}
		// No residual temp files in directory.
		ents, _ := os.ReadDir(filepath.Join(ws, "src"))
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".libcm-staged-") {
				t.Fatalf("residual temp file: %s", e.Name())
			}
		}
	})

	t.Run("allowWriteWithoutApplyStagesUntilCommit", func(t *testing.T) {
		ws, _ := setupWorkspace(t)
		v, rt := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: true})
		enginePath := filepath.Join(ws, "src", "engine.go")

		res := asMap(t, evalScript(t, v, `lib.batchReplace("src/engine.go","TODO","DONE")`))
		if res["applied"].(bool) {
			t.Fatal("expected apply=false to stage only")
		}
		disk, _ := os.ReadFile(enginePath)
		if !strings.Contains(string(disk), "TODO") {
			t.Fatal("staged-only batchReplace mutated disk")
		}
		if len(rt.StagedPaths()) != 1 {
			t.Fatalf("expected 1 staged path, got %v", rt.StagedPaths())
		}
		if err := rt.CommitStaged(); err != nil {
			t.Fatalf("CommitStaged: %v", err)
		}
		disk2, _ := os.ReadFile(enginePath)
		if !strings.Contains(string(disk2), "DONE") {
			t.Fatalf("CommitStaged did not persist change: %q", disk2)
		}
		if len(rt.StagedPaths()) != 0 {
			t.Fatalf("staging not cleared: %v", rt.StagedPaths())
		}
	})
}

func TestBatchReplaceRegexAndCaps(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: false})
	writeTestFile(t, filepath.Join(ws, "src", "re.txt"), "foo foo foo\n")

	res := asMap(t, evalScript(t, v, `lib.batchReplace("src/re.txt", /foo/, "$")`))
	if numOf(t, res["replacements"]) != 3 || numOf(t, res["filesChanged"]) != 1 {
		t.Fatalf("regex replacements mismatch: %#v", res)
	}
	if !strings.Contains(res["diff"].(string), "+$ $ $") {
		t.Fatalf("literal '$' replacement missing from diff:\n%s", res["diff"])
	}
	disk, _ := os.ReadFile(filepath.Join(ws, "src", "re.txt"))
	if string(disk) != "foo foo foo\n" {
		t.Fatalf("dry-run mutated disk: %q", disk)
	}

	// maxFiles cap
	capped := asMap(t, evalScript(t, v, `lib.batchReplace("src/*.go","TODO","DONE",{maxFiles:1})`))
	if numOf(t, capped["filesChanged"]) != 1 {
		t.Fatalf("maxFiles cap mismatch: %#v", capped)
	}

	// File exceeding MaxBytes is skipped, never partially written.
	writeTestFile(t, filepath.Join(ws, "src", "huge.txt"), strings.Repeat("TODO ", 50))
	vSmall, rtSmall := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: true, MaxBytes: 20})
	skipped := asMap(t, evalScript(t, vSmall, `lib.batchReplace("src/huge.txt","TODO","DONE",{apply:true})`))
	if numOf(t, skipped["filesChanged"]) != 0 || numOf(t, skipped["replacements"]) != 0 {
		t.Fatalf("oversized file should be skipped: %#v", skipped)
	}
	huge, _ := os.ReadFile(filepath.Join(ws, "src", "huge.txt"))
	if !strings.Contains(string(huge), "TODO") {
		t.Fatal("oversized file was partially written")
	}
	if len(rtSmall.StagedPaths()) != 0 {
		t.Fatalf("oversized file staged: %v", rtSmall.StagedPaths())
	}

	// Diff clamped to MaxOutputBytes.
	vClamp, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: false, MaxOutputBytes: 40})
	clamped := asMap(t, evalScript(t, vClamp, `lib.batchReplace("src/engine.go","TODO","DONE")`))
	if len(clamped["diff"].(string)) > 40 {
		t.Fatalf("diff not clamped: len=%d", len(clamped["diff"].(string)))
	}
}

func TestStagedConcurrency(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, rt := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowWrite: false})
	evalScript(t, v, `lib.batchReplace("src/*.go","TODO","DONE")`)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				switch (id + i) % 4 {
				case 0:
					_ = rt.StagedPaths()
				case 1:
					_ = rt.StagedDiff()
				case 2:
					if err := rt.CommitStaged(); err == nil || !errors.Is(err, libops.ErrDisabled) {
						t.Errorf("expected ErrDisabled, got %v", err)
					}
				case 3:
					rt.DiscardStaged()
				}
			}
		}(g)
	}
	wg.Wait()
}

type rwCall struct {
	dir  string
	args []string
}

type fakeRipwire struct {
	mu    sync.Mutex
	calls []rwCall
	fn    func(dir string, args []string) (string, string, error)
}

func (f *fakeRipwire) RunRipwire(ctx context.Context, dir string, args []string) (string, string, error) {
	cp := append([]string(nil), args...)
	f.mu.Lock()
	f.calls = append(f.calls, rwCall{dir: dir, args: cp})
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(dir, cp)
	}
	return "", "", nil
}

func (f *fakeRipwire) lastCall() rwCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return rwCall{}
	}
	return f.calls[len(f.calls)-1]
}

func TestRWInspectConnectMultiCheck(t *testing.T) {
	ws, _ := setupWorkspace(t)
	realWS, _ := filepath.EvalSymlinks(ws)

	runner := &fakeRipwire{fn: func(dir string, args []string) (string, string, error) {
		if len(args) > 0 {
			switch {
			case strings.HasPrefix(args[0], "--expand="):
				return "<legend>noise</legend><symbol>RunEngine</symbol>", "", nil
			case strings.HasPrefix(args[0], "--connect="):
				return "<key>noise</key>edge", "", nil
			case args[0] == "--quality-delta":
				if strings.HasSuffix(filepath.ToSlash(dir), "/docs") {
					return "", "boom", errors.New("check failed")
				}
				return "<legend>x</legend>ok", "", nil
			}
		}
		return "", "", nil
	}}

	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, RipwireRunner: runner})

	insp := asMap(t, evalScript(t, v, `lib.rw.inspect("RunEngine")`))
	out := insp["output"].(string)
	if !strings.Contains(out, "<symbol>RunEngine</symbol>") || strings.Contains(out, "<legend>") {
		t.Fatalf("inspect legend not stripped: %q", out)
	}
	call := runner.lastCall()
	if call.dir != realWS || len(call.args) != 1 || call.args[0] != "--expand=RunEngine" {
		t.Fatalf("inspect call mismatch: %#v", call)
	}

	inspDir := asMap(t, evalScript(t, v, `lib.rw.inspect("RunEngine","src")`))
	if inspDir["dir"].(string) != "src" {
		t.Fatalf("inspect dir mismatch: %#v", inspDir)
	}
	if runner.lastCall().dir != filepath.Join(realWS, "src") {
		t.Fatalf("inspect subdir not resolved: %#v", runner.lastCall())
	}

	conn := asMap(t, evalScript(t, v, `lib.rw.connect(["A","B"])`))
	if !strings.Contains(conn["output"].(string), "edge") || strings.Contains(conn["output"].(string), "<key>") {
		t.Fatalf("connect output mismatch: %#v", conn)
	}
	if !reflect.DeepEqual(asSlice(t, conn["symbols"]), []any{"A", "B"}) || conn["path"].(string) != "." {
		t.Fatalf("connect shape mismatch: %#v", conn)
	}
	call = runner.lastCall()
	if len(call.args) != 1 || call.args[0] != "--connect=A,B" {
		t.Fatalf("connect args mismatch: %#v", call)
	}
	connMulti := asMap(t, evalScript(t, v, `lib.rw.connect(["A","B","C","D"],"src")`))
	if connMulti["path"].(string) != "src" || !reflect.DeepEqual(asSlice(t, connMulti["symbols"]), []any{"A", "B", "C", "D"}) {
		t.Fatalf("connect multi-symbol mismatch: %#v", connMulti)
	}
	if call := runner.lastCall(); len(call.args) != 1 || call.args[0] != "--connect=A,B,C,D" {
		t.Fatalf("connect multi-symbol args mismatch: %#v", call)
	}
	// Up to 16 symbols accepted; 17 rejected.
	conn16 := asMap(t, evalScript(t, v, `lib.rw.connect(["s1","s2","s3","s4","s5","s6","s7","s8","s9","s10","s11","s12","s13","s14","s15","s16"])`))
	if len(asSlice(t, conn16["symbols"])) != 16 {
		t.Fatalf("connect 16 symbols mismatch: %#v", conn16)
	}
	connPos := asMap(t, evalScript(t, v, `lib.rw.connect("A","B","src")`))
	if connPos["path"].(string) != "src" || runner.lastCall().dir != filepath.Join(realWS, "src") {
		t.Fatalf("connect positional dir mismatch: %#v", runner.lastCall())
	}

	// Validation.
	assertContainsAny(t, evalCatch(t, v, `lib.rw.inspect("")`), "must not be empty")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.inspect("-bad")`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.connect(["","B"])`), "must not be empty")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.connect(["-A","B"])`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.connect(["A"])`), "2 to 16")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.connect(["s1","s2","s3","s4","s5","s6","s7","s8","s9","s10","s11","s12","s13","s14","s15","s16","s17"])`), "2 to 16")

	// multiCheck: per-item failure does not abort the batch.
	multi := asSlice(t, evalScript(t, v, `lib.rw.multiCheck(["src","docs"])`))
	if len(multi) != 2 {
		t.Fatalf("multiCheck length mismatch: %#v", multi)
	}
	m0 := asMap(t, multi[0])
	m1 := asMap(t, multi[1])
	if !m0["ok"].(bool) || m0["dir"].(string) != "src" {
		t.Fatalf("multiCheck[0] mismatch: %#v", m0)
	}
	if m1["ok"].(bool) {
		t.Fatalf("multiCheck[1] should fail: %#v", m1)
	}
	if _, ok := m1["error"]; !ok {
		t.Fatalf("multiCheck[1] missing error field: %#v", m1)
	}

	// MaxFiles cap on multiCheck.
	vCap, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, RipwireRunner: runner, MaxFiles: 1})
	capped := asSlice(t, evalScript(t, vCap, `lib.rw.multiCheck(["src","docs"])`))
	if len(capped) != 1 {
		t.Fatalf("expected multiCheck cap to 1, got %d", len(capped))
	}

	// Sandbox escape fails the entire call.
	assertContainsAny(t, evalCatch(t, v, `lib.rw.multiCheck(["../outside"])`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.inspect("X","../outside")`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.rw.connect(["A","B"],"../outside")`), "escapes workspace", "sandbox")

	// Disabled when Ripwire is not configured.
	vOff, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})
	assertContainsAny(t, evalCatch(t, vOff, `lib.rw.inspect("X")`), "disabled")
	assertContainsAny(t, evalCatch(t, vOff, `lib.rw.connect(["A","B"])`), "disabled")
	assertContainsAny(t, evalCatch(t, vOff, `lib.rw.multiCheck(["src"])`), "disabled")
}

func haveGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func setupGitWorkspace(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(ws, "src", "util.go"), "package p\nfunc A() {}\n")
	writeTestFile(t, filepath.Join(ws, "src", "engine.go"), "package p\nfunc B() {}\n")
	runGit(t, ws, "init", "-b", "main")
	runGit(t, ws, "config", "user.email", "test@example.com")
	runGit(t, ws, "config", "user.name", "Test")
	runGit(t, ws, "add", "-A")
	runGit(t, ws, "commit", "-m", "init")
	return ws
}

func TestGitParityHelpers(t *testing.T) {
	haveGit(t)
	ws := setupGitWorkspace(t)
	realWS, _ := filepath.EvalSymlinks(ws)

	// Modify a tracked file in the working tree.
	writeTestFile(t, filepath.Join(ws, "src", "util.go"), "package p\nfunc A() { /* changed */ }\n")

	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowGit: true})

	d := asMap(t, evalScript(t, v, `lib.git.diff()`))
	if d["empty"].(bool) || d["truncated"].(bool) || !strings.Contains(d["diff"].(string), "src/util.go") {
		t.Fatalf("git.diff default mismatch: %#v", d)
	}
	if !strings.Contains(d["diff"].(string), "diff --git") {
		t.Fatalf("git.diff output not a diff: %#v", d)
	}

	stat := asMap(t, evalScript(t, v, `lib.git.diff(".",{stat:true})`))
	if !strings.Contains(stat["diff"].(string), "src/util.go") {
		t.Fatalf("git.diff --stat mismatch: %#v", stat)
	}

	byPath := asMap(t, evalScript(t, v, `lib.git.diff(".",{path:"src/util.go"})`))
	if byPath["empty"].(bool) || !strings.Contains(byPath["diff"].(string), "src/util.go") {
		t.Fatalf("git.diff path mismatch: %#v", byPath)
	}
	byPaths := asMap(t, evalScript(t, v, `lib.git.diff(".",{ref:"HEAD",paths:["src/util.go","src/engine.go"]})`))
	if byPaths["empty"].(bool) || !strings.Contains(byPaths["diff"].(string), "src/util.go") {
		t.Fatalf("git.diff ref+paths mismatch: %#v", byPaths)
	}
	otherPath := asMap(t, evalScript(t, v, `lib.git.diff(".",{path:"src/engine.go"})`))
	if !otherPath["empty"].(bool) {
		t.Fatalf("git.diff path should be empty for unchanged file: %#v", otherPath)
	}

	// changedFiles: status mode, base/ref mode, staged mode.
	wantCF := []any{map[string]any{"status": "M", "path": "src/util.go"}}
	cf := asMap(t, evalScript(t, v, `lib.git.changedFiles()`))
	if !reflect.DeepEqual(asSlice(t, cf["files"]), wantCF) || cf["truncated"].(bool) {
		t.Fatalf("changedFiles status mismatch: %#v", cf)
	}
	cfBase := asMap(t, evalScript(t, v, `lib.git.changedFiles(".",{base:"HEAD"})`))
	if !reflect.DeepEqual(asSlice(t, cfBase["files"]), wantCF) || cfBase["truncated"].(bool) {
		t.Fatalf("changedFiles base mismatch: %#v", cfBase)
	}
	cfRef := asMap(t, evalScript(t, v, `lib.git.changedFiles(".",{ref:"HEAD"})`))
	if !reflect.DeepEqual(asSlice(t, cfRef["files"]), wantCF) {
		t.Fatalf("changedFiles ref mismatch: %#v", cfRef)
	}

	runGit(t, ws, "add", "src/util.go")
	staged := asMap(t, evalScript(t, v, `lib.git.diff(".",{staged:true})`))
	if staged["empty"].(bool) || !strings.Contains(staged["diff"].(string), "changed") {
		t.Fatalf("git.diff staged mismatch: %#v", staged)
	}
	cached := asMap(t, evalScript(t, v, `lib.git.diff(".",{cached:true})`))
	if cached["empty"].(bool) {
		t.Fatalf("git.diff cached mismatch: %#v", cached)
	}
	cfStaged := asMap(t, evalScript(t, v, `lib.git.changedFiles(".",{staged:true})`))
	if !reflect.DeepEqual(asSlice(t, cfStaged["files"]), wantCF) {
		t.Fatalf("changedFiles staged mismatch: %#v", cfStaged)
	}

	wtRes := asMap(t, evalScript(t, v, `lib.git.worktrees()`))
	wts := asSlice(t, wtRes["worktrees"])
	if len(wts) < 1 || wtRes["truncated"].(bool) {
		t.Fatalf("expected at least one worktree, got %#v", wtRes)
	}
	wt := asMap(t, wts[0])
	if wt["path"].(string) != realWS {
		t.Fatalf("worktree path mismatch: %#v (want %s)", wt, realWS)
	}
	if wt["branch"].(string) != "main" || wt["head"].(string) == "" {
		t.Fatalf("worktree branch/head mismatch: %#v", wt)
	}
	if wt["bare"].(bool) || wt["detached"].(bool) || wt["locked"].(bool) || wt["prunable"].(bool) {
		t.Fatalf("worktree boolean flags mismatch: %#v", wt)
	}

	// Flag injection base/ref are rejected.
	assertContainsAny(t, evalCatch(t, v, `lib.git.diff(".",{base:"--output=/tmp/x"})`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.git.diff(".",{ref:"--output=/tmp/x"})`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.git.changedFiles(".",{base:"--output=/tmp/x"})`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.git.changedFiles(".",{ref:"--output=/tmp/x"})`), "must not start")

	// Sandbox escapes for dir and opts.path / opts.paths.
	assertContainsAny(t, evalCatch(t, v, `lib.git.diff("../outside")`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.git.diff(".",{path:"../outside/secret.txt"})`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.git.diff(".",{paths:["src/util.go","../outside/secret.txt"]})`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.git.changedFiles("../outside")`), "escapes workspace", "sandbox")
	assertContainsAny(t, evalCatch(t, v, `lib.git.worktrees("../outside")`), "escapes workspace", "sandbox")

	// Disabled without AllowGit / GitRunner.
	vOff, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})
	assertContainsAny(t, evalCatch(t, vOff, `lib.git.diff()`), "disabled")
	assertContainsAny(t, evalCatch(t, vOff, `lib.git.worktrees()`), "disabled")
	assertContainsAny(t, evalCatch(t, vOff, `lib.git.changedFiles()`), "disabled")
}

type gitCall struct {
	dir  string
	args []string
}

type fakeGit struct {
	mu    sync.Mutex
	calls []gitCall
	out   string
	err   error
}

func (f *fakeGit) RunGit(ctx context.Context, dir string, args []string) (string, string, error) {
	cp := append([]string(nil), args...)
	f.mu.Lock()
	f.calls = append(f.calls, gitCall{dir: dir, args: cp})
	out, err := f.out, f.err
	f.mu.Unlock()
	if err != nil {
		return "", "fake stderr", err
	}
	return out, "", nil
}

func (f *fakeGit) lastCall() gitCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return gitCall{}
	}
	return f.calls[len(f.calls)-1]
}

func TestGitParityHelpersMock(t *testing.T) {
	ws, _ := setupWorkspace(t)
	realWS, _ := filepath.EvalSymlinks(ws)
	runner := &fakeGit{}
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, GitRunner: runner})

	evalScript(t, v, `lib.git.diff()`)
	call := runner.lastCall()
	if call.dir != realWS || !reflect.DeepEqual(call.args, []string{"diff", "--no-ext-diff", "--no-textconv"}) {
		t.Fatalf("diff argv mismatch: %#v", call)
	}

	evalScript(t, v, `lib.git.diff("src",{staged:true,stat:true,ref:"HEAD~1",paths:["src/util.go","src/engine.go"]})`)
	call = runner.lastCall()
	wantArgs := []string{"diff", "--no-ext-diff", "--no-textconv", "--cached", "--stat", "HEAD~1", "--", "util.go", "engine.go"}
	if call.dir != filepath.Join(realWS, "src") || !reflect.DeepEqual(call.args, wantArgs) {
		t.Fatalf("diff opts argv mismatch: %#v want %v", call, wantArgs)
	}

	evalScript(t, v, `lib.git.changedFiles()`)
	call = runner.lastCall()
	if !reflect.DeepEqual(call.args, []string{"status", "--porcelain"}) {
		t.Fatalf("changedFiles status argv mismatch: %#v", call.args)
	}

	evalScript(t, v, `lib.git.changedFiles(".",{staged:true,ref:"main"})`)
	call = runner.lastCall()
	wantCF := []string{"diff", "--no-ext-diff", "--no-textconv", "--name-status", "--cached", "main"}
	if !reflect.DeepEqual(call.args, wantCF) {
		t.Fatalf("changedFiles diff argv mismatch: %#v want %v", call.args, wantCF)
	}

	evalScript(t, v, `lib.git.worktrees()`)
	call = runner.lastCall()
	if !reflect.DeepEqual(call.args, []string{"worktree", "list", "--porcelain"}) {
		t.Fatalf("worktrees argv mismatch: %#v", call.args)
	}

	// Deterministic post-processing of fake output.
	runner.out = "M\tb.txt\nA\ta.txt\nM\tb.txt\n"
	got := asMap(t, evalScript(t, v, `lib.git.changedFiles(".",{staged:true})`))
	wantDiffCF := []any{
		map[string]any{"status": "A", "path": "a.txt"},
		map[string]any{"status": "M", "path": "b.txt"},
	}
	if !reflect.DeepEqual(asSlice(t, got["files"]), wantDiffCF) || got["truncated"].(bool) {
		t.Fatalf("changedFiles unique/sorted mismatch: %#v", got)
	}
	runner.out = " M b.txt\n?? a.txt\n M b.txt\n"
	got2 := asMap(t, evalScript(t, v, `lib.git.changedFiles()`))
	wantStatusCF := []any{
		map[string]any{"status": "??", "path": "a.txt"},
		map[string]any{"status": "M", "path": "b.txt"},
	}
	if !reflect.DeepEqual(asSlice(t, got2["files"]), wantStatusCF) || got2["truncated"].(bool) {
		t.Fatalf("changedFiles status parse mismatch: %#v", got2)
	}

	// worktrees locked / prunable parsing.
	runner.out = "worktree /repo/main\nHEAD 1111\nbranch refs/heads/main\n\nworktree /repo/wt1\nHEAD 2222\ndetached\nlocked reason here\nprunable gitdir missing\n"
	wtOut := asMap(t, evalScript(t, v, `lib.git.worktrees()`))
	wtList := asSlice(t, wtOut["worktrees"])
	if len(wtList) != 2 || wtOut["truncated"].(bool) {
		t.Fatalf("worktrees parse count mismatch: %#v", wtOut)
	}
	wt1 := asMap(t, wtList[1])
	if !wt1["detached"].(bool) || !wt1["locked"].(bool) || !wt1["prunable"].(bool) {
		t.Fatalf("worktrees locked/prunable mismatch: %#v", wt1)
	}

	// stdout clamped to MaxOutputBytes sets truncated: true.
	runner.out = strings.Repeat("x", 100)
	vClamp, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, GitRunner: runner, MaxOutputBytes: 10})
	clamped := asMap(t, evalScript(t, vClamp, `lib.git.diff()`))
	if len(clamped["diff"].(string)) > 10 || !clamped["truncated"].(bool) {
		t.Fatalf("git.diff output not clamped/truncated: %#v", clamped)
	}
}

func TestRWGrepArgOrders(t *testing.T) {
	ws, _ := setupWorkspace(t)
	realWS, _ := filepath.EvalSymlinks(ws)
	srcDir := filepath.Join(realWS, "src")
	runner := &fakeRipwire{fn: func(string, []string) (string, string, error) { return "hit", "", nil }}
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, RipwireRunner: runner})

	cases := []struct {
		name, script, wantDir, wantQuery string
	}{
		{"query only", `lib.rw.grep("TODO")`, realWS, "TODO"},
		{"canonical", `lib.rw.grep("TODO", "src")`, srcDir, "TODO"},
		{"reversed", `lib.rw.grep("src", "TODO")`, srcDir, "TODO"},
		{"reversed+opts", `lib.rw.grep("src", "TODO", { limit: 15 })`, srcDir, "TODO"},
		{"reversed dot", `lib.rw.grep(".", "TODO")`, realWS, "TODO"},
		{"opts.path", `lib.rw.grep("TODO", { path: "src" })`, srcDir, "TODO"},
		{"opts.dir", `lib.rw.grep("TODO", { dir: "src" })`, srcDir, "TODO"},
		{"both paths", `lib.rw.grep("docs", "src")`, srcDir, "docs"},
	}
	for _, tc := range cases {
		res := asMap(t, evalScript(t, v, tc.script))
		call := runner.lastCall()
		if call.dir != tc.wantDir || !reflect.DeepEqual(call.args, []string{"--grep=" + tc.wantQuery}) || res["query"] != tc.wantQuery {
			t.Fatalf("%s: call=%#v res=%#v", tc.name, call, res)
		}
	}
}
