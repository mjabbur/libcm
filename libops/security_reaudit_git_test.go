package libops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestSecurityReauditGit_ShowRevisionSearchBypass(t *testing.T) {
	ws := t.TempDir()
	viewTestRepo(t, ws, "README.md", "hello\n")
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET_TOKEN=super_secret_123\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viewTestGit(t, ws, "add", ".env")
	viewTestGit(t, ws, "commit", "-m", "initial secret commit")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viewTestGit(t, ws, "add", "README.md")
	viewTestGit(t, ws, "commit", "-m", "update readme")

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})

	for _, rev := range []string{":/initial", "HEAD..:/initial", "HEAD...:/initial", ":0:.env", "HEAD:.env"} {
		_, err := v.Eval(`lib.git.show(".", ` + `"` + rev + `"` + `)`, compiler.CompileOptions{})
		if err == nil {
			t.Fatalf("expected lib.git.show(%q) to fail, but it succeeded", rev)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "blocked") {
			t.Fatalf("expected blocked error for lib.git.show(%q), got: %v", rev, err)
		}
	}

	// Valid single-revision blob spec for non-blocked file still works.
	blobRes := evalAudit(t, v, `lib.git.show(".", "HEAD:README.md")`).(map[string]any)
	if !strings.Contains(blobRes["output"].(string), "hello world") {
		t.Fatalf("expected HEAD:README.md blob content, got %q", blobRes["output"])
	}

	// Regular commit show still works and filters secret diffs.
	commitRes := evalAudit(t, v, `lib.git.show(".", "HEAD~1")`).(map[string]any)
	if strings.Contains(commitRes["output"].(string), "SECRET_TOKEN") {
		t.Fatalf("HEAD~1 commit show leaked secret: %q", commitRes["output"])
	}

	// Defense-in-depth: filterGitShowOutput never bypasses diff filtering for
	// revision-search, ranges, or reflog timestamps containing ':'.
	rawDiff := strings.Join([]string{
		"commit 1111111",
		"",
		"diff --git a/.env b/.env",
		"--- /dev/null",
		"+++ b/.env",
		"@@ -0,0 +1 @@",
		"+SECRET_TOKEN=super_secret_123",
		"diff --git a/README.md b/README.md",
		"--- a/README.md",
		"+++ b/README.md",
		"@@ -1 +1 @@",
		"-hello",
		"+hello world",
		"",
	}, "\n")
	for _, rev := range []string{":/initial", "HEAD..:/msg", "HEAD@{2020-01-01 12:00:00}"} {
		if isGitBlobSpec(rev) {
			t.Fatalf("isGitBlobSpec(%q) = true, want false", rev)
		}
		filtered := filterGitShowOutput(rawDiff, rev, false)
		if strings.Contains(filtered, "SECRET_TOKEN") || strings.Contains(filtered, ".env") {
			t.Fatalf("filterGitShowOutput(%q) leaked secret: %q", rev, filtered)
		}
		if !strings.Contains(filtered, "README.md") {
			t.Fatalf("filterGitShowOutput(%q) dropped safe diff: %q", rev, filtered)
		}
	}
	if !isGitBlobSpec("HEAD:README.md") || !isGitBlobSpec(":0:README.md") {
		t.Fatalf("expected valid non-blocked blob specs to return true")
	}
	if isGitBlobSpec("HEAD:.env") || isGitBlobSpec("HEAD:.") || isGitBlobSpec("HEAD^{tree}") {
		t.Fatalf("expected blocked/tree specs to return false from isGitBlobSpec")
	}
}

func TestSecurityReauditGit_DiffTreePathRefBlocked(t *testing.T) {
	ws := t.TempDir()
	viewTestRepo(t, ws, "safe.txt", "v1\n")
	credDir := filepath.Join(ws, "credentials")
	if err := os.MkdirAll(credDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "db.json"), []byte(`{"password":"top_secret_pw"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viewTestGit(t, ws, "add", "credentials/db.json")
	viewTestGit(t, ws, "commit", "-m", "add credentials")
	if err := os.WriteFile(filepath.Join(ws, "safe.txt"), []byte("v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viewTestGit(t, ws, "add", "safe.txt")
	viewTestGit(t, ws, "commit", "-m", "update safe")

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})

	blockedCalls := []string{
		`lib.git.diff(".", {ref: "HEAD:credentials"})`,
		`lib.git.diff(".", {base: "HEAD^{tree}"})`,
		`lib.git.diff(".", {ref: ":/add"})`,
		`lib.git.diffStat(".", {ref: "HEAD:credentials"})`,
		`lib.git.diffStat(".", {base: "HEAD^{tree}"})`,
		`lib.git.changedFiles(".", {base: "HEAD:credentials"})`,
		`lib.git.changedFiles(".", {ref: "HEAD^{tree}"})`,
	}
	for _, expr := range blockedCalls {
		_, err := v.Eval(expr, compiler.CompileOptions{})
		if err == nil {
			t.Fatalf("expected %s to fail, but it succeeded", expr)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "blocked") {
			t.Fatalf("expected blocked error for %s, got: %v", expr, err)
		}
	}

	// Normal commit refs continue working and never leak credentials/db.json.
	diffRes := evalAudit(t, v, `lib.git.diff(".", {ref: "HEAD~1"})`).(map[string]any)
	if strings.Contains(diffRes["diff"].(string), "top_secret_pw") {
		t.Fatalf("lib.git.diff leaked secret: %q", diffRes["diff"])
	}
	if !strings.Contains(diffRes["diff"].(string), "safe.txt") {
		t.Fatalf("lib.git.diff missing safe.txt: %q", diffRes["diff"])
	}
	statRes := evalAudit(t, v, `lib.git.diffStat(".", {ref: "HEAD~1"})`).(map[string]any)
	if statRes["empty"].(bool) {
		t.Fatalf("expected non-empty diffStat for safe.txt")
	}
	cfRes := evalAudit(t, v, `lib.git.changedFiles(".", {base: "HEAD~1"})`).(map[string]any)
	files := cfRes["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["path"] != "safe.txt" {
		t.Fatalf("unexpected changedFiles result: %#v", cfRes)
	}
}

func TestSecurityReauditGit_DelimiterEdgeCases(t *testing.T) {
	t.Run("diffStat_pipe_in_path", func(t *testing.T) {
		lines := []string{
			" dir | x/.env | 2 +-",
			` "dir | x/.env" | 2 +-`,
			" dir | a/{old => .env} | 2 +-",
			` "dir => x/.env" => safe.txt | 0`,
			" safe.txt | 1 +",
			" 5 files changed, 7 insertions(+)",
		}
		kept, summary := filterGitDiffStatLines(lines)
		if len(kept) != 2 {
			t.Fatalf("expected 2 kept lines (safe.txt + summary), got %#v", kept)
		}
		if !strings.Contains(kept[0], "safe.txt") {
			t.Fatalf("expected safe.txt to be kept, got %q", kept[0])
		}
		if strings.TrimSpace(summary) != "1 file changed" {
			t.Fatalf("expected adjusted summary '1 file changed', got %q", summary)
		}
	})

	t.Run("show_stat_pipe_in_path", func(t *testing.T) {
		raw := strings.Join([]string{
			"commit abc123",
			"",
			"    msg with | pipe",
			"",
			" dir | x/.env | 2 +-",
			" safe.txt     | 1 +",
			" 2 files changed, 3 insertions(+)",
			"",
		}, "\n")
		out := filterGitShowOutput(raw, "HEAD", true)
		if strings.Contains(out, ".env") {
			t.Fatalf("filterGitShowOutput leaked blocked stat line: %q", out)
		}
		if !strings.Contains(out, "safe.txt") || !strings.Contains(out, "msg with | pipe") {
			t.Fatalf("filterGitShowOutput dropped safe lines: %q", out)
		}
	})

	t.Run("status_porcelain_arrow_in_filename", func(t *testing.T) {
		blocked := []string{
			`R  "dir -> x/.env" -> safe.txt`,
			`R  safe.txt -> "dir -> x/.env"`,
			`R  dir -> x/.env -> safe.txt`,
			`R  safe.txt -> dir -> x/.env`,
			` M "dir -> x/.env"`,
		}
		for _, line := range blocked {
			if item, ok := parseStatusPorcelainLine(line); ok {
				t.Fatalf("expected %q to be blocked, got %+v", line, item)
			}
			if !isBlockedGitStatusPath(line[3:]) {
				t.Fatalf("expected isBlockedGitStatusPath(%q) = true", line[3:])
			}
		}

		item, ok := parseStatusPorcelainLine(`R  "a -> b.txt" -> "c -> d.txt"`)
		if !ok || item.status != "R" || item.path != "c -> d.txt" {
			t.Fatalf("expected safe quoted rename to parse cleanly, got ok=%v item=%+v", ok, item)
		}

		item2, ok2 := parseStatusPorcelainLine(` M "a -> b.txt"`)
		if !ok2 || item2.status != "M" || item2.path != "a -> b.txt" {
			t.Fatalf("expected safe quoted path with arrow to parse cleanly, got ok=%v item=%+v", ok2, item2)
		}
	})
}

func TestSecurityReauditGit_ShowBlobOrTreeOIDBlocked(t *testing.T) {
	ws := t.TempDir()
	viewTestRepo(t, ws, "README.md", "hello\n")
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=blob_leak_val\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viewTestGit(t, ws, "add", ".env")
	viewTestGit(t, ws, "-c", "user.name=Libops Test", "-c", "user.email=libops@example.test", "commit", "-m", "add env")

	blobOID := viewTestGit(t, ws, "rev-parse", "HEAD:.env")
	commitOID := viewTestGit(t, ws, "rev-parse", "HEAD")
	treeOID := viewTestGit(t, ws, "rev-parse", "HEAD^{tree}")
	viewTestGit(t, ws, "tag", "blob-tag", blobOID)
	viewTestGit(t, ws, "tag", "tree-tag", treeOID)
	viewTestGit(t, ws, "-c", "user.name=Libops Test", "-c", "user.email=libops@example.test", "tag", "-a", "blob-atag", "-m", "blob tag", blobOID)
	viewTestGit(t, ws, "-c", "user.name=Libops Test", "-c", "user.email=libops@example.test", "tag", "-a", "commit-atag", "-m", "commit tag", commitOID)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})

	for _, rev := range []string{blobOID, "blob-tag", "blob-atag", treeOID, "tree-tag"} {
		_, err := v.Eval(`lib.git.show(".", `+"`"+rev+"`"+`)`, compiler.CompileOptions{})
		if err == nil {
			t.Fatalf("expected lib.git.show(%q) to fail with SecurityError, but it succeeded", rev)
		}
		if !strings.Contains(err.Error(), "SecurityError") || strings.Contains(err.Error(), "blob_leak_val") {
			t.Fatalf("expected SecurityError without secret leak for lib.git.show(%q), got: %v", rev, err)
		}
	}

	for _, rev := range []string{"HEAD", commitOID, "commit-atag"} {
		res := evalAudit(t, v, `lib.git.show(".", `+"`"+rev+"`"+`)`).(map[string]any)
		out := res["output"].(string)
		if strings.Contains(out, "blob_leak_val") || strings.Contains(out, ".env") {
			t.Fatalf("lib.git.show(%q) leaked .env diff: %q", rev, out)
		}
	}
}
