package arena

import "testing"

func TestWave2_TryAllocStringConcatASCII(t *testing.T) {
	a, err := NewWithInitialCap(1<<20, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	base, err := a.AllocString("item_")
	if err != nil {
		t.Fatal(err)
	}
	if !a.HasBumpHeadroom(64) {
		t.Fatal("expected headroom")
	}
	off, ok := a.TryAllocStringConcatASCII(base, []byte("42"))
	if !ok || a.ReadString(off) != "item_42" {
		t.Fatalf("TryAllocStringConcatASCII = %q ok=%v", a.ReadString(off), ok)
	}
	want, err := a.AllocString("item_42")
	if err != nil {
		t.Fatal(err)
	}
	if a.StringHash(off) != a.StringHash(want) {
		t.Fatalf("hash mismatch: %x != %x", a.StringHash(off), a.StringHash(want))
	}
	a.SetGCZeal(1)
	if _, ok := a.TryAllocStringConcatASCII(base, []byte("1")); ok {
		t.Fatal("expected GCZeal to disable TryAllocStringConcatASCII")
	}
}
