package libops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSecurityReauditExists_BasicAndSymlinks(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "safe/file.txt", "hello\n", 0644)
	writeAuditFile(t, ws, ".ssh/id_rsa", "SECRET\n", 0600)

	if err := os.Symlink("safe/file.txt", filepath.Join(ws, "link_to_file")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink("safe", filepath.Join(ws, "link_to_dir")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink("safe/missing.txt", filepath.Join(ws, "dangling_safe")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(".ssh/id_rsa", filepath.Join(ws, "link_to_secret_file")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(".ssh", filepath.Join(ws, "link_to_secret_dir")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(".ssh/missing.txt", filepath.Join(ws, "dangling_secret")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// Regular files, directories, and missing paths.
	if got := evalAudit(t, v, `lib.exists("safe/file.txt")`); got != true {
		t.Fatalf("lib.exists(safe/file.txt) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists("safe")`); got != true {
		t.Fatalf("lib.exists(safe) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists(".")`); got != true {
		t.Fatalf("lib.exists(.) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists("safe/missing.txt")`); got != false {
		t.Fatalf("lib.exists(safe/missing.txt) = %v, want false", got)
	}
	if got := evalAudit(t, v, `lib.exists("safe/file.txt/child")`); got != false {
		t.Fatalf("lib.exists(safe/file.txt/child) = %v, want false", got)
	}

	// Legitimate non-blocked symlinks succeed after canonical resolution.
	if got := evalAudit(t, v, `lib.exists("link_to_file")`); got != true {
		t.Fatalf("lib.exists(link_to_file) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists("link_to_dir")`); got != true {
		t.Fatalf("lib.exists(link_to_dir) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists("link_to_dir/file.txt")`); got != true {
		t.Fatalf("lib.exists(link_to_dir/file.txt) = %v, want true", got)
	}
	if got := evalAudit(t, v, `lib.exists("link_to_dir/missing.txt")`); got != false {
		t.Fatalf("lib.exists(link_to_dir/missing.txt) = %v, want false", got)
	}
	if got := evalAudit(t, v, `lib.exists("dangling_safe")`); got != false {
		t.Fatalf("lib.exists(dangling_safe) = %v, want false", got)
	}

	// Blocked secret symlinks throw SecurityError.
	assertJSSecurityError(t, v, `lib.exists("link_to_secret_file")`)
	assertJSSecurityError(t, v, `lib.exists("link_to_secret_dir")`)
	assertJSSecurityError(t, v, `lib.exists("link_to_secret_dir/id_rsa")`)
	assertJSSecurityError(t, v, `lib.exists("link_to_secret_dir/missing.txt")`)
	assertJSSecurityError(t, v, `lib.exists("dangling_secret")`)

	// Direct statWorkspaceEntry must reject any uncanonicalized symlink component
	// (closing the TOCTOU window if an ancestor or leaf is swapped after resolvePath).
	for _, uncanonical := range []string{
		"link_to_file",
		"link_to_dir/file.txt",
		"link_to_secret_file",
		"link_to_secret_dir/id_rsa",
		"link_to_secret_dir/missing.txt",
		"dangling_secret",
	} {
		if _, err := statWorkspaceEntry(rt.root, uncanonical); !errors.Is(err, ErrSandboxEscape) {
			t.Fatalf("statWorkspaceEntry(%q): expected ErrSandboxEscape, got %v", uncanonical, err)
		}
	}
}

func TestSecurityReauditExists_ConcurrentSwapNoOracle(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "safe"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "race"), 0755); err != nil {
		t.Fatal(err)
	}
	writeAuditFile(t, ws, ".ssh/only_in_ssh.txt", "SECRET\n", 0600)

	linkPath := filepath.Join(ws, "link")
	if err := os.Symlink("safe", linkPath); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// 1. Concurrent ancestor symlink swap: link flips between safe and .ssh.
	// safe/only_in_ssh.txt does not exist, while .ssh/only_in_ssh.txt exists.
	// lib.exists("link/only_in_ssh.txt") must only return false or throw SecurityError, never true.
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		targets := [2]string{"safe", ".ssh"}
		tmpLink := filepath.Join(ws, ".link_swap_tmp")
		for i := 0; !stop.Load(); i++ {
			_ = os.Remove(tmpLink)
			if err := os.Symlink(targets[i&1], tmpLink); err == nil {
				_ = os.Rename(tmpLink, linkPath)
			}
		}
		_ = os.Remove(tmpLink)
	}()

	for range 500 {
		res := evalAudit(t, v, `(() => { try { return String(lib.exists("link/only_in_ssh.txt")); } catch (e) { return "ERR:" + String(e && e.message ? e.message : e); } })()`).(string)
		if res == "true" {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("ancestor symlink swap oracle leak: lib.exists(\"link/only_in_ssh.txt\") returned true")
		}
		if res != "false" && !strings.Contains(res, "SecurityError") {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("unexpected result during ancestor swap race: %q", res)
		}
	}
	stop.Store(true)
	wg.Wait()

	// 2. Concurrent leaf swap: race/entry alternates between absent and a symlink to ../.ssh/only_in_ssh.txt.
	// If resolved while absent and swapped before stat, statWorkspaceEntry must reject the symlink
	// instead of following it and returning true.
	entryPath := filepath.Join(ws, "race", "entry")
	tmpEntry := filepath.Join(ws, "race", ".tmp_entry")
	stop.Store(false)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			if i&1 == 0 {
				_ = os.Remove(tmpEntry)
				if err := os.Symlink("../.ssh/only_in_ssh.txt", tmpEntry); err == nil {
					_ = os.Rename(tmpEntry, entryPath)
				}
			} else {
				_ = os.Remove(entryPath)
			}
		}
		_ = os.Remove(tmpEntry)
		_ = os.Remove(entryPath)
	}()

	for range 500 {
		res := evalAudit(t, v, `(() => { try { return String(lib.exists("race/entry")); } catch (e) { return "ERR:" + String(e && e.message ? e.message : e); } })()`).(string)
		if res == "true" {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("leaf symlink swap oracle leak: lib.exists(\"race/entry\") returned true")
		}
		if res != "false" && !strings.Contains(res, "SecurityError") {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("unexpected result during leaf swap race: %q", res)
		}
	}
	stop.Store(true)
	wg.Wait()
}
