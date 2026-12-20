//go:build !linux

package libops

import (
	"errors"
	"os"
	"testing"
)

func TestCommandDirIdentityCheck(t *testing.T) {
	ws := t.TempDir()
	rt, err := newRuntime(Config{WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	f, cwd, err := rt.openCommandDir(rt.resolvedRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if current, err := os.Stat(cwd); err != nil || !os.SameFile(info, current) {
		t.Fatalf("cwd is not the directory opened under the root: %q, %v", cwd, err)
	}
	if _, err := pinnedCommandDir(f, t.TempDir(), info); !errors.Is(err, ErrSandboxEscape) {
		t.Fatalf("cwd identity mismatch not rejected: %v", err)
	}
}
