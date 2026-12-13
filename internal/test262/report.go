package test262

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// MaxReportLines bounds the human-readable baseline summary.
const MaxReportLines = 80

// FailureCluster aggregates every test that failed with the same normalized
// signature.
type FailureCluster struct {
	Signature string `json:"signature"`
	Count     int    `json:"count"`
	Sample    string `json:"sample"`
	Detail    string `json:"detail,omitempty"`
}

// CategoryStat is the per-top-level-category rollup (`language`, `built-ins`, ...).
type CategoryStat struct {
	Discovered  int `json:"discovered"`
	Executed    int `json:"executed"`
	Passed      int `json:"passed"`
	Failed      int `json:"failed"`
	Panicked    int `json:"panicked"`
	OutOfFuel   int `json:"out_of_fuel"`
	OutOfMemory int `json:"out_of_memory"`
	Skipped     int `json:"skipped"`
}

// PassPercent returns the category pass rate over executed tests.
func (c *CategoryStat) PassPercent() float64 {
	if c.Executed == 0 {
		return 0
	}
	return 100 * float64(c.Passed) / float64(c.Executed)
}

// Report is the aggregated baseline result of one run.
type Report struct {
	Root        string                   `json:"root"`
	Workers     int                      `json:"workers"`
	ElapsedMS   int64                    `json:"elapsed_ms"`
	Elapsed     time.Duration            `json:"-"`
	Discovered  int                      `json:"discovered"`
	Limited     bool                     `json:"limited"`
	Truncated   bool                     `json:"truncated"`
	Executed    int                      `json:"executed"`
	Skipped     int                      `json:"skipped"`
	Passed      int                      `json:"passed"`
	Failed      int                      `json:"failed"`
	Panicked    int                      `json:"panicked"`
	OutOfFuel   int                      `json:"out_of_fuel"`
	OutOfMemory int                      `json:"out_of_memory"`
	SkipReasons map[string]int           `json:"skip_reasons"`
	Categories  map[string]*CategoryStat `json:"categories"`
	Failures    []FailureCluster         `json:"failure_clusters"`

	// Results holds every individual test outcome. It is kept out of the JSON
	// dump (a full-corpus run would otherwise emit tens of megabytes) but is
	// what the tests and interactive debugging inspect.
	Results []Result `json:"-"`

	clusters map[string]*FailureCluster
}

// NewReport returns an empty report.
func NewReport(root string, workers, discovered int) *Report {
	return &Report{
		Root:        root,
		Workers:     workers,
		Discovered:  discovered,
		SkipReasons: make(map[string]int, 32),
		Categories:  make(map[string]*CategoryStat, 8),
		clusters:    make(map[string]*FailureCluster, 64),
	}
}

// Add folds a single test result into the report.
func (r *Report) Add(res Result) {
	cat := r.Categories[res.Category]
	if cat == nil {
		cat = &CategoryStat{}
		r.Categories[res.Category] = cat
	}
	cat.Discovered++
	r.Results = append(r.Results, res)

	switch res.Outcome {
	case OutcomeSkip:
		r.Skipped++
		cat.Skipped++
		r.SkipReasons[res.SkipReason]++
		return
	}
	r.Executed++
	cat.Executed++

	switch res.Outcome {
	case OutcomePass:
		r.Passed++
		cat.Passed++
	case OutcomePanic:
		r.Panicked++
		cat.Panicked++
	case OutcomeOutOfFuel:
		r.OutOfFuel++
		cat.OutOfFuel++
	case OutcomeOutOfMemory:
		r.OutOfMemory++
		cat.OutOfMemory++
	default:
		r.Failed++
		cat.Failed++
	}
	if res.Outcome == OutcomePass {
		return
	}
	sig := res.Signature
	if sig == "" {
		sig = string(res.Outcome)
	}
	cluster := r.clusters[sig]
	if cluster == nil {
		cluster = &FailureCluster{Signature: sig, Sample: res.Path, Detail: res.Detail}
		r.clusters[sig] = cluster
	}
	cluster.Count++
}

// ResultByPath returns the recorded outcome for a single test path.
func (r *Report) ResultByPath(path string) (Result, bool) {
	for _, res := range r.Results {
		if res.Path == path {
			return res, true
		}
	}
	return Result{}, false
}

// TotalFailures returns the count of every non-passing executed test.
func (r *Report) TotalFailures() int {
	return r.Failed + r.Panicked + r.OutOfFuel + r.OutOfMemory
}

// PassPercent returns the pass rate over executed tests.
func (r *Report) PassPercent() float64 {
	if r.Executed == 0 {
		return 0
	}
	return 100 * float64(r.Passed) / float64(r.Executed)
}

// DiscoveredPercent returns the pass rate over every discovered test.
func (r *Report) DiscoveredPercent() float64 {
	if r.Discovered == 0 {
		return 0
	}
	return 100 * float64(r.Passed) / float64(r.Discovered)
}

// TopFailures returns the failure clusters ordered by descending count.
func (r *Report) TopFailures() []FailureCluster {
	out := make([]FailureCluster, 0, len(r.clusters))
	for _, c := range r.clusters {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Signature < out[j].Signature
	})
	r.Failures = out
	return out
}

// SortedSkipReasons returns skip reasons ordered by descending count.
func (r *Report) SortedSkipReasons() []FailureCluster {
	out := make([]FailureCluster, 0, len(r.SkipReasons))
	for reason, count := range r.SkipReasons {
		out = append(out, FailureCluster{Signature: reason, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Signature < out[j].Signature
	})
	return out
}

// SkipPrefixes sums the skips grouped by reason category (`path`, `flag`, ...).
func (r *Report) SkipPrefixes() []FailureCluster {
	totals := make(map[string]int, 6)
	for reason, count := range r.SkipReasons {
		totals[reasonCategory(reason)] += count
	}
	out := make([]FailureCluster, 0, len(totals))
	for cat, count := range totals {
		out = append(out, FailureCluster{Signature: cat, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Signature < out[j].Signature
	})
	return out
}

// String renders the concise baseline summary (at most MaxReportLines lines).
func (r *Report) String() string {
	return strings.Join(r.Render(), "\n")
}

// Render builds the summary lines, trimming the failure-cluster table until the
// whole report fits in MaxReportLines.
func (r *Report) Render() []string {
	failures := r.TopFailures()
	reasons := r.SortedSkipReasons()
	cats := r.sortedCategories()

	const (
		maxReasons    = 12
		maxCategories = 10
	)
	shownReasons := reasons
	if len(shownReasons) > maxReasons {
		shownReasons = shownReasons[:maxReasons]
	}
	shownCats := cats
	if len(shownCats) > maxCategories {
		shownCats = shownCats[:maxCategories]
	}

	header := r.renderHeader(shownReasons, len(reasons), shownCats)

	maxSigs := len(failures)
	if maxSigs > 20 {
		maxSigs = 20
	}
	for {
		lines := append([]string{}, header...)
		lines = append(lines, r.renderCategories(shownCats)...)
		lines = append(lines, r.renderFailures(failures, maxSigs)...)
		if len(lines) <= MaxReportLines || maxSigs <= 5 {
			return lines
		}
		maxSigs -= 5
	}
}

func (r *Report) renderHeader(reasons []FailureCluster, totalReasons int, cats []string) []string {
	lines := []string{
		"=== Test262 baseline (libcm, pure-Go) ===",
		fmt.Sprintf("root: %s", r.Root),
		fmt.Sprintf("workers: %d   elapsed: %s   filter/limit: %s",
			r.Workers, r.Elapsed.Round(time.Millisecond), r.limitNote()),
		"",
		fmt.Sprintf("discovered: %d   executed: %d   skipped: %d", r.Discovered, r.Executed, r.Skipped),
		fmt.Sprintf("passed: %d (%.2f%% of executed)   failed: %d   panic: %d   out-of-fuel: %d   out-of-memory: %d",
			r.Passed, r.PassPercent(), r.Failed, r.Panicked, r.OutOfFuel, r.OutOfMemory),
		fmt.Sprintf("pass rate: %.2f%% of executed, %.2f%% of discovered   non-passing: %d",
			r.PassPercent(), r.DiscoveredPercent(), r.TotalFailures()),
		"",
	}
	if r.Skipped > 0 {
		lines = append(lines, fmt.Sprintf("skips by reason (%d distinct, %d tests):", totalReasons, r.Skipped))
		for _, reason := range reasons {
			lines = append(lines, fmt.Sprintf("  %-8s %-46s %7d", reasonCategory(reason.Signature), reasonLabel(reason.Signature), reason.Count))
		}
		if totalReasons > len(reasons) {
			lines = append(lines, fmt.Sprintf("  ... %d more reason(s) in the JSON report", totalReasons-len(reasons)))
		}
		lines = append(lines, "")
	}
	if len(cats) == 0 {
		lines = append(lines, "category breakdown: (none)")
	}
	return lines
}

func (r *Report) renderCategories(cats []string) []string {
	if len(cats) == 0 {
		return nil
	}
	lines := []string{
		"category breakdown:",
		fmt.Sprintf("  %-14s %8s %8s %8s %8s %6s %6s %6s %8s %8s",
			"category", "disc", "exec", "pass", "fail", "panic", "oof", "oom", "skip", "pass%"),
	}
	for _, name := range cats {
		c := r.Categories[name]
		lines = append(lines, fmt.Sprintf("  %-14s %8d %8d %8d %8d %6d %6d %6d %8d %7.2f%%",
			name, c.Discovered, c.Executed, c.Passed, c.Failed, c.Panicked, c.OutOfFuel, c.OutOfMemory, c.Skipped, c.PassPercent()))
	}
	return append(lines, "")
}

func (r *Report) renderFailures(failures []FailureCluster, maxSigs int) []string {
	if len(failures) == 0 {
		return []string{"top failure signatures: (none)"}
	}
	lines := []string{fmt.Sprintf("top failure signatures (%d of %d clusters):", maxSigs, len(failures))}
	for i := 0; i < maxSigs; i++ {
		f := failures[i]
		lines = append(lines, fmt.Sprintf("  %2d. %6d  %-62s  %s", i+1, f.Count, truncate(f.Signature, 62), truncate(f.Sample, 60)))
	}
	return lines
}

func (r *Report) sortedCategories() []string {
	names := make([]string, 0, len(r.Categories))
	for name := range r.Categories {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := r.Categories[names[i]], r.Categories[names[j]]
		if a.Discovered != b.Discovered {
			return a.Discovered > b.Discovered
		}
		return names[i] < names[j]
	})
	return names
}

func (r *Report) limitNote() string {
	var parts []string
	if r.Limited {
		parts = append(parts, "limited")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

// WriteJSON serializes the full report (including every skip reason and every
// failure cluster) to path.
func (r *Report) WriteJSON(path string) error {
	r.TopFailures()
	r.ElapsedMS = r.Elapsed.Milliseconds()
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("test262: marshaling report: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("test262: writing report %q: %w", path, err)
	}
	return nil
}
