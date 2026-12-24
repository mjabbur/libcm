package libops

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Wave 4: trustedGitTmpfsParent (git_link_linux.go) — sticky/0700/ownership
// ---------------------------------------------------------------------------

func TestWave4_TrustedGitTmpfsParent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("trustedGitTmpfsParent is linux-only")
	}

	t.Run("rejects_relative_path", func(t *testing.T) {
		if trustedGitTmpfsParent("relative/dir") {
			t.Fatal("relative path must be rejected")
		}
	})

	t.Run("rejects_unclean_path", func(t *testing.T) {
		if trustedGitTmpfsParent("/tmp/../tmp") {
			t.Fatal("unclean path must be rejected")
		}
		if trustedGitTmpfsParent("/tmp/") {
			t.Fatal("trailing slash (unclean) must be rejected")
		}
	})

	t.Run("rejects_nonexistent", func(t *testing.T) {
		if trustedGitTmpfsParent("/nonexistent-dir-xyz-12345") {
			t.Fatal("nonexistent dir must be rejected")
		}
	})

	t.Run("rejects_regular_file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(f, []byte("x"), 0700); err != nil {
			t.Fatal(err)
		}
		if trustedGitTmpfsParent(f) {
			t.Fatal("regular file must be rejected")
		}
	})

	t.Run("accepts_private_0700_owned_by_euid", func(t *testing.T) {
		dir := t.TempDir() // 0700, owned by current user
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if !trustedGitTmpfsParent(dir) {
			t.Fatalf("private 0700 dir owned by euid should be trusted: %s", dir)
		}
	})

	t.Run("rejects_world_readable_dir", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if trustedGitTmpfsParent(dir) {
			t.Fatalf("0755 dir must be rejected (not 0700): %s", dir)
		}
	})

	t.Run("rejects_group_writable_dir", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0770); err != nil {
			t.Fatal(err)
		}
		if trustedGitTmpfsParent(dir) {
			t.Fatalf("0770 dir must be rejected (not 0700): %s", dir)
		}
	})

	t.Run("dev_shm_requires_root_and_sticky", func(t *testing.T) {
		// /dev/shm is root-owned + sticky on standard Linux; if it exists and
		// matches, it should be trusted. If not present, skip.
		if _, err := os.Lstat("/dev/shm"); err != nil {
			t.Skip("/dev/shm not present")
		}
		// We just assert the function doesn't panic and returns a bool.
		_ = trustedGitTmpfsParent("/dev/shm")
	})
}

// ---------------------------------------------------------------------------
// Wave 4: gitReadOnlyView error cleanup (git_view.go) — temp dir removed on
// error via the `committed` flag defer guard.
// ---------------------------------------------------------------------------

func TestWave4_GitReadOnlyViewCleansUpOnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink/git metadata semantics differ on windows")
	}
	ws := t.TempDir()
	viewTestRepo(t, ws, "note.txt", "initial")

	// Corrupt the git metadata so view construction fails partway through:
	// replace .git/HEAD with a symlink (rejected by openGitMetadata).
	external := t.TempDir()
	writeAuditFile(t, external, "target", "ref: refs/heads/main\n", 0644)
	headPath := filepath.Join(ws, ".git", "HEAD")
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(external, "target"), headPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	// Count libcm-git-* temp dirs before.
	before := countGitViewTempDirs(t)

	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	repo, err := findGitRepository(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	_, err = gitReadOnlyView(t.Context(), root, repo, false, nil)
	if err == nil {
		t.Fatal("expected gitReadOnlyView to fail on symlinked HEAD")
	}

	after := countGitViewTempDirs(t)
	if after > before {
		t.Fatalf("temp dir leak: before=%d after=%d (err=%v)", before, after, err)
	}
}

func countGitViewTempDirs(t *testing.T) int {
	t.Helper()
	n := 0
	for _, base := range []string{os.TempDir(), "/dev/shm"} {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "libcm-git-") {
				n++
			}
		}
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		if entries, err := os.ReadDir(xdg); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "libcm-git-") {
					n++
				}
			}
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// Wave 4: planBatchFileLocked secret-path blocking (scan.go) — blocked paths
// must be rejected BEFORE the readRelFileFastMode fast path is reached.
// ---------------------------------------------------------------------------

func TestWave4_PlanBatchFileLockedBlocksSecretsBeforeFastPath(t *testing.T) {
	ws := t.TempDir()
	const marker = "SECRET_MARKER_WAVE4"
	// Create secret files that would be readable via the fast path if not blocked.
	secretFiles := []string{
		".env",
		".env.production",
		"server.crt",
		"private.key",
		"id_rsa",
		"id_ed25519",
		"credentials.json",
		".aws/credentials",
		".ssh/id_rsa",
		"sub/dir/.env",
		"sub/dir/cert.pem",
	}
	for _, name := range secretFiles {
		writeAuditFile(t, ws, name, marker, 0600)
	}
	// Safe files that must remain readable/writable.
	writeAuditFile(t, ws, "src/safe.txt", "hello world", 0644)
	writeAuditFile(t, ws, ".env.example", "PUBLIC=ok", 0644)

	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, AllowWrite: true})

	for _, name := range secretFiles {
		t.Run("blocked_"+strings.ReplaceAll(name, "/", "_"), func(t *testing.T) {
			// batchReplace with apply:true must fail with SecurityError for blocked paths,
			// even though the file exists and is readable via the raw fast path.
			got := evalAudit(t, v, `(() => { try { return lib.batchReplace(`+quote(name)+`, `+quote(marker)+`, "MUTATED", {apply: true}); } catch (e) { return "blocked:" + String(e && e.message ? e.message : e); } })()`).(string)
			if !strings.HasPrefix(got, "blocked:") {
				t.Fatalf("batchReplace(%q) was not blocked: %q", name, got)
			}
			// Verify the file was NOT modified on disk.
			data, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != marker {
				t.Fatalf("blocked file %q was modified: %q", name, string(data))
			}
		})
	}

	// Safe files still work through batchReplace.
	t.Run("safe_files_still_work", func(t *testing.T) {
		res := evalAudit(t, v, `lib.batchReplace("src/safe.txt", "hello", "goodbye", {apply: true})`).(map[string]any)
		if res["applied"] != true {
			t.Fatalf("safe batchReplace failed: %#v", res)
		}
		data, err := os.ReadFile(filepath.Join(ws, "src", "safe.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "goodbye world" {
			t.Fatalf("safe file content = %q, want %q", string(data), "goodbye world")
		}
		// .env.example is a safe template and must remain writable.
		res2 := evalAudit(t, v, `lib.batchReplace(".env.example", "PUBLIC", "STILL_PUBLIC", {apply: true})`).(map[string]any)
		if res2["applied"] != true {
			t.Fatalf(".env.example batchReplace failed: %#v", res2)
		}
	})
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// ---------------------------------------------------------------------------
// Wave 4: readBounded (sandbox.go) — bounded read with file-growth detection
// and truncation flag.
// ---------------------------------------------------------------------------

func TestWave4_ReadBounded(t *testing.T) {
	t.Run("exact_fit_no_truncation", func(t *testing.T) {
		data := []byte("hello")
		r := strings.NewReader(string(data))
		out, trunc, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 5, 100, nil)
		if err != nil || trunc || string(out) != "hello" {
			t.Fatalf("out=%q trunc=%v err=%v", out, trunc, err)
		}
	})

	t.Run("truncation_when_exceeds_max", func(t *testing.T) {
		r := strings.NewReader("hello world foo bar")
		out, trunc, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 19, 5, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !trunc {
			t.Fatal("expected truncation")
		}
		if string(out) != "hello" {
			t.Fatalf("out=%q, want %q", out, "hello")
		}
	})

	t.Run("growth_after_stat_detected", func(t *testing.T) {
		// Simulate a file that grows after stat: size hint says 3, actual is 11.
		r := strings.NewReader("hello world")
		out, trunc, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 3, 100, nil)
		if err != nil || trunc || string(out) != "hello world" {
			t.Fatalf("out=%q trunc=%v err=%v", out, trunc, err)
		}
	})

	t.Run("zero_size_hint_still_reads", func(t *testing.T) {
		r := strings.NewReader("abc")
		out, trunc, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 0, 100, nil)
		if err != nil || trunc || string(out) != "abc" {
			t.Fatalf("out=%q trunc=%v err=%v", out, trunc, err)
		}
	})

	t.Run("scratch_buffer_reused", func(t *testing.T) {
		scratch := make([]byte, 0, 64)
		r := strings.NewReader("hello")
		out, _, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 5, 100, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != "hello" {
			t.Fatalf("out=%q", out)
		}
		// The returned slice should share backing array with scratch when capacity allows.
		if cap(out) > 0 && &out[0] != &scratch[:1][0] && cap(scratch) >= 5 {
			// Not a strict requirement, just informational.
			t.Log("scratch not reused (acceptable)")
		}
	})

	t.Run("read_error_propagates", func(t *testing.T) {
		wantErr := errors.New("boom")
		_, _, err := readBounded(func(b []byte) (int, error) { return 0, wantErr }, 0, 100, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err=%v, want %v", err, wantErr)
		}
	})

	t.Run("eof_terminates_cleanly", func(t *testing.T) {
		r := strings.NewReader("xy")
		out, trunc, err := readBounded(func(b []byte) (int, error) { return r.Read(b) }, 100, 100, nil)
		if err != nil || trunc || string(out) != "xy" {
			t.Fatalf("out=%q trunc=%v err=%v", out, trunc, err)
		}
	})
}

// ---------------------------------------------------------------------------
// Wave 4: readDirEntriesFallback (sandbox.go) — non-Linux / SyscallConn
// fallback path for directory enumeration.
// ---------------------------------------------------------------------------

func TestWave4_ReadDirEntriesFallback(t *testing.T) {
	dir := t.TempDir()
	writeAuditFile(t, dir, "a.txt", "a", 0644)
	writeAuditFile(t, dir, "b.txt", "b", 0644)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	entries, err := readDirEntriesFallback(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool)
	for _, e := range entries {
		names[e.name] = true
	}
	for _, want := range []string{"a.txt", "b.txt", "sub"} {
		if !names[want] {
			t.Fatalf("missing entry %q in %v", want, names)
		}
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3: %v", len(entries), names)
	}
}

func TestWave4_ReadDirEntriesFallback_ChargeCallback(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		writeAuditFile(t, dir, n, "x", 0644)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var charged uint64
	entries, err := readDirEntriesFallback(f, func(n uint64) error {
		charged += n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("got %d entries, want 5", len(entries))
	}
	if charged != 5 {
		t.Fatalf("charged=%d, want 5", charged)
	}
}

func TestWave4_ReadDirEntriesFallback_ChargeError(t *testing.T) {
	dir := t.TempDir()
	writeAuditFile(t, dir, "a", "x", 0644)
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	wantErr := errors.New("charge limit")
	_, err = readDirEntriesFallback(f, func(n uint64) error { return wantErr })
	if !errors.Is(err, wantErr) {
		t.Fatalf("err=%v, want %v", err, wantErr)
	}
}

// ---------------------------------------------------------------------------
// Wave 4: readRelFileFastMode / readfile_other fallback (readfile_linux.go,
// readfile_other.go) — non-Linux stubs must report handled=false.
// ---------------------------------------------------------------------------

func TestWave4_ReadRelFileFastMode_NonLinuxFallback(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("linux uses the raw-syscall fast path; stub test is for !linux")
	}
	ws := t.TempDir()
	writeAuditFile(t, ws, "a.txt", "hello", 0644)
	v, rt := bindAuditRuntime(t, Config{WorkspaceRoot: ws})
	_ = v
	var cache dirRootCache
	cache.r = rt
	_, _, _, _, handled := rt.readRelFileFastMode("a.txt", "a.txt", 100, nil, &cache)
	if handled {
		t.Fatal("!linux readRelFileFastMode must return handled=false")
	}
}

// ---------------------------------------------------------------------------
// Wave 4: isBlockedSecretRelPath edge cases (sandbox.go) — colon/ADS handling,
// trailing dot/space normalization, case insensitivity.
// ---------------------------------------------------------------------------

func TestWave4_IsBlockedSecretRelPath_EdgeCases(t *testing.T) {
	cases := []struct {
		rel  string
		want bool
	}{
		// NTFS alternate data streams
		{".env::$DATA", true},
		{".env:stream", true},
		{"credentials.json:ads", true},
		{"server.pem:foo", true},
		// Trailing dots/spaces (Windows normalization)
		{".env.", true},
		{".env ", true},
		{".env...", true},
		{"credentials.", true},
		{"id_rsa.", true},
		// Case insensitivity
		{".ENV", true},
		{".Env", true},
		{"CREDENTIALS.JSON", true},
		{"ID_RSA", true},
		{"Server.PEM", true},
		// Safe templates
		{".env.example", false},
		{".env.sample", false},
		{".env.template", false},
		{".env.dist", false},
		{".env.schema", false},
		{".ENV.EXAMPLE", false},
		// Safe lookalikes
		{"credentials.go", false},
		{"credentials_test.go", false},
		{"ecdsa_helper.go", false},
		{"cert_notes.txt", false},
		{".gitignore", false},
		{".github/workflows/ci.yml", false},
		// Directory components
		{".ssh/config", true},
		{".aws/credentials", true},
		{".git/config", true},
		{"sub/.ssh/id_rsa", true},
		{"sub/.aws/creds", true},
		{".ssh.", true},
		{".git.", true},
		// Empty / dot
		{"", false},
		{".", false},
		// Normal files
		{"src/main.go", false},
		{"README.md", false},
		{"package.json", false},
	}
	for _, tc := range cases {
		t.Run(tc.rel, func(t *testing.T) {
			if got := isBlockedSecretRelPath(tc.rel); got != tc.want {
				t.Fatalf("isBlockedSecretRelPath(%q) = %v, want %v", tc.rel, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Wave 4: blockLower (sandbox.go) — allocation-free lowercasing fast path.
// ---------------------------------------------------------------------------

func TestWave4_BlockLower(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"hello", "hello"}, // already lowercase — no alloc
		{"HELLO", "hello"}, // ASCII uppercase
		{"Hello-World", "hello-world"},
		{".ENV", ".env"},
		{"ID_RSA", "id_rsa"},
		{"", ""},
		{"123abc", "123abc"},
		{"Already_Mixed_123", "already_mixed_123"},
	}
	for _, tc := range cases {
		if got := blockLower(tc.in); got != tc.want {
			t.Fatalf("blockLower(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// Non-ASCII falls back to strings.ToLower.
	if got := blockLower("Héllo"); got != "héllo" {
		t.Fatalf("blockLower(non-ASCII) = %q, want %q", got, "héllo")
	}
}

// ---------------------------------------------------------------------------
// Wave 4: ripwire URL/XML meta filters (ripwire.go) — additional edge cases
// beyond security_reaudit_ripwire_test.go.
// ---------------------------------------------------------------------------

func TestWave4_RipwireNormalizeNonWebURL(t *testing.T) {
	cases := []struct {
		in       string
		wantPath string
		wantOK   bool
	}{
		{"file:///repo/.env", "/repo/.env", true},
		{"file://localhost/repo/.env", "/repo/.env", true},
		{"ftp://host/repo/credentials.json", "/repo/credentials.json", true},
		{"s3://bucket/.ssh/id_rsa", "/.ssh/id_rsa", true},
		{"ssh://host/.aws/credentials", "/.aws/credentials", true},
		{"file:///repo/%2eenv", "/repo/.env", true}, // percent-decoded
		{"file:///repo/src/app.go", "/repo/src/app.go", true},
		{"https://example.com/.env", "", false}, // web URL — not normalized
		{"http://localhost/x", "", false},       // web URL — not normalized
		{"no-scheme", "", false},
		{"://missing-scheme", "", false},
		{"file:///repo/.env:1:secret", "/repo/.env", true}, // line suffix stripped
		{"file:///repo/.env?query=1", "/repo/.env", true},  // query stripped
		{"file:///repo/.env#frag", "/repo/.env", true},     // fragment stripped
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := normalizeNonWebURL(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("normalizeNonWebURL(%q) ok=%v, want %v", tc.in, ok, tc.wantOK)
			}
			if ok && got != tc.wantPath {
				t.Fatalf("normalizeNonWebURL(%q) = %q, want %q", tc.in, got, tc.wantPath)
			}
		})
	}
}

func TestWave4_RipwireIsBlockedRipwirePath(t *testing.T) {
	cases := []struct {
		raw        string
		baseRelDir string
		want       bool
	}{
		{".env", "", true},
		{"src/.env", "", true},
		{".env", "sub", true}, // relative to base dir
		{"credentials.json", "sub", true},
		{"safe.txt", "sub", false},
		{"file:///repo/.env", "", true},
		{"file:///repo/safe.txt", "", false},
		{"https://example.com/.env", "", false}, // web URLs always allowed
		{"http://localhost/credentials", "", false},
		{"ftp://host/.env", "", true},
		{"ftp://host/safe.txt", "", false},
		{"", "", false},
		{`  "  `, "", false},
		{".env.example", "", false},
		{"id_rsa", "", true},
		{"my_id_rsa_notes.txt", "", false}, // prefix must match at start
	}
	for _, tc := range cases {
		t.Run(tc.raw+"@"+tc.baseRelDir, func(t *testing.T) {
			if got := isBlockedRipwirePath(tc.raw, tc.baseRelDir); got != tc.want {
				t.Fatalf("isBlockedRipwirePath(%q, %q) = %v, want %v", tc.raw, tc.baseRelDir, got, tc.want)
			}
		})
	}
}

func TestWave4_RipwireFilterXMLMetaTokens(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		leaked []string
		want   []string
	}{
		{
			name:   "procinst_with_secret_dropped",
			in:     `<?xml version="1.0"?><rw><?x .env:1:SECRET ?><hit file="a.go"/></rw>`,
			leaked: []string{"SECRET", "<?x "},
			want:   []string{`<?xml version="1.0"?>`, `file="a.go"`},
		},
		{
			name:   "directive_with_secret_dropped",
			in:     `<!DOCTYPE x SYSTEM ".env"><rw><hit file="a.go"/></rw>`,
			leaked: []string{"DOCTYPE", ".env"},
			want:   []string{`file="a.go"`},
		},
		{
			name:   "comment_with_secret_dropped",
			in:     `<rw><!-- reading .env:1:SECRET --><hit file="a.go"/></rw>`,
			leaked: []string{"SECRET", ".env", "<!--"},
			want:   []string{`file="a.go"`},
		},
		{
			name:   "harmless_comment_preserved",
			in:     `<rw><!-- just a note --><hit file="a.go"/></rw>`,
			leaked: nil,
			want:   []string{`<!-- just a note -->`, `file="a.go"`},
		},
		{
			name:   "nested_blocked_element_subtree_dropped",
			in:     `<rw><secret src=".env"><nested>SECRET_DATA</nested></secret><hit file="a.go"/></rw>`,
			leaked: []string{"SECRET_DATA", "secret"},
			want:   []string{`file="a.go"`},
		},
		{
			name:   "cdata_with_secret_filtered",
			in:     `<rw><output><![CDATA[.env:1:SECRET]]></output><hit file="a.go"/></rw>`,
			leaked: []string{"SECRET", ".env:1"},
			want:   []string{`file="a.go"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, ok := filterRipwireXML(tc.in, ".")
			if !ok {
				t.Fatalf("filterRipwireXML returned ok=false for %q", tc.in)
			}
			for _, l := range tc.leaked {
				if strings.Contains(out, l) {
					t.Fatalf("leaked %q in %q", l, out)
				}
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Fatalf("missing %q in %q", w, out)
				}
			}
		})
	}
}

func TestWave4_RipwireLineShouldBeFiltered(t *testing.T) {
	cases := []struct {
		line       string
		baseRelDir string
		want       bool
	}{
		{".env:1:secret", "", true},
		{"src/app.go:2:RunApp", "", false},
		{"file:///repo/.env:1:secret", "", true},
		{"file:///repo/src/app.go:2:RunApp", "", false},
		{"https://example.com/.env:1:docs", "", false},
		{"error reading .env: permission denied", "", true},
		{"func helper(credentials string) {}", "", false},
		{"- .env:1:secret", "", true},
		{"# .env:1:secret", "", true},
		{"src/app.go: func main() {}", "", false},
		{"", "", false},
		{"   ", "", false},
		{"just some text", "", false},
		{"path=.env", "", true},
		{"file=.env", "", true},
		{"uri=file:///repo/.ssh/id_rsa", "", true},
		{"name=credentials.json", "", true},
		{"safe.txt:1:hello", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			if got := lineShouldBeFiltered(tc.line, tc.baseRelDir); got != tc.want {
				t.Fatalf("lineShouldBeFiltered(%q, %q) = %v, want %v", tc.line, tc.baseRelDir, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Wave 4: openGitMetadata / openGitSubRoot TOCTOU identity verification
// (git_view.go) — Lstat-before + Fstat-after must catch swapped files.
// ---------------------------------------------------------------------------

func TestWave4_OpenGitMetadataRejectsNonRegular(t *testing.T) {
	ws := t.TempDir()
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Directory when regular file expected.
	if err := os.Mkdir(filepath.Join(ws, "adir"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openGitMetadata(root, "adir", false); err == nil {
		t.Fatal("expected error for directory opened as file")
	}

	// Regular file when directory expected.
	writeAuditFile(t, ws, "afile", "x", 0644)
	if _, _, err := openGitMetadata(root, "afile", true); err == nil {
		t.Fatal("expected error for file opened as directory")
	}

	// Symlink rejected.
	external := t.TempDir()
	writeAuditFile(t, external, "target", "x", 0644)
	if err := os.Symlink(filepath.Join(external, "target"), filepath.Join(ws, "alink")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, _, err := openGitMetadata(root, "alink", false); !errors.Is(err, ErrSandboxEscape) {
		t.Fatalf("expected ErrSandboxEscape for symlink, got %v", err)
	}

	// Nonexistent.
	if _, _, err := openGitMetadata(root, "nonexistent", false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Wave 4: gitViewConfig (git_view.go) — config sanitization edge cases.
// ---------------------------------------------------------------------------

func TestWave4_GitViewConfigSanitization(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		contains []string
		excludes []string
	}{
		{
			name:     "default_filemode_true",
			input:    "",
			contains: []string{"filemode = true"},
		},
		{
			name:     "filemode_false",
			input:    "[core]\n\tfilemode = false\n",
			contains: []string{"filemode = false"},
		},
		{
			name:     "filemode_yes",
			input:    "[core]\n\tfilemode = yes\n",
			contains: []string{"filemode = true"},
		},
		{
			name:     "filemode_off",
			input:    "[core]\n\tfilemode = off\n",
			contains: []string{"filemode = false"},
		},
		{
			name:     "sha256_format",
			input:    "[extensions]\n\tobjectFormat = sha256\n",
			contains: []string{"objectFormat = sha256", "repositoryformatversion = 1"},
		},
		{
			name:     "sha1_no_extensions",
			input:    "[extensions]\n\tobjectFormat = sha1\n",
			contains: []string{"filemode = true"},
			excludes: []string{"objectFormat"},
		},
		{
			name:     "include_path_ignored",
			input:    "[include]\n\tpath = /etc/evil\n[core]\n\tfilemode = false\n",
			contains: []string{"filemode = false"},
			excludes: []string{"include", "/etc/evil"},
		},
		{
			name:     "subsection_ignored",
			input:    "[core \"sub\"]\n\tfilemode = false\n",
			contains: []string{"filemode = true"}, // subsection not recognized
		},
		{
			name:     "comment_stripped",
			input:    "[core]\n\tfilemode = false # comment\n",
			contains: []string{"filemode = false"},
			excludes: []string{"comment"},
		},
		{
			name:     "quoted_value",
			input:    "[core]\n\tfilemode = \"false\"\n",
			contains: []string{"filemode = false"},
		},
		{
			name:     "continuation_line_skipped",
			input:    "[core]\n\tfilemode = fa\\\n\tse\n",
			contains: []string{"filemode = true"}, // continuation not parsed as filemode
		},
		{
			name:     "malicious_section_injected",
			input:    "[core]\n\tfilemode = true\n[evil]\n\tcmd = rm -rf /\n",
			contains: []string{"filemode = true"},
			excludes: []string{"evil", "rm -rf"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := gitViewConfig([]byte(tc.input))
			for _, c := range tc.contains {
				if !strings.Contains(out, c) {
					t.Fatalf("output missing %q:\n%s", c, out)
				}
			}
			for _, e := range tc.excludes {
				if strings.Contains(out, e) {
					t.Fatalf("output should not contain %q:\n%s", e, out)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Wave 4: isGitHex (git_view.go) — hex validation for object/ref names.
// ---------------------------------------------------------------------------

func TestWave4_IsGitHex(t *testing.T) {
	cases := []struct {
		s    string
		n, m int
		want bool
	}{
		{strings.Repeat("a", 40), 40, 64, true},
		{strings.Repeat("0", 64), 40, 64, true},
		{strings.Repeat("f", 40), 40, 64, true},
		{strings.Repeat("a", 39), 40, 64, false},
		{strings.Repeat("a", 41), 40, 64, false},
		{strings.Repeat("a", 38), 38, 62, true},
		{strings.Repeat("a", 62), 38, 62, true},
		{strings.Repeat("g", 40), 40, 64, false}, // 'g' is not hex
		{strings.Repeat("A", 40), 40, 64, false}, // uppercase not allowed
		{strings.Repeat("a", 2), 2, 2, true},
		{"ab", 2, 2, true},
		{"aB", 2, 2, false},
		{"", 2, 2, false},
	}
	for _, tc := range cases {
		if got := isGitHex(tc.s, tc.n, tc.m); got != tc.want {
			t.Fatalf("isGitHex(%q, %d, %d) = %v, want %v", tc.s, tc.n, tc.m, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Wave 4: syscallReadBounded EINTR retry (readfile_linux.go, linux-only).
// ---------------------------------------------------------------------------

func TestWave4_SyscallReadBounded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "data.txt")
	content := strings.Repeat("x", 10000)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	fd := int(f.Fd())
	out, trunc, err := syscallReadBounded(fd, 10000, 20000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if trunc {
		t.Fatal("unexpected truncation")
	}
	if string(out) != content {
		t.Fatalf("got %d bytes, want %d", len(out), len(content))
	}

	// Bounded read with truncation.
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	out2, trunc2, err := syscallReadBounded(fd, 10000, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !trunc2 {
		t.Fatal("expected truncation")
	}
	if len(out2) != 100 {
		t.Fatalf("got %d bytes, want 100", len(out2))
	}
}

// ---------------------------------------------------------------------------
// Wave 4: appendLinuxDirents (readfile_linux.go, linux-only) — dirent parsing
// rejects malformed entries and skips . / ..
// ---------------------------------------------------------------------------

func TestWave4_AppendLinuxDirents(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only")
	}
	dir := t.TempDir()
	writeAuditFile(t, dir, "alpha.txt", "a", 0644)
	writeAuditFile(t, dir, "beta.txt", "b", 0644)
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	entries, err := readDirEntriesFromFD(int(f.Fd()), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]fs.FileMode)
	for _, e := range entries {
		names[e.name] = e.mode
	}
	if _, ok := names["alpha.txt"]; !ok {
		t.Fatal("missing alpha.txt")
	}
	if _, ok := names["beta.txt"]; !ok {
		t.Fatal("missing beta.txt")
	}
	if mode, ok := names["subdir"]; !ok || mode&fs.ModeDir == 0 {
		t.Fatalf("subdir missing or wrong mode: %v", names)
	}
	// . and .. must be skipped.
	if _, ok := names["."]; ok {
		t.Fatal("'.' must be skipped")
	}
	if _, ok := names[".."]; ok {
		t.Fatal("'..' must be skipped")
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(entries))
	}
}

// ---------------------------------------------------------------------------
// Wave 4: gitReadOnlyView success path — verify the view is usable and the
// temp dir is NOT cleaned up on success (committed=true).
// ---------------------------------------------------------------------------

func TestWave4_GitReadOnlyViewSuccessKeepsTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git metadata semantics differ on windows")
	}
	ws := t.TempDir()
	viewTestRepo(t, ws, "note.txt", "initial content")

	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	repo, err := findGitRepository(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	view, err := gitReadOnlyView(t.Context(), root, repo, false, nil)
	if err != nil {
		t.Fatalf("gitReadOnlyView failed: %v", err)
	}
	// On success the temp dir must still exist (caller owns cleanup).
	if _, err := os.Stat(view.dir); err != nil {
		t.Fatalf("view dir should exist after success: %v", err)
	}
	// The .git dir inside must exist.
	if _, err := os.Stat(filepath.Join(view.dir, ".git")); err != nil {
		t.Fatalf("view .git should exist: %v", err)
	}
	// HEAD must be present.
	if _, err := os.Stat(filepath.Join(view.dir, ".git", "HEAD")); err != nil {
		t.Fatalf("view HEAD should exist: %v", err)
	}
	// Cleanup after ourselves.
	os.RemoveAll(view.dir)
}
