package snapshot_test

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func encodeValidA2Snapshot(t *testing.T, script string) (*vm.SnapshotState, []byte) {
	t.Helper()
	v, err := vm.New(libcm.DefaultConfig())
	if err != nil {
		t.Fatalf("vm.New: %v", err)
	}
	if err := v.RegisterAsyncHostFunc("hostPause"); err != nil {
		t.Fatalf("RegisterAsyncHostFunc: %v", err)
	}
	st, _, err := v.RunAsync(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil || st != vm.StatusIdle {
		t.Fatalf("RunAsync: st=%v err=%v", st, err)
	}
	blob, err := snapshot.Encode(v)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	enc, err := snapshot.Decode(blob)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return enc.State, blob
}

func assertCorruptRestore(t *testing.T, name string, st *vm.SnapshotState, script string) {
	t.Helper()
	blob, err := snapshot.EncodeState(st)
	if err != nil {
		t.Fatalf("%s: EncodeState: %v", name, err)
	}
	_, err = snapshot.Restore(blob, script, snapshot.RestoreOptions{
		Config: libcm.DefaultConfig(),
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("hostPause")
		},
	})
	if !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("%s: expected ErrSnapshotCorrupt, got %v", name, err)
	}
}

func findFirstCell(live []byte, kind arena.CellKind) (uint32, bool) {
	for off := uint32(0); off < uint32(len(live)); {
		k := arena.CellKind(live[off])
		sz := binary.LittleEndian.Uint32(live[off+4 : off+8])
		if k == kind {
			return off, true
		}
		if sz == 0 {
			break
		}
		off += sz
	}
	return 0, false
}

func findFirstObjectWithFlags(live []byte, flagMask uint16) (uint32, bool) {
	for off := uint32(0); off < uint32(len(live)); {
		k := arena.CellKind(live[off])
		flags := binary.LittleEndian.Uint16(live[off+2 : off+4])
		sz := binary.LittleEndian.Uint32(live[off+4 : off+8])
		if k == arena.KindObject && (flags&flagMask) == flagMask {
			return off, true
		}
		if sz == 0 {
			break
		}
		off += sz
	}
	return 0, false
}

func TestSnapshotRejectsCorruptBigIntAndInternalRefs(t *testing.T) {
	const script = `
		const z = 0n;
		const big = 0x1234n;
		await hostPause(1);
		return z + big;
	`

	// 1. KindBigInt with byteLen == 0 and sign == 1 (negative zero).
	st1, _ := encodeValidA2Snapshot(t, script)
	biZeroOff := uint32(0)
	for off := uint32(0); off < uint32(len(st1.Arena.LiveBytes)); {
		k := arena.CellKind(st1.Arena.LiveBytes[off])
		sz := binary.LittleEndian.Uint32(st1.Arena.LiveBytes[off+4 : off+8])
		if k == arena.KindBigInt && binary.LittleEndian.Uint32(st1.Arena.LiveBytes[off+8:off+12]) == 0 {
			biZeroOff = off
			break
		}
		off += sz
	}
	if biZeroOff == 0 {
		t.Fatal("failed to locate zero BigInt cell")
	}
	binary.LittleEndian.PutUint32(st1.Arena.LiveBytes[biZeroOff+12:biZeroOff+16], 1)
	assertCorruptRestore(t, "BigInt-negative-zero", st1, script)

	// 2. KindBigInt with non-canonical leading zero byte.
	st2, _ := encodeValidA2Snapshot(t, script)
	biNonZeroOff := uint32(0)
	for off := uint32(0); off < uint32(len(st2.Arena.LiveBytes)); {
		k := arena.CellKind(st2.Arena.LiveBytes[off])
		sz := binary.LittleEndian.Uint32(st2.Arena.LiveBytes[off+4 : off+8])
		if k == arena.KindBigInt && binary.LittleEndian.Uint32(st2.Arena.LiveBytes[off+8:off+12]) > 0 {
			biNonZeroOff = off
			break
		}
		off += sz
	}
	if biNonZeroOff == 0 {
		t.Fatal("failed to locate non-zero BigInt cell")
	}
	st2.Arena.LiveBytes[biNonZeroOff+16] = 0
	assertCorruptRestore(t, "BigInt-leading-zero", st2, script)

	// 3. TagInternal pointing to KindString in LastResult -> ErrSnapshotCorrupt.
	st3, _ := encodeValidA2Snapshot(t, script)
	strOff, ok := findFirstCell(st3.Arena.LiveBytes, arena.KindString)
	if !ok {
		t.Fatal("failed to locate KindString")
	}
	st3.LastResult = value.InternalRef(strOff)
	assertCorruptRestore(t, "TagInternal-to-String", st3, script)
}

func TestSnapshotRejectsCorruptBinaryViewsAndAsyncGenerator(t *testing.T) {
	const script = `
		const ab = new ArrayBuffer(16);
		const ta = new Uint32Array(ab, 4, 2);
		const dv = new DataView(ab, 4, 8);
		async function* ag() {
			const x = await hostPause(1);
			yield x;
		}
		const it = ag();
		const p = it.next();
		await hostPause(2);
		return ta.length + dv.byteLength + (await p).value;
	`

	// Helper to find PropTable entry offset for a given key atom inside an object.
	setObjProp := func(live []byte, objOff, keyAtom uint32, val value.Value) {
		ptOff := binary.LittleEndian.Uint32(live[objOff+12 : objOff+16])
		capVal := binary.LittleEndian.Uint32(live[ptOff+12 : ptOff+16])
		base := ptOff + 24
		for i := uint32(0); i < capVal; i++ {
			eOff := base + i*16
			k := binary.LittleEndian.Uint32(live[eOff : eOff+4])
			if k == keyAtom {
				binary.LittleEndian.PutUint64(live[eOff+8:eOff+16], uint64(val))
				return
			}
		}
		t.Fatalf("keyAtom %d not found in obj %d", keyAtom, objOff)
	}

	// 1. Tampered HotAtoms (point slotBufData to empty string "") -> ErrSnapshotCorrupt.
	stHot, _ := encodeValidA2Snapshot(t, script)
	stHot.HotAtoms[31] = stHot.HotAtoms[0]
	assertCorruptRestore(t, "tampered-HotAtoms", stHot, script)

	// 2. SuspendAsyncGenerator with out-of-range PromiseID -> ErrSnapshotCorrupt.
	stProm, _ := encodeValidA2Snapshot(t, script)
	foundAG := false
	for i := range stProm.Suspended {
		if stProm.Suspended[i].Present && stProm.Suspended[i].Kind == uint8(vm.SuspendAsyncGenerator) {
			stProm.Suspended[i].PromiseID = 9999
			foundAG = true
		}
	}
	if !foundAG {
		t.Fatal("failed to locate SuspendAsyncGenerator frame")
	}
	assertCorruptRestore(t, "AsyncGen-bad-PromiseID", stProm, script)

	// 3. ArrayBuffer slotBufData pointing to KindValueArray instead of KindByteArray -> ErrSnapshotCorrupt.
	stAB, _ := encodeValidA2Snapshot(t, script)
	abOff, ok := findFirstObjectWithFlags(stAB.Arena.LiveBytes, 1<<10) // objFlagArrayBuffer
	if !ok {
		t.Fatal("failed to locate ArrayBuffer object")
	}
	vaOff, ok := findFirstCell(stAB.Arena.LiveBytes, arena.KindValueArray)
	if !ok {
		t.Fatal("failed to locate KindValueArray")
	}
	setObjProp(stAB.Arena.LiveBytes, abOff, stAB.HotAtoms[31], value.InternalRef(vaOff))
	assertCorruptRestore(t, "ArrayBuffer-bad-slotBufData", stAB, script)

	// 4. TypedArray slotViewOff + slotViewLen*elemSize uint32 wraparound -> ErrSnapshotCorrupt.
	stTA, _ := encodeValidA2Snapshot(t, script)
	taOff, ok := findFirstObjectWithFlags(stTA.Arena.LiveBytes, 1<<11) // objFlagTypedArray
	if !ok {
		t.Fatal("failed to locate TypedArray object")
	}
	setObjProp(stTA.Arena.LiveBytes, taOff, stTA.HotAtoms[33], value.Int32(0x7ffffff0)) // slotViewOff
	setObjProp(stTA.Arena.LiveBytes, taOff, stTA.HotAtoms[34], value.Int32(0x40000010)) // slotViewLen
	assertCorruptRestore(t, "TypedArray-range-overflow", stTA, script)

	// 5. DataView slotViewBuf pointing to non-ArrayBuffer object -> ErrSnapshotCorrupt.
	stDV, _ := encodeValidA2Snapshot(t, script)
	dvOff, ok := findFirstObjectWithFlags(stDV.Arena.LiveBytes, 1<<12) // objFlagDataView
	if !ok {
		t.Fatal("failed to locate DataView object")
	}
	setObjProp(stDV.Arena.LiveBytes, dvOff, stDV.HotAtoms[32], value.ObjectRef(taOff))
	assertCorruptRestore(t, "DataView-non-ArrayBuffer-slotViewBuf", stDV, script)

	// 6. AsyncGenerator slotAsyncGenQueue pointing to KindByteArray instead of KindValueArray -> ErrSnapshotCorrupt.
	stAGQ, _ := encodeValidA2Snapshot(t, script)
	agOff, ok := findFirstObjectWithFlags(stAGQ.Arena.LiveBytes, 1<<15) // objFlagAsyncGen
	if !ok {
		t.Fatal("failed to locate AsyncGenerator object")
	}
	baOff, ok := findFirstCell(stAGQ.Arena.LiveBytes, arena.KindByteArray)
	if !ok {
		t.Fatal("failed to locate KindByteArray")
	}
	setObjProp(stAGQ.Arena.LiveBytes, agOff, stAGQ.HotAtoms[30], value.InternalRef(baOff))
	assertCorruptRestore(t, "AsyncGen-bad-slotAsyncGenQueue", stAGQ, script)
}
