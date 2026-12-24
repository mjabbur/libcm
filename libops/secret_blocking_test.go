package libops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mjabbur/libcm/vm"
)

func assertJSSecurityError(t *testing.T, v *vm.VM, expr string) {
	t.Helper()
	wrapped := fmt.Sprintf(`(() => { try { %s; return ""; } catch (e) { return String(e && e.message ? e.message : e); } })()`, expr)
	msg, ok := evalAudit(t, v, wrapped).(string)
	if !ok || !strings.Contains(msg, "SecurityError") {
		t.Fatalf("%s: expected SecurityError, got %q", expr, msg)
	}
}

func TestSecretBlocking_DirectReadAndWriteBlocked(t *testing.T) {
	ws := t.TempDir()
	targets := []string{
		"server.crt",
		"ca.cer",
		"key.der",
		"bundle.p12",
		"cert.pfx",
		"credentials",
		"credentials.json",
		".credentials",
		".credentials.json",
		"service.credentials",
		"service.credentials.json",
		"id_dsa",
		"id_dsa.pub",
		"id_ecdsa",
		"id_ecdsa.pub",
		"SERVER.CRT",
		"SERVICE.CREDENTIALS.JSON",
		"ID_ECDSA",
	}

	const marker = "SECRET_MARKER"
	for _, name := range targets {
		writeAuditFile(t, ws, name, marker, 0600)
	}

	cfg := Config{WorkspaceRoot: ws, AllowWrite: true}
	v, rt := bindAuditRuntime(t, cfg)

	for _, name := range targets {
		t.Run(name, func(t *testing.T) {
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.read(%q)`, name))
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.exists(%q)`, name))
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.batchReplace(%q, %q, "MUTATED", {apply: true})`, name, marker))

			if err := rt.stageWrite(name, []byte(marker), []byte("MUTATED"), 0600); err != nil {
				t.Fatalf("stageWrite(%q): %v", name, err)
			}
			err := rt.CommitStaged()
			rt.DiscardStaged()
			if !errors.Is(err, ErrBlockedPath) {
				t.Fatalf("CommitStaged(%q): expected ErrBlockedPath, got %v", name, err)
			}

			got, rerr := os.ReadFile(filepath.Join(ws, name))
			if rerr != nil {
				t.Fatalf("read back %q: %v", name, rerr)
			}
			if string(got) != marker {
				t.Fatalf("%q was modified: got %q, want %q", name, string(got), marker)
			}
		})
	}

	files := evalAudit(t, v, `lib.glob(".")`).([]any)
	if len(files) != 0 {
		t.Fatalf("lib.glob leaked sensitive files: %v", files)
	}
}

func TestSecretBlocking_SymlinkAliasBlocked(t *testing.T) {
	ws := t.TempDir()
	const marker = "ORIGINAL_SECRET_MARKER"

	aliases := []struct {
		alias  string
		target string
	}{
		{"cert_alias.txt", "server.crt"},
		{"creds_alias.json", "service.credentials.json"},
		{"key_alias.txt", "id_ecdsa"},
		{"upper_alias.txt", "SERVER.CRT"},
	}

	for _, tc := range aliases {
		writeAuditFile(t, ws, tc.target, marker, 0600)
		if err := os.Symlink(tc.target, filepath.Join(ws, tc.alias)); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}
	}

	cfg := Config{WorkspaceRoot: ws, AllowWrite: true}
	v, rt := bindAuditRuntime(t, cfg)

	for _, tc := range aliases {
		t.Run(tc.alias+"->"+tc.target, func(t *testing.T) {
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.read(%q)`, tc.alias))
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.batchReplace(%q, %q, "MUTATED", {apply: true})`, tc.alias, marker))

			if err := rt.stageWrite(tc.alias, []byte(marker), []byte("MUTATED"), 0600); err != nil {
				t.Fatalf("stageWrite(%q): %v", tc.alias, err)
			}
			err := rt.CommitStaged()
			rt.DiscardStaged()
			if !errors.Is(err, ErrBlockedPath) {
				t.Fatalf("CommitStaged(%q): expected ErrBlockedPath, got %v", tc.alias, err)
			}

			got, rerr := os.ReadFile(filepath.Join(ws, tc.target))
			if rerr != nil {
				t.Fatalf("read back %q: %v", tc.target, rerr)
			}
			if string(got) != marker {
				t.Fatalf("target %q modified via alias %q: got %q, want %q", tc.target, tc.alias, string(got), marker)
			}
		})
	}
}

func TestSecretBlocking_NonExistentWriteTargetBlocked(t *testing.T) {
	ws := t.TempDir()
	cfg := Config{WorkspaceRoot: ws, AllowWrite: true}
	v, rt := bindAuditRuntime(t, cfg)

	targets := []string{
		"new.crt",
		"app.credentials.json",
		"id_dsa",
	}

	for _, name := range targets {
		t.Run(name, func(t *testing.T) {
			if _, err := rt.resolvePath(name); !errors.Is(err, ErrBlockedPath) {
				t.Fatalf("resolvePath(%q): expected ErrBlockedPath, got %v", name, err)
			}
			assertJSSecurityError(t, v, fmt.Sprintf(`lib.exists(%q)`, name))

			if err := rt.stageWrite(name, nil, []byte("evil"), 0600); err != nil {
				t.Fatalf("stageWrite(%q): %v", name, err)
			}
			err := rt.CommitStaged()
			rt.DiscardStaged()
			if !errors.Is(err, ErrBlockedPath) {
				t.Fatalf("CommitStaged(%q): expected ErrBlockedPath, got %v", name, err)
			}

			if _, statErr := os.Stat(filepath.Join(ws, name)); !os.IsNotExist(statErr) {
				t.Fatalf("blocked target %q should not exist on disk (statErr=%v)", name, statErr)
			}
		})
	}
}

func TestSecretBlocking_LookalikeFilesRemainReadableAndWritable(t *testing.T) {
	ws := t.TempDir()
	lookalikes := []string{
		"credentials.go",
		"credentials_test.go",
		"credentials.md",
		"ecdsa_helper.go",
		"cert_notes.txt",
	}

	for _, name := range lookalikes {
		writeAuditFile(t, ws, name, "ORIGINAL_OK", 0644)
	}

	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	for _, name := range lookalikes {
		t.Run(name, func(t *testing.T) {
			got := evalAudit(t, v, fmt.Sprintf(`lib.read(%q)`, name)).(string)
			if got != "ORIGINAL_OK" {
				t.Fatalf("lib.read(%q) = %q, want %q", name, got, "ORIGINAL_OK")
			}

			res := evalAudit(t, v, fmt.Sprintf(`lib.batchReplace(%q, "ORIGINAL_OK", "UPDATED_OK", {apply: true})`, name)).(map[string]any)
			if res["applied"] != true || int(res["filesChanged"].(float64)) != 1 {
				t.Fatalf("batchReplace(%q) unexpected result: %#v", name, res)
			}
			disk, err := os.ReadFile(filepath.Join(ws, name))
			if err != nil {
				t.Fatalf("read %q after batchReplace: %v", name, err)
			}
			if string(disk) != "UPDATED_OK" {
				t.Fatalf("%q after batchReplace = %q, want %q", name, string(disk), "UPDATED_OK")
			}

			if err := rt.stageWrite(name, []byte("UPDATED_OK"), []byte("COMMITTED_OK"), 0644); err != nil {
				t.Fatalf("stageWrite(%q): %v", name, err)
			}
			if err := rt.CommitStaged(); err != nil {
				t.Fatalf("CommitStaged(%q): %v", name, err)
			}
			disk2, err := os.ReadFile(filepath.Join(ws, name))
			if err != nil {
				t.Fatalf("read %q after CommitStaged: %v", name, err)
			}
			if string(disk2) != "COMMITTED_OK" {
				t.Fatalf("%q after CommitStaged = %q, want %q", name, string(disk2), "COMMITTED_OK")
			}
		})
	}
}
