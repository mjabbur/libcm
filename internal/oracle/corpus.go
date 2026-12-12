package oracle

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Mode selects the guest source language dialect.
type Mode string

const (
	ModeJS Mode = "js"
	ModeTS Mode = "ts"
)

// ExpectKind distinguishes value-returning cases from expected error cases.
type ExpectKind string

const (
	ExpectValue ExpectKind = "value"
	ExpectError ExpectKind = "error"
)

// ErrorKind categorizes expected parse or runtime failures.
type ErrorKind string

const (
	ErrorSyntax            ErrorKind = "SyntaxError"
	ErrorUnsupportedSyntax ErrorKind = "UnsupportedSyntax"
	ErrorType              ErrorKind = "TypeError"
	ErrorRange             ErrorKind = "RangeError"
	ErrorReference         ErrorKind = "ReferenceError"
	ErrorRuntime           ErrorKind = "RuntimeError"
)

// ExpectedResult defines the deterministic golden expectation for a corpus case.
type ExpectedResult struct {
	Kind      ExpectKind `json:"kind"`
	Value     any        `json:"value,omitempty"`
	ErrorKind ErrorKind  `json:"error_kind,omitempty"`
	Message   string     `json:"message,omitempty"`
}

// Case represents a single behavioral test case in the agent-codemode oracle corpus.
type Case struct {
	ID          string         `json:"id"`
	Category    string         `json:"category"`
	Description string         `json:"description"`
	Mode        Mode           `json:"mode"`
	Source      string         `json:"source"`
	Expect      ExpectedResult `json:"expect"`
	OracleSkip  []string       `json:"oracle_skip,omitempty"`
}

// Validate checks that a corpus case conforms to the oracle schema.
func (c Case) Validate() error {
	if strings.TrimSpace(c.ID) == "" {
		return fmt.Errorf("oracle case: id must not be empty")
	}
	if strings.TrimSpace(c.Category) == "" {
		return fmt.Errorf("oracle case %q: category must not be empty", c.ID)
	}
	if strings.TrimSpace(c.Description) == "" {
		return fmt.Errorf("oracle case %q: description must not be empty", c.ID)
	}
	switch c.Mode {
	case ModeJS, ModeTS:
	default:
		return fmt.Errorf("oracle case %q: invalid mode %q", c.ID, c.Mode)
	}
	if strings.TrimSpace(c.Source) == "" {
		return fmt.Errorf("oracle case %q: source must not be empty", c.ID)
	}
	switch c.Expect.Kind {
	case ExpectValue:
		if c.Expect.ErrorKind != "" {
			return fmt.Errorf("oracle case %q: error_kind must be empty when kind=%q", c.ID, ExpectValue)
		}
	case ExpectError:
		switch c.Expect.ErrorKind {
		case ErrorSyntax, ErrorUnsupportedSyntax, ErrorType, ErrorRange, ErrorReference, ErrorRuntime:
		default:
			return fmt.Errorf("oracle case %q: invalid error_kind %q", c.ID, c.Expect.ErrorKind)
		}
	default:
		return fmt.Errorf("oracle case %q: invalid expect.kind %q", c.ID, c.Expect.Kind)
	}
	return nil
}

// LoadCorpus reads and validates all *.json corpus cases in dir, sorted by filename.
func LoadCorpus(dir string) ([]Case, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read corpus dir %q: %w", dir, err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)

	if len(files) == 0 {
		return nil, fmt.Errorf("corpus dir %q contains no .json files", dir)
	}

	cases := make([]Case, 0, len(files))
	seen := make(map[string]string, len(files))
	for _, name := range files {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read corpus file %q: %w", path, err)
		}
		var tc Case
		if err := json.Unmarshal(raw, &tc); err != nil {
			return nil, fmt.Errorf("decode corpus file %q: %w", path, err)
		}
		if err := tc.Validate(); err != nil {
			return nil, fmt.Errorf("validate corpus file %q: %w", path, err)
		}
		if prev, dup := seen[tc.ID]; dup {
			return nil, fmt.Errorf("duplicate corpus id %q in %q and %q", tc.ID, prev, name)
		}
		seen[tc.ID] = name
		cases = append(cases, tc)
	}
	return cases, nil
}
