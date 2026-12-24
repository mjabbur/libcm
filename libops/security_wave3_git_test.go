package libops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type wave3StderrGitRunner struct {
	stderr string
	stdout string
	err    error
}

func (g *wave3StderrGitRunner) RunGit(_ context.Context, _ string, _ []string) (string, string, error) {
	return g.stdout, g.stderr, g.err
}

func TestSecurityWave3Git_M19_WorktreeAndStderrPathSanitization(t *testing.T) {
	t.Run("worktrees_relative_paths_root_and_linked", func(t *testing.T) {
		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Repo at workspace root: worktree path must be ".".
		rootRepo := filepath.Join(ws, "rootrepo")
		if err := os.MkdirAll(rootRepo, 0755); err != nil {
			t.Fatal(err)
		}
		viewTestRepo(t, rootRepo, "a.txt", "root")
		vRoot, _ := bindAuditRuntime(t, Config{WorkspaceRoot: rootRepo, AllowGit: true})
		rootRes := evalAudit(t, vRoot, `lib.git.worktrees(".")`).(map[string]any)
		rootWTs := rootRes["worktrees"].([]any)
		if len(rootWTs) != 1 {
			t.Fatalf("expected 1 root worktree, got %#v", rootRes)
		}
		rootPath := rootWTs[0].(map[string]any)["path"].(string)
		if rootPath != "." {
			t.Fatalf("expected root worktree path %q, got %q", ".", rootPath)
		}
		if strings.Contains(rootPath, realWS) || strings.Contains(rootPath, ws) {
			t.Fatalf("root worktree leaked host path: %q", rootPath)
		}

		// 2. Main + nested linked worktree inside workspace: paths must be "main" and "sub/wt".
		mainDir := filepath.Join(ws, "main")
		wtDir := filepath.Join(ws, "sub", "wt")
		if err := os.MkdirAll(mainDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(wtDir), 0755); err != nil {
			t.Fatal(err)
		}
		viewTestRepo(t, mainDir, "note.txt", "init")
		viewTestGit(t, mainDir, "worktree", "add", "-qb", "feat", wtDir)

		vNested, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
		nestedRes := evalAudit(t, vNested, `lib.git.worktrees("main")`).(map[string]any)
		nestedWTs := nestedRes["worktrees"].([]any)
		if len(nestedWTs) != 2 {
			t.Fatalf("expected 2 worktrees, got %#v", nestedRes)
		}
		got0 := nestedWTs[0].(map[string]any)["path"].(string)
		got1 := nestedWTs[1].(map[string]any)["path"].(string)
		if got0 != "main" || got1 != "sub/wt" {
			t.Fatalf("expected relative worktree paths [main, sub/wt], got [%q, %q]", got0, got1)
		}
		for _, p := range []string{got0, got1} {
			if filepath.IsAbs(p) || strings.Contains(p, realWS) || strings.Contains(p, ws) {
				t.Fatalf("worktree path leaked host path: %q", p)
			}
		}
	})

	t.Run("worktrees_redacts_outside_and_rewrites_runner_abs_paths", func(t *testing.T) {
		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		runner := &wave3StderrGitRunner{
			stdout: strings.Join([]string{
				"worktree " + filepath.ToSlash(realWS),
				"HEAD 1111",
				"branch refs/heads/main",
				"",
				"worktree " + filepath.ToSlash(filepath.Join(realWS, "sub", "wt")),
				"HEAD 2222",
				"branch refs/heads/wt",
				"",
				"worktree /external/host/secret-repo",
				"HEAD 3333",
				"detached",
				"",
			}, "\n"),
		}
		v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, GitRunner: runner})
		res := evalAudit(t, v, `lib.git.worktrees(".")`).(map[string]any)
		wts := res["worktrees"].([]any)
		if len(wts) != 3 {
			t.Fatalf("expected 3 worktree entries, got %#v", res)
		}
		p0 := wts[0].(map[string]any)["path"].(string)
		p1 := wts[1].(map[string]any)["path"].(string)
		p2 := wts[2].(map[string]any)["path"].(string)
		if p0 != "." || p1 != "sub/wt" || p2 != "<outside-workspace>" {
			t.Fatalf("unexpected sanitized worktree paths: [%q, %q, %q]", p0, p1, p2)
		}

		// restoreWorktreePaths also redacts unmapped viewDir or host-absolute lines.
		view := gitView{
			dir:           "/tmp/libcm-git-secret",
			worktreePaths: map[string]string{"/tmp/libcm-git-secret": "."},
		}
		restored := view.restoreWorktreePaths("worktree /tmp/libcm-git-secret\nworktree /tmp/libcm-git-secret/unmapped\nworktree /outside/abs\n")
		if strings.Contains(restored, "/tmp/libcm-git-secret") || strings.Contains(restored, "/outside/abs") {
			t.Fatalf("restoreWorktreePaths leaked host path: %q", restored)
		}
	})

	t.Run("sanitizeGitStderr_and_multiStatus_and_execGitRunner", func(t *testing.T) {
		base := t.TempDir()
		realTarget := filepath.Join(base, "real-ws")
		symLink := filepath.Join(base, "sym-ws")
		if err := os.MkdirAll(realTarget, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, symLink); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		realTargetEval, err := filepath.EvalSymlinks(realTarget)
		if err != nil {
			t.Fatal(err)
		}
		viewDir := filepath.Join(base, "libcm-git-999")

		raw := fmt.Sprintf("fatal: '%s/.git/HEAD': bad ref; root='%s/sub'; alias=%s/file; sibling=%s-other/x",
			viewDir, realTargetEval, symLink, realTargetEval)
		clean := sanitizeGitStderr(raw, symLink, viewDir)
		for _, forbidden := range []string{viewDir, realTargetEval + "/sub", symLink} {
			if strings.Contains(clean, forbidden) {
				t.Fatalf("sanitizeGitStderr left host path %q in %q", forbidden, clean)
			}
		}
		if !strings.Contains(clean, "'<workspace>/.git/HEAD'") || !strings.Contains(clean, "'<workspace>/sub'") || !strings.Contains(clean, "alias=<workspace>/file") || !strings.Contains(clean, "sibling="+realTargetEval+"-other/x") {
			t.Fatalf("sanitizeGitStderr unexpected output: %q", clean)
		}

		// Verify lib.git.multiStatus and other ops scrub host paths from stderr and errors.
		runner := &wave3StderrGitRunner{
			stderr: fmt.Sprintf("fatal: cannot access '%s/repo/.git' or '%s/file'", realTargetEval, symLink),
			err:    errors.New("exit status 128"),
		}
		if err := os.MkdirAll(filepath.Join(realTargetEval, "repo"), 0755); err != nil {
			t.Fatal(err)
		}
		v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: symLink, GitRunner: runner})

		ms := evalAudit(t, v, `lib.git.multiStatus(["repo"], { log: 0 })`).([]any)
		if len(ms) != 1 {
			t.Fatalf("expected 1 multiStatus item, got %#v", ms)
		}
		errMsg := ms[0].(map[string]any)["error"].(string)
		if strings.Contains(errMsg, realTargetEval) || strings.Contains(errMsg, symLink) {
			t.Fatalf("multiStatus error leaked host path: %q", errMsg)
		}
		if !strings.Contains(errMsg, "<workspace>/repo/.git") || !strings.Contains(errMsg, "<workspace>/file") {
			t.Fatalf("multiStatus error did not preserve sanitized context: %q", errMsg)
		}

		for _, expr := range []string{
			`lib.git.status("repo")`,
			`lib.git.diff("repo")`,
			`lib.git.diffStat("repo")`,
			`lib.git.log("repo")`,
			`lib.git.show("repo", "HEAD")`,
			`lib.git.worktrees("repo")`,
			`lib.git.changedFiles("repo")`,
		} {
			got := evalAudit(t, v, `(() => { try { `+expr+`; return ""; } catch (e) { return String(e); } })()`).(string)
			if got == "" {
				t.Fatalf("%s unexpectedly succeeded", expr)
			}
			if strings.Contains(got, realTargetEval) || strings.Contains(got, symLink) {
				t.Fatalf("%s error leaked host path: %q", expr, got)
			}
		}

		// Real execGitRunner failure (e.g. non-git subdir) must not leak viewDir or workspace path.
		if err := os.MkdirAll(filepath.Join(realTargetEval, "notgit"), 0755); err != nil {
			t.Fatal(err)
		}
		vReal, _ := bindAuditRuntime(t, Config{WorkspaceRoot: symLink, AllowGit: true})
		msReal := evalAudit(t, vReal, `lib.git.multiStatus(["notgit"], { log: 0 })`).([]any)
		realErrMsg := msReal[0].(map[string]any)["error"].(string)
		if strings.Contains(realErrMsg, realTargetEval) || strings.Contains(realErrMsg, symLink) || strings.Contains(realErrMsg, "libcm-git-") {
			t.Fatalf("real execGitRunner multiStatus leaked host path: %q", realErrMsg)
		}
	})
}
