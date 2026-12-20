package arena

import (
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

func TestRestoreStructuralCellValidation(t *testing.T) {
	for _, tc := range []string{"string hash", "atom probe", "property count", "duplicate property", "accessor cell start", "accessor callable", "accessor HostCall", "base boundary"} {
		t.Run(tc, func(t *testing.T) {
			a, err := New(MinMemoryLimit)
			if err != nil {
				t.Fatal(err)
			}
			key, err := a.InternString("sample")
			if err != nil {
				t.Fatal(err)
			}
			obj, err := a.AllocObject(NullOffset)
			if err != nil {
				t.Fatal(err)
			}
			getter, err := a.AllocObject(NullOffset)
			if err != nil {
				t.Fatal(err)
			}
			a.SetCellFlags(getter, ObjectFlagNativeFn)
			acc, err := a.AllocAccessor(getter, NullOffset)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.ObjectDefineProp(obj, key, value.InternalRef(acc), PropFlagAccessor); err != nil {
				t.Fatal(err)
			}
			pt := a.propTableOff(obj)
			s := a.ExportSnapshot()
			if _, err := RestoreSnapshot(s); err != nil {
				t.Fatalf("valid arena: %v", err)
			}
			switch tc {
			case "string hash":
				a.putU32(key+strHashOff, 0)
			case "atom probe":
				table := a.GetRoot(RootAtomTable)
				mask := a.ValueArrayLen(table) - 1
				slot := a.StringHash(key) & mask
				a.ValueArraySet(table, slot, value.Value(0))
				a.ValueArraySet(table, (slot+1)&mask, value.StringRef(key))
			case "property count":
				a.putU32(pt+ptCountOff, 0)
			case "duplicate property":
				other, err := a.InternString("next")
				if err != nil {
					t.Fatal(err)
				}
				if err := a.ObjectDefineProp(obj, other, value.Int32(1), PropFlagDefault); err != nil {
					t.Fatal(err)
				}
				pt = a.propTableOff(obj)
				for i := uint32(0); i < a.getU32(pt+ptCapOff); i++ {
					off := pt + ptEntriesOff + i*ptEntrySize + ptEntryKeyOff
					if a.getU32(off) == other {
						a.putU32(off, key)
						break
					}
				}
			case "accessor cell start":
				if err := a.ObjectDefineProp(obj, key, value.InternalRef(acc+8), PropFlagAccessor); err != nil {
					t.Fatal(err)
				}
			case "accessor callable":
				a.SetAccessorGetter(acc, obj)
			case "accessor HostCall":
				call, err := a.AllocHostCall(1, key, NullOffset, NullOffset, 0)
				if err != nil {
					t.Fatal(err)
				}
				a.SetAccessorSetter(acc, call)
			case "base boundary":
				a.baseEnd = obj + 8
			}
			if _, err := RestoreSnapshot(a.ExportSnapshot()); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("restore: %v", err)
			}
		})
	}
}

func TestBoxAccessGuardsDoNotAllocate(t *testing.T) {
	a, err := New(MinMemoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	off, err := a.AllocString("unchanged")
	if err != nil {
		t.Fatal(err)
	}
	box, err := a.AllocBoxCell(value.Int32(1))
	if err != nil {
		t.Fatal(err)
	}
	if got := testing.AllocsPerRun(100, func() { a.BoxSet(box, a.BoxGet(box)); a.BoxSet(off, value.Int32(2)) }); got != 0 {
		t.Fatalf("box ops allocated: %f", got)
	}
	if a.ReadString(off) != "unchanged" || !a.BoxGet(off).IsUndefined() || a.BoxGet(box) != value.Int32(1) {
		t.Fatal("box access changed or read a non-box")
	}
}
