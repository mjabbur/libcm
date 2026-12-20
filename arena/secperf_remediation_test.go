package arena

import (
	"encoding/binary"
	"testing"

	"github.com/mjabbur/libcm/value"
)

func TestSecPerfRemediationIncompletePropertySlot(t *testing.T) {
	a, err := New(MinMemoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := a.allocPropTable(2)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(a.buf[obj+objPropTableOff:], pt)
	const slot, key = 1, 123
	entry := pt + ptEntriesOff + slot*ptEntrySize
	binary.LittleEndian.PutUint32(a.buf[entry+ptEntryKeyOff:], key)
	binary.LittleEndian.PutUint32(a.buf[entry+ptEntryFlgOff:], PropFlagLive|PropFlagWritable)
	binary.LittleEndian.PutUint64(a.buf[entry+ptEntryValOff:], uint64(value.Int32(42)))
	end := entry + ptEntrySize
	a.buf = a.buf[:end:end]
	if got, ok := a.ObjectGetOwnSlot(obj, slot, key); !ok || got != value.Int32(42) {
		t.Fatalf("complete end-of-buffer slot: got %v, %v", got, ok)
	}
	if !a.ObjectSetOwnSlotWritable(obj, slot, key, value.Int32(17)) {
		t.Fatal("writing complete end-of-buffer slot failed")
	}
	a.buf = a.buf[: end-1 : end-1]
	if _, ok := a.ObjectGetOwnSlot(obj, slot, key); ok {
		t.Fatal("read from incomplete slot")
	}
	if a.ObjectSetOwnSlotWritable(obj, slot, key, value.Int32(20)) {
		t.Fatal("wrote to incomplete slot")
	}
}
