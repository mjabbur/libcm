package libops_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/libops"
)

type exitCodeError struct {
	code int
	msg  string
}

func (e exitCodeError) Error() string { return e.msg }
func (e exitCodeError) ExitCode() int { return e.code }

func TestExistsAndSecretPathProtection(t *testing.T) {
	ws, _ := setupWorkspace(t)
	writeTestFile(t, filepath.Join(ws, ".env"), "SECRET=1\n")
	writeTestFile(t, filepath.Join(ws, ".env.local"), "SECRET=2\n")
	writeTestFile(t, filepath.Join(ws, ".env.example"), "PUBLIC=ok\n")
	writeTestFile(t, filepath.Join(ws, ".env.sample"), "PUBLIC=ok\n")
	writeTestFile(t, filepath.Join(ws, ".env.template"), "PUBLIC=ok\n")
	writeTestFile(t, filepath.Join(ws, ".env.dist"), "PUBLIC=ok\n")
	writeTestFile(t, filepath.Join(ws, ".env.schema"), "PUBLIC=ok\n")
	writeTestFile(t, filepath.Join(ws, ".ssh", "id_rsa"), "PRIVATE\n")
	writeTestFile(t, filepath.Join(ws, ".aws", "credentials"), "KEY\n")
	writeTestFile(t, filepath.Join(ws, ".git", "config"), "[core]\n")
	writeTestFile(t, filepath.Join(ws, "cert.pem"), "PEM\n")
	writeTestFile(t, filepath.Join(ws, "priv.key"), "KEY\n")
	writeTestFile(t, filepath.Join(ws, "id_ed25519"), "KEY\n")

	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	// Exists: true for file/dir, false for missing, true for safe .env templates.
	got := asMap(t, evalScript(t, v, `({
		file: lib.exists("src/engine.go"),
		dir: lib.exists("src"),
		missing: lib.exists("does_not_exist.go"),
		underFile: lib.exists("src/engine.go/child"),
		envExample: lib.exists(".env.example"),
		envSample: lib.exists(".env.sample"),
		envTemplate: lib.exists(".env.template"),
		envDist: lib.exists(".env.dist"),
		envSchema: lib.exists(".env.schema"),
	})`))
	if got["file"] != true || got["dir"] != true || got["missing"] != false || got["underFile"] != false {
		t.Fatalf("unexpected lib.exists results: %#v", got)
	}
	for _, k := range []string{"envExample", "envSample", "envTemplate", "envDist", "envSchema"} {
		if got[k] != true {
			t.Fatalf("expected safe template %s to be allowed, got %#v", k, got[k])
		}
	}

	// Blocked secret paths and escapes throw SecurityError.
	blocked := []string{
		`lib.exists("../outside/secret.txt")`,
		`lib.exists("escape_file.txt")`,
		`lib.exists(".env")`,
		`lib.exists(".env.local")`,
		`lib.exists(".ssh/id_rsa")`,
		`lib.exists(".aws/credentials")`,
		`lib.exists(".git/config")`,
		`lib.exists("cert.pem")`,
		`lib.exists("priv.key")`,
		`lib.exists("id_ed25519")`,
		`lib.read(".env")`,
		`lib.read(".env.local")`,
		`lib.read(".ssh/id_rsa")`,
		`lib.read("cert.pem")`,
		`lib.read("priv.key")`,
		`lib.read(".git/config")`,
	}
	for _, expr := range blocked {
		msg := evalCatch(t, v, expr)
		if !strings.Contains(msg, "SecurityError") {
			t.Fatalf("%s: expected SecurityError, got %q", expr, msg)
		}
	}

	// Safe .env.example can be read; glob/tree omit blocked secrets.
	ex := evalScript(t, v, `lib.read(".env.example")`).(string)
	if !strings.Contains(ex, "PUBLIC=ok") {
		t.Fatalf("expected .env.example readable, got %q", ex)
	}
	files := asSlice(t, evalScript(t, v, `lib.glob(".")`))
	for _, f := range files {
		s := f.(string)
		if s == ".env" || s == ".env.local" || strings.HasSuffix(s, ".pem") || strings.HasSuffix(s, ".key") || strings.Contains(s, ".ssh") || strings.Contains(s, ".aws") || strings.HasPrefix(s, "id_ed25519") {
			t.Fatalf("lib.glob leaked secret file %q in %v", s, files)
		}
	}
}

func TestTextReadObjectAndGrepRegexHint(t *testing.T) {
	ws, _ := setupWorkspace(t)
	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws})

	// 1. lib.text formats single slice, array of slices, sections, {sections}, {hits}, grepContext, aroundLine.
	got := asMap(t, evalScript(t, v, `({
		singleSlice: lib.text(lib.slices("src/engine.go", 2, 3)),
		arraySlices: lib.text(lib.slices([{ path: "src/engine.go", start: 2, end: 3 }])),
		sectionsArr: lib.text(lib.sections("docs/SPEC.md", /Security/i)),
		sectionsWrap: lib.text({ path: "docs/SPEC.md", sections: [{ title: "Security", start: 12, end: 14, text: "Zero ambient" }] }),
		hitsWrap: lib.text({ hits: [{ file: "src/engine.go", line: 3, snippet: "TODO: optimize" }] }),
		grepCtx: lib.text(lib.grepContext("TODO", { path: "src/engine.go", radius: 1 })),
		around: lib.text(lib.aroundLine("src/engine.go", 3, 1)),
	})`))

	for _, k := range []string{"singleSlice", "arraySlices"} {
		s := got[k].(string)
		if !strings.HasPrefix(s, "--- src/engine.go:2-3 ---\n") || strings.Contains(s, `"content"`) {
			t.Fatalf("%s fell back to JSON or wrong header: %q", k, s)
		}
	}
	if s := got["sectionsArr"].(string); !strings.HasPrefix(s, "--- Security:") || strings.Contains(s, `"title"`) {
		t.Fatalf("sectionsArr wrong format: %q", s)
	}
	if s := got["sectionsWrap"].(string); !strings.HasPrefix(s, "--- docs/SPEC.md:12-14 ---\nZero ambient") {
		t.Fatalf("sectionsWrap wrong format: %q", s)
	}
	if s := got["hitsWrap"].(string); !strings.HasPrefix(s, "--- src/engine.go:3 ---\nTODO: optimize") {
		t.Fatalf("hitsWrap wrong format: %q", s)
	}
	if s := got["grepCtx"].(string); !strings.HasPrefix(s, "--- src/engine.go:2-4 ---\n") {
		t.Fatalf("grepCtx wrong format: %q", s)
	}
	if s := got["around"].(string); !strings.HasPrefix(s, "--- src/engine.go:2-4 ---\n") {
		t.Fatalf("around wrong format: %q", s)
	}

	// 2. lib.read object first arg.
	rd := asMap(t, evalScript(t, v, `({
		byPath: lib.read({ path: "src/engine.go", start: 2, end: 2 }),
		byFile: lib.read({ file: "src/engine.go", startLine: 1, endLine: 1 }),
	})`))
	if rd["byPath"] != "func RunEngine(x int) int {" || rd["byFile"] != "package engine" {
		t.Fatalf("lib.read object form mismatch: %#v", rd)
	}

	// 3. lib.grepSummary regex hint on 0 literal matches.
	gs := asMap(t, evalScript(t, v, `({
		pipe: lib.grepSummary("RunEngine|Helper", { path: "src" }),
		regexOK: lib.grepSummary("RunEngine|Helper", { path: "src", isRegex: true }),
		plainMiss: lib.grepSummary("NO_SUCH_LITERAL", { path: "src" }),
	})`))
	pipe := asMap(t, gs["pipe"])
	if pipe["hint"] != "0 literal matches; query looks like a regex — pass /regex/ or {isRegex: true}" {
		t.Fatalf("expected regex hint on pipe query, got %#v", pipe)
	}
	if _, hasHint := asMap(t, gs["regexOK"])["hint"]; hasHint {
		t.Fatalf("did not expect hint when isRegex=true: %#v", gs["regexOK"])
	}
	if _, hasHint := asMap(t, gs["plainMiss"])["hint"]; hasHint {
		t.Fatalf("did not expect hint for plain literal miss: %#v", gs["plainMiss"])
	}
}

func TestRWCheckAndMultiCheckExitCodes(t *testing.T) {
	ws, _ := setupWorkspace(t)
	if err := os.MkdirAll(filepath.Join(ws, "repo_ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "repo_gate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "repo_partial"), 0o755); err != nil {
		t.Fatal(err)
	}

	var manyRegs strings.Builder
	manyRegs.WriteString(`<quality-delta gating="2">`)
	for i := 0; i < 25; i++ {
		gAttr := ""
		if i == 22 || i == 23 {
			gAttr = ` gating="1"`
		}
		fmt.Fprintf(&manyRegs, `<r kind="complexity" sym="Fn%d" p="a.go:%d" was="5" now="18"%s/>`, i, i+1, gAttr)
	}
	manyRegs.WriteString(`</quality-delta>`)

	runner := &fakeRipwire{fn: func(dir string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "--quality-delta" {
			hasCompact := len(args) >= 2 && args[1] == "--legend=compact"
			if !hasCompact {
				return "", "missing --legend=compact", exitCodeError{code: 1, msg: "missing compact"}
			}
			slash := filepath.ToSlash(dir)
			switch {
			case strings.HasSuffix(slash, "/repo_ok"):
				return `<quality-delta gating="0"/>`, "", nil
			case strings.HasSuffix(slash, "/repo_gate"):
				return manyRegs.String(), "", exitCodeError{code: 2, msg: "exit status 2"}
			case strings.HasSuffix(slash, "/repo_partial"):
				return `<quality-delta partial="1" gating="0"/>`, "", exitCodeError{code: 6, msg: "exit status 6"}
			}
		}
		if len(args) > 0 && strings.HasPrefix(args[0], "--edit-check=") {
			return `<edit-check status="ok"/>`, "", nil
		}
		return "", "", nil
	}}

	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, RipwireRunner: runner})

	got := asMap(t, evalScript(t, v, `({
		ok: lib.rw.check("repo_ok", "RunEngine"),
		gate: lib.rw.check("repo_gate"),
		partial: lib.rw.check("repo_partial"),
		multi: lib.rw.multiCheck(["repo_ok", "repo_gate", "repo_partial"]),
		multiVerbose: lib.rw.multiCheck(["repo_ok"], { verbose: true }),
	})`))

	okRes := asMap(t, got["ok"])
	if okRes["ok"] != true || okRes["status"] != "ok" || okRes["partial"] != false || numOf(t, okRes["exitCode"]) != 0 || numOf(t, okRes["gating"]) != 0 || len(asSlice(t, okRes["checks"])) != 1 {
		t.Fatalf("repo_ok check mismatch: %#v", okRes)
	}

	gateRes := asMap(t, got["gate"])
	if gateRes["ok"] != false || gateRes["status"] != "gating_regressions" || gateRes["partial"] != false || numOf(t, gateRes["exitCode"]) != 2 || numOf(t, gateRes["gating"]) != 2 || gateRes["truncated"] != true {
		t.Fatalf("repo_gate check mismatch: %#v", gateRes)
	}
	if regs := asSlice(t, gateRes["regressions"]); len(regs) != 20 {
		t.Fatalf("expected regressions capped to 20, got %d", len(regs))
	}

	partialRes := asMap(t, got["partial"])
	if partialRes["ok"] != false || partialRes["status"] != "partial" || partialRes["partial"] != true || numOf(t, partialRes["exitCode"]) != 6 {
		t.Fatalf("repo_partial check mismatch: %#v", partialRes)
	}

	multi := asSlice(t, got["multi"])
	if len(multi) != 3 {
		t.Fatalf("expected 3 multiCheck results, got %#v", multi)
	}
	m0 := asMap(t, multi[0])
	m1 := asMap(t, multi[1])
	m2 := asMap(t, multi[2])
	if _, hasOut := m0["output"]; hasOut {
		t.Fatalf("expected compact multiCheck to omit raw output by default: %#v", m0)
	}
	if m1["status"] != "gating_regressions" || numOf(t, m1["regressionsCount"]) != 25 || len(asSlice(t, m1["regressions"])) != 10 {
		t.Fatalf("multiCheck[1] mismatch: %#v", m1)
	}
	if m2["status"] != "partial" || m2["partial"] != true || numOf(t, m2["exitCode"]) != 6 {
		t.Fatalf("multiCheck[2] mismatch: %#v", m2)
	}
	mv0 := asMap(t, asSlice(t, got["multiVerbose"])[0])
	if _, hasOut := mv0["output"]; !hasOut {
		t.Fatalf("expected verbose multiCheck to include output: %#v", mv0)
	}
}

func TestGitShowFileHintOptsAndEnvSanitization(t *testing.T) {
	haveGit(t)
	ws := setupGitWorkspace(t)
	writeTestFile(t, filepath.Join(ws, "src", "util.go"), "package p\nfunc A() { /* v2 */ }\n")
	runGit(t, ws, "add", "src/util.go")
	runGit(t, ws, "commit", "-m", "second commit")
	writeTestFile(t, filepath.Join(ws, "src", "util.go"), "package p\nfunc A() { /* v3 */ }\n")

	// Set hostile GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE in process env to verify sanitization.
	t.Setenv("GIT_DIR", "/nonexistent/evil-git-dir")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/evil-worktree")
	t.Setenv("GIT_INDEX_FILE", "/nonexistent/evil-index")

	v, _ := bindRuntime(t, libops.Config{WorkspaceRoot: ws, AllowGit: true})

	got := asMap(t, evalScript(t, v, `({
		showDefault: lib.git.show(),
		showStat: lib.git.show(".", "HEAD", { stat: true, patch: false }),
		showRevOnly: lib.git.show("HEAD:src/engine.go"),
		showMax: lib.git.show(".", "HEAD", { maxBytes: 24 }),
		diffOpts1: lib.git.diff({ path: "src/util.go" }),
		diffStatOpts1: lib.git.diffStat({ ref: "HEAD~1" }),
		logOpts1: lib.git.log({ limit: 1, file: "src/util.go" }),
		logDirOpts: lib.git.log(".", { n: 2, since: "2000-01-01" }),
	})`))

	sh := asMap(t, got["showDefault"])
	if !strings.Contains(sh["output"].(string), "second commit") || sh["rev"] != "HEAD" {
		t.Fatalf("git.show default mismatch: %#v", sh)
	}
	shStat := asMap(t, got["showStat"])
	if !strings.Contains(shStat["output"].(string), "src/util.go") || strings.Contains(shStat["output"].(string), "diff --git") {
		t.Fatalf("git.show stat+no-patch mismatch: %#v", shStat)
	}
	shBlob := asMap(t, got["showRevOnly"])
	if !strings.Contains(shBlob["output"].(string), "func B()") {
		t.Fatalf("git.show blob mismatch: %#v", shBlob)
	}
	shMax := asMap(t, got["showMax"])
	if len(shMax["output"].(string)) > 24 || shMax["truncated"] != true {
		t.Fatalf("git.show maxBytes mismatch: %#v", shMax)
	}
	if asMap(t, got["diffOpts1"])["empty"] != false {
		t.Fatalf("git.diff opts-as-1st-arg mismatch: %#v", got["diffOpts1"])
	}
	if asMap(t, got["diffStatOpts1"])["empty"] != false {
		t.Fatalf("git.diffStat opts-as-1st-arg mismatch: %#v", got["diffStatOpts1"])
	}
	if len(asSlice(t, asMap(t, got["logOpts1"])["commits"])) != 1 {
		t.Fatalf("git.log opts-as-1st-arg mismatch: %#v", got["logOpts1"])
	}
	if len(asSlice(t, asMap(t, got["logDirOpts"])["commits"])) != 2 {
		t.Fatalf("git.log dir+opts mismatch: %#v", got["logDirOpts"])
	}

	// File-vs-dir hint on git ops.
	for _, expr := range []string{
		`lib.git.status("src/util.go")`,
		`lib.git.diff("src/util.go")`,
		`lib.git.log("src/util.go")`,
		`lib.git.show("src/util.go")`,
	} {
		msg := evalCatch(t, v, expr)
		if !strings.Contains(msg, "(hint: lib.git.* expects a repository directory path, not a file path)") {
			t.Fatalf("%s: missing file-vs-dir hint, got %q", expr, msg)
		}
	}

	// Flag injection & secret-path policy on lib.git.show.
	assertContainsAny(t, evalCatch(t, v, `lib.git.show(".", "--output=/tmp/evil")`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.git.show("--stat")`), "must not start")
	assertContainsAny(t, evalCatch(t, v, `lib.git.show(".", "HEAD:.env")`), "SecurityError")
	assertContainsAny(t, evalCatch(t, v, `lib.git.show("HEAD:.ssh/id_rsa")`), "SecurityError")
}
