package jsregexp

import (
	"reflect"
	"testing"
)

func TestDuplicateNamesScopesAndBackrefs(t *testing.T) {
	valid := []string{`(?<x>a)|(?<x>b)`, `(?:(?<x>a)|(?<x>b))(?<y>c)`, `(?<x>a)|(?:(?<x>b)|(?<x>c))`, `(?<x>a)|(?<x>b)\k<x>`, `\k<x>(?:(?<x>a)|(?<x>b))`}
	for _, pattern := range valid {
		if _, err := Compile(pattern, ""); err != nil {
			t.Errorf("%s: %v", pattern, err)
		}
	}
	invalid := []string{`(?<x>a)(?<x>b)`, `(?<x>(?<x>a))`, `(?:(?<x>a)|b)(?<x>c)`, `(?:(?<x>a)|(?<x>b))(?<x>c)`, `(?=(?<x>a))(?<x>a)`}
	for _, pattern := range invalid {
		if _, err := Compile(pattern, ""); err == nil {
			t.Errorf("accepted %s", pattern)
		}
	}
	p, err := Compile(`^(?:(?<x>a)|(?<x>b)|(?<x>c))\k<x>$`, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.GroupIndices["x"], []int{1, 2, 3}) {
		t.Fatalf("indices: %v", p.GroupIndices)
	}
	for _, tc := range []struct {
		input string
		ok    bool
	}{{"aa", true}, {"bb", true}, {"cc", true}, {"bc", false}, {"ab", false}} {
		u, _ := DecodeWTF8ToUTF16(tc.input)
		_, ok, err := p.FindIndex(u, 0, false, nil)
		if err != nil || ok != tc.ok {
			t.Errorf("%q: %v %v", tc.input, ok, err)
		}
	}
	if _, ok := execPattern(t, `^\k<x>(?:(?<x>a)|(?<x>b))$`, "", "b", 0); !ok {
		t.Fatal("unmatched forward backreference should match empty")
	}
}
