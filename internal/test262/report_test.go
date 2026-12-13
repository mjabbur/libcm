package test262

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleReport() *Report {
	r := NewReport("/tmp/t262", 4, 12)
	r.Elapsed = 1500 * time.Millisecond
	r.Add(Result{Path: "test/language/a.js", Category: "language", Outcome: OutcomePass})
	r.Add(Result{Path: "test/language/b.js", Category: "language", Outcome: OutcomePass})
	r.Add(Result{Path: "test/language/c.js", Category: "language", Outcome: OutcomeFail, Signature: "runtime:TypeError:<id> is not a function"})
	r.Add(Result{Path: "test/built-ins/d.js", Category: "built-ins", Outcome: OutcomeFail, Signature: "runtime:TypeError:<id> is not a function"})
	r.Add(Result{Path: "test/built-ins/e.js", Category: "built-ins", Outcome: OutcomeFail, Signature: "assert:Expected true"})
	r.Add(Result{Path: "test/built-ins/f.js", Category: "built-ins", Outcome: OutcomePanic, Signature: "panic: boom"})
	r.Add(Result{Path: "test/language/g.js", Category: "language", Outcome: OutcomeOutOfFuel})
	r.Add(Result{Path: "test/language/h.js", Category: "language", Outcome: OutcomeOutOfMemory})
	r.Add(Result{Path: "test/language/i.js", Category: "language", Outcome: OutcomeSkip, SkipReason: "flag:noStrict"})
	r.Add(Result{Path: "test/language/j.js", Category: "language", Outcome: OutcomeSkip, SkipReason: "flag:noStrict"})
	r.Add(Result{Path: "test/annexB/k.js", Category: "annexB", Outcome: OutcomeSkip, SkipReason: "path:test/annexB/"})
	r.Add(Result{Path: "test/intl402/l.js", Category: "intl402", Outcome: OutcomeSkip, SkipReason: "feature:Intl.DateTimeFormat"})
	return r
}

func TestReportAggregation(t *testing.T) {
	r := sampleReport()

	if r.Discovered != 12 {
		t.Fatalf("discovered = %d", r.Discovered)
	}
	if r.Executed != 8 {
		t.Fatalf("executed = %d", r.Executed)
	}
	if r.Skipped != 4 {
		t.Fatalf("skipped = %d", r.Skipped)
	}
	if r.Passed != 2 {
		t.Fatalf("passed = %d", r.Passed)
	}
	if r.Failed != 3 {
		t.Fatalf("failed = %d", r.Failed)
	}
	if r.Panicked != 1 || r.OutOfFuel != 1 || r.OutOfMemory != 1 {
		t.Fatalf("panic/oof/oom = %d/%d/%d", r.Panicked, r.OutOfFuel, r.OutOfMemory)
	}
	if got := r.TotalFailures(); got != 6 {
		t.Fatalf("TotalFailures = %d, want 6", got)
	}
	if got, want := r.PassPercent(), 25.0; got != want {
		t.Fatalf("PassPercent = %v, want %v", got, want)
	}
	if got, want := r.DiscoveredPercent(), 100*2.0/12.0; got != want {
		t.Fatalf("DiscoveredPercent = %v, want %v", got, want)
	}

	if r.SkipReasons["flag:noStrict"] != 2 {
		t.Fatalf("skip reasons = %#v", r.SkipReasons)
	}

	fails := r.TopFailures()
	if len(fails) != 5 {
		t.Fatalf("clusters = %d, want 5", len(fails))
	}
	if fails[0].Signature != "runtime:TypeError:<id> is not a function" || fails[0].Count != 2 {
		t.Fatalf("top cluster = %+v", fails[0])
	}
	if fails[0].Sample != "test/language/c.js" {
		t.Fatalf("sample = %q (must be the first observed path)", fails[0].Sample)
	}
	// Deterministic tie-break on signature.
	for i := 1; i < len(fails); i++ {
		if fails[i].Count > fails[i-1].Count {
			t.Fatalf("clusters not sorted: %+v", fails)
		}
	}

	cat := r.Categories["language"]
	if cat.Discovered != 7 || cat.Executed != 5 || cat.Passed != 2 || cat.Skipped != 2 {
		t.Fatalf("language stat = %+v", cat)
	}
	if got := cat.PassPercent(); got != 40 {
		t.Fatalf("language pass%% = %v", got)
	}

	res, ok := r.ResultByPath("test/built-ins/e.js")
	if !ok || res.Signature != "assert:Expected true" {
		t.Fatalf("ResultByPath = %+v, %v", res, ok)
	}
}

func TestReportRender(t *testing.T) {
	r := sampleReport()
	lines := r.Render()
	if len(lines) > MaxReportLines {
		t.Fatalf("report has %d lines, want <= %d", len(lines), MaxReportLines)
	}
	text := strings.Join(lines, "\n")
	for _, want := range []string{
		"Test262 baseline",
		"discovered: 12",
		"executed: 8",
		"skipped: 4",
		"passed: 2 (25.00% of executed)",
		"category breakdown",
		"language",
		"built-ins",
		"skips by reason",
		"flag     noStrict",
		"top failure signatures",
		"runtime:TypeError:<id> is not a function",
		"test/language/c.js",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report missing %q\n%s", want, text)
		}
	}
	if !strings.Contains(text, "top failure signatures (5 of 5 clusters)") {
		t.Errorf("report missing cluster header\n%s", text)
	}
}

func TestReportRenderStaysBounded(t *testing.T) {
	r := NewReport("/tmp/t262", 1, 500)
	for i := 0; i < 200; i++ {
		r.Add(Result{
			Path:      "test/language/x" + strings.Repeat("y", i%7) + ".js",
			Category:  "language",
			Outcome:   OutcomeFail,
			Signature: "sig-" + strings.Repeat("z", i),
		})
		r.Add(Result{Path: "test/language/s.js", Category: "language", Outcome: OutcomeSkip, SkipReason: "feature:Intl.NumberFormat"})
	}
	for _, cat := range []string{"annexB", "intl402", "staging", "built-ins"} {
		for i := 0; i < 20; i++ {
			r.Add(Result{Path: "test/" + cat + "/s.js", Category: cat, Outcome: OutcomeSkip, SkipReason: "path:test/" + cat + "/"})
		}
	}
	for i := 0; i < 15; i++ {
		r.Add(Result{Path: "test/language/skip.js", Category: "language", Outcome: OutcomeSkip, SkipReason: "feature:TestFeature" + strings.Repeat("x", i+1)})
	}
	lines := r.Render()
	if len(lines) > MaxReportLines {
		t.Fatalf("report has %d lines, want <= %d", len(lines), MaxReportLines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "more reason(s)") {
		t.Fatalf("expected the skip-reason list to be elided:\n%s", strings.Join(lines, "\n"))
	}
}

func TestReportWriteJSON(t *testing.T) {
	r := sampleReport()
	path := filepath.Join(t.TempDir(), "report.json")
	if err := r.WriteJSON(path); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var decoded struct {
		Discovered  int            `json:"discovered"`
		Passed      int            `json:"passed"`
		SkipReasons map[string]int `json:"skip_reasons"`
		Failures    []struct {
			Signature string `json:"signature"`
			Count     int    `json:"count"`
			Sample    string `json:"sample"`
		} `json:"failure_clusters"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v\n%s", err, data)
	}
	if decoded.Discovered != 12 || decoded.Passed != 2 {
		t.Fatalf("decoded = %+v", decoded)
	}
	if decoded.SkipReasons["flag:noStrict"] != 2 {
		t.Fatalf("skip reasons = %#v", decoded.SkipReasons)
	}
	if len(decoded.Failures) != 5 || decoded.Failures[0].Count != 2 {
		t.Fatalf("failures = %#v", decoded.Failures)
	}
	if strings.Contains(string(data), "test/language/a.js") {
		t.Fatalf("per-test results must not be dumped into JSON:\n%s", data)
	}
}

func TestReportEmptyRender(t *testing.T) {
	r := NewReport("/tmp/t262", 2, 0)
	r.Elapsed = time.Millisecond
	lines := r.Render()
	if len(lines) == 0 || len(lines) > MaxReportLines {
		t.Fatalf("lines = %d", len(lines))
	}
	if !strings.Contains(strings.Join(lines, "\n"), "(none)") {
		t.Fatalf("expected a (none) marker:\n%s", strings.Join(lines, "\n"))
	}
}
