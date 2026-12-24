package libops

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave1_M01_ReadEmptyFileWithLineRange(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "empty.txt", "", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	cases := []string{
		`lib.read("empty.txt", {start: 1})`,
		`lib.read("empty.txt", {end: 1})`,
		`lib.read("empty.txt", {start: 1, end: 2})`,
		`lib.read("empty.txt", {startLine: 1, endLine: 2})`,
		`lib.read({path: "empty.txt", start: 1, end: 2})`,
	}
	for _, expr := range cases {
		t.Run(expr, func(t *testing.T) {
			got := evalAudit(t, v, expr).(string)
			if got != "" {
				t.Fatalf("%s = %q, want empty string", expr, got)
			}
		})
	}

	sliceRes := evalAudit(t, v, `lib.slices("empty.txt", 1, 2)`).(map[string]any)
	if sliceRes["content"].(string) != "" {
		t.Fatalf("lib.slices empty content = %q, want empty", sliceRes["content"])
	}
}

func TestWave1_M02_SymlinkedParentBlockedAndCommitRejected(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, ".ssh/known_hosts", "ssh-rsa AAAA", 0600)
	if err := os.MkdirAll(filepath.Join(ws, "safe"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh", filepath.Join(ws, "alias")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink("safe", filepath.Join(ws, "safe_alias")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(".ssh/missing", filepath.Join(ws, "dangling_secret")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	// Non-existent leaf under symlinked secret parent must fail with ErrBlockedPath.
	if _, err := rt.resolvePath("alias/authorized_keys"); !errors.Is(err, ErrBlockedPath) {
		t.Fatalf("resolvePath(alias/authorized_keys): expected ErrBlockedPath, got %v", err)
	}
	if _, err := rt.resolvePath("dangling_secret"); !errors.Is(err, ErrBlockedPath) {
		t.Fatalf("resolvePath(dangling_secret): expected ErrBlockedPath, got %v", err)
	}

	// CommitStaged must reject writes through symlinked secret parent.
	if err := rt.stageWrite("alias/authorized_keys", nil, []byte("ssh-ed25519 evil\n"), 0600); err != nil {
		t.Fatalf("stageWrite: %v", err)
	}
	err := rt.CommitStaged()
	rt.DiscardStaged()
	if !errors.Is(err, ErrBlockedPath) {
		t.Fatalf("CommitStaged(alias/authorized_keys): expected ErrBlockedPath, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, ".ssh", "authorized_keys")); !os.IsNotExist(statErr) {
		t.Fatalf(".ssh/authorized_keys should not have been created (statErr=%v)", statErr)
	}

	// CommitStaged must also reject writes through a non-blocked symlinked parent.
	if err := rt.stageWrite("safe_alias/new.txt", nil, []byte("data\n"), 0644); err != nil {
		t.Fatalf("stageWrite(safe_alias/new.txt): %v", err)
	}
	err = rt.CommitStaged()
	rt.DiscardStaged()
	if !errors.Is(err, ErrSandboxEscape) {
		t.Fatalf("CommitStaged(safe_alias/new.txt): expected ErrSandboxEscape, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "safe", "new.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("safe/new.txt should not have been created via symlinked parent (statErr=%v)", statErr)
	}
}

func TestWave1_M07_ExistsNoOracleUnderSymlinkedSecretDir(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, ".ssh/known_hosts", "ssh-rsa AAAA", 0600)
	if err := os.Symlink(".ssh", filepath.Join(ws, "alias")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	assertJSSecurityError(t, v, `lib.exists("alias/known_hosts")`)
	assertJSSecurityError(t, v, `lib.exists("alias/definitely_missing")`)
}

func TestWave1_M03_TOCTOUSymlinkSwapNoSecretLeak(t *testing.T) {
	ws := t.TempDir()
	const safeMarker = "SAFE_NOTE_CONTENT"
	const secretMarker = "TOP_SECRET_SSH_KEY_MATERIAL"

	writeAuditFile(t, ws, "safe/note.txt", safeMarker, 0644)
	writeAuditFile(t, ws, ".ssh/note.txt", secretMarker, 0600)

	linkPath := filepath.Join(ws, "link")
	if err := os.Symlink("safe", linkPath); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	_, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws})

	// 1. Deterministic split-step: resolvePath while link->safe, swap link->.ssh, then read.
	resolved, err := rt.resolvePath("link/note.txt")
	if err != nil {
		t.Fatalf("resolvePath(link/note.txt): %v", err)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh", linkPath); err != nil {
		t.Fatal(err)
	}
	data, _, rerr := rt.readResolvedFileBounded(resolved, "link/note.txt", 4096)
	if rerr == nil && strings.Contains(string(data), secretMarker) {
		t.Fatalf("deterministic TOCTOU leaked secret: %q", string(data))
	}
	if rerr != nil || string(data) != safeMarker {
		t.Fatalf("expected canonical safe read %q, got (%q, %v)", safeMarker, string(data), rerr)
	}

	// Direct uncanonicalized path containing symlink component must also be rejected by openWorkspaceEntry.
	uncanonical := filepath.Join(rt.resolvedRoot, "link", "note.txt")
	data2, _, rerr2 := rt.readResolvedFileBounded(uncanonical, "link/note.txt", 4096)
	if rerr2 == nil || strings.Contains(string(data2), secretMarker) {
		t.Fatalf("expected ErrSandboxEscape on uncanonical symlink path, got (%q, %v)", string(data2), rerr2)
	}
	if !errors.Is(rerr2, ErrSandboxEscape) {
		t.Fatalf("expected ErrSandboxEscape, got %v", rerr2)
	}

	// 2. Concurrent swap race: flip link between safe and .ssh while reading concurrently.
	var stop atomic.Bool
	var leaked atomic.Int64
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

	for range 400 {
		b, _, _, err := rt.readFileBounded("link/note.txt", 4096)
		if err == nil && strings.Contains(string(b), secretMarker) {
			leaked.Add(1)
		}
	}
	stop.Store(true)
	wg.Wait()

	if leaked.Load() > 0 {
		t.Fatalf("concurrent TOCTOU leaked secret %d times", leaked.Load())
	}
}

func TestWave1_M08_IntermediateSecretSegmentBlocked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	ws := t.TempDir()
	const secretVal = "INTERMEDIATE_SEGMENT_SECRET_VALUE"

	secretPaths := []string{
		"credentials/db.json",
		".env/prod.txt",
		"keys.pem/leaf.txt",
	}
	for _, p := range secretPaths {
		writeAuditFile(t, ws, p, secretVal+"\n", 0600)
	}
	writeAuditFile(t, ws, "safe/ok.txt", "SAFE_OK\n", 0644)

	runUnifiedGit(t, ws, "init", "-q")
	runUnifiedGit(t, ws, "add", ".")
	runUnifiedGit(t, ws, "commit", "-q", "-m", "add files")

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true, CommandTimeout: 5 * time.Second})

	for _, p := range secretPaths {
		assertJSSecurityError(t, v, fmt.Sprintf(`lib.read(%q)`, p))
		assertJSSecurityError(t, v, fmt.Sprintf(`lib.git.show(".", %q)`, "HEAD:"+p))
	}
	if got := evalAudit(t, v, `lib.read("safe/ok.txt")`).(string); got != "SAFE_OK\n" {
		t.Fatalf("lib.read(safe/ok.txt) = %q, want SAFE_OK\\n", got)
	}

	globbed := evalAudit(t, v, `lib.glob("**/*")`).([]any)
	if len(globbed) != 1 || globbed[0].(string) != "safe/ok.txt" {
		t.Fatalf("lib.glob leaked intermediate secret paths: %v", globbed)
	}

	scanned := evalAudit(t, v, `lib.scanFiles("**/*")`).(map[string]any)
	files := scanned["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["path"].(string) != "safe/ok.txt" {
		t.Fatalf("lib.scanFiles leaked intermediate secret paths: %#v", files)
	}

	decl := evalAudit(t, v, fmt.Sprintf(`lib.scanFiles("**/*", {pattern: %q})`, secretVal)).(map[string]any)
	if int(decl["totalMatches"].(float64)) != 0 {
		t.Fatalf("declarative scanFiles matched secret content: %#v", decl)
	}
}

func TestWave1_M06_GitOperationsRedactSecrets(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	ws := t.TempDir()

	writeAuditFile(t, ws, "safe.txt", "safe_v1\n", 0644)
	writeAuditFile(t, ws, ".env", "COMMITTED_ENV_SECRET=alpha\n", 0600)
	writeAuditFile(t, ws, "credentials/db.json", `{"pass":"CRED_SECRET_V1"}`+"\n", 0600)

	runUnifiedGit(t, ws, "init", "-q")
	runUnifiedGit(t, ws, "add", ".")
	runUnifiedGit(t, ws, "commit", "-q", "-m", "initial commit")

	// Modify committed files and add untracked secret + non-secret files.
	writeAuditFile(t, ws, "safe.txt", "safe_v2\n", 0644)
	writeAuditFile(t, ws, ".env", "MODIFIED_ENV_SECRET=beta\n", 0600)
	writeAuditFile(t, ws, "credentials/db.json", `{"pass":"CRED_SECRET_V2"}`+"\n", 0600)
	writeAuditFile(t, ws, ".env.local", "LOCAL_ENV_SECRET=gamma\n", 0600)
	writeAuditFile(t, ws, "safe_untracked.txt", "untracked_ok\n", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowGit: true, CommandTimeout: 5 * time.Second})

	forbidden := []string{
		".env",
		".env.local",
		"credentials/db.json",
		"COMMITTED_ENV_SECRET",
		"MODIFIED_ENV_SECRET",
		"LOCAL_ENV_SECRET",
		"CRED_SECRET_V1",
		"CRED_SECRET_V2",
	}
	assertNoLeak := func(label, s string) {
		t.Helper()
		for _, bad := range forbidden {
			if strings.Contains(s, bad) {
				t.Fatalf("%s leaked %q in output:\n%s", label, bad, s)
			}
		}
	}

	// 1. git.show(".", "HEAD") and {stat: true}
	showHead := evalAudit(t, v, `lib.git.show(".", "HEAD")`).(map[string]any)["output"].(string)
	assertNoLeak("git.show(HEAD)", showHead)
	if !strings.Contains(showHead, "safe_v1") {
		t.Fatalf("git.show(HEAD) missing non-secret safe.txt diff:\n%s", showHead)
	}

	showStat := evalAudit(t, v, `lib.git.show(".", "HEAD", {stat: true})`).(map[string]any)["output"].(string)
	assertNoLeak("git.show(HEAD, stat)", showStat)
	if !strings.Contains(showStat, "safe.txt") {
		t.Fatalf("git.show(HEAD, stat) missing safe.txt:\n%s", showStat)
	}

	// Non-secret blob show still works.
	showSafeBlob := evalAudit(t, v, `lib.git.show(".", "HEAD:safe.txt")`).(map[string]any)["output"].(string)
	if showSafeBlob != "safe_v1\n" {
		t.Fatalf("git.show(HEAD:safe.txt) = %q, want safe_v1\\n", showSafeBlob)
	}

	// 2. Bare tree specs blocked with SecurityError.
	assertJSSecurityError(t, v, `lib.git.show(".", "HEAD:")`)
	assertJSSecurityError(t, v, `lib.git.show(".", "HEAD^{tree}")`)
	assertJSSecurityError(t, v, `lib.git.show(".", ":")`)
	assertJSSecurityError(t, v, `lib.git.show(".", "HEAD:.")`)

	// 3. git.diff(".") and git.diff(".", {stat: true})
	diffOut := evalAudit(t, v, `lib.git.diff(".")`).(map[string]any)["diff"].(string)
	assertNoLeak("git.diff", diffOut)
	if !strings.Contains(diffOut, "safe_v2") {
		t.Fatalf("git.diff missing non-secret safe_v2 change:\n%s", diffOut)
	}

	diffStatFlag := evalAudit(t, v, `lib.git.diff(".", {stat: true})`).(map[string]any)["diff"].(string)
	assertNoLeak("git.diff(stat)", diffStatFlag)
	if !strings.Contains(diffStatFlag, "safe.txt") {
		t.Fatalf("git.diff(stat) missing safe.txt:\n%s", diffStatFlag)
	}

	// 4. git.diffStat(".")
	ds := evalAudit(t, v, `lib.git.diffStat(".")`).(map[string]any)
	var dsLines []string
	for _, l := range ds["lines"].([]any) {
		dsLines = append(dsLines, l.(string))
	}
	dsJoined := strings.Join(dsLines, "\n")
	assertNoLeak("git.diffStat", dsJoined)
	if !strings.Contains(dsJoined, "safe.txt") {
		t.Fatalf("git.diffStat missing safe.txt:\n%s", dsJoined)
	}

	// 5. git.status(".")
	st := evalAudit(t, v, `lib.git.status(".")`).(map[string]any)
	var stPaths []string
	for _, item := range st["files"].([]any) {
		stPaths = append(stPaths, item.(map[string]any)["path"].(string))
	}
	stJoined := strings.Join(stPaths, "\n")
	assertNoLeak("git.status", stJoined)
	if !strings.Contains(stJoined, "safe.txt") || !strings.Contains(stJoined, "safe_untracked.txt") {
		t.Fatalf("git.status missing expected safe files: %v", stPaths)
	}

	// 6. git.changedFiles(".") and {ref: "HEAD"}
	cf := evalAudit(t, v, `lib.git.changedFiles(".")`).(map[string]any)
	var cfPaths []string
	for _, item := range cf["files"].([]any) {
		cfPaths = append(cfPaths, item.(map[string]any)["path"].(string))
	}
	cfJoined := strings.Join(cfPaths, "\n")
	assertNoLeak("git.changedFiles", cfJoined)
	if !strings.Contains(cfJoined, "safe.txt") || !strings.Contains(cfJoined, "safe_untracked.txt") {
		t.Fatalf("git.changedFiles missing expected safe files: %v", cfPaths)
	}

	cfRef := evalAudit(t, v, `lib.git.changedFiles(".", {ref: "HEAD"})`).(map[string]any)
	var cfRefPaths []string
	for _, item := range cfRef["files"].([]any) {
		cfRefPaths = append(cfRefPaths, item.(map[string]any)["path"].(string))
	}
	cfRefJoined := strings.Join(cfRefPaths, "\n")
	assertNoLeak("git.changedFiles(HEAD)", cfRefJoined)
	if !strings.Contains(cfRefJoined, "safe.txt") {
		t.Fatalf("git.changedFiles(HEAD) missing safe.txt: %v", cfRefPaths)
	}
}
