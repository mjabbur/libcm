package snapshot_test

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/snapshot"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

func setRootOff(live []byte, slot arena.RootSlot, off uint32) {
	const rootsSlotsOff = 16
	pos := rootsSlotsOff + uint32(slot)*4
	binary.LittleEndian.PutUint32(live[pos:pos+4], off)
}

func getRootOff(live []byte, slot arena.RootSlot) uint32 {
	const rootsSlotsOff = 16
	pos := rootsSlotsOff + uint32(slot)*4
	return binary.LittleEndian.Uint32(live[pos : pos+4])
}

func TestPhase3_SEC10_VMRootsKindConfusion(t *testing.T) {
	const script = `
		const buf = new Uint8Array([1, 2, 3, 4, 5, 6, 7, 8]);
		const r = await hostPause(buf.length);
		return r;
	`
	_, _ = encodeValidA2Snapshot(t, script)

	baSnap, _ := encodeValidA2Snapshot(t, script)
	baOff, ok := findFirstCell(baSnap.Arena.LiveBytes, arena.KindByteArray)
	if !ok {
		t.Fatal("failed to locate KindByteArray cell")
	}

	// 1. RootAtomTable -> KindByteArray (exact SEC-10 PoC).
	st1, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st1.Arena.LiveBytes, arena.RootAtomTable, baOff)
	assertCorruptRestore(t, "RootAtomTable-ByteArray", st1, script)

	// 2. RootGlobalObject -> KindByteArray.
	st2, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st2.Arena.LiveBytes, arena.RootGlobalObject, baOff)
	assertCorruptRestore(t, "RootGlobalObject-ByteArray", st2, script)

	// 3. RootArrayProto -> KindObject.
	st3, _ := encodeValidA2Snapshot(t, script)
	objOff := getRootOff(st3.Arena.LiveBytes, arena.RootObjectProto)
	setRootOff(st3.Arena.LiveBytes, arena.RootArrayProto, objOff)
	assertCorruptRestore(t, "RootArrayProto-Object", st3, script)

	// 4. RootUser0 -> KindByteArray and NullOffset.
	st4, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st4.Arena.LiveBytes, arena.RootUser0, baOff)
	assertCorruptRestore(t, "RootUser0-ByteArray", st4, script)

	st5, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st5.Arena.LiveBytes, arena.RootUser0, arena.NullOffset)
	assertCorruptRestore(t, "RootUser0-Null", st5, script)

	// 5. RootUser1 -> KindByteArray and NullOffset.
	st6, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st6.Arena.LiveBytes, arena.RootUser1, baOff)
	assertCorruptRestore(t, "RootUser1-ByteArray", st6, script)

	st7, _ := encodeValidA2Snapshot(t, script)
	setRootOff(st7.Arena.LiveBytes, arena.RootUser1, arena.NullOffset)
	assertCorruptRestore(t, "RootUser1-Null", st7, script)
}

func TestPhase3_SEC11_RootUserLengthsAndValueArrayTail(t *testing.T) {
	const script = `
		const arr = [1, 2, 3];
		const r = await hostPause(arr.length);
		return r;
	`
	const (
		vaLenOff  = 8
		vaCapOff  = 12
		vaDataOff = 16
		arrLenOff = 16
	)

	// 1. Shrink RootUser0 length below wkCount.
	st1, _ := encodeValidA2Snapshot(t, script)
	u0 := getRootOff(st1.Arena.LiveBytes, arena.RootUser0)
	// Clear slots [1..oldLen) so ValueArray tail check does not fire first; we want wkCount check.
	oldU0Len := binary.LittleEndian.Uint32(st1.Arena.LiveBytes[u0+vaLenOff : u0+vaLenOff+4])
	for i := uint32(1); i < oldU0Len; i++ {
		binary.LittleEndian.PutUint64(st1.Arena.LiveBytes[u0+vaDataOff+i*8:u0+vaDataOff+(i+1)*8], 0)
	}
	binary.LittleEndian.PutUint32(st1.Arena.LiveBytes[u0+vaLenOff:u0+vaLenOff+4], 1)
	assertCorruptRestore(t, "RootUser0-short-len", st1, script)

	// 2. Shrink RootUser1 length below proto count.
	st2, _ := encodeValidA2Snapshot(t, script)
	u1 := getRootOff(st2.Arena.LiveBytes, arena.RootUser1)
	oldU1Len := binary.LittleEndian.Uint32(st2.Arena.LiveBytes[u1+vaLenOff : u1+vaLenOff+4])
	for i := uint32(0); i < oldU1Len; i++ {
		binary.LittleEndian.PutUint64(st2.Arena.LiveBytes[u1+vaDataOff+i*8:u1+vaDataOff+(i+1)*8], 0)
	}
	binary.LittleEndian.PutUint32(st2.Arena.LiveBytes[u1+vaLenOff:u1+vaLenOff+4], 0)
	assertCorruptRestore(t, "RootUser1-short-len", st2, script)

	// 3. Corrupt RootUser1[0] to non-FuncTemplate value.
	st3, _ := encodeValidA2Snapshot(t, script)
	u1 = getRootOff(st3.Arena.LiveBytes, arena.RootUser1)
	binary.LittleEndian.PutUint64(st3.Arena.LiveBytes[u1+vaDataOff:u1+vaDataOff+8], uint64(value.Int32(0)))
	assertCorruptRestore(t, "RootUser1-bad-entry", st3, script)

	// 4. Forged NaN-boxed ref in [vaLen, vaCap) tail of RootUser1 (which has cap=32 > len).
	st4, _ := encodeValidA2Snapshot(t, script)
	u1 = getRootOff(st4.Arena.LiveBytes, arena.RootUser1)
	u1Len := binary.LittleEndian.Uint32(st4.Arena.LiveBytes[u1+vaLenOff : u1+vaLenOff+4])
	u1Cap := binary.LittleEndian.Uint32(st4.Arena.LiveBytes[u1+vaCapOff : u1+vaCapOff+4])
	if u1Len >= u1Cap {
		t.Fatalf("expected RootUser1 len (%d) < cap (%d)", u1Len, u1Cap)
	}
	binary.LittleEndian.PutUint64(
		st4.Arena.LiveBytes[u1+vaDataOff+u1Len*8:u1+vaDataOff+(u1Len+1)*8],
		uint64(value.ObjectRef(0xBEEF0000)),
	)
	assertCorruptRestore(t, "RootUser1-forged-tail", st4, script)

	// 5. KindArray backing vaLen > arrLen.
	st5, _ := encodeValidA2Snapshot(t, script)
	arrOff := uint32(0)
	for off := uint32(0); off < uint32(len(st5.Arena.LiveBytes)); {
		k := arena.CellKind(st5.Arena.LiveBytes[off])
		sz := binary.LittleEndian.Uint32(st5.Arena.LiveBytes[off+4 : off+8])
		if k == arena.KindArray && binary.LittleEndian.Uint32(st5.Arena.LiveBytes[off+arrLenOff:off+arrLenOff+4]) == 3 {
			arrOff = off
			break
		}
		off += sz
	}
	if arrOff == 0 {
		t.Fatal("failed to locate length-3 KindArray")
	}
	binary.LittleEndian.PutUint32(st5.Arena.LiveBytes[arrOff+arrLenOff:arrOff+arrLenOff+4], 1)
	assertCorruptRestore(t, "KindArray-vaLen-gt-arrLen", st5, script)
}

func TestPhase3_SEC17_HostLimitsAndFuelEnforcement(t *testing.T) {
	const script = `
		let sum = 0;
		for (let i = 0; i < 20; i++) sum += i;
		const r = await hostPause(sum);
		return r + sum;
	`
	def := libcm.DefaultConfig()
	bind := func(v *vm.VM) error {
		return v.RegisterAsyncHostFunc("hostPause")
	}

	// 1. Untrusted snapshot with inflated FuelLimit and Arena.Limit restored with zero opts.Config
	//    must be clamped to libcm.DefaultConfig() ceilings.
	st1, _ := encodeValidA2Snapshot(t, script)
	origFuelUsed := st1.FuelUsed
	st1.FuelLimit = math.MaxUint64
	st1.Arena.Limit = 0xFFFF0000 // ~4 GiB
	blob1, err := snapshot.EncodeState(st1)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	v1, err := snapshot.Restore(blob1, script, snapshot.RestoreOptions{
		BindHost: bind,
	})
	if err != nil {
		t.Fatalf("Restore(zero Config with inflated snapshot limits): %v", err)
	}
	if v1.FuelLimit() > def.FuelLimit {
		t.Fatalf("restored FuelLimit = %d, exceeded default ceiling %d", v1.FuelLimit(), def.FuelLimit)
	}
	if v1.Arena().LimitBytes() > def.MemoryLimitBytes {
		t.Fatalf("restored Arena.LimitBytes = %d, exceeded default ceiling %d", v1.Arena().LimitBytes(), def.MemoryLimitBytes)
	}

	// 2. Explicit host Config enforces tighter ceilings even if snapshot claims huge limits.
	tightCfg := def
	tightCfg.FuelLimit = origFuelUsed + 500
	tightCfg.MemoryLimitBytes = (st1.Arena.Top + 16*1024) &^ 7
	v2, err := snapshot.Restore(blob1, script, snapshot.RestoreOptions{
		Config:   tightCfg,
		BindHost: bind,
	})
	if err != nil {
		t.Fatalf("Restore(explicit tight Config): %v", err)
	}
	if v2.FuelLimit() != tightCfg.FuelLimit {
		t.Fatalf("restored FuelLimit = %d, want %d", v2.FuelLimit(), tightCfg.FuelLimit)
	}
	if v2.Arena().LimitBytes() != tightCfg.MemoryLimitBytes {
		t.Fatalf("restored Arena.LimitBytes = %d, want %d", v2.Arena().LimitBytes(), tightCfg.MemoryLimitBytes)
	}

	// 3. Snapshot with FuelLimit == 0 must be rejected.
	stZeroLim, _ := encodeValidA2Snapshot(t, script)
	stZeroLim.FuelLimit = 0
	assertCorruptRestore(t, "FuelLimit-zero", stZeroLim, script)

	// 4. Snapshot with FuelUsed > snapshot FuelLimit must be rejected.
	stOverSnap, _ := encodeValidA2Snapshot(t, script)
	stOverSnap.FuelUsed = stOverSnap.FuelLimit + 1
	assertCorruptRestore(t, "FuelUsed-gt-snapshot-FuelLimit", stOverSnap, script)

	// 5. Snapshot with FuelUsed > host Config.FuelLimit must be rejected.
	stOverHost, _ := encodeValidA2Snapshot(t, script)
	blobOverHost, err := snapshot.EncodeState(stOverHost)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if origFuelUsed < 2 {
		t.Fatalf("expected origFuelUsed >= 2, got %d", origFuelUsed)
	}
	lowFuelCfg := def
	lowFuelCfg.FuelLimit = origFuelUsed - 1
	if _, err := snapshot.Restore(blobOverHost, script, snapshot.RestoreOptions{
		Config:   lowFuelCfg,
		BindHost: bind,
	}); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("FuelUsed > host FuelLimit: got %v, want ErrSnapshotCorrupt", err)
	}

	// 6. Attacker resets FuelUsed to 0; host-tracked MinFuelUsed prevents fuel reset.
	stReset, _ := encodeValidA2Snapshot(t, script)
	stReset.FuelUsed = 0
	blobReset, err := snapshot.EncodeState(stReset)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	vFloor, err := snapshot.Restore(blobReset, script, snapshot.RestoreOptions{
		Config:      def,
		MinFuelUsed: origFuelUsed,
		BindHost:    bind,
	})
	if err != nil {
		t.Fatalf("Restore(MinFuelUsed): %v", err)
	}
	if vFloor.FuelUsed() < origFuelUsed {
		t.Fatalf("restored FuelUsed = %d, want >= MinFuelUsed %d", vFloor.FuelUsed(), origFuelUsed)
	}

	// 7. MinFuelUsed > host FuelLimit must be rejected.
	if _, err := snapshot.Restore(blobReset, script, snapshot.RestoreOptions{
		Config:      lowFuelCfg,
		MinFuelUsed: lowFuelCfg.FuelLimit + 1,
		BindHost:    bind,
	}); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("MinFuelUsed > FuelLimit: got %v, want ErrSnapshotCorrupt", err)
	}
}

func TestPhase3_SEC18_SuspendedFrameHardening(t *testing.T) {
	const script = `
		let total = 100;
		const label = "result";
		try {
			total = total + (await hostPause(label));
		} catch (e) {
			total = -1;
		}
		return label + ":" + total;
	`
	unit, err := compiler.Compile(script, compiler.CompileOptions{Mode: compiler.ModeAsyncFunction})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	mainCode := unit.Main.Code

	// Locate a mid-instruction byte offset (an operand byte of a multi-byte opcode).
	midPC := int32(-1)
	for pos := 0; pos < len(mainCode); {
		sz := compiler.Opcode(mainCode[pos]).InstSize()
		if sz > 1 {
			midPC = int32(pos + 1)
			break
		}
		pos += sz
	}
	if midPC < 0 {
		t.Fatal("failed to locate multi-byte instruction in script bytecode")
	}

	// 1. Misaligned PC (mid-instruction) must be rejected on Restore.
	stMid, _ := encodeValidA2Snapshot(t, script)
	stMid.Suspended[0].PC = midPC
	assertCorruptRestore(t, "misaligned-PC", stMid, script)

	// 2. PC == len(Code) must be rejected on Restore.
	stEnd, _ := encodeValidA2Snapshot(t, script)
	stEnd.Suspended[0].PC = int32(len(mainCode))
	assertCorruptRestore(t, "PC-at-end-of-code", stEnd, script)

	// 3. Valid instruction boundary PC (0) not preceded by OpAwait must be rejected.
	stNonSuspend, _ := encodeValidA2Snapshot(t, script)
	stNonSuspend.Suspended[0].PC = 0
	assertCorruptRestore(t, "PC-not-after-OpAwait", stNonSuspend, script)

	// 4. Undersized ConstsOff ValueArray must be rejected.
	stBadConsts, _ := encodeValidA2Snapshot(t, script)
	cOff := stBadConsts.Suspended[0].ConstsOff
	if cOff == arena.NullOffset {
		t.Fatal("expected non-null ConstsOff")
	}
	oldCLen := binary.LittleEndian.Uint32(stBadConsts.Arena.LiveBytes[cOff+8 : cOff+12])
	for i := uint32(0); i < oldCLen; i++ {
		binary.LittleEndian.PutUint64(stBadConsts.Arena.LiveBytes[cOff+16+i*8:cOff+16+(i+1)*8], 0)
	}
	binary.LittleEndian.PutUint32(stBadConsts.Arena.LiveBytes[cOff+8:cOff+12], 0)
	assertCorruptRestore(t, "undersized-ConstsOff", stBadConsts, script)

	// 5. Type-confused ConstString entry in ConstsOff (replaced with Int32) must be rejected.
	stBadConstType, _ := encodeValidA2Snapshot(t, script)
	cOff = stBadConstType.Suspended[0].ConstsOff
	strConstIdx := -1
	for i, c := range unit.Main.Consts {
		if c.Kind == compiler.ConstString {
			strConstIdx = i
			break
		}
	}
	if strConstIdx < 0 {
		t.Fatal("expected at least one ConstString")
	}
	binary.LittleEndian.PutUint64(
		stBadConstType.Arena.LiveBytes[cOff+16+uint32(strConstIdx)*8:cOff+16+uint32(strConstIdx+1)*8],
		uint64(value.Int32(999)),
	)
	assertCorruptRestore(t, "type-confused-ConstsOff", stBadConstType, script)

	// 6. Locals length mismatch must be rejected.
	stShortLocals, _ := encodeValidA2Snapshot(t, script)
	stShortLocals.Suspended[0].Locals = nil
	assertCorruptRestore(t, "short-Locals", stShortLocals, script)

	// 7. Misaligned TryStack CatchPC must be rejected.
	stBadTry, _ := encodeValidA2Snapshot(t, script)
	if len(stBadTry.Suspended[0].TryStack) == 0 {
		t.Fatal("expected non-empty TryStack")
	}
	stBadTry.Suspended[0].TryStack[0].CatchPC = midPC
	assertCorruptRestore(t, "misaligned-TryStack-CatchPC", stBadTry, script)

	// 8. Non-zero TryStack FrameIdx must be rejected.
	stBadTryIdx, _ := encodeValidA2Snapshot(t, script)
	stBadTryIdx.Suspended[0].TryStack[0].FrameIdx = 2
	assertCorruptRestore(t, "nonzero-TryStack-FrameIdx", stBadTryIdx, script)

	// 9. Tampered empty OperandStack at valid OpAwait in `total + (await hostPause(label))`:
	//    must NEVER panic on resume; must fail closed with ErrSnapshotCorrupt.
	stEmptyStack, _ := encodeValidA2Snapshot(t, script)
	if len(stEmptyStack.Suspended[0].OperandStack) == 0 {
		t.Fatal("expected non-empty OperandStack for binary expression across await")
	}
	stEmptyStack.Suspended[0].OperandStack = nil
	stEmptyStack.Suspended[0].TryStack = nil
	blobEmpty, err := snapshot.EncodeState(stEmptyStack)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	vEmpty, err := snapshot.Restore(blobEmpty, script, snapshot.RestoreOptions{
		Config: libcm.DefaultConfig(),
		BindHost: func(v *vm.VM) error {
			return v.RegisterAsyncHostFunc("hostPause")
		},
	})
	if err == nil {
		calls := vEmpty.PendingHostCalls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 pending host call, got %d", len(calls))
		}
		if err := vEmpty.ResolveHostCall(calls[0].ID, value.Int32(5)); err != nil {
			t.Fatalf("ResolveHostCall: %v", err)
		}
		_, _, stepErr := vEmpty.Step()
		if !errors.Is(stepErr, libcm.ErrSnapshotCorrupt) {
			t.Fatalf("Step with tampered empty OperandStack: got %v, want ErrSnapshotCorrupt", stepErr)
		}
	} else if !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("Restore with tampered empty OperandStack: got %v, want ErrSnapshotCorrupt", err)
	}
}
