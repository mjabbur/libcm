package libops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

type execGitRunner struct {
	timeout        time.Duration
	maxOutputBytes int
	workspace      *Runtime
}

func (g *execGitRunner) RunGit(ctx context.Context, dir string, args []string) (string, string, error) {
	if err := validateReadOnlyGitArgs(args); err != nil {
		return "", "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	safeArgs := []string{"--no-optional-locks", "--no-pager", "--literal-pathspecs",
		"-c", "core.fsmonitor=false", "-c", "core.pager=cat", "-c", "diff.external=",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.ext.allow=never",
		"-c", "core.sshCommand=false", "-c", "credential.helper=", "-c", "maintenance.auto=false",
		"-c", "log.showSignature=false", "-c", "core.attributesFile=" + os.DevNull}
	extraEnv := []string{"GIT_ALLOW_PROTOCOL=", "GIT_ATTR_NOSYSTEM=1"}
	root, rel, err := g.workspace.openWorkspacePath(dir)
	if err != nil {
		return "", "", err
	}
	repo, err := findGitRepository(root, rel)
	if err != nil {
		return "", "", err
	}
	top := filepath.Join(g.workspace.resolvedRoot, repo.top)
	if i := slices.Index(args, "--"); i >= 0 {
		for _, pattern := range args[i+1:] {
			if filepath.IsAbs(pattern) || !isWithinRoot(top, filepath.Join(dir, filepath.FromSlash(pattern))) {
				return "", "", fmt.Errorf("%w: git path is not contained in the repository", ErrSandboxEscape)
			}
		}
	}
	view, err := gitReadOnlyView(runCtx, root, repo, args[0] == "worktree")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(view.dir)
	// Listing uses only the private metadata. For working-tree operations,
	// pin the top and cwd separately (on Linux these are handle-based paths).
	cwd, worktree := view.dir, view.dir
	if args[0] != "worktree" {
		f, path, err := g.workspace.openCommandDir(dir)
		if err != nil {
			return "", "", err
		}
		defer f.Close()
		cwd, worktree = path, path
		if dir != top {
			f, path, err := g.workspace.openCommandDir(top)
			if err != nil {
				return "", "", err
			}
			defer f.Close()
			worktree = path
		}
	}
	fullArgs := append(safeArgs, "--git-dir="+filepath.Join(view.dir, ".git"), "--work-tree="+worktree)
	fullArgs = append(fullArgs, args[0])
	switch args[0] {
	case "diff", "show", "log":
		fullArgs = append(fullArgs, "--no-ext-diff", "--no-textconv", "--ignore-submodules=all")
	case "status":
		fullArgs = append(fullArgs, "--ignore-submodules=all")
	}
	fullArgs = append(fullArgs, args[1:]...)
	maxOut := g.maxOutputBytes
	if maxOut > 0 {
		maxOut++
	}
	stdout, stderr, err := runBoundedCommand(runCtx, cwd, "git", fullArgs, extraEnv, maxOut)
	if args[0] == "worktree" && err == nil {
		stdout = view.restoreWorktreePaths(stdout)
	}
	return stdout, stderr, err
}

// validateReadOnlyGitArgs enforces a default-deny, read-only git subcommand
// allowlist (status, diff, log, worktree list) and rejects flag-injection
// arguments fail-closed.
func validateReadOnlyGitArgs(args []string) error {
	if len(args) == 0 {
		return errors.New("libcm/libops: empty git command")
	}
	for _, a := range args {
		if strings.ContainsRune(a, 0) {
			return errors.New("libcm/libops: NUL byte in git argument")
		}
	}
	sub := args[0]
	switch sub {
	case "status", "log", "diff", "show":
	case "worktree":
		if len(args) < 2 || args[1] != "list" {
			return fmt.Errorf("libcm/libops: git worktree only allows the read-only %q subcommand", "list")
		}
	default:
		return fmt.Errorf("libcm/libops: git subcommand %q is not allowlisted", sub)
	}

	for _, a := range args[1:] {
		if a == "--" {
			break
		}
		lower := strings.ToLower(a)
		if strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-C") ||
			strings.HasPrefix(lower, "--config") ||
			strings.HasPrefix(lower, "--git-dir") ||
			strings.HasPrefix(lower, "--work-tree") ||
			strings.HasPrefix(lower, "--exec-path") ||
			strings.HasPrefix(lower, "--upload-pack") ||
			strings.HasPrefix(lower, "--output") ||
			strings.HasPrefix(lower, "--ext-diff") ||
			strings.HasPrefix(lower, "--textconv") ||
			strings.HasPrefix(lower, "--no-index") || strings.HasPrefix(lower, "--show-signature") {
			return fmt.Errorf("libcm/libops: disallowed git flag %q", a)
		}
	}
	return nil
}

func (r *Runtime) bindGitHelpers(v *vm.VM, libObj value.Value) error {
	poLib := v.PushPinOff(libObj.RefOffset())
	gitObj, err := v.NewObjectWithCap(10)
	if err != nil {
		v.PopPinOff(poLib)
		return err
	}
	poGit := v.PushPinOff(gitObj.RefOffset())

	methods := []struct {
		name string
		fn   vm.HostFunc
	}{
		{"status", r.opGitStatus},
		{"diffStat", r.opGitDiffStat},
		{"log", r.opGitLog},
		{"multiStatus", r.opGitMultiStatus},
		{"diff", r.opGitDiff},
		{"show", r.opGitShow},
		{"worktrees", r.opGitWorktrees},
		{"changedFiles", r.opGitChangedFiles},
	}
	for _, m := range methods {
		if err := setHostMethod(v, value.ObjectRef(v.GetPinOff(poGit)), m.name, m.fn); err != nil {
			v.PopPinOff(poGit)
			v.PopPinOff(poLib)
			return err
		}
	}
	gitVal := value.ObjectRef(v.PopPinOff(poGit))
	libVal := value.ObjectRef(v.PopPinOff(poLib))
	return v.ObjectSet(libVal, "git", gitVal)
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
	res, err := r.gitStatusDir(context.Background(), dir)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

const gitDirHint = "(hint: lib.git.* expects a repository directory path, not a file path)"

func (r *Runtime) resolveGitRepoDir(dir string) (GitRunner, string, error) {
	runner, err := r.requireGit()
	if err != nil {
		return nil, "", err
	}
	resolved, err := r.resolvePath(dir)
	if err != nil {
		return nil, "", err
	}
	if info, serr := r.workspaceStat(resolved); serr == nil && !info.IsDir() {
		return nil, "", fmt.Errorf("lib.git: %q is a file, not a directory %s", dir, gitDirHint)
	}
	return runner, resolved, nil
}

func (r *Runtime) gitStatusDir(ctx context.Context, dir string) (host.OrderedObject, error) {
	runner, resolved, err := r.resolveGitRepoDir(dir)
	if err != nil {
		return nil, err
	}
	stdout, stderr, err := runner.RunGit(ctx, resolved, []string{"status", "--porcelain=v1", "-b"})
	if err != nil {
		return nil, fmt.Errorf("git status failed: %s", gitErrMsg(stderr, err))
	}

	branch := ""
	staged := 0
	unstaged := 0
	untracked := 0
	var files []any

	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSuffix(line, "\r")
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

// lib.git.diffStat(dir = ".", opts?) or lib.git.diffStat(opts)
// opts: { dir?, staged?, cached?, ref?, base?, rev? }
func (r *Runtime) opGitDiffStat(v *vm.VM, args []value.Value) (value.Value, error) {
	dir, opts, err := r.parseGitDirOpts(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	staged := optAnyBool(opts, "staged", "cached")
	ref, err := validateGitRefOpt(v, opts, "lib.git.diffStat")
	if err != nil {
		return value.Undefined(), err
	}
	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}

	gitArgs := []string{"diff", "--no-ext-diff", "--no-textconv", "--stat"}
	if staged {
		gitArgs = append(gitArgs, "--cached")
	}
	if ref != "" {
		gitArgs = append(gitArgs, ref)
	}

	stdout, stderr, err := runner.RunGit(context.Background(), resolved, gitArgs)
	if err != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git diff --stat failed: %s", gitErrMsg(stderr, err)))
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
	rawLines, err := meteredSplitLines(v, trimmed)
	if err != nil {
		return value.Undefined(), err
	}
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

// lib.git.log(dir = ".", nOrOpts?) or lib.git.log(opts)
// opts: { dir?, limit?, n?, since?, file? }
func (r *Runtime) opGitLog(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	limit := 10
	since := ""
	file := ""

	applyLogOpts := func(opts map[string]any) {
		if n, ok := optInt(opts, "limit"); ok {
			limit = n
		} else if n, ok := optInt(opts, "n"); ok {
			limit = n
		}
		if s, ok := optString(opts, "since"); ok {
			since = strings.TrimSpace(s)
		}
		if f, ok := optString(opts, "file"); ok {
			file = strings.TrimSpace(f)
		}
	}

	if len(args) >= 1 {
		switch {
		case args[0].IsObject():
			opts, err := r.optsMap(v, args[0])
			if err != nil {
				return value.Undefined(), err
			}
			if d, ok := optString(opts, "dir"); ok && d != "" {
				dir = d
			}
			applyLogOpts(opts)
		case args[0].IsNumber():
			limit = int(args[0].AsFloat64())
		case args[0].IsString():
			dir = v.Arena().ReadString(args[0].RefOffset())
			if len(args) >= 2 {
				if args[1].IsNumber() {
					limit = int(args[1].AsFloat64())
				} else if args[1].IsObject() {
					opts, err := r.optsMap(v, args[1])
					if err != nil {
						return value.Undefined(), err
					}
					applyLogOpts(opts)
				}
			}
		}
	}

	if limit <= 0 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	if since != "" && (strings.HasPrefix(since, "-") || strings.ContainsRune(since, 0)) {
		return value.Undefined(), v.ThrowTypeError("lib.git.log: since must not start with '-' or contain NUL")
	}

	res, err := r.gitLogDirWithOpts(context.Background(), dir, limit, since, file)
	if err != nil {
		return value.Undefined(), v.ThrowError(err.Error())
	}
	return r.toValue(v, res)
}

func (r *Runtime) gitLogDir(ctx context.Context, dir string, limit int) (host.OrderedObject, error) {
	return r.gitLogDirWithOpts(ctx, dir, limit, "", "")
}

func (r *Runtime) gitLogDirWithOpts(ctx context.Context, dir string, limit int, since, file string) (host.OrderedObject, error) {
	runner, resolved, err := r.resolveGitRepoDir(dir)
	if err != nil {
		return nil, err
	}
	gitArgs := []string{"log", "--no-ext-diff", "--no-textconv", "-n", strconv.Itoa(limit), "--format=%H\x1f%ad\x1f%s", "--date=short"}
	if since != "" {
		gitArgs = append(gitArgs, "--since="+since)
	}
	if file != "" {
		target := file
		if !filepath.IsAbs(file) && dir != "." && dir != "" {
			joined := filepath.Join(dir, file)
			if r.isExistingWorkspacePath(joined) {
				target = joined
			}
		}
		resolvedFile, ferr := r.resolvePath(target)
		if ferr != nil {
			return nil, ferr
		}
		relToRepo, rerr := filepath.Rel(resolved, resolvedFile)
		if rerr != nil || relToRepo == ".." || strings.HasPrefix(relToRepo, ".."+string(os.PathSeparator)) {
			relToRepo = r.relSlash(resolvedFile)
		}
		gitArgs = append(gitArgs, "--", filepath.ToSlash(relToRepo))
	}
	stdout, stderr, err := runner.RunGit(ctx, resolved, gitArgs)
	if err != nil {
		return nil, fmt.Errorf("git log failed: %s", gitErrMsg(stderr, err))
	}

	var commits []any
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		line = strings.TrimSuffix(line, "\r")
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

	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CommandTimeout)
	defer cancel()
	results := make([]any, 0, len(dirsAny))
	for _, rawDir := range dirsAny {
		dirStr := fmt.Sprint(rawDir)
		// Sandbox escapes MUST fail closed immediately rather than being swallowed into per-item error.
		if _, err := r.resolvePath(dirStr); err != nil {
			return value.Undefined(), v.ThrowError(err.Error())
		}
		if ctx.Err() != nil {
			return value.Undefined(), v.ThrowError(ctx.Err().Error())
		}
		st, err := r.gitStatusDir(ctx, dirStr)
		if err != nil {
			results = append(results, host.OrderedObject{
				{Key: "dir", Value: dirStr},
				{Key: "error", Value: err.Error()},
			})
			continue
		}
		if logCount > 0 {
			if lg, lerr := r.gitLogDir(ctx, dirStr, logCount); lerr == nil {
				for _, kv := range lg {
					if kv.Key == "commits" {
						st = append(st,
							host.KV{Key: "recentCommits", Value: kv.Value},
							host.KV{Key: "recent", Value: kv.Value},
						)
						break
					}
				}
			}
		}
		results = append(results, st)
	}
	return r.toValue(v, results)
}

func unquoteGitPath(p string) string {
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if q, err := strconv.Unquote(p); err == nil {
			return q
		}
		return p[1 : len(p)-1]
	}
	return p
}

// lib.git.diff(dir = ".", opts?)
// opts: { staged?, cached?, stat?, ref?, base?, path?, paths? }
func (r *Runtime) opGitDiff(v *vm.VM, args []value.Value) (value.Value, error) {
	dir, opts, err := r.parseGitDirOpts(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}
	gitArgs, err := r.buildGitDiffArgs(v, opts, resolved)
	if err != nil {
		return value.Undefined(), err
	}
	stdout, stderr, runErr := runner.RunGit(context.Background(), resolved, gitArgs)
	if runErr != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git diff failed: %s", gitErrMsg(stderr, runErr)))
	}
	out := r.clampOutput(stdout)
	return r.toValue(v, host.OrderedObject{
		{Key: "empty", Value: strings.TrimSpace(out) == ""},
		{Key: "diff", Value: out},
		{Key: "truncated", Value: len(out) < len(stdout)},
	})
}

func (r *Runtime) parseGitDirOpts(v *vm.VM, args []value.Value) (string, map[string]any, error) {
	dir := "."
	if len(args) >= 1 && args[0].IsObject() {
		opts, err := r.optsMap(v, args[0])
		if err != nil {
			return "", nil, err
		}
		if d, ok := optString(opts, "dir"); ok && d != "" {
			dir = d
		}
		return dir, opts, nil
	}
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) < 2 || !args[1].IsObject() {
		return dir, map[string]any{}, nil
	}
	opts, err := r.optsMap(v, args[1])
	if err != nil {
		return "", nil, err
	}
	return dir, opts, nil
}

func (r *Runtime) resolveGitDir(v *vm.VM, dir string) (GitRunner, string, error) {
	runner, resolved, err := r.resolveGitRepoDir(dir)
	if err != nil {
		return nil, "", v.ThrowError(err.Error())
	}
	return runner, resolved, nil
}

// lib.git.show(dir = ".", rev = "HEAD", opts?) or lib.git.show(opts)
// opts: { dir?, rev?, ref?, stat?: bool, patch?: bool, maxBytes?: number }
func (r *Runtime) opGitShow(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	rev := "HEAD"
	opts := map[string]any{}

	if len(args) >= 1 {
		switch {
		case args[0].IsObject():
			parsed, err := r.optsMap(v, args[0])
			if err != nil {
				return value.Undefined(), err
			}
			opts = parsed
			if d, ok := optString(opts, "dir"); ok && d != "" {
				dir = d
			}
			if rv, ok := optString(opts, "rev"); ok && rv != "" {
				rev = rv
			} else if rv, ok := optString(opts, "ref"); ok && rv != "" {
				rev = rv
			}
		case args[0].IsString():
			s0 := v.Arena().ReadString(args[0].RefOffset())
			if len(args) >= 2 && args[1].IsString() {
				dir = s0
				rev = v.Arena().ReadString(args[1].RefOffset())
				if len(args) >= 3 && args[2].IsObject() {
					parsed, err := r.optsMap(v, args[2])
					if err != nil {
						return value.Undefined(), err
					}
					opts = parsed
				}
			} else if len(args) >= 2 && args[1].IsObject() {
				parsed, err := r.optsMap(v, args[1])
				if err != nil {
					return value.Undefined(), err
				}
				opts = parsed
				if r.isLikelyGitDirArg(s0) {
					dir = s0
					if rv, ok := optString(opts, "rev"); ok && rv != "" {
						rev = rv
					} else if rv, ok := optString(opts, "ref"); ok && rv != "" {
						rev = rv
					}
				} else {
					rev = s0
					if d, ok := optString(opts, "dir"); ok && d != "" {
						dir = d
					}
				}
			} else {
				if strings.HasPrefix(s0, "-") || !r.isLikelyGitDirArg(s0) {
					rev = s0
				} else {
					dir = s0
				}
			}
		}
	}

	if err := validateGitShowRev(rev); err != nil {
		if errors.Is(err, ErrSandboxEscape) || errors.Is(err, ErrBlockedPath) {
			return value.Undefined(), v.ThrowError(err.Error())
		}
		return value.Undefined(), v.ThrowTypeError(err.Error())
	}

	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}

	gitArgs := []string{"show", "--no-ext-diff"}
	stat, _ := optBool(opts, "stat")
	patch, hasPatch := optBool(opts, "patch")
	if stat {
		gitArgs = append(gitArgs, "--stat")
		if hasPatch && patch {
			gitArgs = append(gitArgs, "--patch")
		}
	} else if hasPatch {
		if patch {
			gitArgs = append(gitArgs, "--patch")
		} else {
			gitArgs = append(gitArgs, "--no-patch")
		}
	}
	gitArgs = append(gitArgs, rev)

	stdout, stderr, runErr := runner.RunGit(context.Background(), resolved, gitArgs)
	if runErr != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git show failed: %s", gitErrMsg(stderr, runErr)))
	}

	maxBytes := r.cfg.MaxOutputBytes
	if n, ok := optInt(opts, "maxBytes"); ok && n > 0 && n < maxBytes {
		maxBytes = n
	}
	out := clampStringBytes(stdout, maxBytes)
	return r.toValue(v, host.OrderedObject{
		{Key: "dir", Value: r.relSlash(resolved)},
		{Key: "rev", Value: rev},
		{Key: "output", Value: out},
		{Key: "truncated", Value: len(out) < len(stdout)},
	})
}

func (r *Runtime) isLikelyGitDirArg(s string) bool {
	if s == "" || s == "." || s == ".." {
		return true
	}
	if strings.ContainsRune(s, ':') {
		return false
	}
	if filepath.IsAbs(s) || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.Contains(s, "/../") {
		return true
	}
	return r.isExistingWorkspacePath(s)
}

func validateGitShowRev(rev string) error {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return errors.New("lib.git.show: rev must not be empty")
	}
	if strings.HasPrefix(rev, "-") || strings.ContainsRune(rev, 0) {
		return errors.New("lib.git.show: rev must not start with '-' or contain NUL")
	}
	if idx := strings.IndexByte(rev, ':'); idx >= 0 {
		specPath := rev[idx+1:]
		if idx == 0 && len(specPath) >= 2 && specPath[0] >= '0' && specPath[0] <= '3' && specPath[1] == ':' {
			specPath = specPath[2:]
		}
		if specPath != "" {
			for _, seg := range strings.Split(filepath.ToSlash(specPath), "/") {
				if seg == ".." {
					return fmt.Errorf("%w: %q", ErrSandboxEscape, rev)
				}
			}
			if isBlockedSecretRelPath(specPath) {
				return fmt.Errorf("%w: %q", ErrBlockedPath, specPath)
			}
		}
	}
	return nil
}

func clampStringBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

func (r *Runtime) buildGitDiffArgs(v *vm.VM, opts map[string]any, dir string) ([]string, error) {
	gitArgs := []string{"diff", "--no-ext-diff", "--no-textconv"}
	if optAnyBool(opts, "staged", "cached") {
		gitArgs = append(gitArgs, "--cached")
	}
	if stat, _ := optBool(opts, "stat"); stat {
		gitArgs = append(gitArgs, "--stat")
	}
	ref, err := validateGitRefOpt(v, opts, "lib.git.diff")
	if err != nil {
		return nil, err
	}
	if ref != "" {
		gitArgs = append(gitArgs, ref)
	}
	pathspecs, err := r.collectGitDiffPaths(v, opts, dir)
	if err != nil {
		return nil, err
	}
	if len(pathspecs) > 0 {
		gitArgs = append(gitArgs, "--")
		gitArgs = append(gitArgs, pathspecs...)
	}
	return gitArgs, nil
}

func (r *Runtime) collectGitDiffPaths(v *vm.VM, opts map[string]any, dir string) ([]string, error) {
	var out []string
	spec, _ := optString(opts, "path")
	if spec == "" {
		spec, _ = optString(opts, "file")
	}
	if spec != "" {
		resolved, err := r.resolvePath(spec)
		if err != nil {
			return nil, v.ThrowError(err.Error())
		}
		rel, err := filepath.Rel(dir, resolved)
		if err != nil {
			return nil, v.ThrowError(err.Error())
		}
		if strings.HasPrefix(rel, ":") {
			return nil, v.ThrowTypeError("lib.git.diff: pathspec magic is not allowed")
		}
		out = append(out, filepath.ToSlash(rel))
	}
	rawPaths, hasPaths := opts["paths"]
	if !hasPaths || rawPaths == nil {
		return out, nil
	}
	arr, ok := rawPaths.([]any)
	if !ok {
		return nil, v.ThrowTypeError("lib.git.diff: paths must be an array of strings")
	}
	for _, elem := range arr {
		p, ok := elem.(string)
		if !ok {
			return nil, v.ThrowTypeError("lib.git.diff: paths must contain strings")
		}
		resolved, err := r.resolvePath(p)
		if err != nil {
			return nil, v.ThrowError(err.Error())
		}
		rel, err := filepath.Rel(dir, resolved)
		if err != nil {
			return nil, v.ThrowError(err.Error())
		}
		if strings.HasPrefix(rel, ":") {
			return nil, v.ThrowTypeError("lib.git.diff: pathspec magic is not allowed")
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, nil
}

func optAnyBool(opts map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := optBool(opts, k); ok && b {
			return true
		}
	}
	return false
}

func validateGitRefOpt(v *vm.VM, opts map[string]any, fnName string) (string, error) {
	ref, _ := optString(opts, "ref")
	if ref == "" {
		ref, _ = optString(opts, "base")
	}
	if ref == "" {
		ref, _ = optString(opts, "rev")
	}
	if ref != "" && (strings.HasPrefix(ref, "-") || strings.ContainsRune(ref, 0)) {
		return "", v.ThrowTypeError(fnName + ": ref/base must not start with '-' or contain NUL")
	}
	return ref, nil
}

func gitErrMsg(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if errors.Is(err, syscall.ENOTDIR) || strings.Contains(strings.ToLower(msg), "not a directory") {
		if !strings.Contains(msg, gitDirHint) {
			msg += " " + gitDirHint
		}
	}
	return msg
}

// lib.git.worktrees(dir = ".")
func (r *Runtime) opGitWorktrees(v *vm.VM, args []value.Value) (value.Value, error) {
	dir := "."
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}
	stdout, stderr, runErr := runner.RunGit(context.Background(), resolved, []string{"worktree", "list", "--porcelain"})
	if runErr != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git worktree list failed: %s", gitErrMsg(stderr, runErr)))
	}
	entries := parseWorktreePorcelain(stdout)
	truncated := false
	if len(entries) > r.cfg.MaxFiles {
		entries = entries[:r.cfg.MaxFiles]
		truncated = true
	}
	return r.toValue(v, host.OrderedObject{
		{Key: "worktrees", Value: entries},
		{Key: "truncated", Value: truncated},
	})
}

type worktreeEntry struct {
	path     string
	head     string
	branch   string
	bare     bool
	detached bool
	locked   bool
	prunable bool
}

func (w *worktreeEntry) toObject() host.OrderedObject {
	return host.OrderedObject{
		{Key: "path", Value: w.path},
		{Key: "head", Value: w.head},
		{Key: "branch", Value: w.branch},
		{Key: "bare", Value: w.bare},
		{Key: "detached", Value: w.detached},
		{Key: "locked", Value: w.locked},
		{Key: "prunable", Value: w.prunable},
	}
}

func parseWorktreePorcelain(out string) []any {
	entries := make([]any, 0)
	var cur worktreeEntry
	flush := func() {
		if cur.path != "" {
			entries = append(entries, cur.toObject())
		}
		cur = worktreeEntry{}
	}
	normalized := strings.ReplaceAll(out, "\r\n", "\n")
	for _, raw := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			flush()
			cur.path = strings.TrimPrefix(line, "worktree ")
			continue
		}
		applyWorktreeLine(&cur, line)
	}
	flush()
	return entries
}

func applyWorktreeLine(cur *worktreeEntry, line string) {
	switch {
	case strings.HasPrefix(line, "HEAD "):
		cur.head = strings.TrimPrefix(line, "HEAD ")
	case strings.HasPrefix(line, "branch "):
		cur.branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
	case line == "bare":
		cur.bare = true
	case line == "detached":
		cur.detached = true
	case line == "locked" || strings.HasPrefix(line, "locked "):
		cur.locked = true
	case line == "prunable" || strings.HasPrefix(line, "prunable "):
		cur.prunable = true
	}
}

type changedFileItem struct {
	status string
	path   string
}

// lib.git.changedFiles(dir = ".", opts?)
// opts: { staged?, cached?, ref?, base? }
func (r *Runtime) opGitChangedFiles(v *vm.VM, args []value.Value) (value.Value, error) {
	dir, opts, err := r.parseGitDirOpts(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}
	staged := optAnyBool(opts, "staged", "cached")
	ref, err := validateGitRefOpt(v, opts, "lib.git.changedFiles")
	if err != nil {
		return value.Undefined(), err
	}
	gitArgs, diffMode := buildChangedFilesArgs(staged, ref)
	stdout, stderr, runErr := runner.RunGit(context.Background(), resolved, gitArgs)
	if runErr != nil {
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git %s failed: %s", gitArgs[0], gitErrMsg(stderr, runErr)))
	}
	files, truncated := parseChangedFilesOutput(stdout, diffMode, r.cfg.MaxFiles)
	return r.toValue(v, host.OrderedObject{
		{Key: "files", Value: files},
		{Key: "truncated", Value: truncated},
	})
}

func buildChangedFilesArgs(staged bool, ref string) ([]string, bool) {
	if !staged && ref == "" {
		return []string{"status", "--porcelain"}, false
	}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--name-status"}
	if staged {
		args = append(args, "--cached")
	}
	if ref != "" {
		args = append(args, ref)
	}
	return args, true
}

func parseChangedFilesOutput(stdout string, diffMode bool, maxFiles int) ([]any, bool) {
	seen := make(map[string]bool)
	items := make([]changedFileItem, 0)
	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSuffix(line, "\r")
		item, ok := parseChangedFileLine(line, diffMode)
		if !ok || seen[item.path] {
			continue
		}
		seen[item.path] = true
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].path < items[j].path })
	truncated := false
	if maxFiles > 0 && len(items) > maxFiles {
		items = items[:maxFiles]
		truncated = true
	}
	vals := make([]any, len(items))
	for i, it := range items {
		vals[i] = host.OrderedObject{
			{Key: "status", Value: it.status},
			{Key: "path", Value: it.path},
		}
	}
	return vals, truncated
}

func parseChangedFileLine(line string, diffMode bool) (changedFileItem, bool) {
	if diffMode {
		return parseDiffNameStatusLine(line)
	}
	return parseStatusPorcelainLine(line)
}

func parseDiffNameStatusLine(line string) (changedFileItem, bool) {
	if line == "" {
		return changedFileItem{}, false
	}
	parts := strings.Split(line, "\t")
	if len(parts) >= 2 {
		status := strings.TrimSpace(parts[0])
		path := unquoteGitPath(parts[len(parts)-1])
		return changedFileItem{status: status, path: path}, path != ""
	}
	return changedFileItem{status: "M", path: unquoteGitPath(line)}, true
}

func parseStatusPorcelainLine(line string) (changedFileItem, bool) {
	if len(line) < 4 {
		return changedFileItem{}, false
	}
	status := strings.TrimSpace(line[:2])
	p := line[3:]
	if p == "" {
		return changedFileItem{}, false
	}
	if idx := strings.Index(p, " -> "); idx >= 0 {
		p = p[idx+4:]
	}
	return changedFileItem{status: status, path: unquoteGitPath(p)}, true
}
