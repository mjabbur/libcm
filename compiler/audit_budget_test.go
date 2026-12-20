package compiler

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/internal/jsregexp"
)

func TestAuditRegExpLiteralLimits(t *testing.T) {
	for _, pattern := range []string{
		strings.Repeat("a", jsregexp.MaxPatternBytes+1),
		"[" + strings.Repeat(`\p{RGI_Emoji}`, 500) + "]",
	} {
		if _, err := Compile("/"+pattern+"/iv;", CompileOptions{}); !errors.Is(err, libcm.ErrSyntax) {
			t.Fatalf("pattern of %d bytes: got %v, want syntax error", len(pattern), err)
		}
	}
}

func TestAuditCompilerLookaheadWork(t *testing.T) {
	// The late tokens must not cause a tail scan for each short expression.
	src := strings.Repeat("f(x); (x);", 10000) + "f(...x); x => x;"
	if _, err := Compile(src, CompileOptions{}); err != nil {
		t.Fatal(err)
	}
	// Deep speculative re-lexing with real candidate tokens must be bounded too.
	src = strings.Repeat("f(x,", 200) + "x" + strings.Repeat(")", 200) + "; f(...x); x => x;"
	if _, err := Compile(src, CompileOptions{}); !errors.Is(err, errParserWork) {
		t.Fatalf("nested lookahead: got %v, want parser work limit", err)
	}
}

func TestAuditTypePrefixNesting(t *testing.T) {
	if _, err := Compile("type T = "+strings.Repeat("keyof readonly unique ", 20000)+"X;", CompileOptions{}); err != nil {
		t.Fatalf("iterative prefixes: %v", err)
	}
	if _, err := Compile("type T = "+strings.Repeat("infer U extends ", maxNestingDepth+1)+"X;", CompileOptions{}); !errors.Is(err, libcm.ErrSyntax) || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("infer nesting: %v", err)
	}
}

func TestAuditHugeNumericLiterals(t *testing.T) {
	for _, s := range []string{
		"0x" + strings.Repeat("f", 20000), "0b1" + strings.Repeat("0", 20000),
		"0o" + strings.Repeat("7", 20000), strings.Repeat("9", 20000),
	} {
		f, err := parseNumberLiteral(s)
		if err != nil || !math.IsInf(f, 1) {
			t.Errorf("huge %q...: %v, %v", s[:2], f, err)
		}
	}
	for _, s := range []string{"0x" + strings.Repeat("0", 20000) + "1", "1" + strings.Repeat("0", 20000) + "e-20000"} {
		if f, err := parseNumberLiteral(s); err != nil || f != 1 {
			t.Errorf("finite %q...: %v, %v", s[:2], f, err)
		}
	}
	literal := strings.Repeat("9", 1+int(arena.MaxBigIntBytes)*8*30103/100000) + "n"
	if _, err := Compile(literal, CompileOptions{}); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("above BigInt magnitude cap: %v", err)
	}
}
