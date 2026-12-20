package jsregexp

import (
	"errors"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
)

func TestAuditUnicodeStringPropertiesReuseAndMeter(t *testing.T) {
	const emoji = `\p{RGI_Emoji}`
	pattern := strings.Repeat(emoji+"["+emoji+"]", 64)
	a, err := Compile(pattern, "iv")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Compile(emoji, "iv")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.stringSets) != 1 || &a.stringSets[0].nodes[0] != &b.stringSets[0].nodes[0] {
		t.Fatal("folded emoji trie was not shared within and across programs")
	}
	if err := Validate("["+strings.Repeat(emoji, 500)+"]", "iv"); !errors.Is(err, errCompileWork) {
		t.Fatalf("amplifying class: %v", err)
	}
	if _, err := Parse(strings.Repeat("x", MaxPatternBytes+1), ""); !errors.Is(err, libcm.ErrSyntax) {
		t.Fatalf("pattern size: %v", err)
	}
	if _, err := CompileWithFuel(pattern, "iv", func(uint64) error { return libcm.ErrOutOfFuel }); !errors.Is(err, libcm.ErrOutOfFuel) {
		t.Fatalf("compile fuel: %v", err)
	}
}

func TestAuditRegExpScratchBudget(t *testing.T) {
	for _, tc := range []struct{ pattern, input string }{
		{strings.Repeat("()", 100), ""},
		{"(a|aa)+b", strings.Repeat("a", 100)},
		{strings.Repeat("(?=", 32) + "a" + strings.Repeat(")", 32), "a"},
	} {
		p, err := Compile(tc.pattern, "")
		if err != nil {
			t.Fatal(err)
		}
		u16, _ := DecodeWTF8ToUTF16(tc.input)
		var sc MatchScratch
		const limit = 512
		if _, _, err := p.FindIndexInto(u16, 0, true, &sc, nil, limit); !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Errorf("pattern %.20q: got %v, want scratch OOM", tc.pattern, err)
		}
		if got := sc.bytes(); got > limit {
			t.Errorf("scratch grew past budget: %d > %d", got, limit)
		}
	}
}
