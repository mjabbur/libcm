package vm

import "testing"

func TestCanonicalRegExpFlagsUnicodeSetsOrder(t *testing.T) {
	for _, tc := range []struct{ flags, want string }{
		{"yvsmigd", "dgimsvy"},
		{"yusmigd", "dgimsuy"},
		// Ordering is independent of the separate u/v validation.
		{"yvug", "guvy"},
	} {
		if got := canonicalRegExpFlags(tc.flags); got != tc.want {
			t.Errorf("canonicalRegExpFlags(%q) = %q, want %q", tc.flags, got, tc.want)
		}
	}
}
