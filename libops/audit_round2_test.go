package libops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func bindAuditRuntime(t *testing.T, cfg Config) (*vm.VM, *Runtime) {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Bind(v, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	return v, rt
}

func evalAudit(t *testing.T, v *vm.VM, src string) any {
	t.Helper()
	val, err := v.Eval(src, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
	out, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeAuditFile(t *testing.T, root, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestBatchReplaceRepeatedStageIsCumulative(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "x.txt", "alpha beta", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	evalAudit(t, v, `lib.batchReplace("x.txt", "alpha", "A"); lib.batchReplace("x.txt", "beta", "B")`)
	if diff := rt.StagedDiff(); !strings.Contains(diff, "-alpha beta") || !strings.Contains(diff, "+A B") {
		t.Fatalf("diff is not cumulative: %q", diff)
	}
	if err := rt.CommitStaged(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(ws, "x.txt"))
	if string(got) != "A B" {
		t.Fatalf("commit lost a staged edit: %q", got)
	}

	writeAuditFile(t, ws, "x.txt", "a", 0644)
	evalAudit(t, v, `lib.batchReplace("x.txt", "a", "aa"); lib.batchReplace("x.txt", "aa", "b")`)
	if err := rt.CommitStaged(); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(ws, "x.txt"))
	if string(got) != "b" {
		t.Fatalf("second replacement did not see introduced text: %q", got)
	}
}

func TestBatchReplaceHonorsMaxMatches(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "x.txt", "x x x x", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxMatches: 2})
	res := evalAudit(t, v, `lib.batchReplace("x.txt", "x", "y")`).(map[string]any)
	if int(res["replacements"].(float64)) != 2 || res["truncated"] != true {
		t.Fatalf("result: %#v", res)
	}
	// Inspect the pending diff rather than enabling writes for this cap check.
	if got := rt.StagedDiff(); !strings.Contains(got, "+y y x x") {
		t.Fatalf("bounded replacement mismatch: %q", got)
	}
}

func TestBatchReplaceBoundsGeneratedContentAndDoesNotPartiallyStage(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "x", 0644)
	writeAuditFile(t, ws, "b.txt", "x z", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxBytes: 3})
	_, err := v.Eval(`lib.batchReplace("*.txt", "x", "yy")`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err == nil || !strings.Contains(err.Error(), "resource limit") {
		t.Fatalf("expected generated-content limit error, got %v", err)
	}
	if got := rt.StagedPaths(); len(got) != 0 {
		t.Fatalf("partial batch was published: %v", got)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		data, _ := os.ReadFile(filepath.Join(ws, name))
		if string(data) != map[string]string{"a.txt": "x", "b.txt": "x z"}[name] {
			t.Fatalf("disk changed: %s=%q", name, data)
		}
	}
}

func TestStagedDiffHonorsOutputAndFinalNewline(t *testing.T) {
	ws := t.TempDir()
	_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxOutputBytes: 16})
	rt.stageWrite("many.txt", []byte(strings.Repeat("old\n", 100)), []byte(strings.Repeat("new\n", 100)), 0644)
	if got := rt.StagedDiff(); len(got) > 16 {
		t.Fatalf("diff exceeded cap: %d", len(got))
	}

	_, rt2 := bindAuditRuntime(t, Config{WorkspaceRoot: ws})
	rt2.stageWrite("newline.txt", []byte("hello"), []byte("hello\n"), 0644)
	if got := rt2.StagedDiff(); !strings.Contains(got, "\\ No newline at end of file") {
		t.Fatalf("missing final-newline marker: %q", got)
	}
}

func TestCommitStagedRollbackAfterRenameFailure(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "old-a", 0600)
	writeAuditFile(t, ws, "z.txt", "old-z", 0640)
	_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	rt.stageWrite("a.txt", []byte("old-a"), []byte("new-a"), 0600)
	rt.stageWrite("z.txt", []byte("old-z"), []byte("new-z"), 0640)
	rt.stageRename = func(oldPath, newPath string) error {
		if filepath.Base(newPath) == "z.txt" && strings.Contains(filepath.Base(oldPath), ".libcm-staged-") {
			return errors.New("injected rename failure")
		}
		return os.Rename(oldPath, newPath)
	}
	if err := rt.CommitStaged(); err == nil {
		t.Fatal("expected commit failure")
	}
	for name, want := range map[string]string{"a.txt": "old-a", "z.txt": "old-z"} {
		got, _ := os.ReadFile(filepath.Join(ws, name))
		if string(got) != want {
			t.Fatalf("%s was not rolled back: %q", name, got)
		}
	}
	if got := rt.StagedPaths(); !reflect.DeepEqual(got, []string{"a.txt", "z.txt"}) {
		t.Fatalf("staged state lost after failure: %v", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(ws, ".libcm-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files remain: %v", leftovers)
	}
}

func TestBatchReplaceConcurrentApplyWinsOperationBoundary(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "x.txt", "old", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	entered := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	rt.stageRename = func(oldPath, newPath string) error {
		if strings.Contains(filepath.Base(oldPath), ".libcm-staged-") && once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return os.Rename(oldPath, newPath)
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.Eval(`lib.batchReplace("x.txt", "old", "new", {apply:true})`, compiler.CompileOptions{Mode: compiler.ModeScript})
		done <- err
	}()
	<-entered
	discardDone := make(chan struct{})
	go func() { rt.DiscardStaged(); close(discardDone) }()
	select {
	case <-discardDone:
		t.Fatal("discard interleaved with an active apply")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-discardDone
	got, _ := os.ReadFile(filepath.Join(ws, "x.txt"))
	if string(got) != "new" {
		t.Fatalf("successful apply was not persisted: %q", got)
	}
}

type auditGitRunner struct{}

func (auditGitRunner) RunGit(context.Context, string, []string) (string, string, error) {
	return " M  leading and trailing \n", "", nil
}

func TestGitChangedFilesPreservesWhitespace(t *testing.T) {
	ws := t.TempDir()
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, GitRunner: auditGitRunner{}})
	got := evalAudit(t, v, `lib.git.changedFiles()`).(map[string]any)
	want := []any{map[string]any{"status": "M", "path": " leading and trailing "}}
	if !reflect.DeepEqual(got["files"], want) || got["truncated"] != false {
		t.Fatalf("filename whitespace changed: %#v", got)
	}
}
