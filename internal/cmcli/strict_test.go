package cmcli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestParseRunArgsStrictRejectsInvalidForms(t *testing.T) {
	tests := map[string][]string{
		"repeated workspace":        {"--workspace", "a", "--workspace", "b", "return 1;"},
		"conflicting workspace cwd": {"--workspace", "a", "--cwd", "b", "return 1;"},
		"repeated workspace equals": {"--workspace=a", "--workspace=b", "return 1;"},
		"repeated apply":            {"--apply", "--apply", "return 1;"},
		"repeated verbose alias":    {"--verbose", "-v", "return 1;"},
		"repeated max output":       {"--max-output", "512", "--max-output=1024", "return 1;"},
		"repeated timeout":          {"--timeout", "1", "--timeout=2", "return 1;"},
		"unknown long flag":         {"--unknown", "return 1;"},
		"unknown short flag":        {"-x", "return 1;"},
		"double dash":               {"--", "return 1;"},
		"extra positional":          {"return 1;", "return 2;"},
		"repeated stdin":            {"-", "-"},
		"flag after script":         {"return 1;", "--apply"},
		"workspace after script":    {"return 1;", "--workspace", "."},
		"missing workspace value":   {"--workspace"},
		"empty workspace value":     {"--workspace", "", "return 1;"},
		"empty workspace equals":    {"--workspace=", "return 1;"},
		"flag as workspace value":   {"--workspace", "--apply", "return 1;"},
		"missing max output":        {"--max-output"},
		"zero max output":           {"--max-output", "0", "return 1;"},
		"negative max output":       {"--max-output", "-1", "return 1;"},
		"nondecimal max output":     {"--max-output", "abc", "return 1;"},
		"small max output":          {"--max-output", "511", "return 1;"},
		"large max output":          {"--max-output", strconv.Itoa(MaxAllowedOutputBytes + 1), "return 1;"},
		"missing timeout":           {"--timeout"},
		"zero timeout":              {"--timeout", "0", "return 1;"},
		"negative timeout":          {"--timeout", "-1", "return 1;"},
		"nondecimal timeout":        {"--timeout", "abc", "return 1;"},
		"large timeout":             {"--timeout", strconv.FormatInt(int64(MaxTimeoutMS+1), 10), "return 1;"},
		"empty script":              {""},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseRunArgs(args); err == nil {
				t.Fatalf("expected argument error for %q", args)
			}
		})
	}
}

func TestParseRunArgsStrictAcceptsCompatibleForms(t *testing.T) {
	parsed, err := ParseRunArgs([]string{
		"--workspace", "/fictional/ws", "--apply", "-v",
		"--max-output=512", "--timeout", "1", "return 1;",
	})
	if err != nil {
		t.Fatalf("compatible arguments rejected: %v", err)
	}
	if parsed.Workspace != "/fictional/ws" || !parsed.Apply || !parsed.Verbose ||
		parsed.MaxOutput != 512 || parsed.TimeoutMS != 1 || parsed.CodeArg != "return 1;" || !parsed.HasCodeArg {
		t.Fatalf("unexpected parsed values: %+v", parsed)
	}

	stdin, err := ParseRunArgs([]string{"--cwd=/fictional/ws", "-"})
	if err != nil || stdin.CodeArg != "-" || !stdin.HasCodeArg || stdin.Workspace != "/fictional/ws" {
		t.Fatalf("stdin or cwd alias not preserved: %+v, %v", stdin, err)
	}

	for _, capBytes := range []int{MinMaxOutputBytes, MaxAllowedOutputBytes} {
		if _, err := ParseRunArgs([]string{"--max-output", strconv.Itoa(capBytes), "return 1;"}); err != nil {
			t.Fatalf("valid output cap %d rejected: %v", capBytes, err)
		}
	}
	for _, timeout := range []int64{1, MaxTimeoutMS} {
		if _, err := ParseRunArgs([]string{"--timeout", strconv.FormatInt(timeout, 10), "return 1;"}); err != nil {
			t.Fatalf("valid timeout %d rejected: %v", timeout, err)
		}
	}
}

type trackingReader struct {
	read bool
}

func (r *trackingReader) Read([]byte) (int, error) {
	r.read = true
	return 0, io.EOF
}

func TestMainStrictErrorPrecedesIOAndDoesNotEchoValues(t *testing.T) {
	const marker = "UNIQUE_WORKSPACE_MARKER_7f3ab821"
	reader := &trackingReader{}
	var stdout, stderr bytes.Buffer
	t.Setenv("CODEMODE_WORKSPACE", marker)
	t.Setenv("PLUGIN_ROOT", marker)
	t.Setenv("PWD", marker)

	exit := Main([]string{"run", "--workspace", marker, "--cwd", "other", "-"}, reader, &stdout, &stderr)
	if exit != 2 {
		t.Fatalf("exit=%d, want 2; stdout=%q stderr=%q", exit, stdout.String(), stderr.String())
	}
	if reader.read {
		t.Fatal("stdin was read before argument validation completed")
	}
	combined := stdout.String() + stderr.String()
	if strings.Contains(combined, marker) {
		t.Fatalf("usage error disclosed input marker: %q", combined)
	}
	if os.Getenv("CODEMODE_WORKSPACE") != marker || os.Getenv("PLUGIN_ROOT") != marker || os.Getenv("PWD") != marker {
		t.Fatal("argument error unexpectedly mutated the environment")
	}
}

func canonicalTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(canonical)
}

func TestResolveWorkspaceExplicitCanonicalAndEnvironmentIndependent(t *testing.T) {
	realWS := t.TempDir()
	misleading := t.TempDir()
	link := filepath.Join(t.TempDir(), "workspace-link")
	if err := os.Symlink(realWS, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEMODE_WORKSPACE", misleading)
	t.Setenv("PLUGIN_ROOT", misleading)
	t.Setenv("PWD", misleading)
	want := canonicalTestPath(t, realWS)

	got, err := ResolveWorkspace(link)
	if err != nil || got != want {
		t.Fatalf("explicit symlink workspace: got %q, want %q, err=%v", got, want, err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, realWS)
	if err != nil {
		t.Fatal(err)
	}
	got, err = ResolveWorkspace(relative)
	if err != nil || got != want {
		t.Fatalf("relative explicit workspace used misleading PWD: got %q, want %q, err=%v", got, want, err)
	}

	if _, err := ResolveWorkspace(filepath.Join(realWS, "missing")); err == nil {
		t.Fatal("missing explicit workspace was accepted")
	}
	regular := filepath.Join(realWS, "regular-file")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveWorkspace(regular); err == nil {
		t.Fatal("regular file was accepted as workspace")
	}
}

func TestResolveWorkspaceFallbackPreserved(t *testing.T) {
	t.Run("environment workspace", func(t *testing.T) {
		realWS := t.TempDir()
		t.Setenv("CODEMODE_WORKSPACE", realWS)
		t.Setenv("PLUGIN_ROOT", "")
		t.Setenv("PWD", t.TempDir())
		got, err := ResolveWorkspace("")
		if err != nil || got != canonicalTestPath(t, realWS) {
			t.Fatalf("environment fallback changed: got %q, err=%v", got, err)
		}
	})

	t.Run("PWD inside plugin root", func(t *testing.T) {
		realWS := t.TempDir()
		cwd, err := canonicalWorkingDir()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("CODEMODE_WORKSPACE", "")
		t.Setenv("PLUGIN_ROOT", cwd)
		t.Setenv("PWD", realWS)
		got, err := ResolveWorkspace("")
		if err != nil || got != canonicalTestPath(t, realWS) {
			t.Fatalf("PWD plugin fallback changed: got %q, want %q, err=%v", got, canonicalTestPath(t, realWS), err)
		}
	})
}

func TestSanitizeRunEnvironment(t *testing.T) {
	ws := canonicalTestPath(t, t.TempDir())
	t.Setenv("CODEMODE_WORKSPACE", "misleading")
	t.Setenv("PLUGIN_ROOT", "misleading")
	t.Setenv("PWD", "misleading")
	t.Setenv("CM_TEST_PRESERVE", "keep")
	if err := sanitizeRunEnvironment(ws); err != nil {
		t.Fatal(err)
	}
	if _, ok := os.LookupEnv("CODEMODE_WORKSPACE"); ok {
		t.Fatal("CODEMODE_WORKSPACE was not removed")
	}
	if _, ok := os.LookupEnv("PLUGIN_ROOT"); ok {
		t.Fatal("PLUGIN_ROOT was not removed")
	}
	if got := os.Getenv("PWD"); got != ws {
		t.Fatalf("PWD=%q, want %q", got, ws)
	}
	if got := os.Getenv("CM_TEST_PRESERVE"); got != "keep" {
		t.Fatalf("unrelated CM variable was stripped: %q", got)
	}
}

func TestMainScrubsEnvironmentForGitChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires POSIX")
	}
	ws := t.TempDir()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "git-environment.log")
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	initCmd := exec.Command("git", "-C", ws, "init", "-q")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, string(out))
	}
	fakeGit := fmt.Sprintf(`#!/bin/sh
{
  printf 'CALL\n'
  printf 'CODEMODE_WORKSPACE=%%s\n' "${CODEMODE_WORKSPACE-unset}"
  printf 'PLUGIN_ROOT=%%s\n' "${PLUGIN_ROOT-unset}"
  printf 'CM_TEST_PRESERVE=%%s\n' "${CM_TEST_PRESERVE-unset}"
} >> %q
exit 0
`, logPath)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(fakeGit), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CM_TEST_PRESERVE", "keep")
	t.Setenv("CM_NO_TELEMETRY", "1")
	t.Setenv("CODEMODE_WORKSPACE", "misleading")
	t.Setenv("PLUGIN_ROOT", "misleading")
	t.Setenv("PWD", "misleading")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	exit := Main([]string{"run", "--workspace", ws, `return lib.git.status(".");`}, strings.NewReader(""), &stdout, &stderr)
	if exit == 2 {
		t.Fatalf("valid git invocation rejected: %s", stderr.String())
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("fake git was not called: %v; exit=%d stdout=%s stderr=%s", err, exit, stdout.String(), stderr.String())
	}
	log := string(raw)
	for _, want := range []string{
		"CODEMODE_WORKSPACE=unset",
		"PLUGIN_ROOT=unset",
		"CM_TEST_PRESERVE=unset",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("child environment missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "misleading") {
		t.Fatalf("misleading environment reached child:\n%s", log)
	}
}

func TestExecuteRejectsInvalidOptionsWithoutClamp(t *testing.T) {
	tests := []ExecuteOptions{
		{MaxOutput: MinMaxOutputBytes - 1},
		{MaxOutput: MaxAllowedOutputBytes + 1},
		{MaxOutput: -1},
		{TimeoutMS: -1},
		{TimeoutMS: MaxTimeoutMS + 1},
	}
	for i, opts := range tests {
		t.Run(fmt.Sprintf("invalid_%d", i), func(t *testing.T) {
			const marker = "SCRIPT_MUST_NOT_EXECUTE_51c8e2"
			opts.Workspace = t.TempDir()
			opts.Code = `return "` + marker + `";`
			res := Execute(opts)
			if !res.IsError || res.Telemetry.ErrorKind != "Usage" {
				t.Fatalf("invalid options were not rejected: %+v", res)
			}
			if !strings.Contains(res.Output, "[Usage]") || strings.Contains(res.Output, marker) {
				t.Fatalf("unexpected usage result: %q", res.Output)
			}
		})
	}
}

func TestResolveLimitsDefaultsAndBoundaries(t *testing.T) {
	if got, err := resolveOutputCap(0); err != nil || got != DefaultMaxOutputBytes {
		t.Fatalf("default output cap: got %d, err=%v", got, err)
	}
	if got, err := resolveTimeout(0); err != nil || got.Milliseconds() != DefaultTimeoutMS {
		t.Fatalf("default timeout: got %v, err=%v", got, err)
	}
	if got, err := resolveOutputCap(MaxAllowedOutputBytes); err != nil || got != MaxAllowedOutputBytes {
		t.Fatalf("maximum output cap: got %d, err=%v", got, err)
	}
	if got, err := resolveTimeout(MaxTimeoutMS); err != nil || got.Milliseconds() != MaxTimeoutMS {
		t.Fatalf("maximum timeout: got %v, err=%v", got, err)
	}
}

func TestClassifyErrorLibopsPolicyPrefixes(t *testing.T) {
	for _, message := range []string{
		"libcm/libops: ceiling_unrepresentable: computed ceiling directory contains a ':' list separator",
		"libcm/libops: filter_config_present: effective git configuration contains a filter key",
		"libcm/libops: config_detection_failed: output limit exceeded",
	} {
		if got := classifyError(errors.New(message)); got != "Security" {
			t.Fatalf("classifyError(%q)=%q, want Security", message, got)
		}
	}
	if got := classifyError(errors.New("guest prefix libcm/libops: config_detection_failed: output limit exceeded")); got != "Script" {
		t.Fatalf("non-prefix policy text classified as %q", got)
	}
}

func TestExecuteClassifiesRuntimeWrappedSecurityErrors(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	extDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(extDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	escRepo := filepath.Join(ws, "esc_repo")
	if err := os.MkdirAll(escRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(escRepo, ".git"), []byte("gitdir: "+filepath.Join(extDir, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		code      string
		wantToken string
	}{
		{name: "secret_path", code: `return lib.read(".env");`, wantToken: "SecurityError"},
		{name: "gitdir_escape", code: `return lib.git.status("esc_repo");`, wantToken: "escapes workspace root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := Execute(ExecuteOptions{Workspace: ws, Code: tt.code})
			if !res.IsError || res.Telemetry.ErrorKind != "Security" {
				t.Fatalf("security error was not Security: %+v; output=%q", res.Telemetry, res.Output)
			}
			if !strings.Contains(res.Output, "[Security]") || !strings.Contains(res.Output, tt.wantToken) {
				t.Fatalf("security category missing from output: %q", res.Output)
			}
		})
	}
}
