package test262

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

// Test262Baseline executes the filtered ECMAScript Test262 conformance suite
// when LIBCM_TEST262_DIR is set, logging a bounded summary report and
// optionally writing the full JSON report to LIBCM_TEST262_REPORT.
// Set LIBCM_TEST262_STRICT=1 to fail the Go test on any non-passing case.
func Test262Baseline(t *testing.T) {
	opts, ok := OptionsFromEnv()
	if !ok {
		t.Skipf("%s not set; skipping Test262 conformance baseline", EnvDir)
	}

	runner, err := NewRunner(opts)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	report, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}

	t.Log("\n" + strings.Join(report.Render(), "\n"))

	if reportPath := strings.TrimSpace(os.Getenv(EnvReport)); reportPath != "" {
		if err := report.WriteJSON(reportPath); err != nil {
			t.Fatalf("WriteJSON(%q): %v", reportPath, err)
		}
		t.Logf("wrote JSON report to %s", reportPath)
	}

	if os.Getenv(EnvStrict) == "1" {
		nonPassing := report.Failed + report.Panicked + report.OutOfFuel + report.OutOfMemory
		if nonPassing > 0 {
			t.Fatalf("Test262 strict mode: %d non-passing tests (passed %d / %d executed)", nonPassing, report.Passed, report.Executed)
		}
		if err := strictCoverageError(opts, report); err != nil {
			t.Fatal(err)
		}
	}
}

// strictCoverageError applies the acceptance floor only to a complete,
// unfiltered run; filtered/limited runs are useful for local debugging.
func strictCoverageError(opts Options, report *Report) error {
	if opts.Filter != "" || opts.Limit != 0 {
		return nil
	}
	if report.Truncated {
		return fmt.Errorf("Test262 strict mode: full baseline was truncated")
	}
	const minimumPassed = 39800
	if report.Passed < minimumPassed {
		return fmt.Errorf("Test262 strict mode: passed %d tests, minimum is %d", report.Passed, minimumPassed)
	}
	return nil
}

func TestStrictBaselineCoverage(t *testing.T) {
	for _, tc := range []struct {
		opts      Options
		report    Report
		wantError bool
	}{
		{Options{}, Report{Passed: 39799}, true},
		{Options{}, Report{Passed: 39800}, false},
		{Options{}, Report{Passed: 39801, Truncated: true}, true},
		{Options{Filter: "one"}, Report{Passed: 1}, false},
		{Options{Limit: 1}, Report{Passed: 1}, false},
	} {
		if got := strictCoverageError(tc.opts, &tc.report); (got != nil) != tc.wantError {
			t.Errorf("opts=%+v report=%+v: %v", tc.opts, tc.report, got)
		}
	}
}
