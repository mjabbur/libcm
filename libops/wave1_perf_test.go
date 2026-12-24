package libops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestWave1_GlobNarrowingAndDirPruning(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/lib.rs", "struct CodemodeTool {}\n", 0644)
	writeAuditFile(t, ws, "src/tools/git.rs", "impl CodemodeTool {}\n", 0644)
	writeAuditFile(t, ws, "top.txt", "top level\n", 0644)
	writeAuditFile(t, ws, "alpha/nested/a.go", "package alpha\n", 0644)
	writeAuditFile(t, ws, "beta/nested/b.go", "package beta\n", 0644)
	writeAuditFile(t, ws, ".env", "SECRET=1\n", 0644)

	// Populate a large unrelated directory to verify narrowing avoids walking it.
	for i := range 300 {
		writeAuditFile(t, ws, filepath.Join("target", "debug", "deps", "art_"+string(rune('a'+i%26))+"_"+filepath.Base(t.Name()), "file.rlib"), "bin", 0644)
	}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// 1. Narrowing "src/**/*.rs" matches only src files and does not burn fuel walking target/.
	fuelSrc, err := evalFuelUsed(t, v, `lib.glob("src/**/*.rs").join(",")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("glob src/**/*.rs: %v", err)
	}
	if got := evalAudit(t, v, `lib.glob("src/**/*.rs").join(",")`); got != "src/lib.rs,src/tools/git.rs" {
		t.Fatalf("glob src/**/*.rs = %v", got)
	}
	if fuelSrc > 200 {
		t.Fatalf("glob src/**/*.rs burned too much fuel (%d), likely walked target/", fuelSrc)
	}

	// 2. Non-existent static prefix returns empty without error or walking workspace.
	if got := evalAudit(t, v, `lib.glob("missing/**/*.rs").length`); got != float64(0) {
		t.Fatalf("missing static prefix = %v, want 0", got)
	}

	// 3. Static prefix pointing to a regular file: "top.txt/**" matches file, "top.txt/*" returns empty.
	if got := evalAudit(t, v, `lib.glob("top.txt/**").join(",")`); got != "top.txt" {
		t.Fatalf("top.txt/** = %v, want top.txt", got)
	}
	if got := evalAudit(t, v, `lib.glob("top.txt/*").length`); got != float64(0) {
		t.Fatalf("top.txt/* = %v, want 0", got)
	}

	// 4. Directory pruning on "*.txt" skips subdirectories (including target/).
	fuelTop, err := evalFuelUsed(t, v, `lib.glob("*.txt").join(",")`, libcm.DefaultConfig().FuelLimit)
	if err != nil {
		t.Fatalf("glob *.txt: %v", err)
	}
	if got := evalAudit(t, v, `lib.glob("*.txt").join(",")`); got != "top.txt" {
		t.Fatalf("glob *.txt = %v", got)
	}
	if fuelTop > 200 {
		t.Fatalf("glob *.txt burned too much fuel (%d), likely descended into subdirs", fuelTop)
	}

	// 5. Prefix glob pruning "a*/**/*.go" skips beta/ and target/.
	if got := evalAudit(t, v, `lib.glob("a*/**/*.go").join(",")`); got != "alpha/nested/a.go" {
		t.Fatalf("glob a*/**/*.go = %v", got)
	}

	// 6. maxDepth respects narrowed prefix depth offset.
	if got := evalAudit(t, v, `lib.glob("src/**/*.rs", { maxDepth: 2 }).join(",")`); got != "src/lib.rs" {
		t.Fatalf("glob src/**/*.rs maxDepth=2 = %v, want src/lib.rs", got)
	}
	if got := evalAudit(t, v, `lib.glob("src/**/*.rs", { maxDepth: 1 }).length`); got != float64(0) {
		t.Fatalf("glob src/**/*.rs maxDepth=1 = %v, want 0", got)
	}

	// 7. Blocked secret static prefix still fails closed with SecurityError.
	if got := evalAudit(t, v, `(() => { try { lib.glob(".git/**"); return "ok"; } catch (e) { return String(e); } })()`); !strings.Contains(got.(string), "SecurityError") {
		t.Fatalf("blocked secret prefix not rejected: %v", got)
	}

	// 8. batchReplace with narrowed glob preserves diff and staged state.
	gotBR := evalAudit(t, v, `(() => {
		const r = lib.batchReplace("src/**/*.rs", "CodemodeTool", "CodemodeToolV2");
		return r.filesChanged === 2 && r.replacements === 2 && r.diff.includes("CodemodeToolV2") && !r.applied;
	})()`)
	if gotBR != true {
		t.Fatalf("batchReplace narrowed glob failed: %v", gotBR)
	}

	// 9. Workspace-internal symlink static prefix must NOT be followed.
	linkPath := filepath.Join(ws, "src_link")
	if err := os.Symlink(filepath.Join(ws, "src"), linkPath); err == nil {
		if got := evalAudit(t, v, `lib.glob("src_link/**/*.rs").length`); got != float64(0) {
			t.Fatalf("symlink static prefix unexpectedly followed: %v", got)
		}
	}
}

func TestWave1_GrepContextFastFilterAndSharedGitView(t *testing.T) {
	ws := t.TempDir()
	repo := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	viewTestRepo(t, repo, "src/a.txt", "hello PathPolicy world")
	writeAuditFile(t, repo, "src/b.txt", "nothing matches here\nline two\n", 0644)
	writeAuditFile(t, repo, "src/c.txt", "alpha\nPathPolicy hit\nomega\n", 0644)
	if err := os.MkdirAll(filepath.Join(ws, "notgit"), 0755); err != nil {
		t.Fatal(err)
	}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})

	gotGrep := evalAudit(t, v, `(() => {
		const c1 = lib.grepContext("repo/src", "PathPolicy", { radius: 1 });
		const c2 = lib.grepContext("repo/src", "pathpolicy", { caseSensitive: false, radius: 1 });
		const c3 = lib.grepContext("repo/src", /PathPolicy/, { radius: 1 });
		return c1.totalHits === 2 && c2.totalHits === 2 && c3.totalHits === 2;
	})()`)
	if gotGrep != true {
		t.Fatalf("grepContext parity failed: %v", gotGrep)
	}

	gotGit := evalAudit(t, v, `(() => {
		const ms = lib.git.multiStatus(["repo", "notgit"], { log: 1 });
		const sh = lib.git.show("repo", "HEAD", { stat: true });
		return ms.length === 2 &&
			ms[0].branch === "main" &&
			ms[0].untracked === 2 &&
			ms[0].recent.length === 1 &&
			ms[0].recent[0].subject === "hello PathPolicy world" &&
			typeof ms[1].error === "string" &&
			sh.output.includes("hello PathPolicy world");
	})()`)
	if gotGit != true {
		t.Fatalf("shared-view git multiStatus/show parity failed: %v", gotGit)
	}
}
