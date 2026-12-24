// Package libops implements the hybrid lib.* codemode standard library for libcm:
// pure-Go @leaf host ops with strict workspace sandbox confinement and explicit
// resource caps, paired with a thin JS prelude for callback composition.
package libops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

const (
	defaultMaxBytes       = 256 * 1024 // 256 KiB
	defaultMaxFiles       = 500
	defaultMaxMatches     = 200
	defaultMaxOutputBytes = 64 * 1024 // 64 KiB
	defaultMaxStagedFiles = 500
	defaultMaxStagedBytes = 32 * 1024 * 1024 // 32 MiB
	defaultCommandTimeout = 10 * time.Second
)

var (
	// ErrSandboxEscape is returned when a guest path escapes WorkspaceRoot.
	ErrSandboxEscape = errors.New("libcm/libops: path escapes workspace root")

	// ErrBlockedPath is returned when a guest path targets a protected secret/sensitive file or directory.
	ErrBlockedPath = errors.New("SecurityError: access to sensitive path is blocked")

	// ErrDisabled is returned when a gated subsystem (git, ripwire, or filesystem) is not enabled.
	ErrDisabled = errors.New("libcm/libops: capability disabled")

	// ErrLimitExceeded is returned when an operation exceeds configured resource caps.
	ErrLimitExceeded = errors.New("libcm/libops: resource limit exceeded")
)

// GitRunner executes allowlisted read-only git commands inside a workspace-confined directory.
type GitRunner interface {
	RunGit(ctx context.Context, dir string, args []string) (stdout string, stderr string, err error)
}

// RipwireRunner executes read-only ripwire CLI queries against a workspace-confined directory.
type RipwireRunner interface {
	RunRipwire(ctx context.Context, dir string, args []string) (stdout string, stderr string, err error)
}

// Config configures the sandbox root, resource caps, and optional external runners for lib.*.
type Config struct {
	// WorkspaceRoot confines all filesystem, git, and ripwire paths strictly inside this directory.
	// If empty, pure context-reduction helpers still work, while all FS/git/ripwire ops fail closed.
	WorkspaceRoot string

	// MaxBytes caps per-file reads and aggregate slice reads (default 256 KiB).
	MaxBytes int

	// MaxFiles caps directory listings, walks, and batch file counts (default 500).
	MaxFiles int

	// MaxMatches caps search match counts (default 200).
	MaxMatches int

	// MaxOutputBytes caps formatted string outputs and subprocess stdout/stderr (default 64 KiB).
	MaxOutputBytes int

	// MaxStagedFiles caps concurrently staged in-memory files (default 500).
	MaxStagedFiles int

	// MaxStagedBytes caps total in-memory bytes retained across staged files (default 32 MiB).
	MaxStagedBytes int

	// CommandTimeout caps execution time for read-only git/ripwire subprocesses (default 10s).
	CommandTimeout time.Duration

	// Limits bounds Go <-> Arena value conversions (defaults to host.DefaultConvertLimits()).
	Limits host.ConvertLimits

	// AllowGit enables the default read-only os/exec git runner when GitRunner is nil.
	AllowGit bool

	// GitRunner optionally overrides git execution (e.g., for testing or custom host policy).
	GitRunner GitRunner

	// AllowRipwire enables the default read-only os/exec ripwire runner when RipwireRunner is nil.
	AllowRipwire bool

	// RipwireRunner optionally overrides ripwire execution (e.g., for deterministic testing).
	RipwireRunner RipwireRunner

	// AllowWrite gates all disk-mutating operations (default false = fail-closed).
	// When false, batchReplace stages changes in memory only and CommitStaged /
	// batchReplace({apply:true}) return ErrDisabled without touching any file.
	AllowWrite bool
}

// DefaultConfig returns a conservative default Config with external subprocess runners disabled.
func DefaultConfig(workspaceRoot string) Config {
	return Config{
		WorkspaceRoot:  workspaceRoot,
		MaxBytes:       defaultMaxBytes,
		MaxFiles:       defaultMaxFiles,
		MaxMatches:     defaultMaxMatches,
		MaxOutputBytes: defaultMaxOutputBytes,
		MaxStagedFiles: defaultMaxStagedFiles,
		MaxStagedBytes: defaultMaxStagedBytes,
		CommandTimeout: defaultCommandTimeout,
		Limits:         host.DefaultConvertLimits(),
	}
}

// Runtime holds the normalized configuration and resolved sandbox root bound to a VM.
type Runtime struct {
	cfg           Config
	resolvedRoot  string
	root          *os.Root
	rootInfo      os.FileInfo
	rootFD        int
	rootFDMu      sync.RWMutex
	gitRunner     GitRunner
	ripwireRunner RipwireRunner

	// Stage state for in-memory staged writes (guarded by stageMu).
	stageMu     sync.Mutex
	staged      map[string]*stagedEntry
	stagedBytes int
	stageRename func(oldPath, newPath string) error
}

// Config returns a copy of the normalized Config.
func (r *Runtime) Config() Config { return r.cfg }

// WorkspaceRoot returns the canonicalized workspace root path (or "" if none was configured).
func (r *Runtime) WorkspaceRoot() string { return r.resolvedRoot }

// Close releases the pinned workspace directory. It is safe to call more than
// once, on a nil Runtime, or concurrently with workspace operations.
func (r *Runtime) Close() error {
	if r == nil || r.root == nil {
		return nil
	}
	r.rootFDMu.Lock()
	r.closeWorkspaceRootFD()
	r.rootFDMu.Unlock()
	return r.root.Close()
}

func newRuntime(cfg Config) (*Runtime, error) {
	norm := normalizeConfig(cfg)
	rt := &Runtime{cfg: norm, rootFD: -1}

	if norm.WorkspaceRoot != "" {
		abs, err := filepath.Abs(norm.WorkspaceRoot)
		if err != nil {
			return nil, fmt.Errorf("libcm/libops: resolve WorkspaceRoot: %w", err)
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("libcm/libops: eval symlinks on WorkspaceRoot: %w", err)
		}
		rt.resolvedRoot = filepath.Clean(real)
		root, err := os.OpenRoot(rt.resolvedRoot)
		if err != nil {
			return nil, fmt.Errorf("libcm/libops: open WorkspaceRoot: %w", err)
		}
		rt.rootInfo, err = root.Stat(".")
		if err != nil {
			root.Close()
			return nil, fmt.Errorf("libcm/libops: stat WorkspaceRoot: %w", err)
		}
		rt.root = root
		if fd, ferr := openWorkspaceRootFD(rt.resolvedRoot, rt.rootInfo); ferr == nil {
			rt.rootFD = fd
		}
	}

	if norm.GitRunner != nil {
		rt.gitRunner = norm.GitRunner
	} else if norm.AllowGit {
		rt.gitRunner = &execGitRunner{
			timeout:        norm.CommandTimeout,
			maxOutputBytes: norm.MaxOutputBytes,
			workspace:      rt,
		}
	}

	if norm.RipwireRunner != nil {
		rt.ripwireRunner = norm.RipwireRunner
	} else if norm.AllowRipwire {
		rt.ripwireRunner = &execRipwireRunner{
			workspace:      rt,
			timeout:        norm.CommandTimeout,
			maxOutputBytes: norm.MaxOutputBytes,
		}
	}

	rt.initStaged()
	return rt, nil
}

// Bind installs the global `lib` object (pure context-reduction helpers, sandbox-confined
// FS/Docs/Search helpers, read-only `lib.git.*`, XML-legend-stripped `lib.rw.*`, and the
// thin JS composition prelude) onto v.
// The caller must close the returned Runtime when done using the binding.
func Bind(v *vm.VM, cfg Config) (_ *Runtime, err error) {
	rt, err := newRuntime(cfg)
	if err != nil {
		return nil, err
	}

	defer func() {
		if err != nil {
			rt.Close()
		}
	}()

	libObj, err := v.NewObjectWithCap(48)
	if err != nil {
		return nil, err
	}
	poLib := v.PushPinOff(libObj.RefOffset())

	if err := rt.bindPureHelpers(v, value.ObjectRef(v.GetPinOff(poLib))); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	if err := rt.bindFSDocsHelpers(v, value.ObjectRef(v.GetPinOff(poLib))); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	if err := rt.bindSearchHelpers(v, value.ObjectRef(v.GetPinOff(poLib))); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	if err := rt.bindGitHelpers(v, value.ObjectRef(v.GetPinOff(poLib))); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	if err := rt.bindRipwireHelpers(v, value.ObjectRef(v.GetPinOff(poLib))); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}

	libVal := value.ObjectRef(v.PopPinOff(poLib))
	if err := v.SetGlobal("lib", libVal); err != nil {
		return nil, err
	}

	// Execute pre-compiled thin JS prelude to attach callback-driven composition helpers
	// (batch, sequence, parallel, and callback-capable groupBy/dedupe wrappers).
	preludeUnit, err := getCompiledPrelude()
	if err != nil {
		return nil, fmt.Errorf("libcm/libops: compile JS prelude: %w", err)
	}
	if err := v.StartCompiled(preludeUnit); err != nil {
		return nil, fmt.Errorf("libcm/libops: start JS prelude: %w", err)
	}
	status, _, err := v.Step()
	if err != nil {
		return nil, fmt.Errorf("libcm/libops: install JS prelude: %w", err)
	}
	if status == vm.StatusIdle {
		return nil, fmt.Errorf("libcm/libops: install JS prelude: %w", libcm.ErrDeadlock)
	}

	return rt, nil
}

var (
	preludeOnce sync.Once
	preludeUnit *compiler.CompiledUnit
	preludeErr  error
)

func getCompiledPrelude() (*compiler.CompiledUnit, error) {
	preludeOnce.Do(func() {
		preludeUnit, preludeErr = compiler.Compile(jsPrelude, compiler.CompileOptions{Mode: compiler.ModeScript})
	})
	return preludeUnit, preludeErr
}

func normalizeConfig(cfg Config) Config {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = defaultMaxBytes
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = defaultMaxFiles
	}
	if cfg.MaxMatches <= 0 {
		cfg.MaxMatches = defaultMaxMatches
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = defaultMaxOutputBytes
	}
	if cfg.MaxStagedFiles <= 0 {
		cfg.MaxStagedFiles = defaultMaxStagedFiles
	}
	if cfg.MaxStagedBytes <= 0 {
		cfg.MaxStagedBytes = defaultMaxStagedBytes
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = defaultCommandTimeout
	}
	if cfg.Limits == (host.ConvertLimits{}) {
		cfg.Limits = host.DefaultConvertLimits()
	}
	return cfg
}

func setHostMethod(v *vm.VM, obj value.Value, name string, fn vm.HostFunc) error {
	po := v.PushPinOff(obj.RefOffset())
	err := v.SetHostMethod(po, name, fn)
	v.PopPinOff(po)
	return err
}

func (r *Runtime) toValue(v *vm.VM, goVal any) (value.Value, error) {
	val, err := host.GoToValue(v, goVal, r.cfg.Limits)
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfMemory) || errors.Is(err, libcm.ErrOutOfFuel) {
			return value.Undefined(), err
		}
		return value.Undefined(), v.ThrowRangeError(err.Error())
	}
	return val, nil
}

func (r *Runtime) toGo(v *vm.VM, val value.Value) (any, error) {
	gv, err := host.ValueToGo(v, val, r.cfg.Limits)
	if err != nil {
		return nil, v.ThrowTypeError(err.Error())
	}
	if err := v.ChargeFuel(estimateGoValueFuel(gv)); err != nil {
		return nil, err
	}
	return gv, nil
}

func estimateGoValueFuel(gv any) uint64 {
	switch x := gv.(type) {
	case nil, bool, int, float64:
		return 1
	case string:
		return 1 + uint64(len(x))/32
	case []any:
		cost := uint64(1)
		for _, el := range x {
			cost += estimateGoValueFuel(el)
		}
		return cost
	case map[string]any:
		cost := uint64(1)
		for k, val := range x {
			cost += 1 + uint64(len(k))/32 + estimateGoValueFuel(val)
		}
		return cost
	case host.OrderedObject:
		cost := uint64(1)
		for _, kv := range x {
			cost += 1 + uint64(len(kv.Key))/32 + estimateGoValueFuel(kv.Value)
		}
		return cost
	default:
		return 1
	}
}

func (r *Runtime) clampOutput(s string) string {
	if len(s) <= r.cfg.MaxOutputBytes {
		return s
	}
	// Truncate cleanly at a UTF-8 rune boundary.
	n := r.cfg.MaxOutputBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}
