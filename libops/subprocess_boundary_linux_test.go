//go:build linux

package libops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWorkspaceRejectsSpecialFile(t *testing.T) {
	ws := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0644); err != nil {
		t.Fatal(err)
	}
	r, err := newRuntime(Config{WorkspaceRoot: ws, AllowWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, _, err := r.readFileBounded("pipe", 32); err == nil {
		t.Fatal("accepted FIFO read")
	}
	if err := r.stageWrite("pipe", []byte("old"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := r.CommitStaged(); err == nil {
		t.Fatal("accepted FIFO destination")
	}
}

func TestBoundedSubprocessEnvironmentAndCancellation(t *testing.T) {
	t.Setenv("LIBCM_TEST_HOST_SECRET", "not inherited")
	out, _, err := runBoundedCommand(context.Background(), t.TempDir(), "sh", []string{"-c", `printf '%s/%s' "${LIBCM_TEST_HOST_SECRET-unset}" "$GIT_TERMINAL_PROMPT"`}, nil, 100)
	if err != nil || out != "unset/0" {
		t.Fatalf("child environment: %q, %v", out, err)
	}

	// The child reports its process group before waiting. Cancellation has to
	// terminate both the shell and its worker, not just drop the shell's pipes.
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := runBoundedCommand(ctx, dir, "sh", []string{"-c", `sleep 15 & echo "$!" > worker; wait`}, nil, 128)
		done <- err
	}()
	readyBy := time.Now().Add(3 * time.Second)
	var pid string
	for pid == "" && time.Now().Before(readyBy) {
		b, _ := os.ReadFile(filepath.Join(dir, "worker"))
		pid = strings.TrimSpace(string(b))
		if pid == "" {
			time.Sleep(time.Millisecond)
		}
	}
	if pid == "" {
		t.Fatal("worker did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled child returned success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("process group did not stop")
	}
	for deadline := time.Now().Add(time.Second); ; {
		stat, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
		// A zombie is already stopped; PID 1 may reap it later.
		_, state, _ := strings.Cut(string(stat), ") ")
		if errors.Is(err, os.ErrNotExist) || strings.HasPrefix(state, "Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker is still live: %q, %v", stat, err)
		}
		time.Sleep(time.Millisecond)
	}
}
