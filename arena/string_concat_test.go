package arena

import (
	"strconv"
	"strings"
	"testing"
)

func TestFNV1aStringContinueBitIdentical(t *testing.T) {
	alphabet := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-"
	for aLen := 0; aLen <= 20; aLen++ {
		a := alphabet[:aLen]
		ha := fnv1aString(a)
		for bLen := 0; bLen <= 20; bLen++ {
			b := alphabet[aLen : aLen+bLen]
			want := fnv1aString(a + b)
			got := fnv1aStringContinue(ha, []byte(b))
			if got != want {
				t.Fatalf("fnv1aStringContinue(%q, %q) = %#x, want %#x", a, b, got, want)
			}
		}
	}
}

func TestAllocStringConcatAndBytes(t *testing.T) {
	// Small initial capacity forces multiple buffer reallocations inside allocRaw.
	a, err := NewWithInitialCap(4*1024*1024, 256)
	if err != nil {
		t.Fatalf("NewWithInitialCap: %v", err)
	}

	cases := []struct {
		left, right, want string
	}{
		{"", "", ""},
		{"", "abc", "abc"},
		{"abc", "", "abc"},
		{"a", "b", "ab"},
		{"hello ", "world!", "hello world!"},
		{strings.Repeat("x", 137), strings.Repeat("y", 259), strings.Repeat("x", 137) + strings.Repeat("y", 259)},
		// WTF-8 surrogate-pair boundary merge: U+D83D (ED A0 BD) + U+DE00 (ED B8 80) => U+1F600 (F0 9F 98 80)
		{"\xed\xa0\xbd", "\xed\xb8\x80", "\xf0\x9f\x98\x80"},
		{"pre\xed\xa0\xbd", "\xed\xb8\x80post", "pre\xf0\x9f\x98\x80post"},
		// Non-merging surrogates must stay untouched.
		{"\xed\xa0\xbd", "\xed\xa0\xbd", "\xed\xa0\xbd\xed\xa0\xbd"},
		{"\xed\xb8\x80", "\xed\xa0\xbd", "\xed\xb8\x80\xed\xa0\xbd"},
		{"\xed\xb8\x80", "\xed\xb8\x80", "\xed\xb8\x80\xed\xb8\x80"},
		{"\xed\xa0\xbd", "A", "\xed\xa0\xbdA"},
		{"A", "\xed\xb8\x80", "A\xed\xb8\x80"},
	}

	for _, tc := range cases {
		la, err := a.AllocString(tc.left)
		if err != nil {
			t.Fatalf("AllocString(%q): %v", tc.left, err)
		}
		rb, err := a.AllocString(tc.right)
		if err != nil {
			t.Fatalf("AllocString(%q): %v", tc.right, err)
		}
		wantOff, err := a.AllocString(tc.want)
		if err != nil {
			t.Fatalf("AllocString(%q): %v", tc.want, err)
		}

		// Arena + Arena
		gotOff, err := a.AllocStringConcat(la, rb)
		if err != nil {
			t.Fatalf("AllocStringConcat(%q, %q): %v", tc.left, tc.right, err)
		}
		if got := a.ReadString(gotOff); got != tc.want {
			t.Fatalf("AllocStringConcat(%x, %x) = %x, want %x", tc.left, tc.right, got, tc.want)
		}
		if a.StringHash(gotOff) != a.StringHash(wantOff) {
			t.Fatalf("AllocStringConcat hash mismatch: got %#x, want %#x", a.StringHash(gotOff), a.StringHash(wantOff))
		}
		if !a.StringsEqual(gotOff, wantOff) {
			t.Fatalf("StringsEqual false for %q + %q", tc.left, tc.right)
		}

		// strFirst = true (Arena + bytes)
		gotBytes1, err := a.AllocStringConcatBytes(la, []byte(tc.right), true)
		if err != nil {
			t.Fatalf("AllocStringConcatBytes(true): %v", err)
		}
		if got := a.ReadString(gotBytes1); got != tc.want {
			t.Fatalf("AllocStringConcatBytes(true) = %x, want %x", got, tc.want)
		}
		if a.StringHash(gotBytes1) != a.StringHash(wantOff) {
			t.Fatalf("AllocStringConcatBytes(true) hash mismatch")
		}

		// strFirst = false (bytes + Arena)
		gotBytes2, err := a.AllocStringConcatBytes(rb, []byte(tc.left), false)
		if err != nil {
			t.Fatalf("AllocStringConcatBytes(false): %v", err)
		}
		if got := a.ReadString(gotBytes2); got != tc.want {
			t.Fatalf("AllocStringConcatBytes(false) = %x, want %x", got, tc.want)
		}
		if a.StringHash(gotBytes2) != a.StringHash(wantOff) {
			t.Fatalf("AllocStringConcatBytes(false) hash mismatch")
		}
	}

	// Self-concat: aOff == bOff
	selfOff, err := a.AllocString("echo")
	if err != nil {
		t.Fatalf("AllocString: %v", err)
	}
	dupOff, err := a.AllocStringConcat(selfOff, selfOff)
	if err != nil {
		t.Fatalf("AllocStringConcat(self): %v", err)
	}
	if got := a.ReadString(dupOff); got != "echoecho" || a.StringHash(dupOff) != fnv1aString("echoecho") {
		t.Fatalf("self concat got %q hash=%#x", got, a.StringHash(dupOff))
	}
}

func TestAllocStringConcatZeroAllocs(t *testing.T) {
	a, err := NewWithInitialCap(4*1024*1024, 4*1024*1024)
	if err != nil {
		t.Fatalf("NewWithInitialCap: %v", err)
	}
	la, _ := a.AllocString("svc=worker-")
	rb, _ := a.AllocString("42")
	var numBuf [20]byte

	allocs1 := testing.AllocsPerRun(50, func() {
		if _, err := a.AllocStringConcat(la, rb); err != nil {
			t.Fatalf("AllocStringConcat: %v", err)
		}
	})
	if allocs1 != 0 {
		t.Fatalf("AllocStringConcat allocs = %v, want 0", allocs1)
	}

	allocs2 := testing.AllocsPerRun(50, func() {
		nb := strconv.AppendInt(numBuf[:0], 123456, 10)
		if _, err := a.AllocStringConcatBytes(la, nb, true); err != nil {
			t.Fatalf("AllocStringConcatBytes: %v", err)
		}
	})
	if allocs2 != 0 {
		t.Fatalf("AllocStringConcatBytes allocs = %v, want 0", allocs2)
	}
}
