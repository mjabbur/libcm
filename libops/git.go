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

const subprocessFuelCost = 200

type fuelChargerCtxKey struct{}

func withFuelCharger(ctx context.Context, charge func(uint64) error) context.Context {
	if charge == nil {
		return ctx
	}
	return context.WithValue(ctx, fuelChargerCtxKey{}, charge)
}

func fuelChargerFromContext(ctx context.Context) func(uint64) error {
	if ctx == nil {
		return nil
	}
	charge, _ := ctx.Value(fuelChargerCtxKey{}).(func(uint64) error)
	return charge
}

func (r *Runtime) runGitMetered(v *vm.VM, ctx context.Context, runner GitRunner, dir string, args []string) (string, string, error) {
	if v != nil {
		if err := v.ChargeFuel(subprocessFuelCost); err != nil {
			return "", "", err
		}
		ctx = withFuelCharger(ctx, v.ChargeFuel)
	}
	return runner.RunGit(ctx, dir, args)
}

type execGitRunner struct {
	timeout        time.Duration
	maxOutputBytes int
	workspace      *Runtime
}

type preparedGitView struct {
	g        *execGitRunner
	dir      string
	top      string
	view     gitView
	cwd      string
	worktree string
	cwdFile  *os.File
	topFile  *os.File
}

func (p *preparedGitView) Close() {
	if p == nil {
		return
	}
	if p.topFile != nil {
		_ = p.topFile.Close()
		p.topFile = nil
	}
	if p.cwdFile != nil {
		_ = p.cwdFile.Close()
		p.cwdFile = nil
	}
	if p.view.dir != "" {
		_ = os.RemoveAll(p.view.dir)
		p.view.dir = ""
	}
}

func (g *execGitRunner) prepareView(ctx context.Context, dir string, listWorktrees bool) (*preparedGitView, error) {
	runCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	root, rel, err := g.workspace.openWorkspacePath(dir)
	if err != nil {
		return nil, err
	}
	repo, err := findGitRepository(root, rel)
	if err != nil {
		return nil, err
	}
	top := filepath.Join(g.workspace.resolvedRoot, repo.top)
	view, err := gitReadOnlyView(runCtx, root, repo, listWorktrees, fuelChargerFromContext(ctx))
	if err != nil {
		return nil, wrapSanitizedGitErr(err, g.workspace.resolvedRoot, "", g.workspace.cfg.WorkspaceRoot)
	}
	p := &preparedGitView{
		g:        g,
		dir:      dir,
		top:      top,
		view:     view,
		cwd:      view.dir,
		worktree: view.dir,
	}
	// Listing uses only the private metadata. For working-tree operations,
	// pin the top and cwd separately (on Linux these are handle-based paths).
	if !listWorktrees {
		f, path, err := g.workspace.openCommandDir(dir)
		if err != nil {
			p.Close()
			return nil, wrapSanitizedGitErr(err, g.workspace.resolvedRoot, view.dir, g.workspace.cfg.WorkspaceRoot)
		}
		p.cwdFile = f
		p.cwd, p.worktree = path, path
		if dir != top {
			tf, tpath, err := g.workspace.openCommandDir(top)
			if err != nil {
				p.Close()
				return nil, wrapSanitizedGitErr(err, g.workspace.resolvedRoot, view.dir, g.workspace.cfg.WorkspaceRoot, path)
			}
			p.topFile = tf
			p.worktree = tpath
		}
	}
	return p, nil
}

func (p *preparedGitView) RunGit(ctx context.Context, _ string, args []string) (string, string, error) {
	if err := validateReadOnlyGitArgs(args); err != nil {
		return "", "", err
	}
	if i := slices.Index(args, "--"); i >= 0 {
		for _, pattern := range args[i+1:] {
			if filepath.IsAbs(pattern) || !isWithinRoot(p.top, filepath.Join(p.dir, filepath.FromSlash(pattern))) {
				return "", "", fmt.Errorf("%w: git path is not contained in the repository", ErrSandboxEscape)
			}
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, p.g.timeout)
	defer cancel()
	safeArgs := []string{"--no-optional-locks", "--no-pager", "--literal-pathspecs",
		"-c", "core.fsmonitor=false", "-c", "core.pager=cat", "-c", "diff.external=",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.ext.allow=never",
		"-c", "core.sshCommand=false", "-c", "credential.helper=", "-c", "maintenance.auto=false",
		"-c", "log.showSignature=false", "-c", "core.attributesFile=" + os.DevNull}
	extraEnv := []string{"GIT_ALLOW_PROTOCOL=", "GIT_ATTR_NOSYSTEM=1"}
	fullArgs := append(safeArgs, "--git-dir="+filepath.Join(p.view.dir, ".git"), "--work-tree="+p.worktree)
	fullArgs = append(fullArgs, args[0])
	switch args[0] {
	case "diff", "show", "log":
		fullArgs = append(fullArgs, "--no-ext-diff", "--no-textconv", "--ignore-submodules=all")
	case "status":
		fullArgs = append(fullArgs, "--ignore-submodules=all")
	}
	fullArgs = append(fullArgs, args[1:]...)
	maxOut := p.g.maxOutputBytes
	if maxOut > 0 {
		maxOut++
	}
	stdout, stderr, err := runBoundedCommand(runCtx, p.cwd, "git", fullArgs, extraEnv, maxOut)
	stderr = sanitizeGitStderr(stderr, p.g.workspace.resolvedRoot, p.view.dir, p.g.workspace.cfg.WorkspaceRoot, p.cwd, p.worktree)
	if err != nil {
		err = wrapSanitizedGitErr(err, p.g.workspace.resolvedRoot, p.view.dir, p.g.workspace.cfg.WorkspaceRoot, p.cwd, p.worktree)
	}
	if args[0] == "worktree" && err == nil {
		stdout = p.view.restoreWorktreePaths(stdout)
	}
	return stdout, stderr, err
}

func (g *execGitRunner) RunGit(ctx context.Context, dir string, args []string) (string, string, error) {
	if err := validateReadOnlyGitArgs(args); err != nil {
		return "", "", err
	}
	// Validate pathspec containment before building the read-only view so
	// rejected paths fail fast without copying metadata.
	if i := slices.Index(args, "--"); i >= 0 {
		root, rel, err := g.workspace.openWorkspacePath(dir)
		if err != nil {
			return "", "", err
		}
		repo, err := findGitRepository(root, rel)
		if err != nil {
			return "", "", err
		}
		top := filepath.Join(g.workspace.resolvedRoot, repo.top)
		for _, pattern := range args[i+1:] {
			if filepath.IsAbs(pattern) || !isWithinRoot(top, filepath.Join(dir, filepath.FromSlash(pattern))) {
				return "", "", fmt.Errorf("%w: git path is not contained in the repository", ErrSandboxEscape)
			}
		}
	}
	p, err := g.prepareView(ctx, dir, args[0] == "worktree")
	if err != nil {
		return "", "", err
	}
	defer p.Close()
	return p.RunGit(ctx, dir, args)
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
	case "cat-file":
		if len(args) != 3 || args[1] != "-t" || strings.HasPrefix(args[2], "-") {
			return fmt.Errorf("libcm/libops: git cat-file only allows %q with a single non-flag object spec", "-t")
		}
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
	res, err := r.gitStatusDir(v, context.Background(), dir)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(r.sanitizeHostPaths(err.Error()))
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

func (r *Runtime) gitStatusDir(v *vm.VM, ctx context.Context, dir string) (host.OrderedObject, error) {
	runner, resolved, err := r.resolveGitRepoDir(dir)
	if err != nil {
		return nil, err
	}
	return r.gitStatusWithRunner(v, ctx, runner, resolved)
}

func (r *Runtime) gitStatusWithRunner(v *vm.VM, ctx context.Context, runner GitRunner, resolved string) (host.OrderedObject, error) {
	stdout, stderr, err := r.runGitMetered(v, ctx, runner, resolved, []string{"status", "--porcelain=v1", "-b"})
	if err != nil {
		if isFuelError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("git status failed: %s", r.gitErrMsg(stderr, err))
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
		if isBlockedGitStatusPath(path) {
			continue
		}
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

	stdout, stderr, err := r.runGitMetered(v, context.Background(), runner, resolved, gitArgs)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git diff --stat failed: %s", r.gitErrMsg(stderr, err)))
	}

	res, err := buildGitDiffStatResult(v, r.relSlash(resolved), stdout)
	if err != nil {
		return value.Undefined(), err
	}
	return r.toValue(v, res)
}

func buildGitDiffStatResult(v *vm.VM, relDir, stdout string) (host.OrderedObject, error) {
	emptyResult := func() host.OrderedObject {
		return host.OrderedObject{
			{Key: "dir", Value: relDir},
			{Key: "empty", Value: true},
			{Key: "summary", Value: ""},
			{Key: "lines", Value: []any{}},
		}
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return emptyResult(), nil
	}
	rawLines, err := meteredSplitLines(v, trimmed)
	if err != nil {
		return nil, err
	}
	filteredLines, summary := filterGitDiffStatLines(rawLines)
	if len(filteredLines) == 0 {
		return emptyResult(), nil
	}
	linesAny := make([]any, len(filteredLines))
	for i, l := range filteredLines {
		linesAny[i] = l
	}
	return host.OrderedObject{
		{Key: "dir", Value: relDir},
		{Key: "empty", Value: false},
		{Key: "summary", Value: strings.TrimSpace(summary)},
		{Key: "lines", Value: linesAny},
	}, nil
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

	res, err := r.gitLogDirWithOpts(v, context.Background(), dir, limit, since, file)
	if err != nil {
		if isFuelError(err) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowError(r.sanitizeHostPaths(err.Error()))
	}
	return r.toValue(v, res)
}

func (r *Runtime) gitLogDir(v *vm.VM, ctx context.Context, dir string, limit int) (host.OrderedObject, error) {
	return r.gitLogDirWithOpts(v, ctx, dir, limit, "", "")
}

func (r *Runtime) gitLogDirWithOpts(v *vm.VM, ctx context.Context, dir string, limit int, since, file string) (host.OrderedObject, error) {
	runner, resolved, err := r.resolveGitRepoDir(dir)
	if err != nil {
		return nil, err
	}
	return r.gitLogWithRunner(v, ctx, runner, dir, resolved, limit, since, file)
}

func (r *Runtime) gitLogWithRunner(v *vm.VM, ctx context.Context, runner GitRunner, dir, resolved string, limit int, since, file string) (host.OrderedObject, error) {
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
	stdout, stderr, err := r.runGitMetered(v, ctx, runner, resolved, gitArgs)
	if err != nil {
		if isFuelError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("git log failed: %s", r.gitErrMsg(stderr, err))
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
	dirElems, logCount, err := r.parseMultiStatusArgs(v, args)
	if err != nil {
		return value.Undefined(), err
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CommandTimeout)
	defer cancel()
	results := make([]any, 0, len(dirElems))
	for _, el := range dirElems {
		item, err := r.gitMultiStatusItem(v, ctx, el, logCount)
		if err != nil {
			return value.Undefined(), err
		}
		results = append(results, item)
	}
	return r.toValue(v, results)
}

func (r *Runtime) parseMultiStatusArgs(v *vm.VM, args []value.Value) ([]value.Value, int, error) {
	if len(args) < 1 {
		return nil, 0, v.ThrowTypeError("lib.git.multiStatus(dirs, opts?) requires an array of directories")
	}
	dirElems, _, isArr, err := jsArrayElemsCapped(v, args[0], r.cfg.MaxFiles)
	if err != nil {
		if isFuelError(err) {
			return nil, 0, err
		}
		return nil, 0, v.ThrowError(err.Error())
	}
	if !isArr {
		return nil, 0, v.ThrowTypeError("lib.git.multiStatus: dirs must be an array")
	}
	logCount := 1
	if len(args) >= 2 && args[1].IsObject() {
		opts, err := r.toGo(v, args[1])
		if err != nil {
			return nil, 0, err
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
	return dirElems, logCount, nil
}

func (r *Runtime) prepareSharedGitRunner(v *vm.VM, ctx context.Context, runner GitRunner, resolvedDir string) (GitRunner, func(), error) {
	execRunner, ok := runner.(*execGitRunner)
	if !ok {
		return runner, func() {}, nil
	}
	prepCtx := ctx
	if v != nil {
		prepCtx = withFuelCharger(ctx, v.ChargeFuel)
	}
	prep, err := execRunner.prepareView(prepCtx, resolvedDir, false)
	if err != nil {
		if !isFuelError(err) && v != nil {
			if ferr := v.ChargeFuel(subprocessFuelCost); ferr != nil {
				return nil, func() {}, ferr
			}
		}
		return nil, func() {}, err
	}
	return prep, prep.Close, nil
}

func (r *Runtime) gitMultiStatusItem(v *vm.VM, ctx context.Context, el value.Value, logCount int) (host.OrderedObject, error) {
	dirStr := v.ToString(el)
	if err := v.ChargeFuel(1); err != nil {
		return nil, err
	}
	// Sandbox escapes MUST fail closed immediately rather than being swallowed into per-item error.
	resolvedDir, err := r.resolvePath(dirStr)
	if err != nil {
		return nil, v.ThrowError(r.sanitizeHostPaths(err.Error()))
	}
	if ctx.Err() != nil {
		return nil, v.ThrowError(ctx.Err().Error())
	}
	runner, err := r.requireGit()
	if err != nil {
		return nil, v.ThrowError(r.sanitizeHostPaths(err.Error()))
	}
	if info, serr := r.workspaceStat(resolvedDir); serr == nil && !info.IsDir() {
		return host.OrderedObject{
			{Key: "dir", Value: r.relSlash(resolvedDir)},
			{Key: "error", Value: r.sanitizeHostPaths(fmt.Sprintf("lib.git: %q is a file, not a directory %s", dirStr, gitDirHint))},
		}, nil
	}
	if logCount > 0 {
		shared, closeShared, perr := r.prepareSharedGitRunner(v, ctx, runner, resolvedDir)
		if perr != nil {
			if isFuelError(perr) {
				return nil, perr
			}
			return host.OrderedObject{
				{Key: "dir", Value: r.relSlash(resolvedDir)},
				{Key: "error", Value: r.sanitizeHostPaths(fmt.Sprintf("git status failed: %s", r.gitErrMsg("", perr)))},
			}, nil
		}
		defer closeShared()
		runner = shared
	}
	st, err := r.gitStatusWithRunner(v, ctx, runner, resolvedDir)
	if err != nil {
		if isFuelError(err) {
			return nil, err
		}
		return host.OrderedObject{
			{Key: "dir", Value: r.relSlash(resolvedDir)},
			{Key: "error", Value: r.sanitizeHostPaths(err.Error())},
		}, nil
	}
	if logCount <= 0 {
		return st, nil
	}
	lg, lerr := r.gitLogWithRunner(v, ctx, runner, dirStr, resolvedDir, logCount, "", "")
	if lerr != nil {
		if isFuelError(lerr) {
			return nil, lerr
		}
		return st, nil
	}
	for _, kv := range lg {
		if kv.Key == "commits" {
			st = append(st,
				host.KV{Key: "recentCommits", Value: kv.Value},
				host.KV{Key: "recent", Value: kv.Value},
			)
			break
		}
	}
	return st, nil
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
	dir, optsVal := parseGitDiffTarget(v, args)
	runner, resolved, err := r.resolveGitDir(v, dir)
	if err != nil {
		return value.Undefined(), err
	}
	gitArgs, stat, err := r.buildGitDiffArgsFromVal(v, optsVal, resolved)
	if err != nil {
		return value.Undefined(), err
	}
	stdout, stderr, runErr := r.runGitMetered(v, context.Background(), runner, resolved, gitArgs)
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git diff failed: %s", r.gitErrMsg(stderr, runErr)))
	}
	if stat {
		stdout = filterGitDiffStatText(stdout)
	} else {
		stdout = filterGitUnifiedDiff(stdout)
	}
	out := r.clampOutput(stdout)
	return r.toValue(v, host.OrderedObject{
		{Key: "empty", Value: strings.TrimSpace(out) == ""},
		{Key: "diff", Value: out},
		{Key: "truncated", Value: len(out) < len(stdout)},
	})
}

func parseGitDiffTarget(v *vm.VM, args []value.Value) (string, value.Value) {
	dir := "."
	var optsVal value.Value
	if len(args) >= 1 && args[0].IsObject() {
		optsVal = args[0]
		if dv, ok := v.ObjectGet(optsVal, "dir"); ok && dv.IsString() {
			if s := v.Arena().ReadString(dv.RefOffset()); s != "" {
				dir = s
			}
		}
		return dir, optsVal
	}
	if len(args) >= 1 && args[0].IsString() {
		dir = v.Arena().ReadString(args[0].RefOffset())
	}
	if len(args) >= 2 && args[1].IsObject() {
		optsVal = args[1]
	}
	return dir, optsVal
}

func (r *Runtime) buildGitDiffArgsFromVal(v *vm.VM, optsVal value.Value, dir string) ([]string, bool, error) {
	gitArgs := []string{"diff", "--no-ext-diff", "--no-textconv"}
	if !optsVal.IsObject() {
		return gitArgs, false, nil
	}
	if err := v.ChargeFuel(1); err != nil {
		return nil, false, err
	}
	staged := false
	if bv, ok := v.ObjectGet(optsVal, "staged"); ok && bv.IsBool() && bv.AsBool() {
		staged = true
	} else if bv, ok := v.ObjectGet(optsVal, "cached"); ok && bv.IsBool() && bv.AsBool() {
		staged = true
	}
	if staged {
		gitArgs = append(gitArgs, "--cached")
	}
	stat := false
	if bv, ok := v.ObjectGet(optsVal, "stat"); ok && bv.IsBool() && bv.AsBool() {
		stat = true
		gitArgs = append(gitArgs, "--stat")
	}
	ref := ""
	for _, k := range []string{"ref", "base", "rev"} {
		if sv, ok := v.ObjectGet(optsVal, k); ok && sv.IsString() {
			if s := v.Arena().ReadString(sv.RefOffset()); s != "" {
				ref = s
				break
			}
		}
	}
	if ref != "" {
		if err := validateGitDiffRef(ref, "lib.git.diff"); err != nil {
			if errors.Is(err, ErrBlockedPath) || errors.Is(err, ErrSandboxEscape) {
				return nil, false, v.ThrowError(err.Error())
			}
			return nil, false, v.ThrowTypeError(err.Error())
		}
		gitArgs = append(gitArgs, ref)
	}
	pathspecs, err := r.collectGitDiffPathsFromVal(v, optsVal, dir)
	if err != nil {
		return nil, false, err
	}
	if len(pathspecs) > 0 {
		gitArgs = append(gitArgs, "--")
		gitArgs = append(gitArgs, pathspecs...)
	}
	return gitArgs, stat, nil
}

func (r *Runtime) collectGitDiffPathsFromVal(v *vm.VM, optsVal value.Value, dir string) ([]string, error) {
	var out []string
	spec := ""
	if sv, ok := v.ObjectGet(optsVal, "path"); ok && sv.IsString() {
		spec = v.Arena().ReadString(sv.RefOffset())
	} else if sv, ok := v.ObjectGet(optsVal, "file"); ok && sv.IsString() {
		spec = v.Arena().ReadString(sv.RefOffset())
	}
	if spec != "" {
		if err := v.ChargeFuel(1); err != nil {
			return nil, err
		}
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
	pathsVal, hasPaths := v.ObjectGet(optsVal, "paths")
	if !hasPaths || pathsVal.IsUndefined() || pathsVal.IsNull() {
		return out, nil
	}
	remain := r.cfg.MaxFiles - len(out)
	if remain <= 0 {
		return out, nil
	}
	elems, _, isArr, err := jsArrayElemsCapped(v, pathsVal, remain)
	if err != nil {
		if isFuelError(err) {
			return nil, err
		}
		return nil, v.ThrowError(err.Error())
	}
	if !isArr {
		return nil, v.ThrowTypeError("lib.git.diff: paths must be an array of strings")
	}
	for _, elem := range elems {
		if !elem.IsString() {
			return nil, v.ThrowTypeError("lib.git.diff: paths must contain strings")
		}
		if err := v.ChargeFuel(1); err != nil {
			return nil, err
		}
		p := v.Arena().ReadString(elem.RefOffset())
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

	if !isGitBlobSpec(rev) && !strings.Contains(rev, "..") {
		shared, closeShared, perr := r.prepareSharedGitRunner(v, context.Background(), runner, resolved)
		if perr != nil {
			if isFuelError(perr) {
				return value.Undefined(), perr
			}
			return value.Undefined(), v.ThrowError(fmt.Sprintf("git show failed: %s", r.gitErrMsg("", perr)))
		}
		defer closeShared()
		runner = shared
		if err := r.validateGitShowObjectType(v, runner, resolved, rev); err != nil {
			if isFuelError(err) {
				return value.Undefined(), err
			}
			return value.Undefined(), v.ThrowError(err.Error())
		}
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

	stdout, stderr, runErr := r.runGitMetered(v, context.Background(), runner, resolved, gitArgs)
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git show failed: %s", r.gitErrMsg(stderr, runErr)))
	}
	stdout = filterGitShowOutput(stdout, rev, stat)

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

func (r *Runtime) validateGitShowObjectType(v *vm.VM, runner GitRunner, dir, rev string) error {
	stdout, stderr, err := r.runGitMetered(v, context.Background(), runner, dir, []string{"cat-file", "-t", rev})
	if err != nil {
		if isFuelError(err) {
			return err
		}
		return fmt.Errorf("git show failed: %s", r.gitErrMsg(stderr, err))
	}
	objType := strings.TrimSpace(stdout)
	if objType == "tag" {
		stdout, stderr, err = r.runGitMetered(v, context.Background(), runner, dir, []string{"cat-file", "-t", rev + "^{}"})
		if err != nil {
			if isFuelError(err) {
				return err
			}
			return fmt.Errorf("git show failed: %s", r.gitErrMsg(stderr, err))
		}
		objType = strings.TrimSpace(stdout)
	}
	if objType != "commit" {
		return fmt.Errorf("%w: git show object %q has type %q (only commits are allowed)", ErrBlockedPath, rev, objType)
	}
	return nil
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

func findGitBlobColon(rev string) int {
	braceDepth := 0
	for i := 0; i < len(rev); i++ {
		switch rev[i] {
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case ':':
			if braceDepth == 0 {
				return i
			}
		}
	}
	return -1
}

func isGitBlobSpec(rev string) bool {
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsRune(rev, 0) {
		return false
	}
	if strings.Contains(rev, "..") || strings.Contains(rev, ":/") || strings.Contains(strings.ToLower(rev), "^{tree}") {
		return false
	}
	idx := findGitBlobColon(rev)
	if idx < 0 {
		return false
	}
	specPath := rev[idx+1:]
	if idx == 0 && len(specPath) >= 2 && specPath[0] >= '0' && specPath[0] <= '3' && specPath[1] == ':' {
		specPath = specPath[2:]
	}
	cleanSpec := strings.TrimSpace(specPath)
	if cleanSpec == "" || cleanSpec == "." || cleanSpec == "./" ||
		strings.HasPrefix(cleanSpec, "/") || strings.HasSuffix(cleanSpec, "/") {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(specPath), "/") {
		if seg == ".." {
			return false
		}
	}
	return !isBlockedSecretRelPath(specPath)
}

func validateGitShowRev(rev string) error {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return errors.New("lib.git.show: rev must not be empty")
	}
	if strings.HasPrefix(rev, "-") || strings.ContainsRune(rev, 0) {
		return errors.New("lib.git.show: rev must not start with '-' or contain NUL")
	}
	if strings.Contains(strings.ToLower(rev), "^{tree}") {
		return fmt.Errorf("%w: tree spec %q is not allowed", ErrBlockedPath, rev)
	}
	if strings.Contains(rev, ":/") {
		return fmt.Errorf("%w: revision search syntax %q is not allowed", ErrBlockedPath, rev)
	}
	if strings.ContainsRune(rev, ':') && strings.Contains(rev, "..") {
		return fmt.Errorf("%w: revision range with ':' %q is not allowed", ErrBlockedPath, rev)
	}
	if idx := findGitBlobColon(rev); idx >= 0 {
		specPath := rev[idx+1:]
		if idx == 0 && len(specPath) >= 2 && specPath[0] >= '0' && specPath[0] <= '3' && specPath[1] == ':' {
			specPath = specPath[2:]
		}
		cleanSpec := strings.TrimSpace(specPath)
		if cleanSpec == "" || cleanSpec == "." || cleanSpec == "./" ||
			strings.HasPrefix(cleanSpec, "/") || strings.HasSuffix(cleanSpec, "/") {
			return fmt.Errorf("%w: tree spec %q is not allowed", ErrBlockedPath, rev)
		}
		for _, seg := range strings.Split(filepath.ToSlash(specPath), "/") {
			if seg == ".." {
				return fmt.Errorf("%w: %q", ErrSandboxEscape, rev)
			}
		}
		if isBlockedSecretRelPath(specPath) {
			return fmt.Errorf("%w: %q", ErrBlockedPath, specPath)
		}
	}
	return nil
}

// splitGitRenamePaths splits a git porcelain/stat rename expression (`src <sep> dst`)
// while respecting C-quoted tokens (double quotes with backslash escapes) and
// preserving literal leading/trailing whitespace in unquoted filenames.
func splitGitRenamePaths(raw, sep string) (string, string, bool) {
	if raw == "" {
		return "", "", false
	}
	if raw[0] == '"' {
		tok, tail := parseQuotedToken(raw)
		if strings.HasPrefix(tail, sep) {
			return unquoteGitPath(tok), unquoteGitPath(tail[len(sep):]), true
		}
		return unquoteGitPath(raw), "", false
	}
	inQuote := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if raw[i] == '\\' {
				escaped = true
				continue
			}
			if raw[i] == '"' {
				inQuote = false
			}
			continue
		}
		if raw[i] == '"' {
			inQuote = true
			continue
		}
		if strings.HasPrefix(raw[i:], sep) {
			return unquoteGitPath(raw[:i]), unquoteGitPath(raw[i+len(sep):]), true
		}
	}
	return unquoteGitPath(raw), "", false
}

func isBlockedGitStatusPath(rawPath string) bool {
	s := strings.TrimSpace(rawPath)
	if s == "" {
		return false
	}
	if src, dst, isRename := splitGitRenamePaths(s, " -> "); isRename {
		if isBlockedSecretRelPath(src) || isBlockedSecretRelPath(dst) {
			return true
		}
	}
	// Defense-in-depth for unquoted filenames containing " -> ": check every
	// outside-quote separator position so neither side can hide a blocked path.
	if s[0] != '"' {
		inQuote := false
		escaped := false
		for i := 0; i < len(s); i++ {
			if inQuote {
				if escaped {
					escaped = false
					continue
				}
				if s[i] == '\\' {
					escaped = true
					continue
				}
				if s[i] == '"' {
					inQuote = false
				}
				continue
			}
			if s[i] == '"' {
				inQuote = true
				continue
			}
			if strings.HasPrefix(s[i:], " -> ") {
				l := unquoteGitPath(strings.TrimSpace(s[:i]))
				r := unquoteGitPath(strings.TrimSpace(s[i+4:]))
				if isBlockedSecretRelPath(l) || isBlockedSecretRelPath(r) {
					return true
				}
			}
		}
	}
	return isBlockedSecretRelPath(unquoteGitPath(s))
}

func splitGitStatLine(line string) (string, bool) {
	bar := strings.LastIndex(line, " |")
	if bar < 0 {
		return "", false
	}
	rhs := strings.TrimSpace(line[bar+2:])
	if !isGitStatRHS(rhs) {
		return "", false
	}
	return strings.TrimSpace(line[:bar]), true
}

func isGitStatRHS(rhs string) bool {
	if rhs == "" {
		return false
	}
	if strings.HasPrefix(rhs, "Bin ") || rhs == "Unmerged" {
		return true
	}
	return rhs[0] >= '0' && rhs[0] <= '9'
}

func isBlockedGitStatPath(rawPath string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return false
	}
	if src, dst, isRename := splitGitRenamePaths(trimmed, " => "); isRename {
		if isBlockedSecretRelPath(src) || isBlockedSecretRelPath(dst) {
			return true
		}
	}
	p := unquoteGitPath(trimmed)
	if p == "" {
		return false
	}
	// Handle braced rename syntax: prefix/{old => new}/suffix
	if openIdx := strings.IndexByte(p, '{'); openIdx >= 0 {
		if closeIdx := strings.IndexByte(p[openIdx:], '}'); closeIdx > 0 {
			closeIdx += openIdx
			inner := p[openIdx+1 : closeIdx]
			if arrow := strings.Index(inner, " => "); arrow >= 0 {
				prefix := p[:openIdx]
				suffix := p[closeIdx+1:]
				oldP := filepath.ToSlash(filepath.Clean(prefix + strings.TrimSpace(inner[:arrow]) + suffix))
				newP := filepath.ToSlash(filepath.Clean(prefix + strings.TrimSpace(inner[arrow+4:]) + suffix))
				if isBlockedSecretRelPath(oldP) || isBlockedSecretRelPath(newP) {
					return true
				}
			}
		}
	}
	for off := 0; off < len(p); {
		arrow := strings.Index(p[off:], " => ")
		if arrow < 0 {
			break
		}
		pos := off + arrow
		oldP := unquoteGitPath(strings.TrimSpace(p[:pos]))
		newP := unquoteGitPath(strings.TrimSpace(p[pos+4:]))
		if isBlockedSecretRelPath(oldP) || isBlockedSecretRelPath(newP) {
			return true
		}
		off = pos + 4
	}
	return isBlockedSecretRelPath(p)
}

func filterGitDiffStatLines(lines []string) ([]string, string) {
	if len(lines) == 0 {
		return nil, ""
	}
	kept := make([]string, 0, len(lines))
	fileCount := 0
	dropped := 0
	hasSummary := false
	summaryLine := ""
	for i, line := range lines {
		if pathPart, ok := splitGitStatLine(line); ok {
			if isBlockedGitStatPath(pathPart) {
				dropped++
				continue
			}
			fileCount++
			kept = append(kept, line)
			continue
		}
		if i == len(lines)-1 {
			hasSummary = true
			summaryLine = line
			continue
		}
		kept = append(kept, line)
	}
	if fileCount == 0 && dropped > 0 {
		return nil, ""
	}
	if hasSummary {
		if dropped > 0 {
			if fileCount == 1 {
				summaryLine = " 1 file changed"
			} else {
				summaryLine = fmt.Sprintf(" %d files changed", fileCount)
			}
		}
		kept = append(kept, summaryLine)
	}
	if len(kept) == 0 {
		return nil, ""
	}
	return kept, kept[len(kept)-1]
}

func filterGitDiffStatText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	filtered, _ := filterGitDiffStatLines(lines)
	if len(filtered) == 0 {
		return ""
	}
	return strings.Join(filtered, "\n") + "\n"
}

func stripGitABPrefix(p string) string {
	p = unquoteGitPath(strings.TrimSpace(p))
	if strings.HasPrefix(p, "a/") || strings.HasPrefix(p, "b/") {
		return p[2:]
	}
	return p
}

func parseDiffGitHeaderPaths(line string) (string, string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	if strings.HasPrefix(rest, "\"") {
		p1, tail := parseQuotedToken(rest)
		p2, _ := parseQuotedToken(strings.TrimSpace(tail))
		return stripGitABPrefix(p1), stripGitABPrefix(p2)
	}
	if strings.HasPrefix(rest, "a/") {
		// Fast exact-midpoint check for identical paths (handles spaces cleanly).
		if len(rest)%2 == 1 {
			mid := len(rest) / 2
			if rest[mid] == ' ' && mid+3 <= len(rest) && rest[mid+1:mid+3] == "b/" && rest[2:mid] == rest[mid+3:] {
				p := rest[2:mid]
				return p, p
			}
		}
		if idx := strings.Index(rest, " b/"); idx >= 0 {
			return stripGitABPrefix(rest[:idx]), stripGitABPrefix(rest[idx+1:])
		}
	}
	fields := strings.Fields(rest)
	if len(fields) >= 2 {
		return stripGitABPrefix(fields[0]), stripGitABPrefix(fields[len(fields)-1])
	}
	return "", ""
}

func parseQuotedToken(s string) (string, string) {
	if !strings.HasPrefix(s, "\"") {
		if idx := strings.IndexByte(s, ' '); idx >= 0 {
			return s[:idx], s[idx+1:]
		}
		return s, ""
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return s[:i+1], s[i+1:]
		}
	}
	return s, ""
}

func isDiffSectionHeader(line string) bool {
	return strings.HasPrefix(line, "diff --git ") ||
		strings.HasPrefix(line, "diff --cc ") ||
		strings.HasPrefix(line, "diff --combined ")
}

func isBlockedDiffSection(sectionLines []string) bool {
	if len(sectionLines) == 0 {
		return false
	}
	header := sectionLines[0]
	switch {
	case strings.HasPrefix(header, "diff --git "):
		p1, p2 := parseDiffGitHeaderPaths(header)
		if isBlockedSecretRelPath(p1) || isBlockedSecretRelPath(p2) {
			return true
		}
	case strings.HasPrefix(header, "diff --cc "):
		p := unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(header, "diff --cc ")))
		if isBlockedSecretRelPath(p) {
			return true
		}
	case strings.HasPrefix(header, "diff --combined "):
		p := unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(header, "diff --combined ")))
		if isBlockedSecretRelPath(p) {
			return true
		}
	}
	for _, line := range sectionLines[1:] {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		switch {
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
			if p != "/dev/null" && isBlockedSecretRelPath(stripGitABPrefix(p)) {
				return true
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p != "/dev/null" && isBlockedSecretRelPath(stripGitABPrefix(p)) {
				return true
			}
		case strings.HasPrefix(line, "rename from "):
			if isBlockedSecretRelPath(unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "rename from ")))) {
				return true
			}
		case strings.HasPrefix(line, "rename to "):
			if isBlockedSecretRelPath(unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "rename to ")))) {
				return true
			}
		case strings.HasPrefix(line, "copy from "):
			if isBlockedSecretRelPath(unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "copy from ")))) {
				return true
			}
		case strings.HasPrefix(line, "copy to "):
			if isBlockedSecretRelPath(unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(line, "copy to ")))) {
				return true
			}
		case strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ"):
			body := strings.TrimSuffix(strings.TrimPrefix(line, "Binary files "), " differ")
			if idx := strings.Index(body, " and "); idx >= 0 {
				p1 := stripGitABPrefix(body[:idx])
				p2 := stripGitABPrefix(body[idx+5:])
				if (p1 != "/dev/null" && isBlockedSecretRelPath(p1)) || (p2 != "/dev/null" && isBlockedSecretRelPath(p2)) {
					return true
				}
			}
		}
	}
	return false
}

func filterGitUnifiedDiff(diffText string) string {
	if diffText == "" {
		return ""
	}
	hasTrailingNewline := strings.HasSuffix(diffText, "\n")
	raw := strings.TrimSuffix(diffText, "\n")
	lines := strings.Split(raw, "\n")

	var out []string
	var curSection []string
	inSection := false

	flushSection := func() {
		if !inSection {
			return
		}
		if !isBlockedDiffSection(curSection) {
			out = append(out, curSection...)
		}
		curSection = nil
		inSection = false
	}

	for _, line := range lines {
		if isDiffSectionHeader(line) {
			flushSection()
			inSection = true
			curSection = []string{line}
			continue
		}
		if inSection {
			curSection = append(curSection, line)
		} else {
			out = append(out, line)
		}
	}
	flushSection()
	if len(out) == 0 {
		return ""
	}
	res := strings.Join(out, "\n")
	if hasTrailingNewline {
		res += "\n"
	}
	return res
}

func filterGitShowOutput(stdout, rev string, stat bool) string {
	if stdout == "" {
		return ""
	}
	// Defense-in-depth for git tree listings (e.g. git show <rev>:subdir).
	if strings.HasPrefix(stdout, "tree ") {
		lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
		out := make([]string, 0, len(lines))
		for i, line := range lines {
			if i >= 2 && isBlockedSecretRelPath(unquoteGitPath(strings.TrimSpace(line))) {
				continue
			}
			out = append(out, line)
		}
		if len(out) == 0 {
			return ""
		}
		return strings.Join(out, "\n") + "\n"
	}
	// Only bypass unified-diff filtering for proven single-revision blob specs.
	if isGitBlobSpec(rev) {
		return stdout
	}
	filtered := filterGitUnifiedDiff(stdout)
	if !stat {
		return filtered
	}
	// When --stat is requested on git show, also filter stat lines in the prefix
	// before any diff sections.
	hasTrailingNewline := strings.HasSuffix(filtered, "\n")
	lines := strings.Split(strings.TrimSuffix(filtered, "\n"), "\n")
	out := make([]string, 0, len(lines))
	inDiff := false
	for _, line := range lines {
		if isDiffSectionHeader(line) {
			inDiff = true
		}
		if !inDiff {
			if pathPart, ok := splitGitStatLine(line); ok {
				if isBlockedGitStatPath(pathPart) {
					continue
				}
			}
		}
		out = append(out, line)
	}
	res := strings.Join(out, "\n")
	if hasTrailingNewline && res != "" {
		res += "\n"
	}
	return res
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

func optAnyBool(opts map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := optBool(opts, k); ok && b {
			return true
		}
	}
	return false
}

func validateGitDiffRef(ref, fnName string) error {
	if ref == "" {
		return nil
	}
	if strings.HasPrefix(ref, "-") || strings.ContainsRune(ref, 0) {
		return fmt.Errorf("%s: ref/base must not start with '-' or contain NUL", fnName)
	}
	if strings.ContainsRune(ref, ':') || strings.Contains(strings.ToLower(ref), "^{tree}") {
		return fmt.Errorf("%w: %s: tree/path ref %q is not allowed", ErrBlockedPath, fnName, ref)
	}
	return nil
}

func validateGitRefOpt(v *vm.VM, opts map[string]any, fnName string) (string, error) {
	ref, _ := optString(opts, "ref")
	if ref == "" {
		ref, _ = optString(opts, "base")
	}
	if ref == "" {
		ref, _ = optString(opts, "rev")
	}
	if err := validateGitDiffRef(ref, fnName); err != nil {
		if errors.Is(err, ErrBlockedPath) || errors.Is(err, ErrSandboxEscape) {
			return "", v.ThrowError(err.Error())
		}
		return "", v.ThrowTypeError(err.Error())
	}
	return ref, nil
}

type sanitizedGitError struct {
	msg   string
	cause error
}

func (e *sanitizedGitError) Error() string { return e.msg }
func (e *sanitizedGitError) Unwrap() error { return e.cause }

func wrapSanitizedGitErr(err error, rootDir, viewDir string, extraDirs ...string) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	sanitized := sanitizeGitStderr(raw, rootDir, viewDir, extraDirs...)
	if sanitized == raw {
		return err
	}
	return &sanitizedGitError{msg: sanitized, cause: err}
}

// sanitizeGitStderr scrubs host-absolute workspace, symlink-alias, and private
// git-view directory paths from git stderr or error text.
func sanitizeGitStderr(stderr, rootDir, viewDir string, extraDirs ...string) string {
	if stderr == "" {
		return ""
	}
	seen := make(map[string]struct{}, 8)
	var targets []string
	addTarget := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		for _, candidate := range []string{clean, filepath.ToSlash(clean)} {
			if candidate == "" || candidate == "." || candidate == "/" || candidate == `\` || len(candidate) <= 1 {
				continue
			}
			if _, ok := seen[candidate]; !ok {
				seen[candidate] = struct{}{}
				targets = append(targets, candidate)
			}
		}
	}
	collectDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		addTarget(d)
		if abs, err := filepath.Abs(d); err == nil {
			addTarget(abs)
		}
		if real, err := filepath.EvalSymlinks(d); err == nil {
			addTarget(real)
		}
	}
	collectDir(viewDir)
	collectDir(rootDir)
	for _, d := range extraDirs {
		collectDir(d)
	}
	if len(targets) == 0 {
		return stderr
	}
	sort.Slice(targets, func(i, j int) bool {
		if len(targets[i]) != len(targets[j]) {
			return len(targets[i]) > len(targets[j])
		}
		return targets[i] < targets[j]
	})
	out := stderr
	for _, t := range targets {
		out = replaceHostPathToken(out, t, "<workspace>")
	}
	return out
}

func replaceHostPathToken(s, target, repl string) string {
	if target == "" || !strings.Contains(s, target) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], target)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		start := i + idx
		end := start + len(target)
		beforeOK := start == 0 || isPathBeforeBoundary(s[start-1])
		afterOK := end == len(s) || isPathAfterBoundary(s[end])
		if beforeOK && afterOK {
			b.WriteString(s[i:start])
			b.WriteString(repl)
			i = end
		} else {
			b.WriteString(s[i : start+1])
			i = start + 1
		}
	}
	return b.String()
}

func isPathBeforeBoundary(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\'', '"', '`', '=', ':', '(', '[', '<', ',', ';':
		return true
	default:
		return false
	}
}

func isPathAfterBoundary(c byte) bool {
	switch c {
	case '/', '\\', ' ', '\t', '\n', '\r', '\'', '"', '`', ':', ',', ';', ')', ']', '>':
		return true
	default:
		return false
	}
}

func (r *Runtime) sanitizeHostPaths(s string) string {
	if r == nil || s == "" {
		return s
	}
	return sanitizeGitStderr(s, r.resolvedRoot, "", r.cfg.WorkspaceRoot)
}

func (r *Runtime) gitErrMsg(stderr string, err error) string {
	return r.sanitizeHostPaths(gitErrMsg(stderr, err))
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
	stdout, stderr, runErr := r.runGitMetered(v, context.Background(), runner, resolved, []string{"worktree", "list", "--porcelain"})
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git worktree list failed: %s", r.gitErrMsg(stderr, runErr)))
	}
	entries := r.parseWorktreePorcelain(stdout)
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

func (r *Runtime) parseWorktreePorcelain(out string) []any {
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
			cur.path = r.sanitizeWorktreePath(strings.TrimPrefix(line, "worktree "))
			continue
		}
		applyWorktreeLine(&cur, line)
	}
	flush()
	return entries
}

func (r *Runtime) sanitizeWorktreePath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || p == "<outside-workspace>" {
		return p
	}
	osPath := filepath.FromSlash(p)
	if filepath.IsAbs(osPath) {
		clean := filepath.Clean(osPath)
		if r != nil && r.resolvedRoot != "" {
			if isWithinRoot(r.resolvedRoot, clean) {
				return r.relSlash(clean)
			}
			if r.cfg.WorkspaceRoot != "" {
				if absRoot, err := filepath.Abs(r.cfg.WorkspaceRoot); err == nil {
					absClean := filepath.Clean(absRoot)
					if isWithinRoot(absClean, clean) {
						if rel, rerr := filepath.Rel(absClean, clean); rerr == nil && filepath.IsLocal(rel) {
							return filepath.ToSlash(rel)
						}
					}
				}
			}
		}
		return "<outside-workspace>"
	}
	clean := filepath.ToSlash(filepath.Clean(osPath))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "<outside-workspace>"
	}
	return clean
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
	stdout, stderr, runErr := r.runGitMetered(v, context.Background(), runner, resolved, gitArgs)
	if runErr != nil {
		if isFuelError(runErr) {
			return value.Undefined(), runErr
		}
		return value.Undefined(), v.ThrowError(fmt.Sprintf("git %s failed: %s", gitArgs[0], r.gitErrMsg(stderr, runErr)))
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
		for _, raw := range parts[1:] {
			if isBlockedSecretRelPath(unquoteGitPath(raw)) {
				return changedFileItem{}, false
			}
		}
		path := unquoteGitPath(parts[len(parts)-1])
		return changedFileItem{status: status, path: path}, path != ""
	}
	path := unquoteGitPath(line)
	if isBlockedSecretRelPath(path) {
		return changedFileItem{}, false
	}
	return changedFileItem{status: "M", path: path}, true
}

func parseStatusPorcelainLine(line string) (changedFileItem, bool) {
	if len(line) < 4 {
		return changedFileItem{}, false
	}
	status := strings.TrimSpace(line[:2])
	p := line[3:]
	if p == "" || isBlockedGitStatusPath(p) {
		return changedFileItem{}, false
	}
	src, dst, isRename := splitGitRenamePaths(p, " -> ")
	if isRename {
		if isBlockedSecretRelPath(src) || isBlockedSecretRelPath(dst) {
			return changedFileItem{}, false
		}
		return changedFileItem{status: status, path: dst}, dst != ""
	}
	return changedFileItem{status: status, path: src}, src != ""
}
