package jsregexp

import "testing"

func FuzzJSRegExpCompileAndExec(f *testing.F) {
	seeds := []struct {
		pattern string
		flags   string
		input   string
	}{
		{`abc`, ``, `xxabcyy`},
		{`(a+)+$`, ``, `aaaaaaaaaaaaaaaaaaaaab`},
		{`([a-z]+)\1`, `i`, `AbCabc`},
		{`(?=(a+))a*\1`, ``, `aaa`},
		{`(?!foo)bar`, `m`, "foo\nbar"},
		{`(?i:a)(?-s:.)`, `s`, "A\n"},
		{`\P{Lowercase_Letter}`, `iu`, `a`},
		{`^.$`, `u`, "\U0001F600"},
		{`a{9007199254740991}`, ``, `aaaa`},
		{`[\b\-]`, `u`, "\b-"},
		{`(z)((a+)?(b+)?(c))*`, ``, `zaacbbbcac`},
		{`((((a))))`, ``, `a`},
		{`\k<x>`, ``, `k<x>`},
		{`[a-\d]`, `u`, `a`},
		{`(?<=a)b`, ``, `ab`},
	}
	for _, s := range seeds {
		f.Add(s.pattern, s.flags, s.input)
	}

	f.Fuzz(func(t *testing.T, pattern, flags, input string) {
		prog, err := Compile(pattern, flags)
		if err != nil {
			return
		}
		u16, _ := DecodeWTF8ToUTF16(input)
		const fuelBudget = 10_000
		var used uint64
		caps, matched, err := prog.FindIndex(u16, 0, prog.ParsedFlags.Sticky, func(cost uint64) error {
			used += cost
			if used > fuelBudget {
				return ErrOutOfFuel
			}
			return nil
		})
		if err != nil {
			return
		}
		if matched {
			if len(caps) != 2*(prog.NumCaptures+1) {
				t.Fatalf("invalid caps length %d for NumCaptures=%d", len(caps), prog.NumCaptures)
			}
			for i := 0; i < len(caps); i += 2 {
				s, e := caps[i], caps[i+1]
				if s == -1 && e == -1 {
					continue
				}
				if s < 0 || e < s || e > len(u16) {
					t.Fatalf("invalid capture slice [%d:%d] for len=%d", s, e, len(u16))
				}
			}
		}
	})
}
