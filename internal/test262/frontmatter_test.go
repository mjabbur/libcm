package test262

import (
	"strings"
	"testing"
)

func TestSplitFrontmatter(t *testing.T) {
	src := "// Copyright\n/*---\ndescription: x\n---*/\nvar a = 1;\n"
	yaml, body, ok := SplitFrontmatter(src)
	if !ok {
		t.Fatal("expected frontmatter block to be found")
	}
	if !strings.Contains(yaml, "description: x") {
		t.Fatalf("yaml = %q", yaml)
	}
	if strings.TrimSpace(body) != "var a = 1;" {
		t.Fatalf("body = %q", body)
	}

	if _, _, ok := SplitFrontmatter("var a = 1;"); ok {
		t.Fatal("expected no frontmatter for plain source")
	}
	if _, _, ok := SplitFrontmatter("/*---\ndescription: x\n"); ok {
		t.Fatal("expected unterminated frontmatter to be rejected")
	}
}

func TestParseFrontmatterFull(t *testing.T) {
	src := `// Copyright (C) 2025 Ecma International.  All rights reserved.
/*---
esid: sec-addition-operator-plus
description: >
  The addition operator concatenates two strings
  when either operand is a string.
info: |
  Long info block with a blank line below.

  And a second paragraph: with a colon in it.
flags: [onlyStrict, async]
features: [
  Symbol.toPrimitive,
  BigInt
]
includes: [propertyHelper.js, doneprintHandle.js]
negative:
  phase: parse
  type: SyntaxError
locale: [en-US]
---*/
assert.sameValue(1 + 1, 2);
`
	fm, body, err := ParseTest(src)
	if err != nil {
		t.Fatalf("ParseTest: %v", err)
	}
	if !fm.Present {
		t.Fatal("Present should be true")
	}
	if fm.ESID != "sec-addition-operator-plus" {
		t.Fatalf("esid = %q", fm.ESID)
	}
	if want := "The addition operator concatenates two strings when either operand is a string."; fm.Description != want {
		t.Fatalf("description = %q, want %q", fm.Description, want)
	}
	if !fm.HasFlag("onlyStrict") || !fm.HasFlag("async") || fm.HasFlag("raw") {
		t.Fatalf("flags = %#v", fm.Flags)
	}
	if got := strings.Join(fm.Features, ","); got != "Symbol.toPrimitive,BigInt" {
		t.Fatalf("features = %q", got)
	}
	if got := strings.Join(fm.Includes, ","); got != "propertyHelper.js,doneprintHandle.js" {
		t.Fatalf("includes = %q", got)
	}
	if fm.Negative == nil || fm.Negative.Phase != "parse" || fm.Negative.Type != "SyntaxError" {
		t.Fatalf("negative = %#v", fm.Negative)
	}
	if strings.TrimSpace(body) != "assert.sameValue(1 + 1, 2);" {
		t.Fatalf("body = %q", body)
	}
}

func TestParseFrontmatterVariants(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want func(*testing.T, Frontmatter)
	}{
		{
			name: "quoted description with escapes",
			src:  "/*---\ndescription: \"it's a \\\"quoted\\\" thing\"\nflags: []\n---*/\n",
			want: func(t *testing.T, fm Frontmatter) {
				if fm.Description != `it's a "quoted" thing` {
					t.Fatalf("description = %q", fm.Description)
				}
				if len(fm.Flags) != 0 {
					t.Fatalf("flags = %#v", fm.Flags)
				}
			},
		},
		{
			name: "single quoted description",
			src:  "/*---\ndescription: 'b''a'\n---*/\n",
			want: func(t *testing.T, fm Frontmatter) {
				if fm.Description != "b'a" {
					t.Fatalf("description = %q", fm.Description)
				}
			},
		},
		{
			name: "negative defaults to runtime phase",
			src:  "/*---\nnegative:\n  type: TypeError\n---*/\n",
			want: func(t *testing.T, fm Frontmatter) {
				if fm.Negative == nil || fm.Negative.Phase != "runtime" || fm.Negative.Type != "TypeError" {
					t.Fatalf("negative = %#v", fm.Negative)
				}
			},
		},
		{
			name: "crlf line endings and comments",
			src:  "/*---\r\n# a comment\r\nflags: [raw]\r\ndescription: crlf\r\n---*/\r\n",
			want: func(t *testing.T, fm Frontmatter) {
				if !fm.HasFlag("raw") || fm.Description != "crlf" {
					t.Fatalf("fm = %#v", fm)
				}
			},
		},
		{
			name: "unknown keys are ignored",
			src:  "/*---\nes6id: 12.6.4\nauthor: someone\nfeatures: [Symbol.iterator]\n---*/\n",
			want: func(t *testing.T, fm Frontmatter) {
				if !fm.HasFeature("Symbol.iterator") {
					t.Fatalf("features = %#v", fm.Features)
				}
			},
		},
		{
			name: "empty frontmatter",
			src:  "/*---\n---*/\nvar x = 1;\n",
			want: func(t *testing.T, fm Frontmatter) {
				if !fm.Present || fm.Negative != nil || len(fm.Flags) != 0 {
					t.Fatalf("fm = %#v", fm)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm, _, err := ParseTest(tc.src)
			if err != nil {
				t.Fatalf("ParseTest: %v", err)
			}
			tc.want(t, fm)
		})
	}
}

func TestParseTestErrors(t *testing.T) {
	if _, _, err := ParseTest("var x = 1;\n"); err == nil {
		t.Fatal("expected an error for source without frontmatter")
	}
	// A stray indented top-level line is malformed YAML.
	if _, _, err := ParseTest("/*---\n  description: x\n---*/\n"); err == nil {
		t.Fatal("expected an error for unexpected indentation")
	}
	if _, _, err := ParseTest("/*---\nthis-line-has-no-colon\n---*/\n"); err == nil {
		t.Fatal("expected an error for a malformed frontmatter line")
	}
}

func TestParseFrontmatterMultiLineFlags(t *testing.T) {
	src := "/*---\nflags: [\n  async,\n  onlyStrict\n]\ndescription: multi\n---*/\n"
	fm, _, err := ParseTest(src)
	if err != nil {
		t.Fatalf("ParseTest: %v", err)
	}
	if got := strings.Join(fm.Flags, ","); got != "async,onlyStrict" {
		t.Fatalf("flags = %q", got)
	}
}
