package libops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkspaceRootReplacementRejected(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "workspace")
	writeAuditFile(t, ws, "note.txt", "original", 0644)
	r, err := newRuntime(Config{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.Rename(ws, ws+"-old"); err != nil {
		t.Fatal(err)
	}
	writeAuditFile(t, ws, "note.txt", "new workspace", 0644)
	if data, err := r.root.ReadFile("note.txt"); err != nil || string(data) != "original" {
		t.Fatalf("pinned root was redirected: %q, %v", data, err)
	}
	if _, _, _, err := r.readFileBounded("note.txt", 32); !errors.Is(err, ErrSandboxEscape) {
		t.Fatalf("replacement workspace: %v", err)
	}
}

func TestTextBudgetsAndMetering(t *testing.T) {
	v, _ := bindAuditRuntime(t, Config{})
	if _, err := meteredSplitLines(v, strings.Repeat("\n", maxSplitLines)); err == nil {
		t.Fatal("accepted excessive line count")
	}
	if _, err := meteredSplitLines(v, strings.Repeat("x", maxTextBytes+1)); err == nil {
		t.Fatal("accepted excessive text size")
	}
	if _, err := compileRE2(v, "(?:abc){500}", ""); err == nil {
		t.Fatal("accepted oversized compiled regex")
	}
	if _, err := compileRE2(v, strings.Repeat("x", maxRE2PatternBytes+1), ""); err == nil {
		t.Fatal("accepted excessive regex input")
	}
	before := v.FuelUsed()
	if _, err := meteredSplitLines(v, strings.Repeat("text\n", 128)); err != nil || v.FuelUsed() <= before+1 {
		t.Fatalf("bounded split did not charge fuel: %v", err)
	}
}

func TestGitSanitizedMetadataAndArgs(t *testing.T) {
	for _, arg := range []string{"-ccore.pager=cat", "-Csubdir"} {
		if err := validateReadOnlyGitArgs([]string{"log", arg}); err == nil {
			t.Fatalf("accepted %q", arg)
		}
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	ws := t.TempDir()
	action := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	action("init", "-q")
	action("config", "diff.noprefix", "true")
	writeAuditFile(t, ws, "note.txt", "a\n", 0644)
	action("add", "note.txt")
	writeAuditFile(t, ws, "note.txt", "b\n", 0644)
	v, r := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true})
	msg, _ := evalAudit(t, v, `let msg = ""; try { lib.git.diff(".", {path: ":(top)note.txt"}); } catch (err) { msg = String(err); } msg;`).(string)
	if !strings.Contains(msg, "pathspec magic") {
		t.Fatalf("pathspec validation: %v", msg)
	}
	out, stderr, err := r.gitRunner.RunGit(context.Background(), r.resolvedRoot, []string{"diff", "--", "note.txt"})
	if err != nil || !strings.Contains(out, "a/note.txt b/note.txt") {
		t.Fatalf("diff did not use the isolated configuration: %v %q %q", err, out, stderr)
	}
}

type checkDeadlineRunner struct{ deadlines []time.Time }

func (r *checkDeadlineRunner) RunRipwire(ctx context.Context, _ string, _ []string) (string, string, error) {
	d, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, d)
	return "ok", "", nil
}

func TestRipwireChecksShareDeadline(t *testing.T) {
	runner := new(checkDeadlineRunner)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: t.TempDir(), RipwireRunner: runner})
	evalAudit(t, v, `lib.rw.check(".", ["one", "two"]);`)
	evalAudit(t, v, `lib.rw.multiCheck([".", "."]);`)
	ds := runner.deadlines
	if len(ds) != 5 || ds[0].IsZero() || !ds[0].Equal(ds[1]) || !ds[0].Equal(ds[2]) || ds[3].IsZero() || !ds[3].Equal(ds[4]) {
		t.Fatalf("missing shared deadlines: %v", ds)
	}
}

func TestRuntimeReusesAndClosesWorkspaceRoot(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "note.txt", "pinned", 0644)
	rt, err := newRuntime(Config{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	a, _, err := rt.openWorkspacePath(rt.resolvedRoot)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := rt.openWorkspacePath(filepath.Join(rt.resolvedRoot, "note.txt"))
	if err != nil || a != b {
		t.Fatalf("workspace operations did not reuse the same Root: %p %p %v", a, b, err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := a.Stat("note.txt"); err != nil && !errors.Is(err, os.ErrClosed) {
				t.Errorf("root Stat racing with Close: %v", err)
			}
			if err := rt.Close(); err != nil {
				t.Errorf("runtime Close: %v", err)
			}
		})
	}
	wg.Wait()
	if _, _, _, err := rt.readFileBounded("note.txt", 32); err == nil {
		t.Fatal("runtime still allowed workspace reads after Close")
	}
	if err := (*Runtime)(nil).Close(); err != nil {
		t.Fatalf("nil runtime Close: %v", err)
	}
}
