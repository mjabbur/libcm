package oracle

import (
	"context"
	"testing"
)

func TestCorpusSchemaAndCoverage(t *testing.T) {
	cases, err := LoadCorpus("testdata/corpus")
	if err != nil {
		t.Fatalf("LoadCorpus failed: %v", err)
	}
	if len(cases) < 12 {
		t.Fatalf("expected at least 12 corpus cases, got %d", len(cases))
	}

	requiredCategories := []string{
		"arithmetic",
		"strings",
		"arrays",
		"objects",
		"control-flow",
		"stdlib",
		"typescript",
		"agent-codemode",
		"fail-closed",
	}
	seenCategories := make(map[string]int, len(requiredCategories))
	for _, tc := range cases {
		seenCategories[tc.Category]++
	}
	for _, cat := range requiredCategories {
		if seenCategories[cat] == 0 {
			t.Errorf("corpus missing required category %q", cat)
		}
	}
}

func TestCaseValidateRejectsInvalid(t *testing.T) {
	valid := Case{
		ID:          "sample",
		Category:    "arithmetic",
		Description: "sample case",
		Mode:        ModeJS,
		Source:      "1 + 1",
		Expect: ExpectedResult{
			Kind:  ExpectValue,
			Value: float64(2),
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid case rejected: %v", err)
	}

	badCases := []struct {
		name   string
		mutate func(*Case)
	}{
		{"empty id", func(c *Case) { c.ID = "  " }},
		{"empty category", func(c *Case) { c.Category = "" }},
		{"empty description", func(c *Case) { c.Description = "" }},
		{"bad mode", func(c *Case) { c.Mode = Mode("py") }},
		{"empty source", func(c *Case) { c.Source = "" }},
		{"bad expect kind", func(c *Case) { c.Expect.Kind = ExpectKind("other") }},
		{"value with error_kind", func(c *Case) { c.Expect.ErrorKind = ErrorSyntax }},
		{"error without error_kind", func(c *Case) { c.Expect = ExpectedResult{Kind: ExpectError} }},
	}
	for _, tc := range badCases {
		c := valid
		tc.mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}

func TestParseOracleOutputAndCompare(t *testing.T) {
	valRes, err := ParseOracleOutput([]byte(`{"ok":true,"value":{"sum":3}}`))
	if err != nil {
		t.Fatalf("ParseOracleOutput value failed: %v", err)
	}
	wantVal := ExpectedResult{
		Kind:  ExpectValue,
		Value: map[string]any{"sum": float64(3)},
	}
	if err := CompareResult(wantVal, valRes); err != nil {
		t.Fatalf("CompareResult value failed: %v", err)
	}

	errRes, err := ParseOracleOutput([]byte(`{"ok":false,"error_kind":"SyntaxError","message":"Unexpected token"}`))
	if err != nil {
		t.Fatalf("ParseOracleOutput error failed: %v", err)
	}
	wantErr := ExpectedResult{
		Kind:      ExpectError,
		ErrorKind: ErrorSyntax,
		Message:   "Unexpected",
	}
	if err := CompareResult(wantErr, errRes); err != nil {
		t.Fatalf("CompareResult error failed: %v", err)
	}

	if err := CompareResult(wantVal, errRes); err == nil {
		t.Errorf("expected mismatch when error returned for value expectation")
	}
	if err := CompareResult(wantErr, valRes); err == nil {
		t.Errorf("expected mismatch when value returned for error expectation")
	}
	if _, err := ParseOracleOutput(nil); err == nil {
		t.Errorf("expected error for empty oracle output")
	}
	if _, err := ParseOracleOutput([]byte("{not-json")); err == nil {
		t.Errorf("expected error for invalid JSON oracle output")
	}
}

func TestRunnerSupportsCase(t *testing.T) {
	nodeRunner := NewRunner(DetectedRuntime{Name: RuntimeNode, Path: "/usr/bin/node", SupportsTS: false})
	bunRunner := NewRunner(DetectedRuntime{Name: RuntimeBun, Path: "/usr/bin/bun", SupportsTS: true})

	tsCase := Case{Mode: ModeTS}
	if nodeRunner.SupportsCase(tsCase) {
		t.Errorf("node runner should not claim TS support")
	}
	if !bunRunner.SupportsCase(tsCase) {
		t.Errorf("bun runner should support TS")
	}

	skipCase := Case{Mode: ModeJS, OracleSkip: []string{"bun", "node"}}
	if nodeRunner.SupportsCase(skipCase) || bunRunner.SupportsCase(skipCase) {
		t.Errorf("runner should skip cases listed in OracleSkip")
	}
}

func TestOracleSmoke(t *testing.T) {
	runtimes := DetectRuntimes()
	if len(runtimes) == 0 {
		t.Skip("no external JS/TS oracle (bun, node, qjs) found on PATH; golden corpus schema validated")
	}

	cases, err := LoadCorpus("testdata/corpus")
	if err != nil {
		t.Fatalf("LoadCorpus failed: %v", err)
	}

	for _, rt := range runtimes {
		runner := NewRunner(rt)
		t.Run(string(rt.Name), func(t *testing.T) {
			for _, tc := range cases {
				if !runner.SupportsCase(tc) {
					continue
				}
				t.Run(tc.ID, func(t *testing.T) {
					res, err := runner.Eval(context.Background(), tc.Mode, tc.Source)
					if err != nil {
						t.Fatalf("Eval failed: %v", err)
					}
					if err := CompareResult(tc.Expect, res); err != nil {
						t.Fatalf("oracle mismatch for %s on %s: %v", tc.ID, rt.Name, err)
					}
				})
			}
		})
	}
}
