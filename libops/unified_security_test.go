package libops

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/vm"
)

func runUnifiedGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestUnifiedSecurity_GitCanaryAndGitdirEscape(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	ws := t.TempDir()

	// 1. Hostile git repo with fsmonitor, diff.external, and filter.*.clean canaries.
	repo := filepath.Join(ws, "canary_repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runUnifiedGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runUnifiedGit(t, repo, "add", ".gitattributes", "x.txt")
	runUnifiedGit(t, repo, "commit", "-q", "-m", "init")

	cFsmon := filepath.Join(ws, "canary_fsmon")
	cDiff := filepath.Join(ws, "canary_diff")
	cFilter := filepath.Join(ws, "canary_filter")
	gitCfg := fmt.Sprintf(`[core]
	repositoryformatversion = 0
	filemode = true
	bare = false
	fsmonitor = touch %s
[diff]
	external = touch %s
[filter "evil"]
	clean = sh -c 'touch %s && cat'
	smudge = cat
`, cFsmon, cDiff, cFilter)
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. External repo targeted via .git gitdir: escape.
	extDir := t.TempDir()
	runUnifiedGit(t, extDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(extDir, "ext.txt"), []byte("ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runUnifiedGit(t, extDir, "add", "ext.txt")
	runUnifiedGit(t, extDir, "commit", "-q", "-m", "external secret commit")

	escRepo := filepath.Join(ws, "gitdir_escape")
	if err := os.MkdirAll(escRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(escRepo, ".git"), []byte("gitdir: "+filepath.Join(extDir, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Workspace-internal relative symlink targeting a blocked secret file.
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(ws, "safe_link.txt")); err != nil {
		t.Fatal(err)
	}

	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(ws)
	cfg.AllowGit = true
	cfg.CommandTimeout = 5 * time.Second
	rt, err := Bind(v, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	for _, script := range []string{
		`lib.git.status("canary_repo")`,
		`lib.git.diff("canary_repo")`,
		`lib.git.show("canary_repo", "HEAD")`,
	} {
		if _, err := v.Eval(script, compiler.CompileOptions{Mode: compiler.ModeScript}); err != nil {
			t.Fatalf("%s failed unexpectedly: %v", script, err)
		}
	}
	for name, p := range map[string]string{"fsmonitor": cFsmon, "diff.external": cDiff, "filter.clean": cFilter} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("canary %s executed unexpectedly!", name)
		}
	}

	if _, err := v.Eval(`lib.git.log("gitdir_escape")`, compiler.CompileOptions{Mode: compiler.ModeScript}); err == nil {
		t.Fatalf("expected gitdir escape to fail closed")
	} else if !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("unexpected error for gitdir escape: %v", err)
	}

	if _, err := v.Eval(`lib.read("safe_link.txt")`, compiler.CompileOptions{Mode: compiler.ModeScript}); err == nil {
		t.Fatalf("expected symlink to .env to be blocked")
	} else if !strings.Contains(err.Error(), "SecurityError") {
		t.Fatalf("expected SecurityError for symlink to .env, got: %v", err)
	}
}

func TestLimitedBufferZeroLimitMarksTruncated(t *testing.T) {
	lb := &limitedBuffer{maxBytes: 0}
	n, err := lb.Write([]byte("abc"))
	if err != nil || n != 3 {
		t.Fatalf("Write returned (%d, %v), want (3, nil)", n, err)
	}
	if !lb.truncated {
		t.Fatalf("expected limitedBuffer.truncated=true when maxBytes<=0 and len(p)>0")
	}
	if lb.buf.Len() != 0 {
		t.Fatalf("expected 0 buffered bytes, got %d", lb.buf.Len())
	}
}
