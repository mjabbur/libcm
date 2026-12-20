//go:build unix

package libops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestBoundedCommandWaitDelayCancelsGroup(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	out, _, err := runBoundedCommand(context.Background(), dir, "sh", []string{"-c",
		`(sleep 1; : > survived) & printf started`}, nil, 128)
	if !errors.Is(err, exec.ErrWaitDelay) || out != "started" {
		t.Fatalf("inherited pipe did not trigger WaitDelay: %q, %v", out, err)
	}
	// The group, not just the already-exited shell, must be stopped.
	time.Sleep(time.Until(start.Add(1100 * time.Millisecond)))
	if _, err := os.Stat(filepath.Join(dir, "survived")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant survived group cancellation: %v", err)
	}
}
