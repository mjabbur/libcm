package libops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

type execGitRunner struct {
	timeout        time.Duration
	maxOutputBytes int
	ceilingDir     string
}

func (g *execGitRunner) RunGit(ctx context.Context, dir string, args []string) (string, string, error) {
	if err := validateReadOnlyGitArgs(args); err != nil {
		return "", "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+1)
	fullArgs = append(fullArgs, "--no-optional-locks")
	fullArgs = append(fullArgs, args...)
	var extraEnv []string
	if g.ceilingDir != "" {
		extraEnv = []string{"GIT_CEILING_DIRECTORIES=" + g.ceilingDir}
	}
	return runBoundedCommand(runCtx, dir, "git", fullArgs, extraEnv, g.maxOutputBytes)
}

// validateReadOnlyGitArgs enforces the strict read-only git subcommand allowlist
// (status, diff --stat, log) and rejects flag-injection arguments fail-closed.
func validateReadOnlyGitArgs(args []string) error {
	if len(args) == 0 {
		return errors.New("libcm/libops: empty git command")
	}
	sub := args[0]
	switch sub {
	case "status", "log":
	case "diff":
		hasStat := false
		for _, a := range args[1:] {
			if a == "--stat" {
				hasStat = true
				break
			}
		}
		if !hasStat {
			return errors.New("libcm/libops: git diff requires --stat")
		}
	default:
		return fmt.Errorf("libcm/libops: git subcommand %q is not allowlisted", sub)
	}

	for _, a := range args[1:] {
		if strings.ContainsRune(a, 0) {
			return errors.New("libcm/libops: NUL byte in git argument")
		}
		lower := strings.ToLower(a)
		if lower == "-c" ||
			strings.HasPrefix(lower, "--config") ||
			strings.HasPrefix(lower, "--git-dir") ||
			strings.HasPrefix(lower, "--work-tree") ||
			strings.HasPrefix(lower, "--exec-path") ||
			strings.HasPrefix(lower, "--upload-pack") ||
			strings.HasPrefix(lower, "--output") ||
			strings.HasPrefix(lower, "--ext-diff") {
			return fmt.Errorf("libcm/libops: disallowed git flag %q", a)
		}
	}
	return nil
}

func (r *Runtime) bindGitHelpers(v *vm.VM, libObj value.Value) error {
	gitObj, err := v.NewObject()
	if err != nil {
		return err
	}
	uGit := v.PinVal(&gitObj)
	defer uGit()

	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"status", r.opGitStatus},
		{"diffStat", r.opGitDiffStat},
		{"log", r.opGitLog},
		{"multiStatus", r.opGitMultiStatus},
	}
	for _, m := range methods {
		if err := setHostMethod(v, gitObj, m.name, m.fn); err != nil {
			return err
		}
	}
	return v.ObjectSet(libObj, "git", gitObj)
}

func (r *Runtime) requireGit() (GitRunner, error) {
	if r.gitRunner == nil {
		return nil, fmt.Errorf("%w: lib.git is disabled (set Config.AllowGit or Config.GitRunner)", ErrDisabled)
	}
	return r.gitRunner, nil
}

// lib.git.status(dir = ".")
func (r *Runtime) opGitStatus(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	res, err := r.gitStatusDir(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) gitStatusDir(dir string) (host.OrderedObject, error) {
	runner, err := r.requireGit()
	if err != nil {
		return nil, err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return nil, err
	}
	stdout, stderr, err := runner.RunGit(context.Background(), resolved, []string{"status", "--porcelain=v1", "-b"})
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git status failed: %s", msg)
	}

	branch := ""
	staged := 0
	unstaged := 0
	untracked := 0
	var files []any

	for _, line := range splitLines(stdout) {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			b := strings.TrimPrefix(line, "## ")
			if idx := strings.Index(b, "..."); idx >= 0 {
				b = b[:idx]
			}
			b = strings.TrimPrefix(b, "No commits yet on ")
			branch = strings.TrimSpace(b)
			continue
		}
		if len(line) < 4 {
			continue
		}
		xy := line[:2]
		path := strings.TrimSpace(line[3:])
		if xy == "??" {
			untracked++
		} else {
			if xy[0] != ' ' && xy[0] != '?' {
				staged++
			}
			if xy[1] != ' ' && xy[1] != '?' {
				unstaged++
			}
		}
		files = append(files, host.OrderedObject{
			{Key: "status", Value: strings.TrimSpace(xy)},
			{Key: "path", Value: path},
		})
	}
	if files == nil {
		files = []any{}
	}
	clean := len(files) == 0
	return host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "branch", Value: branch},
		{Key: "clean", Value: clean},
		{Key: "staged", Value: staged},
		{Key: "unstaged", Value: unstaged},
		{Key: "untracked", Value: untracked},
		{Key: "files", Value: files},
	}, nil
}

// lib.git.diffStat(dir = ".", opts?)
// opts: { staged?: bool, ref?: string }
func (r *Runtime) opGitDiffStat(v *vm.VM, args []value.Value) (value.Value, error) {
	runner, err := r.requireGit()
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	dir := "."
	staged := false
	ref := ""

	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if b, ok := optBool(m, "staged"); ok {
				staged = b
			}
			if s, ok := optString(m, "ref"); ok {
				ref = strings.TrimSpace(s)
			}
		}
	}

	if ref != "" && strings.HasPrefix(ref, "-") {
		return value.Undefined(), v.ThrowTypeError("lib.git.diffStat: ref must not start with '-'")
	}

	resolved, err := r.resolvePath(dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}

	gitArgs := []string{"diff", "--stat"}
	if staged {
		gitArgs = append(gitArgs, "--cached")
	}
	if ref != "" {
		gitArgs = append(gitArgs, ref)
	}

	stdout, stderr, err := runner.RunGit(context.Background(), resolved, gitArgs)
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git diff --stat failed: %s", msg))
	}

	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return r.toValue(v, host.OrderedObject{
			{Key: "dir", Value: r.relSlash(resolved)},
			{Key: "empty", Value: true},
			{Key: "summary", Value: ""},
			{Key: "lines", Value: []any{}},
		})
	}
	rawLines := splitLines(trimmed)
	summary := rawLines[len(rawLines)-1]
	linesAny := make([]any, len(rawLines))
	for i, l := range rawLines {
		linesAny[i] = l
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "empty", Value: false},
		{Key: "summary", Value: strings.TrimSpace(summary)},
		{Key: "lines", Value: linesAny},
	})
}

// lib.git.log(dir = ".", n = 10)
func (r *Runtime) opGitLog(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	limit := 10
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && args[1].IsNumber() {
		limit = int(args[1].AsFloat64())
	}
	if limit <= 0 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}

	res, err := r.gitLogDir(dir, limit)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) gitLogDir(dir string, limit int) (host.OrderedObject, error) {
	runner, err := r.requireGit()
	if err != nil {
		return nil, err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return nil, err
	}
	gitArgs := []string{"log", "-n", strconv.Itoa(limit), "--format=%H\x1f%ad\x1f%s", "--date=short"}
	stdout, stderr, err := runner.RunGit(context.Background(), resolved, gitArgs)
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git log failed: %s", msg)
	}

	var commits []any
	for _, line := range splitLines(strings.TrimSpace(stdout)) {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x1f", 3)
		if len(parts) < 3 {
			continue
		}
		commits = append(commits, host.OrderedObject{
			{Key: "hash", Value: parts[0]},
			{Key: "date", Value: parts[1]},
			{Key: "subject", Value: parts[2]},
		})
	}
	if commits == nil {
		commits = []any{}
	}
	return host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "commits", Value: commits},
	}, nil
}

// lib.git.multiStatus(dirs, opts?)
// opts: { log?: number (default 1) }
func (r *Runtime) opGitMultiStatus(v *vm.VM, args []value.Value) (value.Value, error) {
	if _, err := r.requireGit(); err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	if len(args) < 1 {
		return value.Undefined(), v.ThrowTypeError("lib.git.multiStatus(dirs, opts?) requires an array of directories")
	}
	rawDirs, err := r.toGo(v, args[0])
	if err != nil {
		return value.Undefined(), err
	}
	dirsAny, ok := rawDirs.([]any)
	if !ok {
		return value.Undefined(), v.ThrowTypeError("lib.git.multiStatus: dirs must be an array")
	}
	logCount := 1
	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return value.Undefined(), err
		}
		if m, ok := opts.(map[string]any); ok {
			if n, ok := optInt(m, "log"); ok && n >= 0 {
				logCount = n
			}
		}
	}
	if logCount > 20 {
		logCount = 20
	}
	if len(dirsAny) > r.cfg.MaxFiles {
		dirsAny = dirsAny[:r.cfg.MaxFiles]
	}

	results := make([]any, 0, len(dirsAny))
	for _, rawDir := range dirsAny {
		dirStr := fmt.Sprint(rawDir)
		// Sandbox escapes MUST fail closed immediately rather than being swallowed into per-item error.
		if _, err := r.resolvePath(dirStr); err != nil {
			return value.Undefined(), v.ThrowError(err.Error())
		}
		st, err := r.gitStatusDir(dirStr)
		if err != nil {
			results = append(results, host.OrderedObject{
				{Key: "dir", Value: dirStr},
				{Key: "error", Value: err.Error()},
			})
			continue
		}
		if logCount > 0 {
			if lg, lerr := r.gitLogDir(dirStr, logCount); lerr == nil {
				for _, kv := range lg {
					if kv.Key == "commits" {
						st = append(st, host.KV{Key: "recentCommits", Value: kv.Value})
						break
					}
				}
			}
		}
		results = append(results, st)
	}
	return r.toValue(v, results)
}
