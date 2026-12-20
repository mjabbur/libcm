package libops_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/libops"
	"github.com/mjabbur/libcm/vm"
)

func setupWorkspace(t *testing.T) (ws string, outside string) {
	t.Helper()
	base := t.TempDir()
	ws = filepath.Join(base, "ws")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, filepath.Join(outside, "secret.txt"), "TOP_SECRET_DATA\n")
	writeTestFile(t, filepath.Join(ws, "src", "engine.go"), strings.Join([]string{
		"package engine",
		"func RunEngine(x int) int {",
		"\t// TODO: optimize loop",
		"\treturn x * 2",
		"}",
		"func Helper() string {",
		"\treturn \"ok\"",
		"}",
	}, "\n")+"\n")
	writeTestFile(t, filepath.Join(ws, "src", "util.go"), strings.Join([]string{
		"package engine",
		"// TODO: add validation",
		"func Check(s string) bool {",
		"\treturn len(s) > 0",
		"}",
	}, "\n")+"\n")
	writeTestFile(t, filepath.Join(ws, "src", "config.json"), `{"name":"libcm","version":4,"features":["arena","async"]}`)
	writeTestFile(t, filepath.Join(ws, "src", "binary.dat"), "abc\x00defTODOghi")
	writeTestFile(t, filepath.Join(ws, "docs", "SPEC.md"), strings.Join([]string{
		"# Spec Title",
		"Intro line.",
		"",
		"## Architecture",
		"Arena layout details.",
		"```md",
		"# Fake Heading Inside Fence",
		"```",
		"### Memory Model",
		"Deterministic bump allocator.",
		"",
		"## Security",
		"Zero ambient authority.",
		"Strict sandbox confinement.",
	}, "\n")+"\n")

	// Create escaping symlinks inside workspace pointing to outside.
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "escape_file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	return ws, outside
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newBoundVM(t *testing.T, cfg libops.Config) *vm.VM {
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
	return v
}

func evalScript(t *testing.T, v *vm.VM, src string) any {
	t.Helper()
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	goVal, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
	if err != nil {
		t.Fatalf("ValueToGo failed: %v", err)
	}
	return goVal
}

func TestSandboxEscapesFailClosed(t *testing.T) {
	ws, outside := setupWorkspace(t)
	outsideFile := filepath.Join(outside, "secret.txt")
	v := newBoundVM(t, libops.Config{
		WorkspaceRoot: ws,
		AllowGit:      true,
		RipwireRunner: &mockRipwireRunner{},
	})

	cases := []struct {
		name string
		expr string
	}{
		{"relTraversalRead", `lib.read("../outside/secret.txt")`},
		{"nestedTraversalRead", `lib.read("src/../../outside/secret.txt")`},
		{"absOutsideRead", fmt.Sprintf(`lib.read(%q)`, outsideFile)},
		{"symlinkFileEscape", `lib.read("escape_file.txt")`},
		{"symlinkDirEscape", `lib.read("escape_dir/secret.txt")`},
		{"symlinkNonExistentEscape", `lib.read("escape_dir/does_not_exist.txt")`},
		{"globTraversal", `lib.glob("../outside/*")`},
		{"tocTraversal", `lib.toc("../outside/secret.txt")`},
		{"sectionsTraversal", `lib.sections("../outside/secret.txt", "TOP")`},
		{"gitTraversal", `lib.git.status("../outside")`},
		{"rwTraversal", `lib.rw.orient("../outside")`},
		{"readJsonEscape", `lib.readJson("escape_file.txt")`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf(`
				let caught = "";
				try {
					%s;
				} catch (e) {
					caught = e.message || String(e);
				}
				caught;
			`, tc.expr)
			msg := evalScript(t, v, src).(string)
			if msg == "" {
				t.Fatalf("expected sandbox escape error for %s, but call succeeded", tc.expr)
			}
			if !strings.Contains(msg, "escapes workspace root") {
				t.Fatalf("expected sandbox escape message, got %q", msg)
			}
		})
	}

	// Verify glob & tree never leak escaping symlinks even when walking "."
	got := evalScript(t, v, `({ files: lib.glob("."), tree: lib.tree(".") })`).(map[string]any)
	files := got["files"].([]any)
	for _, f := range files {
		s := f.(string)
		if strings.Contains(s, "escape") || strings.Contains(s, "secret") {
			t.Fatalf("glob leaked escaping symlink: %v", files)
		}
	}
	if strings.Contains(got["tree"].(string), "escape") {
		t.Fatalf("tree leaked escaping symlink:\n%s", got["tree"])
	}
}

func TestCapEnforcement(t *testing.T) {
	ws, _ := setupWorkspace(t)
	// Create a big file and multiple files to test caps.
	writeTestFile(t, filepath.Join(ws, "big.txt"), strings.Repeat("MATCH_LINE\n", 100))
	for i := 0; i < 10; i++ {
		writeTestFile(t, filepath.Join(ws, "many", fmt.Sprintf("f%02d.txt", i)), "MATCH_LINE\nMATCH_LINE\n")
	}

	v := newBoundVM(t, libops.Config{
		WorkspaceRoot:  ws,
		MaxBytes:       40,
		MaxFiles:       3,
		MaxMatches:     4,
		MaxOutputBytes: 50,
	})

	// 1. MaxBytes caps read()
	gotRead := evalScript(t, v, `lib.read("big.txt")`).(string)
	if len(gotRead) != 40 {
		t.Fatalf("expected read capped at 40 bytes, got %d", len(gotRead))
	}

	// 2. MaxBytes rejects oversized readJson() fail-closed
	jsonErr := evalScript(t, v, `let m=""; try { lib.readJson("src/config.json"); } catch (e) { m = e.message; } m`).(string)
	if !strings.Contains(jsonErr, "MaxBytes") {
		t.Fatalf("expected MaxBytes error on readJson, got %q", jsonErr)
	}

	// 3. MaxFiles caps glob()
	gotGlob := evalScript(t, v, `lib.glob("many")`).([]any)
	if len(gotGlob) != 3 {
		t.Fatalf("expected glob capped at 3 files, got %d (%v)", len(gotGlob), gotGlob)
	}

	// 4. MaxMatches caps grepSummary() and sets truncated=true
	gotGrep := evalScript(t, v, `lib.grepSummary("MATCH_LINE", { path: "many" })`).(map[string]any)
	if gotGrep["truncated"] != true || gotGrep["totalMatches"].(float64) > 4 {
		t.Fatalf("expected grepSummary capped at 4 matches, got %#v", gotGrep)
	}

	// 5. MaxOutputBytes clamps truncate()
	gotTrunc := evalScript(t, v, `lib.truncate("a".repeat(200), 150)`).(string)
	if len(gotTrunc) > 50 {
		t.Fatalf("expected MaxOutputBytes=50 clamp, got len=%d", len(gotTrunc))
	}
}

func TestPureContextReductionHelpers(t *testing.T) {
	v := newBoundVM(t, libops.DefaultConfig(""))

	src := `
		const t1 = lib.truncate("hello world", 8);
		const t2 = lib.truncate("short", 20);
		const ht = lib.headTail("L1\nL2\nL3\nL4\nL5\nL6", { head: 2, tail: 1 });
		const nl = lib.numberLines("alpha\nbeta", { start: 10, sep: " | " });

		const rows = [
			{ id: 1, meta: { kind: "a" }, v: 10, extra: "x" },
			{ id: 2, meta: { kind: "b" }, v: 20, extra: "y" },
			{ id: 3, meta: { kind: "a" }, v: 30, extra: "z" },
			{ id: 1, meta: { kind: "a" }, v: 99, extra: "dup" },
		];

		const grpKey = lib.groupBy(rows, "meta.kind");
		const grpFn = lib.groupBy(rows, r => r.v >= 20 ? "hi" : "lo");
		const picked = lib.pick(rows.slice(0, 2), ["id", "v"]);
		const dedupedKey = lib.dedupe(rows, "id");
		const dedupedFn = lib.dedupe(rows, r => r.meta.kind);
		const dedupedPrim = lib.dedupe([1, 2, 1, 3, 2]);
		const compacted = lib.compact({
			keepZero: 0,
			keepFalse: false,
			dropNull: null,
			dropEmpty: "",
			dropArr: [null, "", {}],
			nested: { ok: "yes", bad: [] }
		});

		({ t1, t2, ht, nl, grpKey, grpFn, picked, dedupedKey, dedupedFn, dedupedPrim, compacted });
	`
	got := evalScript(t, v, src).(map[string]any)

	if got["t1"] != "hello..." {
		t.Fatalf("t1 = %q, want %q", got["t1"], "hello...")
	}
	if got["t2"] != "short" {
		t.Fatalf("t2 = %q, want %q", got["t2"], "short")
	}
	if got["ht"] != "L1\nL2\n... (3 lines omitted) ...\nL6" {
		t.Fatalf("ht = %q", got["ht"])
	}
	if got["nl"] != "10 | alpha\n11 | beta" {
		t.Fatalf("nl = %q", got["nl"])
	}
	grpKey := got["grpKey"].(map[string]any)
	if len(grpKey["a"].([]any)) != 3 || len(grpKey["b"].([]any)) != 1 {
		t.Fatalf("grpKey mismatch: %#v", grpKey)
	}
	grpFn := got["grpFn"].(map[string]any)
	if len(grpFn["hi"].([]any)) != 3 || len(grpFn["lo"].([]any)) != 1 {
		t.Fatalf("grpFn mismatch: %#v", grpFn)
	}
	picked := got["picked"].([]any)
	wantPicked := []any{
		map[string]any{"id": float64(1), "v": float64(10)},
		map[string]any{"id": float64(2), "v": float64(20)},
	}
	if !reflect.DeepEqual(picked, wantPicked) {
		t.Fatalf("picked = %#v, want %#v", picked, wantPicked)
	}
	if len(got["dedupedKey"].([]any)) != 3 {
		t.Fatalf("dedupedKey len = %d, want 3", len(got["dedupedKey"].([]any)))
	}
	if len(got["dedupedFn"].([]any)) != 2 {
		t.Fatalf("dedupedFn len = %d, want 2", len(got["dedupedFn"].([]any)))
	}
	if !reflect.DeepEqual(got["dedupedPrim"], []any{float64(1), float64(2), float64(3)}) {
		t.Fatalf("dedupedPrim = %#v", got["dedupedPrim"])
	}
	wantCompact := map[string]any{
		"keepZero":  float64(0),
		"keepFalse": false,
		"nested":    map[string]any{"ok": "yes"},
	}
	if !reflect.DeepEqual(got["compacted"], wantCompact) {
		t.Fatalf("compacted = %#v, want %#v", got["compacted"], wantCompact)
	}
}

func TestFSDocsAndSearchHelpers(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v := newBoundVM(t, libops.DefaultConfig(ws))

	src := `
		const cfg = lib.readJson("src/config.json");
		const rng = lib.range("src/engine.go", 2, 4);
		const slSingle = lib.slices("src/engine.go", 2, 3);
		const slMulti = lib.slices([
			{ path: "src/engine.go", start: 1, end: 2 },
			{ file: "src/util.go", startLine: 3, endLine: 4 }
		]);
		const around = lib.aroundLine("src/engine.go", 3, 1);
		const goFiles = lib.glob("**/*.go");
		const tree = lib.tree("src");
		const toc = lib.toc("docs/SPEC.md");
		const secs = lib.sections("docs/SPEC.md", /security|memory/i);
		const gs = lib.grepSummary("TODO", { path: "src" });
		const gc = lib.grepContext("src", /func\s+\w+/, { radius: 1 });
		({ cfg, rng, slSingle, slMulti, around, goFiles, tree, toc, secs, gs, gc });
	`
	got := evalScript(t, v, src).(map[string]any)

	cfg := got["cfg"].(map[string]any)
	if cfg["name"] != "libcm" || cfg["version"] != float64(4) {
		t.Fatalf("readJson mismatch: %#v", cfg)
	}
	if !strings.Contains(got["rng"].(map[string]any)["content"].(string), "func RunEngine") {
		t.Fatalf("range mismatch: %#v", got["rng"])
	}
	if !strings.HasPrefix(got["slSingle"].(map[string]any)["content"].(string), "2: func RunEngine") {
		t.Fatalf("slices single mismatch: %#v", got["slSingle"])
	}
	if len(got["slMulti"].([]any)) != 2 {
		t.Fatalf("slices multi len = %d", len(got["slMulti"].([]any)))
	}
	around := got["around"].(map[string]any)
	if around["start"] != float64(2) || around["end"] != float64(4) {
		t.Fatalf("aroundLine mismatch: %#v", around)
	}
	if !reflect.DeepEqual(got["goFiles"], []any{"src/engine.go", "src/util.go"}) {
		t.Fatalf("glob **/*.go mismatch: %#v", got["goFiles"])
	}
	if !strings.Contains(got["tree"].(string), "engine.go") {
		t.Fatalf("tree mismatch: %q", got["tree"])
	}

	// TOC must skip "# Fake Heading Inside Fence"
	toc := got["toc"].([]any)
	if len(toc) != 4 {
		t.Fatalf("expected 4 headings (fenced skipped), got %d: %#v", len(toc), toc)
	}
	if toc[1].(map[string]any)["title"] != "Architecture" || toc[3].(map[string]any)["title"] != "Security" {
		t.Fatalf("toc mismatch: %#v", toc)
	}

	secs := got["secs"].([]any)
	if len(secs) != 2 {
		t.Fatalf("expected 2 matching sections, got %d: %#v", len(secs), secs)
	}

	// grepSummary must skip binary.dat containing NUL byte
	gs := got["gs"].(map[string]any)
	if gs["totalFiles"] != float64(2) || gs["totalMatches"] != float64(2) {
		t.Fatalf("grepSummary mismatch (should skip binary.dat): %#v", gs)
	}
	gc := got["gc"].(map[string]any)
	if gc["totalHits"] != float64(3) {
		t.Fatalf("grepContext expected 3 func hits, got %#v", gc)
	}
}

func TestGitHelpers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}

	ws := t.TempDir()
	repoDir := filepath.Join(ws, "repoA")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init", "-b", "main")
	writeTestFile(t, filepath.Join(repoDir, "a.txt"), "hello\n")
	runGit("add", "a.txt")
	runGit("commit", "-m", "initial commit")

	// Modify tracked file + add untracked file.
	writeTestFile(t, filepath.Join(repoDir, "a.txt"), "hello\nworld\n")
	writeTestFile(t, filepath.Join(repoDir, "untracked.txt"), "new\n")

	// Verify AllowGit: false fails closed.
	vDisabled := newBoundVM(t, libops.DefaultConfig(ws))
	disErr := evalScript(t, vDisabled, `let e=""; try { lib.git.status("repoA"); } catch (err) { e = err.message; } e`).(string)
	if !strings.Contains(disErr, "disabled") {
		t.Fatalf("expected disabled error when AllowGit=false, got %q", disErr)
	}

	cfg := libops.DefaultConfig(ws)
	cfg.AllowGit = true
	v := newBoundVM(t, cfg)

	src := `
		const st = lib.git.status("repoA");
		const ds = lib.git.diffStat("repoA");
		const lg = lib.git.log("repoA", 5);
		const ms = lib.git.multiStatus(["repoA"], { log: 1 });
		let refErr = "";
		try {
			lib.git.diffStat("repoA", { ref: "--output=/tmp/pwn" });
		} catch (e) {
			refErr = e.message;
		}
		({ st, ds, lg, ms, refErr });
	`
	got := evalScript(t, v, src).(map[string]any)

	st := got["st"].(map[string]any)
	if st["branch"] != "main" || st["clean"] != false || st["unstaged"] != float64(1) || st["untracked"] != float64(1) {
		t.Fatalf("git.status mismatch: %#v", st)
	}
	ds := got["ds"].(map[string]any)
	if ds["empty"] != false || !strings.Contains(ds["summary"].(string), "1 file changed") {
		t.Fatalf("git.diffStat mismatch: %#v", ds)
	}
	commits := got["lg"].(map[string]any)["commits"].([]any)
	if len(commits) != 1 || commits[0].(map[string]any)["subject"] != "initial commit" {
		t.Fatalf("git.log mismatch: %#v", commits)
	}
	ms := got["ms"].([]any)
	if len(ms) != 1 || len(ms[0].(map[string]any)["recentCommits"].([]any)) != 1 {
		t.Fatalf("git.multiStatus mismatch: %#v", ms)
	}
	if !strings.Contains(got["refErr"].(string), "must not start with '-'") {
		t.Fatalf("expected flag injection rejection, got %q", got["refErr"])
	}
}

type mockRipwireRunner struct {
	calls [][]string
}

func (m *mockRipwireRunner) RunRipwire(_ context.Context, _ string, args []string) (string, string, error) {
	m.calls = append(m.calls, append([]string(nil), args...))
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "--max-tokens"):
		return `<rw><legend>f=file s=symbol l=line</legend><!-- verbose comment --><f p="src/engine.go"><s n="RunEngine" l="2" e="5"/></f></rw>`, "", nil
	case strings.Contains(joined, "--for="):
		return `<rw><legend>Legend text to strip</legend><help>Help to strip</help><f p="src/engine.go"><s n="RunEngine" l="2" e="5"/></f></rw>`, "", nil
	case strings.Contains(joined, "--grep="):
		return `<rw><legend>strip me</legend><f p="src/engine.go"><hit l="3">TODO: optimize loop</hit></f></rw>`, "", nil
	case strings.Contains(joined, "--impact="):
		return `<rw><legend>strip me</legend><impact sym="RunEngine"><caller p="src/util.go" l="3"/></impact></rw>`, "", nil
	case strings.Contains(joined, "--quality-delta"):
		return `<rw><legend>strip me</legend><delta status="clean"/></rw>`, "", nil
	case strings.Contains(joined, "--edit-check="):
		return `<rw><edit-check status="ok"/></rw>`, "", nil
	default:
		return "<rw/>", "", nil
	}
}

func TestRipwireHelpers(t *testing.T) {
	ws, _ := setupWorkspace(t)
	mock := &mockRipwireRunner{}
	cfg := libops.DefaultConfig(ws)
	cfg.RipwireRunner = mock
	v := newBoundVM(t, cfg)

	src := `
		const o = lib.rw.orient(".", { maxTokens: 1500 });
		const loc = lib.rw.locate("RunEngine", ".");
		const g = lib.rw.grep("TODO", ".");
		const b = lib.rw.blast("RunEngine", ".");
		const chk = lib.rw.check(".", ["RunEngine"]);
		const opened = lib.rw.open("RunEngine", ".", { top: 2, maxLines: 20 });
		({ o, loc, g, b, chk, opened });
	`
	got := evalScript(t, v, src).(map[string]any)

	// Verify XML legends and comments were stripped everywhere.
	for _, key := range []string{"o", "loc", "g", "b", "chk"} {
		out := got[key].(map[string]any)["output"].(string)
		if strings.Contains(out, "<legend>") || strings.Contains(out, "<help>") || strings.Contains(out, "<!--") {
			t.Fatalf("lib.rw.%s did not strip XML legend/comment: %q", key, out)
		}
	}

	locSyms := got["loc"].(map[string]any)["symbols"].([]any)
	if len(locSyms) != 1 || locSyms[0].(map[string]any)["name"] != "RunEngine" {
		t.Fatalf("rw.locate symbols mismatch: %#v", locSyms)
	}

	chk := got["chk"].(map[string]any)
	if chk["ok"] != true || len(chk["checks"].([]any)) != 1 {
		t.Fatalf("rw.check mismatch: %#v", chk)
	}

	opened := got["opened"].(map[string]any)
	slices := opened["slices"].([]any)
	if len(slices) != 1 {
		t.Fatalf("rw.open expected 1 slice, got %#v", slices)
	}
	sl0 := slices[0].(map[string]any)
	if sl0["name"] != "RunEngine" || !strings.Contains(sl0["content"].(string), "2: func RunEngine") {
		t.Fatalf("rw.open slice mismatch: %#v", sl0)
	}
}

func TestPreludeBatchSequenceParallel(t *testing.T) {
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Tools: []host.ToolSpec{
			{Name: "fetch", Description: "Async fetch", Async: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := libops.Bind(v, libops.DefaultConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	src := `
		// 1. Sync batch (returns array directly without requiring await)
		const syncRes = lib.batch([1, 2, 3, 4], x => x * 10);

		// 2. Async batch with bounded concurrency = 2
		const asyncBatch = await lib.batch(["a", "b", "c", "d", "e"], async (item) => {
			return await tools.fetch(item);
		}, { concurrency: 2 });

		// 3. Sequential async execution
		const seqOrder = [];
		const seqRes = await lib.sequence(["x", "y"], async (item) => {
			seqOrder.push("start:" + item);
			const r = await tools.fetch("seq-" + item);
			seqOrder.push("end:" + item);
			return r;
		});

		// 4. Parallel Promise.all composition (thunks + promises)
		const parRes = await lib.parallel([
			() => tools.fetch("p1"),
			tools.fetch("p2"),
			Promise.resolve("p3"),
		]);

		return { syncRes, asyncBatch, seqOrder, seqRes, parRes };
	`

	status, _, err := v.RunAsync(src, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	maxInFlightBatch := 0
	var resVal any
	for status == vm.StatusIdle {
		pending := v.PendingHostCalls()
		if len(pending) == 0 {
			t.Fatal("StatusIdle with 0 pending host calls")
		}
		// Check concurrency cap for the 5-item batch phase.
		batchCount := 0
		for _, call := range pending {
			args, err := env.DecodeCallArgs(call)
			if err != nil {
				t.Fatal(err)
			}
			arg := args[0].(string)
			if len(arg) == 1 && arg >= "a" && arg <= "e" {
				batchCount++
			}
		}
		if batchCount > maxInFlightBatch {
			maxInFlightBatch = batchCount
		}
		for _, call := range pending {
			args, err := env.DecodeCallArgs(call)
			if err != nil {
				t.Fatal(err)
			}
			if err := env.ResolveToolCall(call.ID, "res:"+args[0].(string)); err != nil {
				t.Fatal(err)
			}
		}
		var rawRes any
		var rv any
		st, val, serr := v.Step()
		if serr != nil {
			t.Fatalf("Step: %v", serr)
		}
		status = st
		if status == vm.StatusDone {
			rawRes, err = host.ValueToGo(v, val, host.DefaultConvertLimits())
			if err != nil {
				t.Fatal(err)
			}
			rv = rawRes
			resVal = rv
		}
	}

	if maxInFlightBatch > 2 {
		t.Fatalf("lib.batch concurrency cap violated: maxInFlight=%d, want <= 2", maxInFlightBatch)
	}
	if maxInFlightBatch != 2 {
		t.Fatalf("expected lib.batch to actually run 2 in flight, got %d", maxInFlightBatch)
	}

	m := resVal.(map[string]any)
	if !reflect.DeepEqual(m["syncRes"], []any{float64(10), float64(20), float64(30), float64(40)}) {
		t.Fatalf("syncRes = %#v", m["syncRes"])
	}
	if !reflect.DeepEqual(m["asyncBatch"], []any{"res:a", "res:b", "res:c", "res:d", "res:e"}) {
		t.Fatalf("asyncBatch = %#v", m["asyncBatch"])
	}
	if !reflect.DeepEqual(m["seqOrder"], []any{"start:x", "end:x", "start:y", "end:y"}) {
		t.Fatalf("seqOrder = %#v", m["seqOrder"])
	}
	if !reflect.DeepEqual(m["parRes"], []any{"res:p1", "res:p2", "p3"}) {
		t.Fatalf("parRes = %#v", m["parRes"])
	}
}

func TestAgentPipelineEndToEnd(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	st := host.NewMemoryStore(64, 256*1024)
	env, err := host.BindAgentEnv(v, host.EnvConfig{
		Store: st,
		Tools: []host.ToolSpec{
			{Name: "analyze_chunk", Description: "Async LLM/tool analyzer", Async: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := libops.Bind(v, libops.DefaultConfig(ws))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	script := `
		const goFiles = lib.glob("**/*.go");
		const toc = lib.toc("docs/SPEC.md");
		const todos = lib.grepSummary("TODO", { path: "src" });

		const specs = todos.files.map(f => ({
			path: f.path,
			start: Math.max(1, f.firstLine - 1),
			end: f.firstLine + 2
		}));
		const slices = lib.slices(specs);

		const analyses = await lib.batch(slices, async (sl) => {
			return await tools.analyze_chunk({ path: sl.path, lines: sl.end - sl.start + 1 });
		}, { concurrency: 2 });

		const summary = lib.compact({
			fileCount: goFiles.length,
			headingCount: toc.length,
			todoCount: todos.totalMatches,
			emptyNote: "",
			analyses: lib.pick(analyses, ["path", "score"])
		});

		text("Analyzed " + summary.todoCount + " TODOs across " + summary.fileCount + " Go files");
		store("lastAudit", summary);
		return summary;
	`

	status, _, err := v.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	var result any
	for status == vm.StatusIdle {
		for _, call := range v.PendingHostCalls() {
			args, err := env.DecodeCallArgs(call)
			if err != nil {
				t.Fatal(err)
			}
			in := args[0].(map[string]any)
			reply := map[string]any{
				"path":   in["path"],
				"score":  95,
				"detail": "ignored by pick",
			}
			if err := env.ResolveToolCall(call.ID, reply); err != nil {
				t.Fatal(err)
			}
		}
		stNext, val, serr := v.Step()
		if serr != nil {
			t.Fatalf("Step: %v", serr)
		}
		status = stNext
		if status == vm.StatusDone {
			result, err = host.ValueToGo(v, val, host.DefaultConvertLimits())
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	m := result.(map[string]any)
	if m["fileCount"] != float64(2) || m["headingCount"] != float64(4) || m["todoCount"] != float64(2) {
		t.Fatalf("unexpected pipeline summary: %#v", m)
	}
	if _, hasEmpty := m["emptyNote"]; hasEmpty {
		t.Fatalf("expected lib.compact to drop emptyNote: %#v", m)
	}
	outs := env.Outputs()
	if len(outs) != 1 || outs[0].Text != "Analyzed 2 TODOs across 2 Go files" {
		t.Fatalf("unexpected text() output: %+v", outs)
	}
	stored, ok, err := st.Get("lastAudit")
	if err != nil || !ok || stored == nil {
		t.Fatalf("expected store('lastAudit') to persist: ok=%v err=%v", ok, err)
	}
}

func BenchmarkLibops_AgentPipeline(b *testing.B) {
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

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := vm.New(libcm.DefaultConfig())
		if err != nil {
			b.Fatal(err)
		}
		rt, err := libops.Bind(v, libops.DefaultConfig(ws))
		if err != nil {
			b.Fatal(err)
		}
		status, _, err := v.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
		rt.Close()
		if err != nil || status != vm.StatusDone {
			b.Fatalf("pipeline failed: status=%v err=%v", status, err)
		}
	}
}

func TestRegression_P1_HeadTailHugeFloatNoPanic(t *testing.T) {
	v := newBoundVM(t, libops.DefaultConfig(""))
	got := evalScript(t, v, `
		const a = lib.headTail("L1\nL2\nL3", { head: 1e19, tail: 10 });
		const b = lib.headTail("L1\nL2\nL3", { head: 9223372036854774784, tail: 10 });
		const c = lib.headTail("L1\nL2\nL3", { head: 1, tail: 1e19 });
		[a, b, c];
	`).([]any)
	want := []any{"L1\nL2\nL3", "L1\nL2\nL3", "L1\nL2\nL3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headTail huge float: got %#v, want %#v", got, want)
	}
}

func TestRegression_P1_AggregateCapsAndToValueOOM(t *testing.T) {
	ws, _ := setupWorkspace(t)
	// Write a big Go file with multiple symbols for rw.open aggregate MaxBytes test,
	// and a Markdown file with many sections for lib.sections maxSections cap.
	var goBuf strings.Builder
	goBuf.WriteString("package src\n")
	for i := 0; i < 6; i++ {
		goBuf.WriteString(fmt.Sprintf("func Sym%d() string { return %q }\n", i, strings.Repeat("x", 60)))
	}
	writeTestFile(t, filepath.Join(ws, "src", "big.go"), goBuf.String())

	var mdBuf strings.Builder
	for i := 0; i < 8; i++ {
		mdBuf.WriteString(fmt.Sprintf("## Sec %d\nBody %d\n", i, i))
	}
	writeTestFile(t, filepath.Join(ws, "docs", "MANY.md"), mdBuf.String())

	mock := &multiSymMockRipwire{}
	cfg := libops.DefaultConfig(ws)
	cfg.RipwireRunner = mock
	cfg.MaxFiles = 2
	cfg.MaxMatches = 2
	cfg.MaxBytes = 120
	v := newBoundVM(t, cfg)

	got := evalScript(t, v, `
		const chk = lib.rw.check(".", ["S0", "S1", "S2", "S3"]);
		const opened = lib.rw.open("Sym", ".", { top: 5, maxLines: 10 });
		const secs = lib.sections("docs/MANY.md", "Sec", { maxSections: 50 });
		({ chk, opened, secs });
	`).(map[string]any)

	chk := got["chk"].(map[string]any)
	if chk["truncated"] != true || len(chk["checks"].([]any)) != 2 {
		t.Fatalf("rw.check cap mismatch: %#v", chk)
	}

	opened := got["opened"].(map[string]any)
	slices := opened["slices"].([]any)
	if len(slices) == 0 || len(slices) >= 6 {
		t.Fatalf("expected rw.open aggregate MaxBytes cap to limit slices, got %d", len(slices))
	}
	totalContent := 0
	for _, sl := range slices {
		totalContent += len(sl.(map[string]any)["content"].(string))
	}
	// Each slice content truncated cleanly with suffix; total without suffix <= MaxBytes (+ len("\n... [truncated]")).
	if totalContent > cfg.MaxBytes+len("\n... [truncated]") {
		t.Fatalf("rw.open exceeded aggregate MaxBytes: total=%d max=%d", totalContent, cfg.MaxBytes)
	}

	secs := got["secs"].([]any)
	if len(secs) != 2 {
		t.Fatalf("expected lib.sections clamped to MaxMatches=2, got %d", len(secs))
	}

	// Verify Runtime.toValue propagates ErrOutOfMemory instead of throwing catchable RangeError.
	// Leave room for the current built-ins and JS prelude, while keeping the
	// arena smaller than the single string allocated by the host result below.
	oomVM, err := vm.New(libcm.Config{
		MemoryLimitBytes: 160 * 1024,
		FuelLimit:        1_000_000,
		MaxCallDepth:     64,
		MaxJSONDepth:     32,
		MaxOutputBytes:   256 * 1024,
	})
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	writeTestFile(t, filepath.Join(ws, "docs", "HUGE.txt"), strings.Repeat("H", 200*1024))
	oomCfg := libops.DefaultConfig(ws)
	oomCfg.MaxBytes = 256 * 1024
	oomCfg.MaxOutputBytes = 256 * 1024
	rt, err := libops.Bind(oomVM, oomCfg)
	if err != nil {
		t.Fatalf("libops.Bind: %v", err)
	}
	defer rt.Close()
	st, _, runErr := oomVM.RunAsync(`try { lib.read("docs/HUGE.txt"); } catch (e) { "caught:" + e.name; }`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if st != vm.StatusOutOfMemory || !errors.Is(runErr, libcm.ErrOutOfMemory) {
		t.Fatalf("expected StatusOutOfMemory/ErrOutOfMemory from lib.read OOM, got status=%v err=%v", st, runErr)
	}
}

type multiSymMockRipwire struct{}

func (m *multiSymMockRipwire) RunRipwire(_ context.Context, _ string, args []string) (string, string, error) {
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--for=") {
		return `<rw><f p="src/big.go">` +
			`<s n="Sym0" l="2" e="2"/>` +
			`<s n="Sym1" l="3" e="3"/>` +
			`<s n="Sym2" l="4" e="4"/>` +
			`<s n="Sym3" l="5" e="5"/>` +
			`<s n="Sym4" l="6" e="6"/>` +
			`</f></rw>`, "", nil
	}
	return `<rw><ok/></rw>`, "", nil
}

func TestRegression_P2_GitCeilingPreventsWalkingAboveWorkspaceRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found")
	}
	runGitAt := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}
	outer := t.TempDir()
	runGitAt(outer, "init")
	ws := filepath.Join(outer, "ws")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(sub, "f.txt"), "hello\n")

	cfg := libops.DefaultConfig(ws)
	cfg.AllowGit = true
	v := newBoundVM(t, cfg)

	got := evalScript(t, v, `
		let errRoot = "";
		try { lib.git.status("."); } catch (e) { errRoot = e.message; }
		let errSub = "";
		try { lib.git.status("sub"); } catch (e) { errSub = e.message; }
		[errRoot, errSub];
	`).([]any)
	if got[0] == "" || got[1] == "" {
		t.Fatalf("expected git status inside non-repo workspace to fail instead of discovering outer/.git, got %#v", got)
	}

	// Verify a repo rooted AT WorkspaceRoot still works from both "." and "sub".
	repoWS := filepath.Join(outer, "repo-ws")
	repoSub := filepath.Join(repoWS, "sub")
	if err := os.MkdirAll(repoSub, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitAt(repoWS, "init", "-b", "main")
	writeTestFile(t, filepath.Join(repoSub, "g.txt"), "world\n")

	cfg2 := libops.DefaultConfig(repoWS)
	cfg2.AllowGit = true
	v2 := newBoundVM(t, cfg2)
	got2 := evalScript(t, v2, `({ root: lib.git.status("."), sub: lib.git.status("sub") })`).(map[string]any)
	if got2["root"].(map[string]any)["branch"] != "main" || got2["sub"].(map[string]any)["branch"] != "main" {
		t.Fatalf("expected git status inside WorkspaceRoot repo to succeed, got %#v", got2)
	}
}
