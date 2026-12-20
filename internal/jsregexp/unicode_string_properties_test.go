package jsregexp

import "testing"

func TestUnicodeStringPropertyTables(t *testing.T) {
	names := []string{"Basic_Emoji", "Emoji_Keycap_Sequence", "RGI_Emoji_Modifier_Sequence", "RGI_Emoji_Flag_Sequence", "RGI_Emoji_Tag_Sequence", "RGI_Emoji_ZWJ_Sequence", "RGI_Emoji"}
	if len(ucdStringProperties) != len(names) {
		t.Fatalf("got %d properties", len(ucdStringProperties))
	}
	union := ucdStringProperties["RGI_Emoji"]
	unionStrings := make(map[string]bool)
	for _, s := range union.strings {
		unionStrings[string(s)] = true
	}
	for _, name := range names {
		p, ok := ucdStringProperties[name]
		if !ok || len(p.ranges)+len(p.strings) == 0 {
			t.Fatalf("missing or empty property %s", name)
		}
		for i, r := range p.ranges {
			if r[0] > r[1] || (i > 0 && p.ranges[i-1][1]+1 >= r[0]) {
				t.Fatalf("%s: invalid ranges", name)
			}
			found := false
			for _, u := range union.ranges {
				if u[0] <= r[0] && u[1] >= r[1] {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: range %x missing from union", name, r)
			}
		}
		seen := make(map[string]bool)
		for _, s := range p.strings {
			if len(s) < 2 || seen[string(s)] || !unionStrings[string(s)] {
				t.Fatalf("%s: invalid or missing union sequence %x", name, s)
			}
			seen[string(s)] = true
		}
	}
}
