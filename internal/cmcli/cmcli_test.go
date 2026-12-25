package cmcli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveWorkspacePrecedence(t *testing.T) {
	pluginDir := t.TempDir()
	activeWS := t.TempDir()
	explicitWS := t.TempDir()

	if got := ResolveWorkspaceFrom("", "", pluginDir, pluginDir, activeWS); got != activeWS {
		t.Fatalf("expected PWD when inside PLUGIN_ROOT: got %q, want %q", got, activeWS)
	}
	if got := ResolveWorkspaceFrom(explicitWS, activeWS, pluginDir, pluginDir, activeWS); got != explicitWS {
		t.Fatalf("expected --workspace flag precedence: got %q, want %q", got, explicitWS)
	}
	if got := ResolveWorkspaceFrom("", explicitWS, pluginDir, pluginDir, activeWS); got != explicitWS {
		t.Fatalf("expected CODEMODE_WORKSPACE precedence: got %q, want %q", got, explicitWS)
	}
	if got := ResolveWorkspaceFrom("", "", activeWS, "", explicitWS); got != activeWS {
		t.Fatalf("expected cwd outside PLUGIN_ROOT: got %q, want %q", got, activeWS)
	}
}

func TestStdlibFSDocsSearchAndText(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "notes.md"), []byte("# Title\n\n## Alpha\nline one\nalpha match\n\n## Beta\nfoo bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "data.json"), []byte(`{"name":"cm","count":3}`), 0o644); err != nil {
		t.Fatal(err)
	}

	code := `
const files = lib.glob(".", { maxDepth: 2 });
const data = lib.readJson("data.json");
const toc = lib.toc("notes.md");
const sec = lib.sections("notes.md", /Alpha/);
const sl = lib.slices([{ path: "notes.md", start: 1, end: 5 }]);
const slSingle = lib.slices("notes.md", 1, 5);
const txt = lib.text(sl);
const txtSingle = lib.text(slSingle);
const around = lib.aroundLine("notes.md", 4, 1);
const gs = lib.grepSummary("alpha", { path: "." });
const gc = lib.grepCount("alpha", { path: "." });
const mg = lib.multiGrep(["alpha", "foo"], { path: "." });
const gctx = lib.grepContext("alpha", { path: "notes.md", radius: 1 });
const scanned = lib.scanFiles("*.md", (src, file) => ({ path: file, lines: src.split("\n").length }));
return {
  filesCount: files.length,
  dataName: data.name,
  tocCount: toc.length,
  secCount: sec.length,
  hasTxtHeader: txt.startsWith("--- notes.md:1-5 ---\n") && !txt.includes('"content"'),
  hasSingleTxtHeader: txtSingle.startsWith("--- notes.md:1-5 ---\n") && !txtSingle.includes('"content"'),
  aroundLine: around.line,
  gsHits: gs.totalMatches ?? gs.totalHits,
  gcTotal: gc.totalMatches ?? gc.total ?? gc.count,
  mgKeys: Object.keys(mg.results ?? mg).length,
  gctxLen: (gctx.hits ?? gctx).length,
  scannedLen: scanned.results.length
};
`
	res := Execute(ExecuteOptions{Workspace: ws, Code: code})
	if res.IsError {
		t.Fatalf("expected success, got error:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, `"dataName":"cm"`) ||
		!strings.Contains(res.Output, `"hasTxtHeader":true`) ||
		!strings.Contains(res.Output, `"hasSingleTxtHeader":true`) ||
		!strings.Contains(res.Output, `"gctxLen":1`) {
		t.Fatalf("unexpected output:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "[HINT]") {
		t.Fatalf("expected zero hints on success, got:\n%s", res.Output)
	}
}

func TestBatchReplaceDryRunAndApply(t *testing.T) {
	ws := t.TempDir()
	f1 := filepath.Join(ws, "a.txt")
	f2 := filepath.Join(ws, "b.txt")
	_ = os.WriteFile(f1, []byte("hello old world\n"), 0o644)
	_ = os.WriteFile(f2, []byte("another old line\n"), 0o644)

	code := `return lib.batchReplace(["a.txt", "b.txt"], "old", "new");`

	// Dry-run must NOT modify files on disk.
	dry := Execute(ExecuteOptions{Workspace: ws, Code: code, Apply: false})
	if dry.IsError {
		t.Fatalf("dry-run failed:\n%s", dry.Output)
	}
	if !strings.Contains(dry.Output, "=== Staged Changes") {
		t.Fatalf("expected staged changes section in dry-run:\n%s", dry.Output)
	}
	raw1, _ := os.ReadFile(f1)
	if string(raw1) != "hello old world\n" {
		t.Fatalf("dry-run unexpectedly modified disk: %q", string(raw1))
	}

	// With --apply, staged edits are committed atomically to disk.
	applied := Execute(ExecuteOptions{Workspace: ws, Code: code, Apply: true})
	if applied.IsError {
		t.Fatalf("apply failed:\n%s", applied.Output)
	}
	raw1, _ = os.ReadFile(f1)
	raw2, _ := os.ReadFile(f2)
	if string(raw1) != "hello new world\n" || string(raw2) != "another new line\n" {
		t.Fatalf("apply did not update files: f1=%q f2=%q", string(raw1), string(raw2))
	}
}

func TestSecurityFailClosedAndTypeScriptAndAsync(t *testing.T) {
	ws := t.TempDir()

	// Path escape must fail closed.
	esc := Execute(ExecuteOptions{Workspace: ws, Code: `return lib.read("../../etc/passwd");`})
	if !esc.IsError {
		t.Fatalf("expected path escape error, got:\n%s", esc.Output)
	}
	if esc.Telemetry.ErrorKind != "Security" {
		t.Fatalf("expected Security error kind, got %q (%s)", esc.Telemetry.ErrorKind, esc.Output)
	}

	// eval must fail closed.
	ev := Execute(ExecuteOptions{Workspace: ws, Code: `return eval("1+1");`})
	if !ev.IsError {
		t.Fatalf("expected eval error, got:\n%s", ev.Output)
	}

	// Native TypeScript type erasure + async/await + console.log.
	tsCode := `
interface Item { id: number; name: string }
const items: Item[] = [{ id: 1, name: "a" }, { id: 2, name: "b" }];
console.log("count", items.length);
const doubled = await Promise.all(items.map(async (it: Item) => it.id * 2));
return { doubled };
`
	tsRes := Execute(ExecuteOptions{Workspace: ws, Code: tsCode})
	if tsRes.IsError {
		t.Fatalf("expected TS+async success, got:\n%s", tsRes.Output)
	}
	if !strings.Contains(tsRes.Output, "=== Output ===") || !strings.Contains(tsRes.Output, `"doubled":[2,4]`) {
		t.Fatalf("unexpected TS+async output:\n%s", tsRes.Output)
	}
}

func TestOutputTruncationAndStructureOutline(t *testing.T) {
	ws := t.TempDir()
	code := `return { big: "x".repeat(6000), list: [1, 2, 3, 4] };`
	res := Execute(ExecuteOptions{Workspace: ws, Code: code, MaxOutput: 600})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !res.Telemetry.Truncated {
		t.Fatalf("expected truncated=true")
	}
	if !strings.Contains(res.Output, "Output truncated at 600") || !strings.Contains(res.Output, "structure:") {
		t.Fatalf("expected truncation hint with structure outline:\n%s", res.Output)
	}
}

func TestGitHelpersInTempRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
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
	runGit("init", "-q")
	_ = os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("v1\n"), 0o644)
	runGit("add", "hello.txt")
	runGit("commit", "-q", "-m", "initial")
	_ = os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("v2\n"), 0o644)

	code := `
return {
  st: lib.git.status("."),
  ds: lib.git.diffStat("."),
  df: lib.git.diff("."),
  lg: lib.git.log(".", 5),
  cf: lib.git.changedFiles("."),
  wt: lib.git.worktrees("."),
  ms: lib.git.multiStatus(["."])
};
`
	res := Execute(ExecuteOptions{Workspace: ws, Code: code})
	if res.IsError {
		t.Fatalf("git helpers failed:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "hello.txt") {
		t.Fatalf("expected hello.txt in git output:\n%s", res.Output)
	}
}

func TestTelemetryPermissionsOptOutAndStats(t *testing.T) {
	ws := t.TempDir()
	telDir := t.TempDir()
	telFile := filepath.Join(telDir, "telemetry.jsonl")

	t.Setenv("CM_TELEMETRY_PATH", telFile)
	t.Setenv("CM_NO_TELEMETRY", "")
	t.Setenv("CM_CALLER", "antigravity")

	var out, errBuf bytes.Buffer
	code1 := Main([]string{"run", "--workspace", ws, `return lib.glob(".", {maxDepth:1});`}, strings.NewReader(""), &out, &errBuf)
	if code1 != 0 {
		t.Fatalf("expected exit 0, got %d: %s %s", code1, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code2 := Main([]string{"run", "--workspace", ws, `return lib.read("../secret.env");`}, strings.NewReader(""), &out, &errBuf)
	if code2 != 1 {
		t.Fatalf("expected exit 1 on escape, got %d", code2)
	}

	info, err := os.Stat(telFile)
	if err != nil {
		t.Fatalf("telemetry file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions on telemetry.jsonl, got %04o", perm)
	}

	// Ensure no source code or secret filenames leaked into telemetry.jsonl.
	rawTel, _ := os.ReadFile(telFile)
	if strings.Contains(string(rawTel), "secret.env") || strings.Contains(string(rawTel), "maxDepth") {
		t.Fatalf("telemetry leaked script content:\n%s", string(rawTel))
	}

	// Opt-out check.
	t.Setenv("CM_NO_TELEMETRY", "1")
	out.Reset()
	_ = Main([]string{"run", "--workspace", ws, `return 123;`}, strings.NewReader(""), &out, &errBuf)
	rawTelAfter, _ := os.ReadFile(telFile)
	if len(rawTelAfter) != len(rawTel) {
		t.Fatalf("CM_NO_TELEMETRY=1 still appended to telemetry")
	}

	// cm stats --json check.
	out.Reset()
	errBuf.Reset()
	sc := Main([]string{"stats", "--days", "7", "--json"}, strings.NewReader(""), &out, &errBuf)
	if sc != 0 {
		t.Fatalf("cm stats failed (%d): %s", sc, errBuf.String())
	}
	var summary StatsSummary
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatalf("invalid stats json: %v\n%s", err, out.String())
	}
	if summary.Total != 2 || summary.OK != 1 || summary.Errors != 1 {
		t.Fatalf("unexpected stats summary: %+v", summary)
	}
	if summary.ByCaller["antigravity"] != 2 || summary.ByErrorKind["Security"] != 1 {
		t.Fatalf("unexpected caller/error breakdown: %+v", summary)
	}
}

func TestDefaultMaxOutputBytesIs12KiB(t *testing.T) {
	if DefaultMaxOutputBytes != 12288 {
		t.Fatalf("DefaultMaxOutputBytes = %d, want 12288", DefaultMaxOutputBytes)
	}
	ws := t.TempDir()
	// 8 KiB string must NOT be truncated under default 12 KiB cap.
	res := Execute(ExecuteOptions{Workspace: ws, Code: `return "a".repeat(8192);`})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if res.Telemetry.Truncated {
		t.Fatalf("expected 8 KiB output not to truncate under 12 KiB default cap")
	}
}

func TestExistsAndSecretProtectionViaCMCLI(t *testing.T) {
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "sub", "ok.txt"), []byte("hi\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, ".env.example"), []byte("KEY=\n"), 0o644)

	okRes := Execute(ExecuteOptions{Workspace: ws, Code: `return {
		f: lib.exists("sub/ok.txt"),
		d: lib.exists("sub"),
		m: lib.exists("sub/missing.txt"),
		ex: lib.exists(".env.example")
	};`})
	if okRes.IsError {
		t.Fatalf("exists failed: %s", okRes.Output)
	}
	if !strings.Contains(okRes.Output, `"f":true`) ||
		!strings.Contains(okRes.Output, `"d":true`) ||
		!strings.Contains(okRes.Output, `"m":false`) ||
		!strings.Contains(okRes.Output, `"ex":true`) {
		t.Fatalf("unexpected exists output: %s", okRes.Output)
	}

	for _, expr := range []string{
		`return lib.exists("../outside");`,
		`return lib.exists(".env");`,
		`return lib.read(".env");`,
	} {
		errRes := Execute(ExecuteOptions{Workspace: ws, Code: expr})
		if !errRes.IsError || errRes.Telemetry.ErrorKind != "Security" {
			t.Fatalf("%s: expected Security error, got isErr=%v kind=%q out=%s", expr, errRes.IsError, errRes.Telemetry.ErrorKind, errRes.Output)
		}
	}
}

func TestGitShowAndFileVsDirHint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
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
	runGit("init", "-q")
	_ = os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("v1\n"), 0o644)
	runGit("add", "hello.txt")
	runGit("commit", "-q", "-m", "init commit")

	res := Execute(ExecuteOptions{Workspace: ws, Code: `return {
		sh: lib.git.show(".", "HEAD", { stat: true }),
		blob: lib.git.show("HEAD:hello.txt")
	};`})
	if res.IsError {
		t.Fatalf("lib.git.show failed:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "init commit") || !strings.Contains(res.Output, "v1") {
		t.Fatalf("unexpected lib.git.show output:\n%s", res.Output)
	}

	hintRes := Execute(ExecuteOptions{Workspace: ws, Code: `return lib.git.status("hello.txt");`})
	if !hintRes.IsError {
		t.Fatalf("expected error passing file to lib.git.status")
	}
	if !strings.Contains(hintRes.Output, "(hint: lib.git.* expects a repository directory path, not a file path)") {
		t.Fatalf("expected file-vs-dir hint, got:\n%s", hintRes.Output)
	}
}

func TestRWCheckAndMultiCheckExitCodesEndToEnd(t *testing.T) {
	ws := t.TempDir()
	for _, d := range []string{"repo_ok", "repo_gate", "repo_partial"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	binDir := t.TempDir()
	fakeRW := filepath.Join(binDir, "ripwire")
	script := `#!/bin/sh
dir="$(readlink -f "$1" 2>/dev/null || printf '%s' "$1")"
shift
case "$dir" in
  */repo_ok)
    echo '<quality-delta gating="0"/>'
    exit 0
    ;;
  */repo_gate)
    echo '<quality-delta gating="1"><r kind="complexity" sym="Foo" p="a.go:10" was="5" now="18" gating="1"/></quality-delta>'
    exit 2
    ;;
  */repo_partial)
    echo '<quality-delta partial="1" gating="0"/>'
    exit 6
    ;;
esac
echo '<quality-delta gating="0"/>'
exit 0
`
	if err := os.WriteFile(fakeRW, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	res := Execute(ExecuteOptions{Workspace: ws, Code: `return {
		ok: lib.rw.check("repo_ok"),
		gate: lib.rw.check("repo_gate"),
		partial: lib.rw.check("repo_partial"),
		multi: lib.rw.multiCheck(["repo_ok", "repo_gate", "repo_partial"])
	};`})
	if res.IsError {
		t.Fatalf("rw check failed:\n%s", res.Output)
	}
	rawJSON := strings.TrimPrefix(res.Output, "=== Return ===\n")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		t.Fatalf("failed parsing JSON return: %v\n%s", err, res.Output)
	}
	okM := parsed["ok"].(map[string]any)
	gateM := parsed["gate"].(map[string]any)
	partM := parsed["partial"].(map[string]any)
	if okM["status"] != "ok" || okM["ok"] != true || okM["exitCode"].(float64) != 0 {
		t.Fatalf("ok check mismatch: %#v", okM)
	}
	if gateM["status"] != "gating_regressions" || gateM["ok"] != false || gateM["exitCode"].(float64) != 2 || gateM["gating"].(float64) != 1 {
		t.Fatalf("gate check mismatch: %#v", gateM)
	}
	if partM["status"] != "partial" || partM["ok"] != false || partM["partial"] != true || partM["exitCode"].(float64) != 6 {
		t.Fatalf("partial check mismatch: %#v", partM)
	}
	multi := parsed["multi"].([]any)
	if len(multi) != 3 {
		t.Fatalf("multiCheck len = %d, want 3", len(multi))
	}
	if multi[1].(map[string]any)["status"] != "gating_regressions" || multi[2].(map[string]any)["status"] != "partial" {
		t.Fatalf("multiCheck mismatch: %#v", multi)
	}
}

func TestJustInTimeErrorHints(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha\nbeta\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "big.json"), []byte(`{"x":"`+strings.Repeat("a", 2*1024*1024+16)+`"}`), 0o644)

	cases := []struct {
		name     string
		code     string
		wantHint string
	}{
		{
			name:     "grepSummary_map",
			code:     `return lib.grepSummary("alpha").map(x => x.path);`,
			wantHint: "lib.grepSummary() returns {query, totalMatches, totalFiles, files} — use .files",
		},
		{
			name:     "grepContext_map",
			code:     `return lib.grepContext("alpha").map(x => x.line);`,
			wantHint: "lib.grepContext() returns {query, totalHits, hits} — use .hits",
		},
		{
			name:     "slices_split",
			code:     `return lib.slices("a.txt", 1, 2).split("\n");`,
			wantHint: "lib.slices() returns slice object(s) with .content — wrap with lib.text(...)",
		},
		{
			name:     "unknown_helper_typo",
			code:     `return lib.grepSumary("alpha");`,
			wantHint: "lib.grepSummary",
		},
		{
			name:     "readJson_limit",
			code:     `return lib.readJson("big.json");`,
			wantHint: "file exceeds readJson limit (2 MiB); use lib.slices/lib.grepContext instead",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := Execute(ExecuteOptions{Workspace: ws, Code: tc.code})
			if !res.IsError {
				t.Fatalf("expected error for %s, got:\n%s", tc.name, res.Output)
			}
			if !strings.Contains(res.Output, "[HINT]") || !strings.Contains(res.Output, tc.wantHint) {
				t.Fatalf("%s: expected hint containing %q, got:\n%s", tc.name, tc.wantHint, res.Output)
			}
		})
	}

	// Also test lib.git.diff().split(...) hint in a real temp git repo.
	if _, err := exec.LookPath("git"); err == nil {
		gws := t.TempDir()
		cmd := exec.Command("git", "-C", gws, "init", "-q")
		if err := cmd.Run(); err == nil {
			res := Execute(ExecuteOptions{Workspace: gws, Code: `return lib.git.diff().split("\n");`})
			if !res.IsError || !strings.Contains(res.Output, "lib.git.diff() returns {empty, diff, truncated} — use .diff") {
				t.Fatalf("git.diff hint mismatch:\n%s", res.Output)
			}
		}
	}
}

func TestHelperAndAwaitExtractionParity(t *testing.T) {
	if containsAwaitKeyword("const myawait = 1; const awaiting = 2;") {
		t.Fatalf("false positive on identifier containing await")
	}
	if !containsAwaitKeyword("return await lib.parallel([]);") {
		t.Fatalf("missed standalone await keyword")
	}
	if !containsAwaitKeyword("await(x)") {
		t.Fatalf("missed await followed by paren")
	}

	helpers := extractHelpersUsed(`
		const a = mylib.read("x");
		const b = lib.rw.orient(".");
		const c = lib.git.multiStatus(["."]);
		const d = lib.slices("a.go", 1, 2);
		const e = lib.rw;
		const f = lib.git;
		const g = lib.rw.123;
		const h = lib.slices("b.go", 1, 2);
	`)
	want := []string{"lib.git.multiStatus", "lib.rw.orient", "lib.slices"}
	if strings.Join(helpers, ",") != strings.Join(want, ",") {
		t.Fatalf("extractHelpersUsed = %v, want %v", helpers, want)
	}

	// Verify lazy structure outline is still included when output is truncated.
	ws := t.TempDir()
	res := Execute(ExecuteOptions{
		Workspace: ws,
		MaxOutput: 512,
		Code:      `return { items: Array.from({length: 100}, (_, i) => "item-" + i) };`,
	})
	if res.IsError || !res.Telemetry.Truncated {
		t.Fatalf("expected truncated non-error output, got isErr=%v trunc=%v out=%s", res.IsError, res.Telemetry.Truncated, res.Output)
	}
	if !strings.Contains(res.Output, "structure: items(arr[100],") {
		t.Fatalf("missing structure outline in truncated output:\n%s", res.Output)
	}
}

func TestDetectCaller(t *testing.T) {
	origAncestor := ancestorCallerFn
	ancestorCallerFn = func() string { return "" }
	t.Cleanup(func() { ancestorCallerFn = origAncestor })

	clear := func(t *testing.T) {
		for _, k := range []string{"CM_CALLER", "ANTIGRAVITY_CONVERSATION_ID", "VIBE_SESSION_ID", "VIBE_HOME", "VIBE_CWD", "MISTRAL_VIBE", "PI_SESSION_ID", "PI_CODING_AGENT"} {
			t.Setenv(k, "")
		}
	}

	t.Run("default_cli", func(t *testing.T) {
		clear(t)
		if got := detectCaller(); got != "cli" {
			t.Fatalf("detectCaller() = %q, want cli", got)
		}
	})
	t.Run("vibe_env", func(t *testing.T) {
		clear(t)
		t.Setenv("VIBE_SESSION_ID", "sess-123")
		if got := detectCaller(); got != "vibe" {
			t.Fatalf("detectCaller() = %q, want vibe", got)
		}
	})
	t.Run("antigravity_env", func(t *testing.T) {
		clear(t)
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-1")
		if got := detectCaller(); got != "antigravity" {
			t.Fatalf("detectCaller() = %q, want antigravity", got)
		}
	})
	t.Run("explicit_override", func(t *testing.T) {
		clear(t)
		t.Setenv("VIBE_HOME", "/tmp/vibe")
		t.Setenv("CM_CALLER", "custom")
		if got := detectCaller(); got != "custom" {
			t.Fatalf("detectCaller() = %q, want custom", got)
		}
	})
	t.Run("ancestor_fallback", func(t *testing.T) {
		clear(t)
		ancestorCallerFn = func() string { return "vibe" }
		t.Cleanup(func() { ancestorCallerFn = func() string { return "" } })
		if got := detectCaller(); got != "vibe" {
			t.Fatalf("detectCaller() = %q, want vibe", got)
		}
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-1")
		if got := detectCaller(); got != "antigravity" {
			t.Fatalf("detectCaller() with env = %q, want antigravity", got)
		}
	})
}
