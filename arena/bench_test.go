package arena_test

import (
	"fmt"
	"testing"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func TestPropTableOrderBeyondUint16(t *testing.T) {
	// Verify that inserting and deleting > 65,535 times does not wrap uint16
	// insertion order and preserves exact key enumeration order.
	a, err := arena.New(16 * 1024 * 1024)
	if err != nil {
		t.Fatalf("arena.New: %v", err)
	}
	obj, err := a.AllocObject(arena.NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	kFirst, err := a.InternString("first")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	if err := a.ObjectSet(obj, kFirst, value.Int32(1)); err != nil {
		t.Fatalf("ObjectSet first: %v", err)
	}
	kTemp, err := a.InternString("temp")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	// Churn 70,000 insert/delete cycles (> 65,535 uint16 limit).
	for i := 0; i < 70000; i++ {
		if err := a.ObjectSet(obj, kTemp, value.Int32(int32(i))); err != nil {
			t.Fatalf("ObjectSet temp %d: %v", i, err)
		}
		if !a.ObjectDelete(obj, kTemp) {
			t.Fatalf("ObjectDelete temp %d returned false", i)
		}
	}
	kLast, err := a.InternString("last")
	if err != nil {
		t.Fatalf("InternString: %v", err)
	}
	if err := a.ObjectSet(obj, kLast, value.Int32(2)); err != nil {
		t.Fatalf("ObjectSet last: %v", err)
	}
	keys := a.ObjectKeys(obj)
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(keys))
	}
	if got0, got1 := a.ReadString(keys[0]), a.ReadString(keys[1]); got0 != "first" || got1 != "last" {
		t.Fatalf("insertion order broken after >65535 ops: got [%q, %q], want [\"first\", \"last\"]", got0, got1)
	}
}

func BenchmarkArenaClone(b *testing.B) {
	// Build a realistic 32 KiB base image inside a 4 MiB arena limit.
	base, err := arena.New(4 * 1024 * 1024)
	if err != nil {
		b.Fatalf("arena.New: %v", err)
	}
	rootObj, err := base.AllocObject(arena.NullOffset)
	if err != nil {
		b.Fatalf("AllocObject: %v", err)
	}
	base.SetRoot(arena.RootUser0, rootObj)
	for i := 0; i < 200; i++ {
		k, err := base.InternString(fmt.Sprintf("builtin_%d", i))
		if err != nil {
			b.Fatalf("InternString: %v", err)
		}
		if err := base.ObjectSet(rootObj, k, value.Int32(int32(i))); err != nil {
			b.Fatalf("ObjectSet: %v", err)
		}
	}
	base.SealBaseImage()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c := base.Clone()
		_ = c.UsedBytes()
	}
}

func BenchmarkGC_DenseObjectGraph(b *testing.B) {
	// Construct a dense live graph of 1,000 linked objects plus dead garbage so
	// Pass 3 (pointer remapping) exercises forwarding lookup heavily.
	a, err := arena.New(8 * 1024 * 1024)
	if err != nil {
		b.Fatalf("arena.New: %v", err)
	}
	kNext, _ := a.InternString("next")
	kVal, _ := a.InternString("val")
	a.SealBaseImage()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// Allocate dead prefix so live cells must slide and remap.
		for g := 0; g < 100; g++ {
			_, _ = a.AllocObject(arena.NullOffset)
		}
		var head uint32
		for n := 0; n < 500; n++ {
			o, err := a.AllocObject(arena.NullOffset)
			if err != nil {
				b.Fatalf("AllocObject: %v", err)
			}
			_ = a.ObjectSet(o, kVal, value.Int32(int32(n)))
			if head != arena.NullOffset {
				_ = a.ObjectSet(o, kNext, value.ObjectRef(head))
			}
			head = o
		}
		a.SetRoot(arena.RootUser0, head)
		b.StartTimer()
		a.Collect(nil, nil)
		b.StopTimer()
		// Clear root and reclaim for next iteration.
		a.SetRoot(arena.RootUser0, arena.NullOffset)
		a.Collect(nil, nil)
	}
}

func BenchmarkGC_HighMortality(b *testing.B) {
	a, err := arena.New(4 * 1024 * 1024)
	if err != nil {
		b.Fatalf("arena.New: %v", err)
	}
	a.SealBaseImage()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// 95% garbage, 5% surviving cells.
		surv, err := a.AllocArray(64)
		if err != nil {
			b.Fatalf("AllocArray: %v", err)
		}
		a.SetRoot(arena.RootUser0, surv)
		for g := 0; g < 1000; g++ {
			s, err := a.AllocString("ephemeral-payload-0123456789")
			if err != nil {
				b.Fatalf("AllocString: %v", err)
			}
			if g%20 == 0 {
				_, _ = a.ArrayPush(surv, value.StringRef(s))
			}
		}
		b.StartTimer()
		a.Collect(nil, nil)
		b.StopTimer()
		a.SetRoot(arena.RootUser0, arena.NullOffset)
		a.Collect(nil, nil)
	}
}
