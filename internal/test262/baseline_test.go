package test262

import (
	"context"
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
	}
}
