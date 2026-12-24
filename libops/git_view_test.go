package libops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func viewTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if len(args) > 0 && args[0] == "commit" {
		args = append([]string{"-c", "user.name=Libops Test", "-c", "user.email=libops@example.test"}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, stderr, err := runBoundedCommand(ctx, dir, "git", args, nil, 64<<10)
	if err != nil {
		t.Fatalf("git %v: %v\n%s\n%s", args, err, stderr, out)
	}
	return strings.TrimSpace(out)
}

func viewTestRepo(t *testing.T, dir, file, content string) string {
	t.Helper()
	viewTestGit(t, dir, "init", "-q", "-b", "main")
	writeAuditFile(t, dir, file, content+"\n", 0644)
	viewTestGit(t, dir, "add", "--", file)
	tree := viewTestGit(t, dir, "write-tree")
	hash := viewTestGit(t, dir, "-c", "user.name=Libops Test", "-c", "user.email=libops@example.test", "commit-tree", tree, "-m", content)
	viewTestGit(t, dir, "update-ref", "HEAD", hash)
	return hash
}

func TestGitViewOmitsAlternateObjectStores(t *testing.T) {
	external, ws := t.TempDir(), t.TempDir()
	const secret = "external-object-content"
	hash := viewTestRepo(t, external, "external.txt", secret)
	viewTestRepo(t, ws, "local.txt", "local content")
	for _, name := range []string{"alternates", "http-alternates"} {
		writeAuditFile(t, ws, filepath.Join(".git", "objects", "info", name), filepath.ToSlash(filepath.Join(external, ".git", "objects"))+"\n", 0644)
	}
	if got := viewTestGit(t, ws, "log", "-1", "--format=%s", hash); got != secret {
		t.Fatalf("native git did not use the alternate store: %q", got)
	}
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
	if got := evalAudit(t, v, `lib.git.status().clean && lib.git.log().commits[0].subject === "local content"`); got != true {
		t.Fatalf("local objects should remain usable: %v", got)
	}
	assertRejected := func(expr string) {
		t.Helper()
		got := evalAudit(t, v, `(() => { try { return `+expr+`; } catch (e) { return "rejected"; } })()`)
		if got != "rejected" {
			t.Fatalf("%s accepted an external object: %#v", expr, got)
		}
	}
	assertRejected(fmt.Sprintf(`lib.git.diff(".", {ref: %q})`, hash))
	viewTestGit(t, ws, "update-ref", "HEAD", hash)
	viewTestGit(t, ws, "status", "--porcelain") // native can read the external HEAD
	assertRejected(`lib.git.log()`)
	assertRejected(`lib.git.status()`)
}

func TestGitViewRejectsSymlinkedMetadata(t *testing.T) {
	for _, name := range []string{"refs/heads/external", "HEAD", "index", "packed-refs", "shallow", "config", "sharedindex." + strings.Repeat("a", 40), "objects/aa/" + strings.Repeat("b", 38), "objects/pack/pack-" + strings.Repeat("a", 40) + ".idx"} {
		t.Run(name, func(t *testing.T) {
			ws, external := t.TempDir(), t.TempDir()
			hash := viewTestRepo(t, ws, "local.txt", "local content")
			writeAuditFile(t, external, "target", hash+"\n", 0644)
			link := filepath.Join(ws, ".git", filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(external, "target"), link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
			if out, stderr, err := rt.gitRunner.RunGit(context.Background(), rt.resolvedRoot, []string{"status", "--porcelain"}); !errors.Is(err, ErrSandboxEscape) {
				t.Fatalf("wanted metadata rejection, got %v: %q %q", err, out, stderr)
			}
		})
	}
}

func TestGitViewNeverLoadsRepoCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell marker script")
	}
	ws, external := t.TempDir(), t.TempDir()
	writeAuditFile(t, ws, ".gitattributes", "*.txt diff=marker filter=marker\n", 0644)
	viewTestRepo(t, ws, "note.txt", "old")
	marker := filepath.Join(external, "called")
	script := filepath.Join(external, "marker.sh")
	writeAuditFile(t, external, "marker.sh", "#!/bin/sh\nprintf 'called' >> '"+strings.ReplaceAll(marker, "'", "'\\''")+"'\ncat\n", 0755)
	for _, key := range []string{"core.fsmonitor", "diff.external", "diff.marker.textconv", "filter.marker.clean"} {
		viewTestGit(t, ws, "config", key, script)
	}
	writeAuditFile(t, ws, "note.txt", "new\n", 0644)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
	check := func() {
		t.Helper()
		if got := evalAudit(t, v, `lib.git.worktrees().worktrees.length === 1 &&
			lib.git.status().unstaged === 1 && lib.git.diff().diff.includes("+new") &&
			lib.git.log().commits[0].subject === "old"`); got != true {
			t.Fatalf("sanitized operations did not return expected results: %v", got)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("repository configured command executed (marker stat: %v)", err)
		}
	}
	check()
	// A malformed include would fail even a rev-parse discovery subprocess.
	writeAuditFile(t, external, "invalid-config", "[[\n", 0644)
	viewTestGit(t, ws, "config", "include.path", filepath.Join(external, "invalid-config"))
	check()
}

func TestGitViewConfinesWorktrees(t *testing.T) {
	ws, external := t.TempDir(), t.TempDir()
	ws, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(ws, "main"), filepath.Join(ws, "linked")
	if err := os.Mkdir(main, 0755); err != nil {
		t.Fatal(err)
	}
	viewTestRepo(t, main, "note.txt", "initial")
	viewTestGit(t, main, "worktree", "add", "-qb", "linked", linked)
	viewTestGit(t, main, "worktree", "lock", "--reason", "fixture", linked)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
	if got := evalAudit(t, v, `(() => {
		const entries = lib.git.worktrees("linked").worktrees;
		return entries.length === 2 && entries[0].branch === "main" &&
			entries[1].branch === "linked" && entries[1].path === "linked" &&
			entries[1].locked && !entries[1].prunable && lib.git.status("linked").clean;
	})()`); got != true {
		t.Fatalf("confined linked worktree not preserved: %v", got)
	}
	viewTestGit(t, main, "worktree", "add", "-qb", "external", filepath.Join(external, "external"))
	if got := evalAudit(t, v, `(() => { try { return lib.git.worktrees("main"); } catch (e) { return String(e); } })()`); !strings.Contains(fmt.Sprint(got), "unconfined git metadata") {
		t.Fatalf("external worktree not rejected: %#v", got)
	}
	outsideVM, _ := bindAuditRuntime(t, Config{WorkspaceRoot: external, AllowGit: true})
	if got := evalAudit(t, outsideVM, `(() => { try { return lib.git.status("external"); } catch (e) { return String(e); } })()`); !strings.Contains(fmt.Sprint(got), "unconfined git metadata") {
		t.Fatalf("external git directory not rejected: %#v", got)
	}
}

func TestGitViewStatusParity(t *testing.T) {
	for _, setup := range []string{"split-index", "filemode", "packed-objects"} {
		t.Run(setup, func(t *testing.T) {
			ws := t.TempDir()
			viewTestRepo(t, ws, "note.txt", "initial")
			switch setup {
			case "split-index":
				viewTestGit(t, ws, "update-index", "--split-index")
				if indexes, err := filepath.Glob(filepath.Join(ws, ".git", "sharedindex.*")); err != nil || len(indexes) == 0 {
					t.Fatalf("split index fixture missing shared index: %v", err)
				}
			case "filemode":
				if runtime.GOOS == "windows" {
					t.Skip("executable bit unavailable")
				}
				viewTestGit(t, ws, "config", "core.filemode", "false")
				if err := os.Chmod(filepath.Join(ws, "note.txt"), 0755); err != nil {
					t.Fatal(err)
				}
			case "packed-objects":
				viewTestGit(t, ws, "repack", "-ad")
				viewTestGit(t, ws, "pack-refs", "--all")
			}
			if got := viewTestGit(t, ws, "status", "--porcelain=v1"); got != "" {
				t.Fatalf("native status is not clean: %s", got)
			}
			v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
			if got := evalAudit(t, v, `lib.git.status().clean && lib.git.log().commits[0].subject === "initial"`); got != true {
				t.Fatalf("status/log do not match native git: %v", got)
			}
		})
	}
}

func TestGitViewConfigFilemodeSpellings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bit unavailable")
	}
	for _, spelling := range []string{"0", "no", "NO", "off"} {
		t.Run("false_"+spelling, func(t *testing.T) {
			ws := t.TempDir()
			viewTestRepo(t, ws, "note.txt", "initial")
			viewTestGit(t, ws, "config", "core.filemode", spelling)
			if err := os.Chmod(filepath.Join(ws, "note.txt"), 0755); err != nil {
				t.Fatal(err)
			}
			if got := viewTestGit(t, ws, "status", "--porcelain=v1"); got != "" {
				t.Fatalf("native status is not clean for %q: %s", spelling, got)
			}
			v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
			data, err := os.ReadFile(filepath.Join(ws, ".git", "config"))
			if err != nil {
				t.Fatal(err)
			}
			if got := gitViewConfig(data); !strings.Contains(got, "\tfilemode = false\n") {
				t.Fatalf("synthetic config did not canonicalize %q to false: %q", spelling, got)
			}
			if got := evalAudit(t, v, `lib.git.status().clean && lib.git.status().files.length === 0`); got != true {
				t.Fatalf("status reported dirty on chmod +x with core.filemode=%s: %v", spelling, got)
			}
		})
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"1", "true"},
		{"yes", "true"},
		{"ON", "true"},
		{"0", "false"},
		{"no", "false"},
		{"off", "false"},
	} {
		cfg := gitViewConfig([]byte("[core]\n\tfilemode = " + tc.raw + "\n"))
		if !strings.Contains(cfg, "\tfilemode = "+tc.want+"\n") {
			t.Fatalf("gitViewConfig(%q) = %q, want filemode = %s", tc.raw, cfg, tc.want)
		}
	}
}
