// Package snapshot implements a deterministic, versioned, checksummed binary codec
// for persisting and restoring libcm VM idle-point snapshots (StatusIdle).
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

const (
	// FormatVersion is the current binary snapshot wire format version.
	FormatVersion uint32 = 3

	headerSize   = 8 + 4 + 4 // magic(8) + version(4) + payloadLen(4)
	checksumSize = 32        // trailing SHA-256
	minSnapSize  = headerSize + checksumSize
)

var magicBytes = [8]byte{'L', 'C', 'M', 'S', 'N', 'A', 'P', 0x01}

// EncodedSnapshot is the decoded representation of a binary snapshot envelope.
type EncodedSnapshot struct {
	Version uint32
	State   *vm.SnapshotState
}

// DefaultMaxSnapshotBytes is the default restore wire-size ceiling.
const DefaultMaxSnapshotBytes = 64 << 20

// RestoreOptions configures fresh VM creation and host binding during Restore.
type RestoreOptions struct {
	// MaxSnapshotBytes caps the full V3 blob before decoding (default 64 MiB).
	MaxSnapshotBytes int
	// Config is the VM resource budget configuration. If zero-valued, libcm.DefaultConfig()
	// is used as the host ceiling so untrusted snapshots cannot raise MemoryLimitBytes or
	// FuelLimit above host defaults.
	Config libcm.Config
	// MinFuelUsed optionally enforces a host-tracked cumulative fuel floor across
	// snapshot/restore cycles. When non-zero, the restored VM's FuelUsed is never
	// lower than MinFuelUsed (preventing attacker-controlled fuel resets), and
	// Restore fails with ErrSnapshotCorrupt if MinFuelUsed exceeds the resolved FuelLimit.
	MinFuelUsed uint64
	// VMOptions are forwarded to vm.New (e.g., vm.WithNowFn).
	VMOptions []vm.Option
	// CompileOpts optionally overrides the compiler options used to recompile scriptSource.
	// When nil, compiler.CompileOptions{Mode: snap.State.ScriptMode} is used.
	CompileOpts *compiler.CompileOptions
	// BindHost is invoked on the fresh VM before restoring snapshot state so the caller
	// can register synchronous and asynchronous host functions (RegisterHostFunc,
	// RegisterAsyncHostFunc, host.BindAgentEnv, libops.Bind, etc.).
	BindHost func(v *vm.VM) error
	// BaseImage optionally provides a pre-built sealed stdlib BaseImage used via
	// vm.NewFromBase to avoid re-initializing the JS standard library on every Restore.
	// When nil, a lazily initialized default BaseImage is used automatically when
	// compatible with the resolved MemoryLimitBytes.
	BaseImage *vm.BaseImage
}

var (
	defaultBaseOnce sync.Once
	defaultBaseImg  *vm.BaseImage
	defaultBaseErr  error
)

func getDefaultBaseImage() (*vm.BaseImage, error) {
	defaultBaseOnce.Do(func() {
		defaultBaseImg, defaultBaseErr = vm.BuildBaseImage(libcm.DefaultConfig())
	})
	return defaultBaseImg, defaultBaseErr
}

// Encode exports the idle-point state of v and serializes it into a deterministic,
// versioned, SHA-256-checksummed binary blob. Returns libcm.ErrNotIdle if v is not at StatusIdle.
func Encode(v *vm.VM) (data []byte, retErr error) {
	if v == nil {
		return nil, fmt.Errorf("%w: nil vm", libcm.ErrNotIdle)
	}
	cfg := v.Config()
	if !cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				data = nil
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	st, err := v.ExportIdleStateView()
	if err != nil {
		return nil, err
	}
	return encodeState(st)
}

func encodedPayloadSize(st *vm.SnapshotState) int {
	// 1. Metadata & scalar VM fields: 32+32+1+4+4+8+8+4+4+4+8+1+4+4 + 40*4 = 278 bytes.
	n := 278
	// 2. Host functions: 4 + sum(4+1+4+len(Name)).
	n += 4
	for i := range st.HostFuncs {
		n += 9 + len(st.HostFuncs[i].Name)
	}
	// 3. Arena snapshot: 4+4+4+4+1+8 + 4 + len(LiveBytes).
	n += 29 + len(st.Arena.LiveBytes)
	// 4. Combinators: 4 + len*13.
	n += 4 + len(st.Combinators)*13
	// 5. Promises: 4 + per-promise.
	n += 4
	n += st.PromiseSlotCount()
	for i := range st.Promises {
		p := &st.Promises[i]
		if !p.Present {
			continue
		}
		n += 23 + len(p.Reactions)*41
	}
	// 6. Suspended frames: 4 + per-frame.
	n += 4
	n += st.SuspendedSlotCount()
	for i := range st.Suspended {
		sf := &st.Suspended[i]
		if !sf.Present {
			continue
		}
		n += 70 + len(sf.Locals)*8 + len(sf.OperandStack)*8 + len(sf.TryStack)*16 + len(sf.Pending)*29
	}
	// 7. Pending calls: 4 + per-call.
	n += 4
	for i := range st.PendingCalls {
		c := &st.PendingCalls[i]
		n += 16 + len(c.Name) + len(c.Args)*8
	}
	return n
}

// EncodeState serializes an already-exported SnapshotState into the versioned binary format.
func EncodeState(st *vm.SnapshotState) (data []byte, retErr error) {
	if !libcm.EnvPanicRecoveryDisabled() {
		defer func() {
			if r := recover(); r != nil {
				if libcm.EnvPanicRecoveryDisabled() {
					panic(r)
				}
				data = nil
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	return encodeState(st)
}

func encodeState(st *vm.SnapshotState) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("%w: nil snapshot state", libcm.ErrSnapshotCorrupt)
	}

	if st.PromiseSlots != 0 || st.SuspendedSlots != 0 {
		if err := st.ValidateDirectories(); err != nil {
			return nil, err
		}
	}

	// Pre-size buffer to exact final size: header + payload + checksum.
	est := headerSize + encodedPayloadSize(st) + checksumSize
	w := binWriter{buf: make([]byte, headerSize, est)}

	// Write header placeholder (magic + version; payloadLen filled after encoding).
	copy(w.buf[0:8], magicBytes[:])
	binary.LittleEndian.PutUint32(w.buf[8:12], FormatVersion)

	// 1. Metadata & scalar VM fields.
	w.writeRaw(st.ScriptHash[:])
	w.writeRaw(st.ABIFingerprint[:])
	w.writeU8(uint8(st.ScriptMode))
	w.writeU32(st.ProtoCount)
	w.writeU32(st.StdlibNativeCount)
	w.writeU64(st.FuelUsed)
	w.writeU64(st.FuelLimit)
	w.writeU32(st.StepCount)
	// V3 encodes the last issued ID, not the next available one.
	lastHostCallID := st.NextHostCallID
	if lastHostCallID != 0 {
		lastHostCallID--
	}
	w.writeU32(lastHostCallID)
	w.writeI32(st.TopPromiseID)
	w.writeU64(uint64(st.LastResult))
	w.writeBool(st.Exited)
	w.writeI32(st.ExitCode)
	w.writeU32(st.ScriptProtoBase)
	for i := range st.HotAtoms {
		w.writeU32(st.HotAtoms[i])
	}

	// 2. Registered host functions.
	w.writeU32(uint32(len(st.HostFuncs)))
	for _, hf := range st.HostFuncs {
		w.writeI32(hf.NativeID)
		w.writeU8(uint8(hf.Kind))
		w.writeString(hf.Name)
	}

	// 3. Arena snapshot.
	w.writeU32(st.Arena.Limit)
	w.writeU32(st.Arena.Top)
	w.writeU32(st.Arena.BaseEnd)
	w.writeU32(st.Arena.GCThreshold)
	w.writeBool(st.Arena.GCPending)
	w.writeU64(st.Arena.GCCount)
	w.writeBytes(st.Arena.LiveBytes)

	// 4. Shared promise combinators.
	w.writeU32(uint32(len(st.Combinators)))
	for _, c := range st.Combinators {
		w.writeI32(c.TargetPID)
		w.writeU32(c.ResultsArrOff)
		w.writeI32(c.Remaining)
		w.writeBool(c.Settled)
	}

	// 5. Promises.
	w.writeU32(uint32(st.PromiseSlotCount()))
	posPromise := 0
	for i := 0; i < st.PromiseSlotCount(); i++ {
		var p vm.PromiseSnapshot
		if st.PromiseSlots == 0 {
			p = st.Promises[i]
		} else if posPromise < len(st.Promises) && st.Promises[posPromise].ID == int32(i) {
			p = st.Promises[posPromise]
			posPromise++
		}
		w.writeBool(p.Present)
		if !p.Present {
			continue
		}
		w.writeI32(p.ID)
		w.writeU32(p.ObjOff)
		w.writeU8(p.State)
		w.writeU64(uint64(p.Result))
		w.writeBool(p.Handled)
		w.writeBool(p.Reported)
		w.writeU32(uint32(len(p.Reactions)))
		for _, r := range p.Reactions {
			w.writeU8(r.Kind)
			w.writeI32(r.ChildPID)
			w.writeI32(r.AsyncFrameID)
			w.writeU64(uint64(r.OnFulfilled))
			w.writeU64(uint64(r.OnRejected))
			w.writeU64(uint64(r.OnFinally))
			w.writeI32(r.CombinatorRef)
			w.writeU32(r.CombinatorElemIdx)
		}
	}

	// 6. Suspended frames.
	w.writeU32(uint32(st.SuspendedSlotCount()))
	posSuspended := 0
	for i := 0; i < st.SuspendedSlotCount(); i++ {
		var sf vm.SuspendedFrameSnapshot
		if st.SuspendedSlots == 0 {
			sf = st.Suspended[i]
		} else if posSuspended < len(st.Suspended) && st.Suspended[posSuspended].ID == int32(i) {
			sf = st.Suspended[posSuspended]
			posSuspended++
		}
		w.writeBool(sf.Present)
		if !sf.Present {
			continue
		}
		w.writeI32(sf.ID)
		w.writeU8(sf.Kind)
		w.writeU8(sf.State)
		w.writeU16(sf.ProtoID)
		w.writeU32(sf.ProtoBaseID)
		w.writeU32(sf.ClosureOff)
		w.writeU32(sf.ConstsOff)
		w.writeU64(uint64(sf.ThisVal))
		w.writeI32(sf.PC)
		w.writeValues(sf.Locals)
		w.writeValues(sf.OperandStack)
		w.writeU32(uint32(len(sf.TryStack)))
		for _, th := range sf.TryStack {
			w.writeI32(th.FrameIdx)
			w.writeI32(th.SP)
			w.writeI32(th.CatchPC)
			w.writeI32(th.FinallyPC)
		}
		w.writeU32(uint32(len(sf.Pending)))
		for _, pc := range sf.Pending {
			w.writeI32(pc.FrameIdx)
			w.writeI32(pc.FinallyPC)
			w.writeU8(pc.Kind)
			w.writeU64(uint64(pc.Val))
			w.writeI32(pc.TargetPC)
			w.writeI32(pc.RemainingTries)
			w.writeI32(pc.StackPops)
		}
		w.writeI32(sf.PromiseID)
		w.writeBool(sf.InitialCall)
		w.writeU64(uint64(sf.DelegatedIter))
		w.writeU64(uint64(sf.DelegatedAsyncIter))
		w.writeU8(sf.DelegateReqMode)
	}

	// 7. Pending async host calls.
	w.writeU32(uint32(len(st.PendingCalls)))
	for _, c := range st.PendingCalls {
		w.writeU32(c.ID)
		w.writeString(c.Name)
		w.writeI32(c.PromiseID)
		w.writeValues(c.Args)
	}

	payloadLen := len(w.buf) - headerSize
	binary.LittleEndian.PutUint32(w.buf[12:16], uint32(payloadLen))

	sum := sha256.Sum256(w.buf)
	w.writeRaw(sum[:])
	return w.buf, nil
}

// Decode validates the magic, version, framing, SHA-256 checksum, and strict bounds
// of data, returning the decoded EncodedSnapshot. Never panics on malformed input.
// Decoded promise and frame directories store only present records; the slot
// counts preserve all V3 IDs, including trailing empty entries.
func Decode(data []byte) (enc *EncodedSnapshot, retErr error) {
	if !libcm.EnvPanicRecoveryDisabled() {
		defer func() {
			if r := recover(); r != nil {
				if libcm.EnvPanicRecoveryDisabled() {
					panic(r)
				}
				enc = nil
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	return decode(data, true, nil)
}

func decode(data []byte, copyArenaBytes bool, dst *vm.SnapshotState) (*EncodedSnapshot, error) {
	if len(data) < minSnapSize {
		return nil, fmt.Errorf("%w: snapshot too short (%d bytes)", libcm.ErrSnapshotCorrupt, len(data))
	}
	if !bytes.Equal(data[0:8], magicBytes[:]) {
		return nil, fmt.Errorf("%w: invalid snapshot magic", libcm.ErrSnapshotCorrupt)
	}
	version := binary.LittleEndian.Uint32(data[8:12])
	if version != FormatVersion {
		return nil, fmt.Errorf("%w: got version %d, supported %d", libcm.ErrSnapshotVersion, version, FormatVersion)
	}
	payloadLen := binary.LittleEndian.Uint32(data[12:16])
	expectedTotal := uint64(headerSize) + uint64(payloadLen) + uint64(checksumSize)
	if expectedTotal != uint64(len(data)) {
		return nil, fmt.Errorf("%w: payload length %d does not match buffer size %d",
			libcm.ErrSnapshotCorrupt, payloadLen, len(data))
	}

	bodyEnd := headerSize + int(payloadLen)
	wantSum := sha256.Sum256(data[:bodyEnd])
	if !bytes.Equal(wantSum[:], data[bodyEnd:]) {
		return nil, fmt.Errorf("%w: checksum mismatch", libcm.ErrSnapshotCorrupt)
	}

	r := binReader{buf: data[headerSize:bodyEnd]}
	st := dst
	if st == nil {
		st = &vm.SnapshotState{}
	}

	// 1. Metadata & scalar VM fields.
	hashBytes, err := r.readRaw(32)
	if err != nil {
		return nil, err
	}
	copy(st.ScriptHash[:], hashBytes)

	abiBytes, err := r.readRaw(32)
	if err != nil {
		return nil, err
	}
	copy(st.ABIFingerprint[:], abiBytes)

	scriptMode, err := r.readU8()
	if err != nil {
		return nil, err
	}
	st.ScriptMode = compiler.CompileMode(scriptMode)

	if st.ProtoCount, err = r.readU32(); err != nil {
		return nil, err
	}
	if st.StdlibNativeCount, err = r.readU32(); err != nil {
		return nil, err
	}
	if st.FuelUsed, err = r.readU64(); err != nil {
		return nil, err
	}
	if st.FuelLimit, err = r.readU64(); err != nil {
		return nil, err
	}
	if st.StepCount, err = r.readU32(); err != nil {
		return nil, err
	}
	if st.NextHostCallID, err = r.readU32(); err != nil {
		return nil, err
	}
	// Convert the historical V3 high-water mark to the next available ID.
	// An exhausted counter stays saturated; restore rejects any pending ID
	// that is not strictly below it.
	if st.NextHostCallID != 0 && st.NextHostCallID < ^uint32(0) {
		st.NextHostCallID++
	}
	if st.TopPromiseID, err = r.readI32(); err != nil {
		return nil, err
	}
	lastRes, err := r.readU64()
	if err != nil {
		return nil, err
	}
	st.LastResult = value.Value(lastRes)
	if st.Exited, err = r.readBool(); err != nil {
		return nil, err
	}
	if st.ExitCode, err = r.readI32(); err != nil {
		return nil, err
	}
	if st.ScriptProtoBase, err = r.readU32(); err != nil {
		return nil, err
	}
	for i := range st.HotAtoms {
		if st.HotAtoms[i], err = r.readU32(); err != nil {
			return nil, err
		}
	}

	// 2. Host functions (min 9 bytes each: i32 + u8 + u32 nameLen).
	hfCount, err := r.readCount(9)
	if err != nil {
		return nil, err
	}
	if hfCount > 0 {
		st.HostFuncs = make([]vm.HostFuncSnapshot, hfCount)
		for i := range st.HostFuncs {
			nid, err := r.readI32()
			if err != nil {
				return nil, err
			}
			kind, err := r.readU8()
			if err != nil {
				return nil, err
			}
			var name string
			if copyArenaBytes {
				name, err = r.readString()
			} else {
				// HostFuncs[i].Name is only compared during RestoreIdleState and never retained on vm.
				name, err = r.readStringView()
			}
			if err != nil {
				return nil, err
			}
			st.HostFuncs[i] = vm.HostFuncSnapshot{
				NativeID: nid,
				Kind:     vm.NativeKind(kind),
				Name:     name,
			}
		}
	}

	// 3. Arena snapshot.
	var aSnap arena.Snapshot
	if aSnap.Limit, err = r.readU32(); err != nil {
		return nil, err
	}
	if aSnap.Top, err = r.readU32(); err != nil {
		return nil, err
	}
	if aSnap.BaseEnd, err = r.readU32(); err != nil {
		return nil, err
	}
	if aSnap.GCThreshold, err = r.readU32(); err != nil {
		return nil, err
	}
	if aSnap.GCPending, err = r.readBool(); err != nil {
		return nil, err
	}
	if aSnap.GCCount, err = r.readU64(); err != nil {
		return nil, err
	}
	if copyArenaBytes {
		if aSnap.LiveBytes, err = r.readBytes(); err != nil {
			return nil, err
		}
	} else {
		nBytes, err := r.readCount(1)
		if err != nil {
			return nil, err
		}
		if aSnap.LiveBytes, err = r.readRaw(nBytes); err != nil {
			return nil, err
		}
	}
	st.Arena = aSnap

	// 4. Combinators (13 bytes each).
	combCount, err := r.readCount(13)
	if err != nil {
		return nil, err
	}
	if combCount > 0 {
		st.Combinators = make([]vm.CombinatorSnapshot, combCount)
		for i := range st.Combinators {
			c := &st.Combinators[i]
			if c.TargetPID, err = r.readI32(); err != nil {
				return nil, err
			}
			if c.ResultsArrOff, err = r.readU32(); err != nil {
				return nil, err
			}
			if c.Remaining, err = r.readI32(); err != nil {
				return nil, err
			}
			if c.Settled, err = r.readBool(); err != nil {
				return nil, err
			}
		}
	}

	// 5. Promises (min 1 byte each for present flag).
	promCount, err := r.readDirectoryCount(vm.MaxSnapshotPromiseEntries)
	if err != nil {
		return nil, err
	}
	st.PromiseSlots = promCount
	if promCount > 0 {
		for i := 0; i < promCount; i++ {
			present, err := r.readBool()
			if err != nil {
				return nil, err
			}
			if !present {
				continue
			}
			p := vm.PromiseSnapshot{Present: true}
			if p.ID, err = r.readI32(); err != nil {
				return nil, err
			}
			if p.ID != int32(i) {
				return nil, fmt.Errorf("%w: promise slot %d has ID %d", libcm.ErrSnapshotCorrupt, i, p.ID)
			}
			if p.ObjOff, err = r.readU32(); err != nil {
				return nil, err
			}
			if p.State, err = r.readU8(); err != nil {
				return nil, err
			}
			resU64, err := r.readU64()
			if err != nil {
				return nil, err
			}
			p.Result = value.Value(resU64)
			if p.Handled, err = r.readBool(); err != nil {
				return nil, err
			}
			if p.Reported, err = r.readBool(); err != nil {
				return nil, err
			}
			// Each reaction is 1 + 4 + 4 + 8 + 8 + 8 + 4 + 4 = 41 bytes.
			reactCount, err := r.readCount(41)
			if err != nil {
				return nil, err
			}
			if reactCount > 0 {
				p.Reactions = make([]vm.ReactionSnapshot, reactCount)
				for j := range p.Reactions {
					rx := &p.Reactions[j]
					if rx.Kind, err = r.readU8(); err != nil {
						return nil, err
					}
					if rx.ChildPID, err = r.readI32(); err != nil {
						return nil, err
					}
					if rx.AsyncFrameID, err = r.readI32(); err != nil {
						return nil, err
					}
					v1, err := r.readU64()
					if err != nil {
						return nil, err
					}
					v2, err := r.readU64()
					if err != nil {
						return nil, err
					}
					v3, err := r.readU64()
					if err != nil {
						return nil, err
					}
					rx.OnFulfilled = value.Value(v1)
					rx.OnRejected = value.Value(v2)
					rx.OnFinally = value.Value(v3)
					if rx.CombinatorRef, err = r.readI32(); err != nil {
						return nil, err
					}
					if rx.CombinatorElemIdx, err = r.readU32(); err != nil {
						return nil, err
					}
				}
			}
			if st.Promises == nil {
				st.Promises = make([]vm.PromiseSnapshot, 0, min(promCount-i, 4))
			}
			st.Promises = append(st.Promises, p)
		}
	}

	// 6. Suspended frames (min 1 byte each for present flag).
	suspCount, err := r.readDirectoryCount(vm.MaxSnapshotSuspendedEntries)
	if err != nil {
		return nil, err
	}
	st.SuspendedSlots = suspCount
	if suspCount > 0 {
		for i := 0; i < suspCount; i++ {
			present, err := r.readBool()
			if err != nil {
				return nil, err
			}
			if !present {
				continue
			}
			sf := vm.SuspendedFrameSnapshot{Present: true}
			if sf.ID, err = r.readI32(); err != nil {
				return nil, err
			}
			if sf.ID != int32(i) {
				return nil, fmt.Errorf("%w: suspended slot %d has ID %d", libcm.ErrSnapshotCorrupt, i, sf.ID)
			}
			if sf.Kind, err = r.readU8(); err != nil {
				return nil, err
			}
			if sf.State, err = r.readU8(); err != nil {
				return nil, err
			}
			if sf.ProtoID, err = r.readU16(); err != nil {
				return nil, err
			}
			if sf.ProtoBaseID, err = r.readU32(); err != nil {
				return nil, err
			}
			if sf.ClosureOff, err = r.readU32(); err != nil {
				return nil, err
			}
			if sf.ConstsOff, err = r.readU32(); err != nil {
				return nil, err
			}
			thisU64, err := r.readU64()
			if err != nil {
				return nil, err
			}
			sf.ThisVal = value.Value(thisU64)
			if sf.PC, err = r.readI32(); err != nil {
				return nil, err
			}
			if sf.Locals, err = r.readValues(); err != nil {
				return nil, err
			}
			if sf.OperandStack, err = r.readValues(); err != nil {
				return nil, err
			}
			// Each TryHandler is 16 bytes.
			tryCount, err := r.readCount(16)
			if err != nil {
				return nil, err
			}
			if tryCount > 0 {
				sf.TryStack = make([]vm.TryHandlerSnapshot, tryCount)
				for j := range sf.TryStack {
					th := &sf.TryStack[j]
					if th.FrameIdx, err = r.readI32(); err != nil {
						return nil, err
					}
					if th.SP, err = r.readI32(); err != nil {
						return nil, err
					}
					if th.CatchPC, err = r.readI32(); err != nil {
						return nil, err
					}
					if th.FinallyPC, err = r.readI32(); err != nil {
						return nil, err
					}
				}
			}
			// Each PendingCompletion is 29 bytes.
			pendCount, err := r.readCount(29)
			if err != nil {
				return nil, err
			}
			if pendCount > 0 {
				sf.Pending = make([]vm.PendingCompletionSnapshot, pendCount)
				for j := range sf.Pending {
					pc := &sf.Pending[j]
					if pc.FrameIdx, err = r.readI32(); err != nil {
						return nil, err
					}
					if pc.FinallyPC, err = r.readI32(); err != nil {
						return nil, err
					}
					if pc.Kind, err = r.readU8(); err != nil {
						return nil, err
					}
					valU64, err := r.readU64()
					if err != nil {
						return nil, err
					}
					pc.Val = value.Value(valU64)
					if pc.TargetPC, err = r.readI32(); err != nil {
						return nil, err
					}
					if pc.RemainingTries, err = r.readI32(); err != nil {
						return nil, err
					}
					if pc.StackPops, err = r.readI32(); err != nil {
						return nil, err
					}
				}
			}
			if sf.PromiseID, err = r.readI32(); err != nil {
				return nil, err
			}
			if sf.InitialCall, err = r.readBool(); err != nil {
				return nil, err
			}
			delU64, err := r.readU64()
			if err != nil {
				return nil, err
			}
			sf.DelegatedIter = value.Value(delU64)
			delAsyncU64, err := r.readU64()
			if err != nil {
				return nil, err
			}
			sf.DelegatedAsyncIter = value.Value(delAsyncU64)
			if sf.DelegateReqMode, err = r.readU8(); err != nil {
				return nil, err
			}
			if st.Suspended == nil {
				st.Suspended = make([]vm.SuspendedFrameSnapshot, 0, min(suspCount-i, 4))
			}
			st.Suspended = append(st.Suspended, sf)
		}
	}

	// 7. Pending async host calls (min 16 bytes each: u32 id + u32 nameLen + i32 pid + u32 argsLen).
	callCount, err := r.readCount(16)
	if err != nil {
		return nil, err
	}
	if callCount > 0 {
		st.PendingCalls = make([]vm.PendingHostCallSnapshot, callCount)
		for i := range st.PendingCalls {
			c := &st.PendingCalls[i]
			if c.ID, err = r.readU32(); err != nil {
				return nil, err
			}
			if c.Name, err = r.readString(); err != nil {
				return nil, err
			}
			if c.PromiseID, err = r.readI32(); err != nil {
				return nil, err
			}
			if c.Args, err = r.readValues(); err != nil {
				return nil, err
			}
		}
	}

	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: %d trailing bytes in snapshot payload", libcm.ErrSnapshotCorrupt, r.remaining())
	}

	if dst != nil {
		return nil, nil
	}
	return &EncodedSnapshot{
		Version: version,
		State:   st,
	}, nil
}

// Restore decodes data, creates a fresh VM, invokes opts.BindHost, verifies scriptSource
// and host bindings, and restores the VM to StatusIdle ready for ResolveHostCall/Step.
func Restore(data []byte, scriptSource string, opts RestoreOptions) (retVM *vm.VM, retErr error) {
	if !opts.Config.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if opts.Config.PanicRecoveryDisabled() {
					panic(r)
				}
				retVM = nil
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	maxBytes := opts.MaxSnapshotBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxSnapshotBytes
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: snapshot exceeds MaxSnapshotBytes (%d)", libcm.ErrSnapshotCorrupt, maxBytes)
	}
	var stateBuf vm.SnapshotState
	_, err := decode(data, false, &stateBuf)
	if err != nil {
		return nil, err
	}
	enc := struct{ State *vm.SnapshotState }{State: &stateBuf}

	def := libcm.DefaultConfig()
	cfg := opts.Config
	if cfg.MemoryLimitBytes == 0 {
		cfg.MemoryLimitBytes = def.MemoryLimitBytes
		if enc.State.Arena.Limit >= arena.MinMemoryLimit && enc.State.Arena.Limit < def.MemoryLimitBytes {
			cfg.MemoryLimitBytes = enc.State.Arena.Limit
		}
	}
	alignedMem := cfg.MemoryLimitBytes &^ 7
	if enc.State.Arena.Top >= 64 && enc.State.Arena.Top <= enc.State.Arena.Limit &&
		(alignedMem < arena.MinMemoryLimit || alignedMem < enc.State.Arena.Top) {
		return nil, fmt.Errorf("%w: configured memory limit %d < snapshot arena top %d",
			libcm.ErrOutOfMemory, cfg.MemoryLimitBytes, enc.State.Arena.Top)
	}
	if cfg.FuelLimit == 0 {
		cfg.FuelLimit = def.FuelLimit
		if enc.State.FuelLimit > 0 && enc.State.FuelLimit < def.FuelLimit {
			cfg.FuelLimit = enc.State.FuelLimit
		}
	}
	if opts.MinFuelUsed > cfg.FuelLimit {
		return nil, fmt.Errorf("%w: host minFuelUsed %d exceeds fuel limit %d",
			libcm.ErrSnapshotCorrupt, opts.MinFuelUsed, cfg.FuelLimit)
	}
	if cfg.MaxCallDepth == 0 {
		cfg.MaxCallDepth = def.MaxCallDepth
	}
	if cfg.MaxJSONDepth == 0 {
		cfg.MaxJSONDepth = def.MaxJSONDepth
	}
	if cfg.MaxOutputBytes == 0 {
		cfg.MaxOutputBytes = def.MaxOutputBytes
	}

	var baseImg *vm.BaseImage
	if opts.BaseImage != nil {
		baseImg = opts.BaseImage
	} else if defBase, bErr := getDefaultBaseImage(); bErr == nil && defBase != nil && alignedMem >= defBase.ArenaBytes() {
		baseImg = defBase
	}

	var v *vm.VM
	if opts.BindHost == nil && baseImg != nil {
		v, err = vm.RestoreFromBase(baseImg, cfg, enc.State, scriptSource, opts.CompileOpts, opts.VMOptions...)
		if err != nil {
			return nil, err
		}
	} else {
		if baseImg != nil {
			var minCap uint32
			if uint64(len(enc.State.Arena.LiveBytes)) == uint64(enc.State.Arena.Top) &&
				enc.State.Arena.Top >= 64 && enc.State.Arena.Top <= alignedMem {
				minCap = arena.SnapshotBufferLen(enc.State.Arena.Top, alignedMem)
			}
			v, err = vm.NewFromBaseWithMinCap(baseImg, cfg, minCap, opts.VMOptions...)
		} else {
			v, err = vm.New(cfg, opts.VMOptions...)
		}
		if err != nil {
			return nil, err
		}
		if opts.BindHost != nil {
			if cfg.FuelLimit < def.FuelLimit {
				v.ResetFuel(def.FuelLimit)
			}
			if err := opts.BindHost(v); err != nil {
				return nil, err
			}
			v.ResetFuel(cfg.FuelLimit)
		}
		if err := v.RestoreIdleState(enc.State, scriptSource, opts.CompileOpts); err != nil {
			return nil, err
		}
	}
	if opts.MinFuelUsed > 0 && v.FuelUsed() < opts.MinFuelUsed {
		if err := v.ChargeFuel(opts.MinFuelUsed - v.FuelUsed()); err != nil {
			return nil, fmt.Errorf("%w: failed to apply host minFuelUsed %d: %v",
				libcm.ErrSnapshotCorrupt, opts.MinFuelUsed, err)
		}
	}
	return v, nil
}

// ---- Deterministic Fixed-Width Binary Writer / Reader ----

type binWriter struct {
	buf []byte
}

func (w *binWriter) writeRaw(b []byte) {
	w.buf = append(w.buf, b...)
}

func (w *binWriter) writeU8(v uint8) {
	w.buf = append(w.buf, v)
}

func (w *binWriter) writeBool(b bool) {
	if b {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

func (w *binWriter) writeU16(v uint16) {
	w.buf = binary.LittleEndian.AppendUint16(w.buf, v)
}

func (w *binWriter) writeU32(v uint32) {
	w.buf = binary.LittleEndian.AppendUint32(w.buf, v)
}

func (w *binWriter) writeI32(v int32) {
	w.buf = binary.LittleEndian.AppendUint32(w.buf, uint32(v))
}

func (w *binWriter) writeU64(v uint64) {
	w.buf = binary.LittleEndian.AppendUint64(w.buf, v)
}

func (w *binWriter) writeBytes(b []byte) {
	w.writeU32(uint32(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *binWriter) writeString(s string) {
	w.writeU32(uint32(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *binWriter) writeValues(vals []value.Value) {
	w.writeU32(uint32(len(vals)))
	for _, v := range vals {
		w.writeU64(uint64(v))
	}
}

type binReader struct {
	buf []byte
	pos int
}

func (r *binReader) remaining() int {
	return len(r.buf) - r.pos
}

func (r *binReader) readRaw(n int) ([]byte, error) {
	if n < 0 || n > r.remaining() {
		return nil, fmt.Errorf("%w: unexpected EOF reading %d bytes (have %d)", libcm.ErrSnapshotCorrupt, n, r.remaining())
	}
	b := r.buf[r.pos : r.pos+n]
	r.pos += n
	return b, nil
}

func (r *binReader) readU8() (uint8, error) {
	b, err := r.readRaw(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *binReader) readBool() (bool, error) {
	v, err := r.readU8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, fmt.Errorf("%w: invalid bool byte %d", libcm.ErrSnapshotCorrupt, v)
	}
	return v == 1, nil
}

func (r *binReader) readU16() (uint16, error) {
	b, err := r.readRaw(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(b), nil
}

func (r *binReader) readU32() (uint32, error) {
	b, err := r.readRaw(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (r *binReader) readI32() (int32, error) {
	u, err := r.readU32()
	return int32(u), err
}

func (r *binReader) readU64() (uint64, error) {
	b, err := r.readRaw(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

// readCount reads a uint32 slice length and verifies that count*minElemBytes fits
// within r.remaining(), preventing OOM allocations from corrupt length prefixes.
func (r *binReader) readCount(minElemBytes uint64) (int, error) {
	n, err := r.readU32()
	if err != nil {
		return 0, err
	}
	if minElemBytes > 0 && uint64(n) > uint64(r.remaining())/minElemBytes {
		return 0, fmt.Errorf("%w: slice count %d exceeds remaining payload %d bytes",
			libcm.ErrSnapshotCorrupt, n, r.remaining())
	}
	return int(n), nil
}

// Unlike ordinary lists, these tables can encode a whole Go struct in just
// one byte (an absent slot), so remaining wire bytes alone are not a safe cap.
func (r *binReader) readDirectoryCount(maxEntries int) (int, error) {
	n, err := r.readCount(1)
	if err != nil {
		return 0, err
	}
	if n > maxEntries {
		return 0, fmt.Errorf("%w: async directory count %d exceeds limit %d", libcm.ErrSnapshotCorrupt, n, maxEntries)
	}
	return n, nil
}

func (r *binReader) readBytes() ([]byte, error) {
	n, err := r.readCount(1)
	if err != nil {
		return nil, err
	}
	raw, err := r.readRaw(n)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, raw)
	return out, nil
}

func (r *binReader) readString() (string, error) {
	n, err := r.readCount(1)
	if err != nil {
		return "", err
	}
	raw, err := r.readRaw(n)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (r *binReader) readStringView() (string, error) {
	n, err := r.readCount(1)
	if err != nil {
		return "", err
	}
	raw, err := r.readRaw(n)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", nil
	}
	return unsafe.String(unsafe.SliceData(raw), n), nil
}

func (r *binReader) readValues() ([]value.Value, error) {
	n, err := r.readCount(8)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	raw, err := r.readRaw(n * 8) // readCount already checked the full byte span
	if err != nil {
		return nil, err
	}
	out := make([]value.Value, n)
	for i := range out {
		out[i] = value.Value(binary.LittleEndian.Uint64(raw[:8]))
		raw = raw[8:]
	}
	return out, nil
}
