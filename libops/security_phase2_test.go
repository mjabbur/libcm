package libops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/compiler"
)

func TestPhase2_SEC07_JsArrayElemsSparseArrayRejected(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	v, _ := bindAuditRuntime(t, Config{
		WorkspaceRoot: ws,
		MaxFiles:      16,
	})

	cases := []struct {
		name string
		src  string
	}{
		{"scanFilesSparse", `lib.scanFiles(new Array(0xFFFFFFFF))`},
		{"multiGrepSparse", `lib.multiGrep(new Array(0xFFFFFFFF))`},
		{"rwConnectSparse", `lib.rw.connect(new Array(0xFFFFFFFF))`},
		{"rwMultiCheckSparse", `lib.rw.multiCheck(new Array(0xFFFFFFFF))`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Eval(tc.src, compiler.CompileOptions{Mode: compiler.ModeScript})
			if err == nil {
				t.Fatalf("%s: expected error on sparse 0xFFFFFFFF array, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "resource limit exceeded") {
				t.Fatalf("%s: expected ErrLimitExceeded message, got %v", tc.name, err)
			}
		})
	}
}

func TestPhase2_SEC39_StagedFileAndByteCaps(t *testing.T) {
	ws := t.TempDir()
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte("old-content"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Enforce MaxStagedFiles.
	_, rt := bindAuditRuntime(t, Config{
		WorkspaceRoot:  ws,
		MaxStagedFiles: 2,
		MaxStagedBytes: 1024 * 1024,
	})
	if err := rt.stageWrite("f1.txt", []byte("a"), []byte("b"), 0644); err != nil {
		t.Fatalf("stage f1: %v", err)
	}
	if err := rt.stageWrite("f2.txt", []byte("a"), []byte("b"), 0644); err != nil {
		t.Fatalf("stage f2: %v", err)
	}
	if err := rt.stageWrite("f3.txt", []byte("a"), []byte("b"), 0644); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("stage f3: expected ErrLimitExceeded, got %v", err)
	}
	// Updating an existing staged path stays within MaxStagedFiles.
	if err := rt.stageWrite("f1.txt", []byte("a"), []byte("b2"), 0644); err != nil {
		t.Fatalf("re-stage f1: %v", err)
	}

	// 2. Enforce MaxStagedBytes & verify DiscardStaged/CommitStaged reclaim budget.
	v2, rt2 := bindAuditRuntime(t, Config{
		WorkspaceRoot:  ws,
		AllowWrite:     true,
		MaxStagedFiles: 10,
		MaxStagedBytes: 40,
	})
	if err := rt2.stageWrite("f1.txt", []byte("old-content"), []byte("new-content"), 0644); err != nil {
		t.Fatalf("stage f1 within bytes: %v", err)
	}
	if err := rt2.stageWrite("f2.txt", []byte("old-content"), []byte("new-content"), 0644); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("stage f2 over MaxStagedBytes: expected ErrLimitExceeded, got %v", err)
	}
	rt2.DiscardStaged()
	if err := rt2.stageWrite("f2.txt", []byte("old-content"), []byte("new-content"), 0644); err != nil {
		t.Fatalf("stage f2 after DiscardStaged: %v", err)
	}
	if err := rt2.CommitStaged(); err != nil {
		t.Fatalf("CommitStaged: %v", err)
	}
	// After commit, stagedBytes is back to 0 so another file fits.
	if err := rt2.stageWrite("f3.txt", []byte("old-content"), []byte("new-content"), 0644); err != nil {
		t.Fatalf("stage f3 after CommitStaged: %v", err)
	}
	rt2.DiscardStaged()

	// 3. batchReplace fails atomically when plan exceeds MaxStagedBytes without staging partial files.
	_, err := v2.Eval(`lib.batchReplace("*.txt", "old", "new")`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err == nil || !strings.Contains(err.Error(), "resource limit exceeded") {
		t.Fatalf("batchReplace over MaxStagedBytes: expected limit error, got %v", err)
	}
	if paths := rt2.StagedPaths(); len(paths) != 0 {
		t.Fatalf("batchReplace should fail atomically with 0 staged paths, got %v", paths)
	}
}
