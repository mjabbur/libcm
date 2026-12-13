package test262

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Environment variables understood by the harness.
const (
	// EnvDir points at a Test262 checkout (a directory containing `harness/`
	// and `test/`). When unset the runner is completely inactive.
	EnvDir = "LIBCM_TEST262_DIR"
	// EnvWorkers overrides the worker-pool size (default runtime.NumCPU()).
	EnvWorkers = "LIBCM_TEST262_WORKERS"
	// EnvFilter restricts execution to paths containing this prefix/substring.
	EnvFilter = "LIBCM_TEST262_FILTER"
	// EnvLimit caps the number of tests executed.
	EnvLimit = "LIBCM_TEST262_LIMIT"
	// EnvReport is an optional path for a JSON dump of the full report.
	EnvReport = "LIBCM_TEST262_REPORT"
	// EnvStrict makes Test262Baseline fail the Go test when any executed test fails.
	EnvStrict = "LIBCM_TEST262_STRICT"
)

// Case is a single discovered Test262 test file.
type Case struct {
	// Path is the slash-separated path relative to the Test262 root, e.g.
	// "test/language/expressions/addition/S11.6.1_A1.1_T1.js".
	Path string
	// AbsPath is the on-disk path used to read the file.
	AbsPath string
	// Category is the first path segment under `test/`.
	Category string
}

// Options configures a Runner.
type Options struct {
	// Root is the Test262 checkout directory (contains harness/ and test/).
	Root string
	// Filter restricts discovery to paths containing this substring.
	Filter string
	// Limit caps the number of discovered tests (0 == unlimited).
	Limit int
	// Workers is the worker-pool size (<= 0 == runtime.NumCPU()).
	Workers int
}

// OptionsFromEnv builds Options from the LIBCM_TEST262_* environment.
// ok is false when LIBCM_TEST262_DIR is unset or empty, which means the whole
// harness must stay inactive.
func OptionsFromEnv() (opts Options, ok bool) {
	root := strings.TrimSpace(os.Getenv(EnvDir))
	if root == "" {
		return Options{}, false
	}
	opts.Root = root
	opts.Filter = strings.TrimSpace(os.Getenv(EnvFilter))
	opts.Workers = runtime.NumCPU()
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvWorkers))); err == nil && n > 0 {
		opts.Workers = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvLimit))); err == nil && n > 0 {
		opts.Limit = n
	}
	return opts, true
}

// ReportPath returns the JSON report destination from the environment ("" when
// unset).
func ReportPath() string { return strings.TrimSpace(os.Getenv(EnvReport)) }

// Discover walks <root>/test and returns the candidate tests in a stable
// (lexicographic) order, after applying the path filter and the limit.
//
// Files named *_FIXTURE.js are module fixtures imported by tests, not tests
// themselves, and are excluded.
func Discover(root, filter string, limit int) ([]Case, error) {
	testDir := filepath.Join(root, "test")
	info, err := os.Stat(testDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("test262: %q is not a Test262 checkout (missing test/ directory)", root)
	}

	var cases []Case
	walkErr := filepath.WalkDir(testDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".js") || strings.HasSuffix(name, "_FIXTURE.js") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if filter != "" && !strings.Contains(rel, filter) {
			return nil
		}
		cases = append(cases, Case{Path: rel, AbsPath: path, Category: CategoryOf(rel)})
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("test262: walking %q: %w", testDir, walkErr)
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].Path < cases[j].Path })
	if limit > 0 && len(cases) > limit {
		cases = cases[:limit]
	}
	return cases, nil
}

// harnessCache memoizes Test262 harness files (assert.js, sta.js, and any
// per-test `includes`) across the worker pool.
type harnessCache struct {
	root string

	mu    sync.RWMutex
	files map[string]string
}

func newHarnessCache(root string) *harnessCache {
	return &harnessCache{root: root, files: make(map[string]string, 16)}
}

func (h *harnessCache) read(name string) (string, error) {
	h.mu.RLock()
	text, ok := h.files[name]
	h.mu.RUnlock()
	if ok {
		return text, nil
	}
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("test262: rejecting unsafe harness include %q", name)
	}
	data, err := os.ReadFile(filepath.Join(h.root, "harness", name))
	if err != nil {
		return "", fmt.Errorf("test262: missing harness include %q", name)
	}
	text = string(data)
	h.mu.Lock()
	h.files[name] = text
	h.mu.Unlock()
	return text, nil
}
