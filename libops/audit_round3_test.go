package libops

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestCommitStagedPreservesBackupOnRollbackFailure(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "old-a", 0644)
	writeAuditFile(t, ws, "b.txt", "old-b", 0644)
	writeAuditFile(t, ws, "z.txt", "old-z", 0644)

	_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	rt.stageWrite("a.txt", []byte("old-a"), []byte("new-a"), 0644)
	rt.stageWrite("b.txt", []byte("old-b"), []byte("new-b"), 0644)
	rt.stageWrite("z.txt", []byte("old-z"), []byte("new-z"), 0644)

	errCommitZ := errors.New("injected z commit failure")
	errRollbackA := errors.New("injected a rollback failure")
	errRollbackB := errors.New("injected b rollback failure")

	rt.stageRename = func(oldPath, newPath string) error {
		oldBase := filepath.Base(oldPath)
		newBase := filepath.Base(newPath)
		if newBase == "z.txt" && strings.HasPrefix(oldBase, ".libcm-staged-") {
			return errCommitZ
		}
		if strings.HasPrefix(oldBase, ".libcm-backup-") {
			switch newBase {
			case "a.txt":
				return errRollbackA
			case "b.txt":
				return errRollbackB
			}
		}
		return os.Rename(oldPath, newPath)
	}

	err := rt.CommitStaged()
	if err == nil {
		t.Fatal("expected commit and rollback error")
	}
	if !errors.Is(err, errCommitZ) || !errors.Is(err, errRollbackA) || !errors.Is(err, errRollbackB) {
		t.Fatalf("expected joined commit and rollback errors, got: %v", err)
	}

	backups, _ := filepath.Glob(filepath.Join(ws, ".libcm-backup-*"))
	if len(backups) != 2 {
		t.Fatalf("expected 2 preserved backups for failed rollbacks, got %d (%v)", len(backups), backups)
	}
	seenContents := map[string]bool{}
	for _, b := range backups {
		if !strings.Contains(err.Error(), b) {
			t.Fatalf("error %q did not report preserved backup path %q", err.Error(), b)
		}
		data, rerr := os.ReadFile(b)
		if rerr != nil {
			t.Fatalf("failed reading preserved backup %q: %v", b, rerr)
		}
		seenContents[string(data)] = true
	}
	if !seenContents["old-a"] || !seenContents["old-b"] {
		t.Fatalf("preserved backups missing original content: %#v", seenContents)
	}

	temps, _ := filepath.Glob(filepath.Join(ws, ".libcm-staged-*"))
	if len(temps) != 0 {
		t.Fatalf("staged temp files should be cleaned up, got: %v", temps)
	}
}

func TestBatchReplaceApplyCommitsOnlyBatchPaths(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "other.txt", "other-disk", 0644)
	writeAuditFile(t, ws, "batch.txt", "old", 0644)

	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	rt.stageWrite("other.txt", []byte("other-disk"), []byte("other-staged"), 0644)
	rt.stageWrite("batch.txt", []byte("old"), []byte("old-staged"), 0644)

	res := evalAudit(t, v, `lib.batchReplace("batch.txt", "old", "new", {apply: true})`).(map[string]any)
	if int(res["filesChanged"].(float64)) != 1 || res["applied"] != true {
		t.Fatalf("unexpected batchReplace result: %#v", res)
	}

	batchDisk, _ := os.ReadFile(filepath.Join(ws, "batch.txt"))
	if string(batchDisk) != "new-staged" {
		t.Fatalf("expected batch.txt on disk to be %q, got %q", "new-staged", batchDisk)
	}
	otherDisk, _ := os.ReadFile(filepath.Join(ws, "other.txt"))
	if string(otherDisk) != "other-disk" {
		t.Fatalf("unrelated staged file other.txt was committed to disk: %q", otherDisk)
	}
	if got := rt.StagedPaths(); !reflect.DeepEqual(got, []string{"other.txt"}) {
		t.Fatalf("expected only other.txt to remain staged, got %v", got)
	}
}

func TestBatchReplaceApplyEmptyBatchLeavesStagedUntouched(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "other.txt", "other-disk", 0644)
	writeAuditFile(t, ws, "batch.txt", "hello", 0644)

	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})
	rt.stageWrite("other.txt", []byte("other-disk"), []byte("other-staged"), 0644)
	rt.stageRename = func(oldPath, newPath string) error {
		t.Fatalf("unexpected rename during empty batchReplace: %s -> %s", oldPath, newPath)
		return nil
	}

	res := evalAudit(t, v, `lib.batchReplace("batch.txt", "MISSING", "new", {apply: true})`).(map[string]any)
	if int(res["filesChanged"].(float64)) != 0 || res["applied"] != true {
		t.Fatalf("unexpected result for empty batch: %#v", res)
	}
	otherDisk, _ := os.ReadFile(filepath.Join(ws, "other.txt"))
	if string(otherDisk) != "other-disk" {
		t.Fatalf("other.txt mutated on disk: %q", otherDisk)
	}
	if got := rt.StagedPaths(); !reflect.DeepEqual(got, []string{"other.txt"}) {
		t.Fatalf("expected other.txt to remain staged, got %v", got)
	}
}

func TestBatchReplaceDiffTruncationFlag(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "alpha\n", 0644)

	vFull, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxOutputBytes: 4096})
	fullRes := evalAudit(t, vFull, `lib.batchReplace("a.txt", "alpha", "omega")`).(map[string]any)
	if fullRes["truncated"] != false {
		t.Fatalf("expected truncated=false when diff fits, got %#v", fullRes)
	}
	exactLen := len(fullRes["diff"].(string))

	vExact, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxOutputBytes: exactLen})
	exactRes := evalAudit(t, vExact, `lib.batchReplace("a.txt", "alpha", "omega")`).(map[string]any)
	if exactRes["truncated"] != false {
		t.Fatalf("expected truncated=false when diff fits MaxOutputBytes exactly (%d), got %#v", exactLen, exactRes)
	}

	vClamp, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxOutputBytes: exactLen - 1})
	clampRes := evalAudit(t, vClamp, `lib.batchReplace("a.txt", "alpha", "omega")`).(map[string]any)
	if clampRes["truncated"] != true || len(clampRes["diff"].(string)) > exactLen-1 {
		t.Fatalf("expected truncated=true when diff exceeds MaxOutputBytes, got %#v", clampRes)
	}

	writeAuditFile(t, ws, "b.txt", "alpha\n", 0644)
	vMulti, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxOutputBytes: exactLen})
	multiRes := evalAudit(t, vMulti, `lib.batchReplace("*.txt", "alpha", "omega")`).(map[string]any)
	if multiRes["truncated"] != true {
		t.Fatalf("expected truncated=true when second file diff is omitted at MaxOutputBytes, got %#v", multiRes)
	}
}

func TestSearchTruncationExactMaxMatchesAndMaxBytes(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "hit 1\nhit 2\n", 0644)
	writeAuditFile(t, ws, "b.txt", "hit 3\n", 0644)
	writeAuditFile(t, ws, "c.txt", "no match here\n", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, MaxMatches: 3})

	// Exact MaxMatches across multiple files with trailing non-matching file => truncated: false.
	gsExact := evalAudit(t, v, `lib.grepSummary("hit")`).(map[string]any)
	gcExact := evalAudit(t, v, `lib.grepCount("hit")`).(map[string]any)
	gxExact := evalAudit(t, v, `lib.grepContext("hit")`).(map[string]any)
	mgExact := evalAudit(t, v, `lib.multiGrep(["hit"])`).([]any)[0].(map[string]any)
	if int(gsExact["totalMatches"].(float64)) != 3 || gsExact["truncated"] != false {
		t.Fatalf("grepSummary exact MaxMatches mismatch: %#v", gsExact)
	}
	if int(gcExact["count"].(float64)) != 3 || gcExact["truncated"] != false {
		t.Fatalf("grepCount exact MaxMatches mismatch: %#v", gcExact)
	}
	if int(gxExact["totalHits"].(float64)) != 3 || gxExact["truncated"] != false {
		t.Fatalf("grepContext exact MaxMatches mismatch: %#v", gxExact)
	}
	if int(mgExact["totalMatches"].(float64)) != 3 || mgExact["truncated"] != false {
		t.Fatalf("multiGrep exact MaxMatches mismatch: %#v", mgExact)
	}

	// Exact MaxFiles (2 matching files) with trailing non-matching file => truncated: false.
	gsFilesExact := evalAudit(t, v, `lib.grepSummary("hit", {maxFiles: 2})`).(map[string]any)
	gcFilesExact := evalAudit(t, v, `lib.grepCount("hit", {maxFiles: 2})`).(map[string]any)
	if int(gsFilesExact["totalFiles"].(float64)) != 2 || gsFilesExact["truncated"] != false {
		t.Fatalf("grepSummary exact maxFiles mismatch: %#v", gsFilesExact)
	}
	if int(gcFilesExact["files"].(float64)) != 2 || gcFilesExact["truncated"] != false {
		t.Fatalf("grepCount exact maxFiles mismatch: %#v", gcFilesExact)
	}

	// MaxMatches + 1 => truncated: true.
	writeAuditFile(t, ws, "c.txt", "hit 4\n", 0644)
	gsOver := evalAudit(t, v, `lib.grepSummary("hit")`).(map[string]any)
	gcOver := evalAudit(t, v, `lib.grepCount("hit")`).(map[string]any)
	gxOver := evalAudit(t, v, `lib.grepContext("hit")`).(map[string]any)
	mgOver := evalAudit(t, v, `lib.multiGrep(["hit"])`).([]any)[0].(map[string]any)
	if int(gsOver["totalMatches"].(float64)) != 3 || gsOver["truncated"] != true {
		t.Fatalf("grepSummary MaxMatches+1 mismatch: %#v", gsOver)
	}
	if int(gcOver["count"].(float64)) != 3 || gcOver["truncated"] != true {
		t.Fatalf("grepCount MaxMatches+1 mismatch: %#v", gcOver)
	}
	if int(gxOver["totalHits"].(float64)) != 3 || gxOver["truncated"] != true {
		t.Fatalf("grepContext MaxMatches+1 mismatch: %#v", gxOver)
	}
	if int(mgOver["totalMatches"].(float64)) != 3 || mgOver["truncated"] != true {
		t.Fatalf("multiGrep MaxMatches+1 mismatch: %#v", mgOver)
	}

	// File exceeding MaxBytes => truncated: true even with fewer than MaxMatches matches.
	wsBig := t.TempDir()
	writeAuditFile(t, wsBig, "big.txt", "hit\n"+strings.Repeat("x", 64), 0644)
	vBig, _ := bindAuditRuntime(t, Config{WorkspaceRoot: wsBig, MaxBytes: 16, MaxMatches: 10})
	gsBig := evalAudit(t, vBig, `lib.grepSummary("hit")`).(map[string]any)
	gcBig := evalAudit(t, vBig, `lib.grepCount("hit")`).(map[string]any)
	gxBig := evalAudit(t, vBig, `lib.grepContext("hit")`).(map[string]any)
	if gsBig["truncated"] != true || gcBig["truncated"] != true || gxBig["truncated"] != true {
		t.Fatalf("expected truncated=true for oversized file: summary=%#v count=%#v ctx=%#v", gsBig, gcBig, gxBig)
	}
}

func TestScanFilesOverlappingInputsBudget(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "dir/a.txt", "a\n", 0644)
	writeAuditFile(t, ws, "dir/b.txt", "b\n", 0644)
	writeAuditFile(t, ws, "dir/c.txt", "c\n", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// Overlapping explicit files + directory should not displace dir/c.txt when maxFiles=3.
	exact := evalAudit(t, v, `lib.scanFiles(["dir/a.txt", "dir/b.txt", "dir"], {maxFiles: 3})`).(map[string]any)
	if int(exact["totalFiles"].(float64)) != 3 || exact["truncated"] != false {
		t.Fatalf("expected 3 unique files and truncated=false, got %#v", exact)
	}

	// Overlapping inputs filling exact budget of 2 when dir only has 2 files => truncated=false.
	wsTwo := t.TempDir()
	writeAuditFile(t, wsTwo, "dir/a.txt", "a\n", 0644)
	writeAuditFile(t, wsTwo, "dir/b.txt", "b\n", 0644)
	vTwo, _ := bindAuditRuntime(t, Config{WorkspaceRoot: wsTwo})
	exactTwo := evalAudit(t, vTwo, `lib.scanFiles(["dir/a.txt", "dir/b.txt", "dir"], {maxFiles: 2})`).(map[string]any)
	if int(exactTwo["totalFiles"].(float64)) != 2 || exactTwo["truncated"] != false {
		t.Fatalf("expected 2 unique files and truncated=false, got %#v", exactTwo)
	}

	// Adding a 4th file in dir with maxFiles=3 => still returns 3 unique files and truncated=true.
	writeAuditFile(t, ws, "dir/d.txt", "d\n", 0644)
	over := evalAudit(t, v, `lib.scanFiles(["dir/a.txt", "dir/b.txt", "dir"], {maxFiles: 3})`).(map[string]any)
	if int(over["totalFiles"].(float64)) != 3 || over["truncated"] != true {
		t.Fatalf("expected 3 unique files and truncated=true, got %#v", over)
	}

	// Verify unused compiler import guard isn't hit (also test callback-mode scanFiles).
	_, err := v.Eval(`lib.scanFiles(["dir/a.txt", "dir/b.txt", "dir"], (s, p) => p, {maxFiles: 3})`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		t.Fatal(err)
	}
}

func mustReadAuditFile(t *testing.T, ws, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(ws, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCommitStagedRejectsInterveningEdit(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "x.txt", "alpha beta", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	_ = evalAudit(t, v, `lib.batchReplace(["x.txt"], "alpha", "A")`)

	// Simulate an independent on-disk edit between staging and commit.
	writeAuditFile(t, ws, "x.txt", "alpha revised", 0644)

	err := rt.CommitStaged()
	if !errors.Is(err, ErrStagedConflict) {
		t.Fatalf("expected ErrStagedConflict, got %v", err)
	}
	if got := mustReadAuditFile(t, ws, "x.txt"); got != "alpha revised" {
		t.Fatalf("intervening edit was overwritten: got %q", got)
	}
	if paths := rt.StagedPaths(); len(paths) != 1 || paths[0] != "x.txt" {
		t.Fatalf("staged entry should be preserved on conflict, got %v", paths)
	}
}

func TestCommitStagedRejectsInterveningDelete(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "x.txt", "alpha beta", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	_ = evalAudit(t, v, `lib.batchReplace(["x.txt"], "alpha", "A")`)

	if err := os.Remove(filepath.Join(ws, "x.txt")); err != nil {
		t.Fatal(err)
	}

	err := rt.CommitStaged()
	if !errors.Is(err, ErrStagedConflict) {
		t.Fatalf("expected ErrStagedConflict on deleted file, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "x.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("deleted file should not be recreated on conflict, statErr=%v", statErr)
	}
	if paths := rt.StagedPaths(); len(paths) != 1 || paths[0] != "x.txt" {
		t.Fatalf("staged entry should be preserved on delete conflict, got %v", paths)
	}
}

func TestCommitStagedMultiFileConflictWritesNothing(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "alpha 1", 0644)
	writeAuditFile(t, ws, "b.txt", "alpha 2", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	_ = evalAudit(t, v, `lib.batchReplace(["a.txt", "b.txt"], "alpha", "A")`)

	// Only b.txt changes on disk before commit.
	writeAuditFile(t, ws, "b.txt", "alpha modified", 0644)

	err := rt.CommitStaged()
	if !errors.Is(err, ErrStagedConflict) {
		t.Fatalf("expected ErrStagedConflict on multi-file batch, got %v", err)
	}
	if got := mustReadAuditFile(t, ws, "a.txt"); got != "alpha 1" {
		t.Fatalf("a.txt must not be modified when b.txt conflicts, got %q", got)
	}
	if got := mustReadAuditFile(t, ws, "b.txt"); got != "alpha modified" {
		t.Fatalf("b.txt must preserve intervening edit, got %q", got)
	}
	if paths := rt.StagedPaths(); len(paths) != 2 {
		t.Fatalf("all staged entries must remain preserved on conflict, got %v", paths)
	}
}

func TestGrepArgOrderAndParityAliases(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "sub/doc.md", "# Intro\nneedle line\n## Next\nother\n", 0644)
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// (query, dir) and (dir, query) and (regex, dir) must all work.
	gs1 := evalAudit(t, v, `lib.grepSummary("needle", "sub")`).(map[string]any)
	gs2 := evalAudit(t, v, `lib.grepSummary("sub", "needle")`).(map[string]any)
	gs3 := evalAudit(t, v, `lib.grepSummary(/needle/, "sub")`).(map[string]any)
	gx1 := evalAudit(t, v, `lib.grepContext("needle", "sub/doc.md")`).(map[string]any)
	gc1 := evalAudit(t, v, `lib.grepCount("needle", "sub")`).(map[string]any)
	if int(gs1["totalMatches"].(float64)) != 1 || int(gs2["totalMatches"].(float64)) != 1 || int(gs3["totalMatches"].(float64)) != 1 {
		t.Fatalf("grepSummary arg-order mismatch: gs1=%#v gs2=%#v gs3=%#v", gs1, gs2, gs3)
	}
	if int(gx1["totalHits"].(float64)) != 1 || int(gc1["count"].(float64)) != 1 {
		t.Fatalf("grepContext/grepCount arg-order mismatch: gx1=%#v gc1=%#v", gx1, gc1)
	}

	// lib.sections exposes both .content and .text aliases.
	secs := evalAudit(t, v, `lib.sections("sub/doc.md", /Intro/)`).([]any)
	if len(secs) != 1 {
		t.Fatalf("expected 1 section, got %#v", secs)
	}
	sec := secs[0].(map[string]any)
	if sec["content"] != sec["text"] || !strings.Contains(sec["text"].(string), "needle line") {
		t.Fatalf("sections .text/.content mismatch: %#v", sec)
	}
}
