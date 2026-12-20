package arena

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

func TestNewAndAlignment(t *testing.T) {
	if _, err := New(1024); err == nil {
		t.Fatalf("expected error for memoryLimit below MinMemoryLimit")
	}

	a, err := New(8195) // rounds down to 8192
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if a.LimitBytes() != 8192 {
		t.Fatalf("LimitBytes = %d, want 8192", a.LimitBytes())
	}
	if a.CellKindOf(RootsOffset) != KindRoots {
		t.Fatalf("offset 0 kind = %d, want KindRoots", a.CellKindOf(RootsOffset))
	}
	if a.UsedBytes() != rootsCellSize || a.BaseEnd() != rootsCellSize {
		t.Fatalf("initial top=%d baseEnd=%d, want %d", a.UsedBytes(), a.BaseEnd(), rootsCellSize)
	}
	if Align8(0) != 0 || Align8(1) != 8 || Align8(8) != 8 || Align8(9) != 16 {
		t.Fatalf("Align8 failed")
	}
}

func TestStringsAndAtomInterning(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	s1, err := a.AllocString("hello, libcm!")
	if err != nil {
		t.Fatalf("AllocString: %v", err)
	}
	if s1 == NullOffset || s1%8 != 0 {
		t.Fatalf("invalid offset %d", s1)
	}
	if got := a.ReadString(s1); got != "hello, libcm!" {
		t.Fatalf("ReadString = %q", got)
	}
	if a.StringLen(s1) != uint32(len("hello, libcm!")) {
		t.Fatalf("StringLen mismatch")
	}

	// Interning deduplicates and grows the atom table across multiple rehashes.
	offsets := make(map[string]uint32)
	for i := 0; i < 120; i++ {
		k := fmt.Sprintf("prop_key_%03d", i)
		off, err := a.InternString(k)
		if err != nil {
			t.Fatalf("InternString(%q): %v", k, err)
		}
		offsets[k] = off
	}
	if a.AtomCount() != 120 {
		t.Fatalf("AtomCount = %d, want 120", a.AtomCount())
	}
	for k, wantOff := range offsets {
		gotOff, err := a.InternString(k)
		if err != nil {
			t.Fatalf("re-InternString(%q): %v", k, err)
		}
		if gotOff != wantOff {
			t.Fatalf("InternString(%q) returned %d, want deduplicated %d", k, gotOff, wantOff)
		}
		if a.ReadString(gotOff) != k {
			t.Fatalf("ReadString mismatch for %q", k)
		}
	}
}

func TestValueArrayAndByteArray(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	va, err := a.AllocValueArray(4)
	if err != nil {
		t.Fatalf("AllocValueArray: %v", err)
	}
	if a.ValueArrayLen(va) != 4 || a.ValueArrayCap(va) != 4 {
		t.Fatalf("unexpected ValueArray len/cap")
	}
	a.ValueArraySet(va, 0, value.Int32(10))
	a.ValueArraySet(va, 1, value.Number(3.5))
	a.ValueArraySet(va, 2, value.Bool(true))
	a.ValueArraySet(va, 3, value.Null())
	if a.ValueArrayGet(va, 0).AsInt32() != 10 || a.ValueArrayGet(va, 1).AsFloat64() != 3.5 ||
		!a.ValueArrayGet(va, 2).AsBool() || !a.ValueArrayGet(va, 3).IsNull() {
		t.Fatalf("ValueArray get/set mismatch")
	}

	raw := []byte{0x01, 0x02, 0xFE, 0xFF, 0x42}
	ba, err := a.AllocByteArray(raw)
	if err != nil {
		t.Fatalf("AllocByteArray: %v", err)
	}
	if a.ByteArrayLen(ba) != uint32(len(raw)) || !bytes.Equal(a.ReadByteArray(ba), raw) {
		t.Fatalf("ByteArray round-trip mismatch")
	}
}

func TestDenseArrayGrowthAndHoles(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	arr, err := a.AllocArray(0)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	for i := int32(0); i < 50; i++ {
		n, err := a.ArrayPush(arr, value.Int32(i*2))
		if err != nil {
			t.Fatalf("ArrayPush(%d): %v", i, err)
		}
		if n != uint32(i+1) {
			t.Fatalf("ArrayPush len = %d, want %d", n, i+1)
		}
	}
	if a.ArrayLen(arr) != 50 {
		t.Fatalf("ArrayLen = %d, want 50", a.ArrayLen(arr))
	}
	for i := uint32(0); i < 50; i++ {
		if got := a.ArrayGet(arr, i).AsInt32(); got != int32(i*2) {
			t.Fatalf("ArrayGet(%d) = %d, want %d", i, got, i*2)
		}
	}

	// Sparse set creates holes that read back as undefined.
	if err := a.ArraySet(arr, 60, value.Int32(999)); err != nil {
		t.Fatalf("ArraySet(60): %v", err)
	}
	if a.ArrayLen(arr) != 61 {
		t.Fatalf("ArrayLen = %d, want 61", a.ArrayLen(arr))
	}
	if !a.ArrayGet(arr, 55).IsUndefined() {
		t.Fatalf("hole at index 55 must read as Undefined")
	}
	if a.ArrayGet(arr, 60).AsInt32() != 999 {
		t.Fatalf("ArrayGet(60) = %d, want 999", a.ArrayGet(arr, 60).AsInt32())
	}
	if !a.ArrayGet(arr, 100).IsUndefined() {
		t.Fatalf("out-of-bounds ArrayGet must return Undefined")
	}
}

func TestObjectCRUDRehashDeleteAndOrder(t *testing.T) {
	a, err := New(128 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	proto, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject proto: %v", err)
	}
	obj, err := a.AllocObject(proto)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	if a.ObjectProto(obj) != proto {
		t.Fatalf("ObjectProto mismatch")
	}

	// Insert 40 keys (triggers multiple PropTable rehashes).
	var wantKeys []string
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("k_%02d", i)
		atom, err := a.InternString(name)
		if err != nil {
			t.Fatalf("InternString: %v", err)
		}
		if err := a.ObjectSet(obj, atom, value.Int32(int32(i))); err != nil {
			t.Fatalf("ObjectSet(%s): %v", name, err)
		}
		wantKeys = append(wantKeys, name)
	}

	// Update an existing key; insertion order must NOT change.
	k5, _ := a.InternString("k_05")
	if err := a.ObjectSet(obj, k5, value.Int32(555)); err != nil {
		t.Fatalf("ObjectSet update: %v", err)
	}
	if v, ok := a.ObjectGet(obj, k5); !ok || v.AsInt32() != 555 {
		t.Fatalf("ObjectGet(k_05) = (%v, %v), want 555", v, ok)
	}

	// Delete every even key and verify remaining keys stay intact and ordered.
	var remaining []string
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("k_%02d", i)
		atom, _ := a.InternString(name)
		if i%2 == 0 {
			if !a.ObjectDelete(obj, atom) {
				t.Fatalf("ObjectDelete(%s) returned false", name)
			}
			if a.ObjectHas(obj, atom) {
				t.Fatalf("ObjectHas(%s) still true after delete", name)
			}
		} else {
			remaining = append(remaining, name)
		}
	}
	if a.ObjectDelete(obj, k5) {
		// Delete k_05 too to verify re-insertion moves it to the end.
		if a.ObjectHas(obj, k5) {
			t.Fatalf("k_05 still present")
		}
		if err := a.ObjectSet(obj, k5, value.Int32(777)); err != nil {
			t.Fatalf("re-insert k_05: %v", err)
		}
		// Remove k_05 from middle of remaining and append to end.
		filtered := remaining[:0]
		for _, r := range remaining {
			if r != "k_05" {
				filtered = append(filtered, r)
			}
		}
		remaining = append(filtered, "k_05")
	}

	gotKeyAtoms := a.ObjectKeys(obj)
	if len(gotKeyAtoms) != len(remaining) {
		t.Fatalf("ObjectKeys len = %d, want %d", len(gotKeyAtoms), len(remaining))
	}
	for i, kOff := range gotKeyAtoms {
		if got := a.ReadString(kOff); got != remaining[i] {
			t.Fatalf("ObjectKeys[%d] = %q, want %q", i, got, remaining[i])
		}
	}
}

func TestBoxCellAndVMCellsAcrossGC(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Allocate garbage first so live cells MUST slide downward on GC.
	for i := 0; i < 50; i++ {
		if _, err := a.AllocString("dead_garbage_string_before_live_cells"); err != nil {
			t.Fatalf("AllocString garbage: %v", err)
		}
	}

	payloadStr, _ := a.AllocString("captured_value")
	box, _ := a.AllocBoxCell(value.StringRef(payloadStr))
	if a.BoxGet(box).RefOffset() != payloadStr {
		t.Fatalf("BoxGet mismatch")
	}

	fnName, _ := a.InternString("myFunc")
	bc, _ := a.AllocByteArray([]byte{0x10, 0x20, 0x30})
	consts, _ := a.AllocValueArray(1)
	a.ValueArraySet(consts, 0, value.StringRef(payloadStr))
	lines, _ := a.AllocByteArray([]byte{1, 2, 3})
	ft, _ := a.AllocFuncTemplate(fnName, bc, consts, lines, 2, 4, 1, 0)

	upvals, _ := a.AllocValueArray(1)
	a.ValueArraySet(upvals, 0, value.InternalRef(box))
	cl, _ := a.AllocClosure(ft, upvals, NullOffset)

	frame, _ := a.AllocFrameSlice(2)
	a.FrameSliceSet(frame, 0, value.ObjectRef(cl))
	a.FrameSliceSet(frame, 1, value.InternalRef(box))

	hcArgs, _ := a.AllocValueArray(1)
	a.ValueArraySet(hcArgs, 0, value.Int32(42))
	hcPromise, _ := a.AllocObject(NullOffset)
	hc, _ := a.AllocHostCall(7, fnName, hcArgs, hcPromise, 1)

	usedBefore := a.UsedBytes()
	a.Collect([]uint32{frame, hc}, func(remap func(uint32) uint32) {
		frame = remap(frame)
		hc = remap(hc)
	})
	if a.UsedBytes() >= usedBefore {
		t.Fatalf("expected GC to reclaim garbage: before=%d after=%d", usedBefore, a.UsedBytes())
	}

	// Verify all remapped handles and payloads remain intact.
	cl2 := a.FrameSliceGet(frame, 0).RefOffset()
	box2 := a.FrameSliceGet(frame, 1).RefOffset()
	if a.ReadString(a.BoxGet(box2).RefOffset()) != "captured_value" {
		t.Fatalf("BoxCell string corrupted after GC")
	}
	ft2, up2, _ := a.ClosureHandles(cl2)
	if a.ValueArrayGet(up2, 0).RefOffset() != box2 {
		t.Fatalf("Closure upvalue remap mismatch")
	}
	name2, bc2, consts2, _ := a.FuncTemplateHandles(ft2)
	if a.ReadString(name2) != "myFunc" {
		t.Fatalf("FuncTemplate name corrupted: %q", a.ReadString(name2))
	}
	if !bytes.Equal(a.ReadByteArray(bc2), []byte{0x10, 0x20, 0x30}) {
		t.Fatalf("FuncTemplate bytecode corrupted")
	}
	if a.ReadString(a.ValueArrayGet(consts2, 0).RefOffset()) != "captured_value" {
		t.Fatalf("FuncTemplate constant corrupted")
	}
	hcName2, hcArgs2, _ := a.HostCallHandles(hc)
	if a.ReadString(hcName2) != "myFunc" || a.ValueArrayGet(hcArgs2, 0).AsInt32() != 42 {
		t.Fatalf("HostCall corrupted after GC")
	}
}

func TestSealBaseImageAndCloneIsolation(t *testing.T) {
	base, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	globalObj, err := base.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	base.SetRoot(RootGlobalObject, globalObj)
	versionKey, _ := base.InternString("version")
	versionVal, _ := base.AllocString("1.0.0")
	if err := base.ObjectSet(globalObj, versionKey, value.StringRef(versionVal)); err != nil {
		t.Fatalf("ObjectSet: %v", err)
	}
	base.SealBaseImage()
	sealedEnd := base.BaseEnd()

	c1 := base.Clone()
	c2 := base.Clone()

	// Allocate garbage and dynamic data in c1, mutate sealed globalObj to point to dynamic cell.
	for i := 0; i < 40; i++ {
		_, _ = c1.AllocString("clone1_garbage_padding_bytes")
	}
	dynKey, _ := c1.InternString("dynamic")
	dynVal, _ := c1.AllocString("hello_from_c1")
	if err := c1.ObjectSet(c1.GetRoot(RootGlobalObject), dynKey, value.StringRef(dynVal)); err != nil {
		t.Fatalf("c1 ObjectSet: %v", err)
	}
	c1.Collect(nil, nil)

	// Sealed globalObj must not have moved.
	if c1.GetRoot(RootGlobalObject) != globalObj || c1.BaseEnd() != sealedEnd {
		t.Fatalf("sealed base image moved during GC")
	}
	// Dynamic reference stored on sealed globalObj must survive compaction intact!
	dynKeyAfter, _ := c1.InternString("dynamic")
	gotDyn, ok := c1.ObjectGet(globalObj, dynKeyAfter)
	if !ok || c1.ReadString(gotDyn.RefOffset()) != "hello_from_c1" {
		t.Fatalf("dynamic prop on sealed object lost after GC: ok=%v", ok)
	}

	// c2 must remain completely isolated from c1's mutations.
	dynKeyC2, _ := c2.InternString("dynamic")
	if c2.ObjectHas(c2.GetRoot(RootGlobalObject), dynKeyC2) {
		t.Fatalf("c2 observed mutation from c1")
	}
	vC2, ok := c2.ObjectGet(c2.GetRoot(RootGlobalObject), versionKey)
	if !ok || c2.ReadString(vC2.RefOffset()) != "1.0.0" {
		t.Fatalf("c2 base image property corrupted")
	}
}

func TestGCStressSmallLimit(t *testing.T) {
	// 64 KiB arena allocating far more than 64 KiB of temporary objects/strings/arrays.
	const limit = 64 * 1024
	a, err := New(limit)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Rooted live graph with cyclic reference + array + interned keys.
	rootObj, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	a.SetRoot(RootGlobalObject, rootObj)

	selfKey, err := a.InternString("self")
	if err != nil {
		t.Fatalf("InternString(self): %v", err)
	}
	arrKey, err := a.InternString("items")
	if err != nil {
		t.Fatalf("InternString(items): %v", err)
	}
	tagKey, err := a.InternString("tag")
	if err != nil {
		t.Fatalf("InternString(tag): %v", err)
	}

	// Cycle: rootObj.self = rootObj
	if err := a.ObjectSet(rootObj, selfKey, value.ObjectRef(rootObj)); err != nil {
		t.Fatalf("ObjectSet(self): %v", err)
	}
	liveArr, err := a.AllocArray(8)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	for i := 0; i < 16; i++ {
		s, err := a.AllocString(fmt.Sprintf("live_item_%02d", i))
		if err != nil {
			t.Fatalf("AllocString live: %v", err)
		}
		if _, err := a.ArrayPush(liveArr, value.StringRef(s)); err != nil {
			t.Fatalf("ArrayPush live: %v", err)
		}
	}
	if err := a.ObjectSet(rootObj, arrKey, value.ObjectRef(liveArr)); err != nil {
		t.Fatalf("ObjectSet(items): %v", err)
	}
	tagStr, err := a.AllocString("persistent_marker")
	if err != nil {
		t.Fatalf("AllocString tag: %v", err)
	}
	if err := a.ObjectSet(rootObj, tagKey, value.StringRef(tagStr)); err != nil {
		t.Fatalf("ObjectSet(tag): %v", err)
	}

	// Allocate ~2 MiB of transient garbage inside a 64 KiB arena, collecting at safepoints.
	const iterations = 2000
	for i := 0; i < iterations; i++ {
		if a.GCPending() {
			a.Collect(nil, nil)
		}
		// Allocate temporary string, object, and array via safepoint AllocWithGC.
		_, err := a.AllocWithGC(nil, nil, func() (uint32, error) {
			s, err := a.AllocString(fmt.Sprintf("transient_payload_%06d_padding_0123456789abcdef", i))
			if err != nil {
				return NullOffset, err
			}
			tmpObj, err := a.AllocObject(NullOffset)
			if err != nil {
				return NullOffset, err
			}
			tmpKey, err := a.InternString("tag") // already interned -> 0 alloc
			if err != nil {
				return NullOffset, err
			}
			if err := a.ObjectSet(tmpObj, tmpKey, value.StringRef(s)); err != nil {
				return NullOffset, err
			}
			tmpArr, err := a.AllocArray(4)
			if err != nil {
				return NullOffset, err
			}
			if _, err := a.ArrayPush(tmpArr, value.ObjectRef(tmpObj)); err != nil {
				return NullOffset, err
			}
			return tmpArr, nil
		})
		if err != nil {
			t.Fatalf("iteration %d failed unexpectedly: %v (used=%d/%d, gc=%d)",
				i, err, a.UsedBytes(), a.LimitBytes(), a.GCCount())
		}
	}

	if a.GCCount() == 0 {
		t.Fatalf("expected multiple GC cycles during stress test")
	}

	// Force one final collection and verify entire live graph & atom table are 100% intact.
	a.Collect(nil, nil)
	if a.UsedBytes() > limit/4 {
		t.Fatalf("dead memory not reclaimed: used=%d, limit=%d", a.UsedBytes(), limit)
	}

	liveRoot := a.GetRoot(RootGlobalObject)
	selfKeyNow, err := a.InternString("self")
	if err != nil {
		t.Fatalf("InternString(self) after GC: %v", err)
	}
	arrKeyNow, _ := a.InternString("items")
	tagKeyNow, _ := a.InternString("tag")

	if a.AtomCount() != 3 {
		t.Fatalf("AtomCount = %d, want 3", a.AtomCount())
	}

	vSelf, ok := a.ObjectGet(liveRoot, selfKeyNow)
	if !ok || !vSelf.IsObject() || vSelf.RefOffset() != liveRoot {
		t.Fatalf("cyclic self reference corrupted after GC")
	}
	vTag, ok := a.ObjectGet(liveRoot, tagKeyNow)
	if !ok || a.ReadString(vTag.RefOffset()) != "persistent_marker" {
		t.Fatalf("tag property corrupted after GC")
	}
	vArr, ok := a.ObjectGet(liveRoot, arrKeyNow)
	if !ok || !vArr.IsObject() {
		t.Fatalf("items array reference corrupted after GC")
	}
	arrOff := vArr.RefOffset()
	if a.ArrayLen(arrOff) != 16 {
		t.Fatalf("ArrayLen = %d, want 16", a.ArrayLen(arrOff))
	}
	for i := uint32(0); i < 16; i++ {
		elem := a.ArrayGet(arrOff, i)
		want := fmt.Sprintf("live_item_%02d", i)
		if !elem.IsString() || a.ReadString(elem.RefOffset()) != want {
			t.Fatalf("ArrayGet(%d) = %q, want %q", i, a.ReadString(elem.RefOffset()), want)
		}
	}
}

func TestHardMemoryLimitOOM(t *testing.T) {
	const limit = 16 * 1024
	a, err := New(limit)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	liveArr, err := a.AllocArray(16)
	if err != nil {
		t.Fatalf("AllocArray: %v", err)
	}
	a.SetRoot(RootUser0, liveArr)

	// Retain every allocated 256-byte string inside liveArr until hard OOM is hit.
	payload := string(bytes.Repeat([]byte("A"), 256))
	var hitOOM bool
	for i := 0; i < 500; i++ {
		_, err := a.AllocWithGC(nil, nil, func() (uint32, error) {
			s, err := a.AllocString(payload)
			if err != nil {
				return NullOffset, err
			}
			if _, err := a.ArrayPush(a.GetRoot(RootUser0), value.StringRef(s)); err != nil {
				return NullOffset, err
			}
			return s, nil
		})
		if err != nil {
			if !errors.Is(err, libcm.ErrOutOfMemory) {
				t.Fatalf("expected libcm.ErrOutOfMemory, got %v", err)
			}
			hitOOM = true
			break
		}
	}

	if !hitOOM {
		t.Fatalf("expected hard memoryLimit OOM, but loop completed without error")
	}
	if a.GCCount() == 0 {
		t.Fatalf("expected AllocWithGC to run at least one GC before returning ErrOutOfMemory")
	}
	if a.UsedBytes() > limit {
		t.Fatalf("UsedBytes %d exceeded hard limit %d", a.UsedBytes(), limit)
	}
	if len(a.buf) > limit {
		t.Fatalf("backing buffer len %d exceeded hard limit %d", len(a.buf), limit)
	}

	// Verify previously retained items remain completely intact after OOM.
	arrOff := a.GetRoot(RootUser0)
	n := a.ArrayLen(arrOff)
	if n == 0 {
		t.Fatalf("expected non-empty retained array before OOM")
	}
	for i := uint32(0); i < n; i++ {
		v := a.ArrayGet(arrOff, i)
		if !v.IsString() || a.ReadString(v.RefOffset()) != payload {
			t.Fatalf("retained element %d corrupted after OOM", i)
		}
	}
}

func TestRebuildBaseCardsNearUint32Limit(t *testing.T) {
	for _, end := range []uint32{0xfffffe00, 0xffffff00, 0xffffff08, 0xfffffff8} {
		t.Run(fmt.Sprintf("%x", end), func(t *testing.T) {
			a := &Arena{buf: make([]byte, rootsCellSize+CellHeaderSize), baseEnd: end}
			binary.LittleEndian.PutUint32(a.buf[rootsCellSize+4:], end-rootsCellSize)
			a.rebuildBaseCards()
			want := int((uint64(end) + 511) >> baseCardShift)
			if len(a.baseCardFirstCell) != want || a.baseCardFirstCell[want-1] != rootsCellSize {
				t.Fatalf("cards len=%d, want %d with last cell %d", len(a.baseCardFirstCell), want, rootsCellSize)
			}
		})
	}
}

func TestCollectFinalizerBudgetFailureIsAtomic(t *testing.T) {
	a, _ := New(8192)
	cb, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := a.AllocFinalizationRegistry(value.ObjectRef(cb), 8)
	if err != nil {
		t.Fatal(err)
	}
	target, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	if !a.FinRegRegister(reg, value.ObjectRef(target), value.Int32(0), value.Undefined()) {
		t.Fatal("failed to register initial target")
	}
	if err := a.Collect([]uint32{reg}, nil); err != nil {
		t.Fatal(err)
	}
	if len(a.pendingFinalizers()) != 1 {
		t.Fatal("initial finalizer was not queued")
	}

	target, err = a.AllocObject(NullOffset)
	if err != nil {
		t.Fatal(err)
	}
	for i := int32(1); i <= 8; i++ {
		if !a.FinRegRegister(reg, value.ObjectRef(target), value.Int32(i), value.Undefined()) {
			t.Fatal("failed to register another target")
		}
	}
	filler, err := a.AllocZeroByteArray(a.RemainingBytes() - 32)
	if err != nil {
		t.Fatal(err)
	}
	before := a.ExportSnapshot()
	queued := a.pendingFinalizers()[0]
	for i := 0; i < 2; i++ {
		err := a.Collect([]uint32{reg, filler}, func(func(uint32) uint32) {
			t.Fatal("failed collection attempted to remap external roots")
		})
		if !errors.Is(err, libcm.ErrOutOfMemory) {
			t.Fatalf("attempt %d: got %v, want ErrOutOfMemory", i, err)
		}
		if !reflect.DeepEqual(a.ExportSnapshot(), before) ||
			len(a.pendingFinalizers()) != 1 || a.pendingFinalizers()[0] != queued {
			t.Fatal("failed collection modified the heap or queue")
		}
	}
	if _, err := RestoreSnapshot(before); err != nil {
		t.Fatalf("snapshot with live registrations failed validation: %v", err)
	}

	// Letting the filler die makes space. The original queue and new batch
	// are both still available, in order and without duplicates.
	if err := a.Collect([]uint32{reg}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(a.pendingFinalizers()); got != 9 {
		t.Fatalf("recovered %d callbacks, want 9", got)
	}
	if a.UsedBytes()+uint32(cap(a.gcFinalizers))*pendingFinalizerBytes > a.LimitBytes() {
		t.Fatal("pending storage exceeds the available budget")
	}
	for i := int32(0); i <= 8; i++ {
		if got := a.PopFinalizer().HeldValue; got != value.Int32(i) {
			t.Fatalf("popped %v, want %d", got, i)
		}
	}
}

func TestResetFromBasePreservesFinalizers(t *testing.T) {
	src, _ := New(8192)
	dst, _ := New(8192)
	entries := []pendingFinalizer{
		{FinalizerEntry: FinalizerEntry{Callback: value.Undefined(), HeldValue: value.Null()}},
		{FinalizerEntry: FinalizerEntry{Callback: value.Null(), HeldValue: value.Undefined()}},
	}
	src.gcFinalizers = append(src.gcFinalizers, entries...)
	dst.gcFinalizers = append(dst.gcFinalizers, pendingFinalizer{})
	for _, target := range []*Arena{dst, src} {
		if err := target.ResetFromBase(src, src.limit); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(target.gcFinalizers, entries) {
			t.Fatalf("finalizers = %v, want %v", target.gcFinalizers, entries)
		}
	}
	dst.gcFinalizers[0] = pendingFinalizer{}
	if !reflect.DeepEqual(src.gcFinalizers, entries) {
		t.Fatal("destination aliases source finalizers")
	}
}

func TestObjectKeysLimited(t *testing.T) {
	a, err := New(128 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	obj, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}

	internalAtom, err := a.InternString("\x00slot")
	if err != nil {
		t.Fatalf("InternString internal: %v", err)
	}
	if err := a.ObjectSet(obj, internalAtom, value.Int32(1)); err != nil {
		t.Fatalf("ObjectSet internal: %v", err)
	}

	hiddenAtom, err := a.InternString("hidden")
	if err != nil {
		t.Fatalf("InternString hidden: %v", err)
	}
	if err := a.ObjectDefineProp(obj, hiddenAtom, value.Int32(2), 0); err != nil {
		t.Fatalf("ObjectDefineProp hidden: %v", err)
	}

	const total = 200
	for i := 0; i < total; i++ {
		atom, err := a.InternString(fmt.Sprintf("k_%03d", i))
		if err != nil {
			t.Fatalf("InternString(%d): %v", i, err)
		}
		if err := a.ObjectSet(obj, atom, value.Int32(int32(i))); err != nil {
			t.Fatalf("ObjectSet(%d): %v", i, err)
		}
	}

	readKeys := func(atoms []uint32) []string {
		out := make([]string, len(atoms))
		for i, k := range atoms {
			out[i] = a.ReadString(k)
		}
		return out
	}

	if got := readKeys(a.ObjectKeysEnumerableLimited(obj, 3, true)); !reflect.DeepEqual(got, []string{"k_000", "k_001", "k_002", "k_003"}) {
		t.Fatalf("ObjectKeysEnumerableLimited(3, true) = %v, want [k_000 k_001 k_002 k_003]", got)
	}
	if got := readKeys(a.ObjectKeysEnumerableLimited(obj, 0, true)); !reflect.DeepEqual(got, []string{"k_000"}) {
		t.Fatalf("ObjectKeysEnumerableLimited(0, true) = %v, want [k_000]", got)
	}
	if got := readKeys(a.ObjectKeysLimited(obj, 2, true)); !reflect.DeepEqual(got, []string{"hidden", "k_000", "k_001"}) {
		t.Fatalf("ObjectKeysLimited(2, true) = %v, want [hidden k_000 k_001]", got)
	}
	if got := readKeys(a.ObjectKeysLimited(obj, 2, false)); !reflect.DeepEqual(got, []string{"\x00slot", "hidden", "k_000"}) {
		t.Fatalf("ObjectKeysLimited(2, false) = %v, want [\\x00slot hidden k_000]", got)
	}
	if got := a.ObjectKeysEnumerableLimited(obj, -1, true); len(got) != total {
		t.Fatalf("ObjectKeysEnumerableLimited(-1, true) len = %d, want %d", len(got), total)
	}
}

func TestGCZealMovesLiveCellsAndRespectsLimit(t *testing.T) {
	a, err := New(8192)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	base, err := a.AllocString("sealed-base")
	if err != nil {
		t.Fatalf("AllocString(base): %v", err)
	}
	a.SealBaseImage()

	// Disabled (zeal=0) must not trigger spurious OOMs or move cells when no garbage exists.
	s1, err := a.AllocString("alpha")
	if err != nil {
		t.Fatalf("AllocString(alpha): %v", err)
	}
	a.SetRoot(RootUser0, s1)
	beforeOff := a.GetRoot(RootUser0)
	a.Collect(nil, nil)
	if got := a.GetRoot(RootUser0); got != beforeOff {
		t.Fatalf("zeal=0 moved live cell without garbage: before=%d after=%d", beforeOff, got)
	}

	// Enable zeal=1: allocation triggers OOM, Collect shifts live cells by +16 then -16.
	a.SetGCZeal(1)
	if _, err := a.AllocString("beta"); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected zeal ErrOutOfMemory, got %v", err)
	}
	a.Collect(nil, nil)
	afterOdd := a.GetRoot(RootUser0)
	if afterOdd != beforeOff+16 {
		t.Fatalf("odd zeal GC did not shift live cell by +16: before=%d after=%d", beforeOff, afterOdd)
	}
	if a.ReadString(afterOdd) != "alpha" {
		t.Fatalf("ReadString after +16 shift = %q, want %q", a.ReadString(afterOdd), "alpha")
	}
	if a.ReadString(base) != "sealed-base" {
		t.Fatalf("base string corrupted: %q", a.ReadString(base))
	}
	// Retry after Collect must succeed (including multi-alloc methods).
	obj, err := a.AllocObjectWithPropCap(NullOffset, 4)
	if err != nil {
		t.Fatalf("post-Collect AllocObjectWithPropCap retry failed: %v", err)
	}
	a.SetRoot(RootUser1, obj)

	// Next allocation triggers zeal OOM again, and even zeal GC shifts back down by -16.
	if _, err := a.AllocString("gamma"); !errors.Is(err, libcm.ErrOutOfMemory) {
		t.Fatalf("expected second zeal ErrOutOfMemory, got %v", err)
	}
	a.Collect(nil, nil)
	afterEven := a.GetRoot(RootUser0)
	if afterEven != beforeOff {
		t.Fatalf("even zeal GC did not shift live cell back by -16: before=%d after=%d", afterOdd, afterEven)
	}
	if a.ReadString(afterEven) != "alpha" {
		t.Fatalf("ReadString after -16 shift = %q, want %q", a.ReadString(afterEven), "alpha")
	}
	if a.CellKindOf(a.GetRoot(RootUser1)) != KindObject {
		t.Fatalf("RootUser1 kind = %v, want KindObject", a.CellKindOf(a.GetRoot(RootUser1)))
	}

	// Verify snapshot validation accepts an arena with a KindFree zeal pad cell.
	a.Collect(nil, nil) // inserts 16-byte KindFree pad at baseEnd
	snap := a.ExportSnapshot()
	if _, err := RestoreSnapshot(snap); err != nil {
		t.Fatalf("RestoreSnapshot with KindFree pad failed: %v", err)
	}
}

func TestFNV1aStringUnrollBitIdentical(t *testing.T) {
	scalar := func(s string) uint32 {
		var h uint32 = 2166136261
		for i := 0; i < len(s); i++ {
			h ^= uint32(s[i])
			h *= 16777619
		}
		return h
	}
	buf := make([]byte, 64)
	for i := range buf {
		buf[i] = byte(i*37 + 13)
	}
	for n := 0; n <= 64; n++ {
		s := string(buf[:n])
		got := fnv1aString(s)
		want := scalar(s)
		if got != want {
			t.Fatalf("len=%d: fnv1aString=0x%08x, scalar=0x%08x", n, got, want)
		}
	}
}

func TestStrFlagInternedAndZeroCopyCellHelpers(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s1, err := a.AllocString("hello_world")
	if err != nil {
		t.Fatalf("AllocString: %v", err)
	}
	if (a.CellFlagsOf(s1) & StrFlagInterned) != 0 {
		t.Fatalf("AllocString unexpectedly set StrFlagInterned")
	}
	if _, ok := a.FindInternedCell(s1); ok {
		t.Fatalf("FindInternedCell unexpectedly hit before intern")
	}
	atom1, err := a.InternStringCell(s1)
	if err != nil {
		t.Fatalf("InternStringCell: %v", err)
	}
	if atom1 != s1 {
		t.Fatalf("InternStringCell returned %d, want original cell %d", atom1, s1)
	}
	if (a.CellFlagsOf(atom1) & StrFlagInterned) == 0 {
		t.Fatalf("InternStringCell did not set StrFlagInterned")
	}
	s2, err := a.AllocString("hello_world")
	if err != nil {
		t.Fatalf("AllocString s2: %v", err)
	}
	found, ok := a.FindInternedCell(s2)
	if !ok || found != atom1 {
		t.Fatalf("FindInternedCell(s2) = (%d, %v), want (%d, true)", found, ok, atom1)
	}
	atom2, err := a.InternStringCell(s2)
	if err != nil || atom2 != atom1 {
		t.Fatalf("InternStringCell(s2) = (%d, %v), want (%d, nil)", atom2, err, atom1)
	}
	if n, ascii := a.StringASCIILen(s1); !ascii || n != 11 {
		t.Fatalf("StringASCIILen(ascii) = (%d, %v), want (11, true)", n, ascii)
	}
	utf8Str, err := a.AllocString("olá_mundo_😀")
	if err != nil {
		t.Fatalf("AllocString utf8: %v", err)
	}
	if _, ascii := a.StringASCIILen(utf8Str); ascii {
		t.Fatalf("StringASCIILen(utf8) unexpectedly returned ascii=true")
	}

	// Verify base sealing prevents mutating flags of cells < baseEnd.
	uninternedBase, err := a.AllocString("uninterned_in_base")
	if err != nil {
		t.Fatalf("AllocString uninternedBase: %v", err)
	}
	a.SealBaseImage()
	if (a.CellFlagsOf(atom1) & StrFlagInterned) == 0 {
		t.Fatalf("StrFlagInterned lost after SealBaseImage")
	}
	gotBase, err := a.InternStringCell(uninternedBase)
	if err != nil || gotBase != uninternedBase {
		t.Fatalf("InternStringCell(uninternedBase) = (%d, %v), want (%d, nil)", gotBase, err, uninternedBase)
	}
	if a.CellFlagsOf(uninternedBase) != 0 {
		t.Fatalf("InternStringCell mutated header flags of base cell < baseEnd: 0x%x", a.CellFlagsOf(uninternedBase))
	}
}

func TestObjectDefinePropIfConfigurableAndUpdateWritable(t *testing.T) {
	a, err := New(64 * 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	obj, err := a.AllocObject(NullOffset)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	kA, err := a.InternString("a")
	if err != nil {
		t.Fatalf("InternString a: %v", err)
	}
	kB, err := a.InternString("b")
	if err != nil {
		t.Fatalf("InternString b: %v", err)
	}

	ok, err := a.ObjectDefinePropIfConfigurable(obj, kA, value.Int32(10), PropFlagDefault)
	if err != nil || !ok {
		t.Fatalf("define a: (%v, %v)", ok, err)
	}
	if !a.ObjectUpdateWritable(obj, kA, value.Int32(42)) {
		t.Fatalf("ObjectUpdateWritable(a) = false, want true")
	}
	if v, found := a.ObjectGet(obj, kA); !found || v != value.Int32(42) {
		t.Fatalf("ObjectGet(a) = (%v, %v), want (42, true)", v, found)
	}
	if a.ObjectUpdateWritable(obj, kB, value.Int32(1)) {
		t.Fatalf("ObjectUpdateWritable(absent b) = true, want false")
	}

	// Non-configurable, non-writable property must reject both helpers.
	if err := a.ObjectDefineProp(obj, kB, value.Int32(7), PropFlagEnumerable); err != nil {
		t.Fatalf("ObjectDefineProp b: %v", err)
	}
	if ok, err := a.ObjectDefinePropIfConfigurable(obj, kB, value.Int32(9), PropFlagDefault); err != nil || ok {
		t.Fatalf("ObjectDefinePropIfConfigurable(non-config b) = (%v, %v), want (false, nil)", ok, err)
	}
	if a.ObjectUpdateWritable(obj, kB, value.Int32(9)) {
		t.Fatalf("ObjectUpdateWritable(non-writable b) = true, want false")
	}
	if v, found := a.ObjectGet(obj, kB); !found || v != value.Int32(7) {
		t.Fatalf("ObjectGet(b) = (%v, %v), want (7, true)", v, found)
	}
}
