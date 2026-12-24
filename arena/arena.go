// Package arena implements a contiguous, 8-byte-aligned byte-slice heap with
// hard memoryLimit enforcement, safepoint-only 4-pass sliding mark-compact GC,
// and zero Go pointers inside heap cells.
package arena

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

const (
	// NullOffset is the sentinel offset representing a null/absent cell handle.
	// Offset 0 is permanently occupied by the KindRoots cell, so no user cell
	// ever has offset 0.
	NullOffset uint32 = 0

	// RootsOffset is the fixed arena offset of the KindRoots cell.
	RootsOffset uint32 = 0

	// CellHeaderSize is the size in bytes of the 8-byte cell header present
	// at the start of every heap cell:
	//   [0]    CellKind (uint8)
	//   [1]    gcBits   (uint8, bit 0 = marked)
	//   [2..3] flags    (uint16, little-endian)
	//   [4..7] size     (uint32, little-endian, 8-byte aligned, >= 8)
	CellHeaderSize uint32 = 8

	// MinMemoryLimit is the minimum allowed arena memory limit in bytes.
	MinMemoryLimit uint32 = 4096

	// initialBufSize is the initial backing buffer allocation before lazy growth up to limit.
	initialBufSize uint32 = 4096

	// baseCardShift defines the 512-byte card granularity for the sealed-base
	// remembered set (dirtyBase). 8 inline uint64 words cover up to 256 KiB of
	// sealed base image with zero heap allocation on Clone().
	baseCardShift        = 9
	dirtyBaseInlineWords = 8

	gcMarkBit byte = 0x01

	// KindRoots layout (64 bytes total):
	//   [0..7]   header (KindRoots, size=64)
	//   [8..11]  atomCount (uint32, non-pointer metadata)
	//   [12..15] nextSymbolID (uint32, non-pointer metadata)
	//   [16..63] 12 traced uint32 root slots
	rootsAtomCountOff     uint32 = 8
	rootsSymbolCounterOff uint32 = 12
	rootsSlotsOff         uint32 = 16
	numRootSlots                 = 12
	rootsCellSize         uint32 = 16 + numRootSlots*4 // 64 bytes
)

// CellKind identifies the layout and GC tracing rules of a heap cell.
type CellKind uint8

const (
	KindInvalid              CellKind = 0
	KindRoots                CellKind = 1
	KindFree                 CellKind = 2
	KindString               CellKind = 3
	KindValueArray           CellKind = 4
	KindByteArray            CellKind = 5
	KindPropTable            CellKind = 6
	KindObject               CellKind = 7
	KindArray                CellKind = 8
	KindBoxCell              CellKind = 9
	KindFuncTemplate         CellKind = 10
	KindClosure              CellKind = 11
	KindFrameSlice           CellKind = 12
	KindHostCall             CellKind = 13
	KindSymbol               CellKind = 14
	KindAccessor             CellKind = 15
	KindBigInt               CellKind = 16
	KindWeakMap              CellKind = 17
	KindWeakSet              CellKind = 18
	KindWeakRef              CellKind = 19
	KindFinalizationRegistry CellKind = 20
	KindProxy                CellKind = 21
)

// RootSlot identifies a traced root slot inside the fixed KindRoots cell at offset 0.
type RootSlot uint32

const (
	RootAtomTable        RootSlot = 0
	RootGlobalObject     RootSlot = 1
	RootObjectProto      RootSlot = 2
	RootArrayProto       RootSlot = 3
	RootFunctionProto    RootSlot = 4
	RootStringProto      RootSlot = 5
	RootErrorProto       RootSlot = 6
	RootPromiseProto     RootSlot = 7
	RootMicrotaskQueue   RootSlot = 8
	RootPendingHostCalls RootSlot = 9
	RootUser0            RootSlot = 10
	RootUser1            RootSlot = 11
)

// Align8 rounds n up to the next multiple of 8 bytes.
func Align8(n uint32) uint32 {
	return (n + 7) &^ 7
}

type fwdEntry struct {
	oldOff uint32
	newOff uint32
	size   uint32
}

// FinalizerEntry holds a collected FinalizationRegistry callback and its held value.
type FinalizerEntry struct {
	Callback  value.Value
	HeldValue value.Value
}

// A collected registration remains unregisterable until its callback starts.
// The registry and holdings stay live for delivery, but the token stays weak.
type pendingFinalizer struct {
	FinalizerEntry
	registryOff uint32
	token       value.Value
}

const pendingFinalizerBytes = uint32(unsafe.Sizeof(pendingFinalizer{}))

// Arena is a contiguous byte-slice heap. Its hard memory limit includes the
// backing storage for queued finalizers.
// All heap references are 8-byte-aligned uint32 offsets into buf.
type Arena struct {
	buf         []byte
	limit       uint32
	top         uint32
	peakTop     uint32
	baseEnd     uint32
	gcThreshold uint32
	gcPending   bool
	gcCount     uint64

	// GCZeal test/debug mode (0 = disabled, zero runtime overhead).
	// When gcZeal > 0, every gcZeal-th dynamic allocation returns ErrOutOfMemory
	// to force a moving GC cycle, and Collect alternates a 16-byte KindFree pad
	// at baseEnd so live dynamic cells shift offsets on every zeal collection.
	gcZeal        uint32
	gcZealCounter uint32
	gcZealSkip    uint8

	// Sealed-base remembered set: baseCardFirstCell maps each 512-byte card in
	// [0, baseEnd) to the start offset of the first cell overlapping that card
	// (immutable after SealBaseImage, shared read-only across Clone()).
	// dirtyBase tracks which base cards have received writes referencing [baseEnd, top).
	baseCardFirstCell []uint32
	dirtyBase         []uint64
	dirtyBaseInline   [dirtyBaseInlineWords]uint64

	// Offset watches are ephemeral, not part of the arena image. The VM
	// re-registers them after compaction or restore before using its method IC.
	watchedPrototypes   [10]uint32
	maxWatchedPrototype uint32
	prototypeEpoch      uint64

	// Reusable GC scratch slices to avoid per-collection Go heap churn.
	gcWork     []uint32
	gcFwd      []fwdEntry
	gcFwdMap   []uint32
	gcPageIdx  []uint32
	gcWeakMaps []uint32
	gcWeakSets []uint32
	gcWeakRefs []uint32
	gcFinRegs  []uint32
	// Keep the backing slice anchored at index zero so capacity accounts for
	// its entire allocation, including entries already popped from the head.
	gcFinalizers        []pendingFinalizer
	gcFinalizerHead     int
	gcRemapFn           func(uint32) uint32
	gcRemapCompactStart uint32
	gcRemapTop          uint32
	gcRemapUseMap       bool
}

// New creates a new Arena with the given hard memoryLimit (must be >= MinMemoryLimit).
// The limit is aligned down to a multiple of 8 bytes. Offset 0 is initialized
// with the permanent KindRoots cell.
func New(memoryLimit uint32) (*Arena, error) {
	return NewWithInitialCap(memoryLimit, initialBufSize)
}

// NewWithInitialCap creates a new Arena with the given hard memoryLimit and an
// initial backing buffer capacity (clamped to [initialBufSize, limit] and aligned).
func NewWithInitialCap(memoryLimit, initialCap uint32) (*Arena, error) {
	if memoryLimit < MinMemoryLimit {
		return nil, fmt.Errorf("arena: memoryLimit %d is below minimum %d", memoryLimit, MinMemoryLimit)
	}
	limit := memoryLimit &^ 7
	// Clamp before aligning: Align8(initialCap) wraps uint32 for initialCap
	// within 7 bytes of the maximum, silently dropping the requested capacity.
	initLen := initialCap
	if initLen > limit {
		initLen = limit
	}
	initLen = Align8(initLen)
	if initLen < initialBufSize {
		initLen = initialBufSize
	}
	if initLen > limit {
		initLen = limit
	}

	a := &Arena{
		buf:         make([]byte, initLen),
		limit:       limit,
		top:         rootsCellSize,
		peakTop:     rootsCellSize,
		baseEnd:     rootsCellSize,
		gcThreshold: computeInitialThreshold(rootsCellSize, limit),
	}
	a.writeHeader(RootsOffset, KindRoots, 0, rootsCellSize)
	return a, nil
}

func computeInitialThreshold(top, limit uint32) uint32 {
	return computeNextThreshold(top, top, limit)
}

func cloneBufferLen(top, limit uint32) uint32 {
	const cloneHeadroom uint32 = 4096
	cloneLen := top
	if cloneLen < initialBufSize {
		cloneLen = initialBufSize
	}
	if limit-top >= cloneHeadroom {
		// uint64 arithmetic: top+cloneHeadroom+4095 can wrap uint32 near 4GiB.
		wanted := (uint64(top) + uint64(cloneHeadroom) + 4095) &^ 4095
		if wanted > uint64(limit) {
			wanted = uint64(limit)
		}
		if wanted > uint64(cloneLen) {
			cloneLen = uint32(wanted)
		}
	} else {
		cloneLen = limit
	}
	if cloneLen > limit {
		cloneLen = limit
	}
	if cloneLen < top {
		cloneLen = top
	}
	return cloneLen
}

// Clone returns an independent copy of the Arena by copying its live prefix.
// The backing buffer is right-sized to top + headroom (capped at limit), and
// collector scratch slices are kept nil/independent between clones.
func (a *Arena) Clone() *Arena {
	cloneLen := cloneBufferLen(a.top, a.heapLimit())
	cloneBuf := make([]byte, cloneLen)
	copy(cloneBuf, a.buf[:a.top])
	clone := &Arena{
		buf:               cloneBuf,
		limit:             a.limit,
		top:               a.top,
		peakTop:           a.top,
		baseEnd:           a.baseEnd,
		gcThreshold:       a.gcThreshold,
		gcPending:         a.gcPending,
		gcCount:           a.gcCount,
		gcZeal:            a.gcZeal,
		baseCardFirstCell: a.baseCardFirstCell,
	}
	if nWords := len(a.dirtyBase); nWords > 0 {
		if nWords <= len(clone.dirtyBaseInline) {
			clone.dirtyBase = clone.dirtyBaseInline[:nWords]
		} else {
			clone.dirtyBase = make([]uint64, nWords)
		}
		copy(clone.dirtyBase, a.dirtyBase)
	}
	clone.copyFinalizers(a.pendingFinalizers())
	return clone
}

// CloneWithLimit returns an independent copy of the Arena with hard memoryLimit
// set to limit (aligned down to 8 bytes). It must be at least MinMemoryLimit
// and large enough for the heap and pending finalizers.
func (a *Arena) CloneWithLimit(limit uint32) (*Arena, error) {
	return a.CloneWithLimitAndMinCap(limit, 0)
}

// CloneWithLimitAndMinCap returns an independent copy of the Arena with hard memoryLimit
// set to limit and an initial backing buffer of at least minCap bytes (clamped to limit).
func (a *Arena) CloneWithLimitAndMinCap(limit, minCap uint32) (*Arena, error) {
	targetLimit := limit &^ 7
	queueBytes := uint32(len(a.pendingFinalizers())) * pendingFinalizerBytes
	if targetLimit < MinMemoryLimit || targetLimit < a.top+queueBytes {
		return nil, fmt.Errorf("%w: configured memory limit %d < arena size %d",
			libcm.ErrOutOfMemory, limit, a.top+queueBytes)
	}
	heapLimit := targetLimit - queueBytes
	cloneLen := cloneBufferLen(a.top, heapLimit)
	if minCap > cloneLen {
		if minCap > heapLimit {
			minCap = heapLimit
		}
		cloneLen = minCap
	}
	cloneBuf := make([]byte, cloneLen)
	copy(cloneBuf, a.buf[:a.top])
	threshold := a.gcThreshold
	if targetLimit != a.limit {
		threshold = computeNextThreshold(a.top, a.baseEnd, heapLimit)
	}
	clone := &Arena{
		buf:               cloneBuf,
		limit:             targetLimit,
		top:               a.top,
		peakTop:           a.top,
		baseEnd:           a.baseEnd,
		gcThreshold:       threshold,
		gcPending:         a.top >= threshold,
		gcCount:           a.gcCount,
		gcZeal:            a.gcZeal,
		baseCardFirstCell: a.baseCardFirstCell,
	}
	if nWords := len(a.dirtyBase); nWords > 0 {
		if nWords <= len(clone.dirtyBaseInline) {
			clone.dirtyBase = clone.dirtyBaseInline[:nWords]
		} else {
			clone.dirtyBase = make([]uint64, nWords)
		}
		copy(clone.dirtyBase, a.dirtyBase)
	}
	clone.copyFinalizers(a.pendingFinalizers())
	return clone, nil
}

// ResetGCCount resets the completed GC cycle counter to zero.
func (a *Arena) ResetGCCount() {
	a.gcCount = 0
}

// SetGCZeal configures the GCZeal debug/test mode (0 disables it).
// When every > 0, every N-th dynamic allocation triggers ErrOutOfMemory so the
// VM's normal OOM-retry path invokes a moving mark-compact collection.
func (a *Arena) SetGCZeal(every uint32) {
	a.gcZeal = every
	a.gcZealCounter = 0
	a.gcZealSkip = 0
}

// GCZeal returns the currently configured GCZeal cadence (0 = disabled).
func (a *Arena) GCZeal() uint32 {
	return a.gcZeal
}

// ResetFrom resets a to match src, reusing a's backing buffer and GC scratch
// slices when capacity permits.
func (a *Arena) ResetFrom(src *Arena) error {
	if src == nil {
		return fmt.Errorf("arena: nil source arena")
	}
	return a.ResetFromBase(src, src.limit)
}

func (a *Arena) resetBufferFrom(src *Arena, limit uint32) {
	targetLen := cloneBufferLen(src.top, limit)
	prevLen := uint32(len(a.buf))
	if prevLen > targetLen {
		targetLen = min(prevLen, limit)
	}

	prevTop := a.top
	if uint32(cap(a.buf)) < targetLen {
		a.buf = make([]byte, targetLen)
	} else {
		a.buf = a.buf[:targetLen]
		if targetLen > prevLen {
			clear(a.buf[src.top:targetLen])
		} else if prevTop > src.top {
			clear(a.buf[src.top:min(prevTop, targetLen)])
		}
	}
	copy(a.buf[:src.top], src.buf[:src.top])
}

func (a *Arena) resetDirtyBaseFrom(src *Arena) {
	nWords := len(src.dirtyBase)
	if nWords == 0 {
		clear(a.dirtyBase)
		a.dirtyBase = nil
		return
	}
	if nWords <= len(a.dirtyBaseInline) {
		a.dirtyBase = a.dirtyBaseInline[:nWords]
	} else if cap(a.dirtyBase) >= nWords {
		// cap > dirtyBaseInlineWords guarantees backing storage is not dirtyBaseInline.
		a.dirtyBase = a.dirtyBase[:nWords]
	} else {
		a.dirtyBase = make([]uint64, nWords)
	}
	copy(a.dirtyBase, src.dirtyBase)
}

func (a *Arena) clearGCScratch() {
	a.gcWork = a.gcWork[:0]
	a.gcFwd = a.gcFwd[:0]
	a.gcFwdMap = a.gcFwdMap[:0]
	a.gcPageIdx = a.gcPageIdx[:0]
	a.gcWeakMaps = a.gcWeakMaps[:0]
	a.gcWeakSets = a.gcWeakSets[:0]
	a.gcWeakRefs = a.gcWeakRefs[:0]
	a.gcFinRegs = a.gcFinRegs[:0]
}

// ResetFromBase resets a to match src under newLimit (aligned down to 8 bytes),
// reusing a's backing buffer and GC scratch slices when capacity permits so
// steady-state sandbox resets perform zero Go heap allocations.
func (a *Arena) ResetFromBase(src *Arena, newLimit uint32) error {
	if a == nil {
		return fmt.Errorf("arena: nil destination arena")
	}
	if src == nil {
		return fmt.Errorf("arena: nil source arena")
	}
	limit := newLimit &^ 7
	queued := src.pendingFinalizers()
	queueBytes := uint32(len(queued)) * pendingFinalizerBytes
	if limit < MinMemoryLimit || limit < src.top+queueBytes {
		return libcm.ErrOutOfMemory
	}

	if a != src {
		a.resetBufferFrom(src, limit-queueBytes)
		a.top = src.top
		a.baseEnd = src.baseEnd
		a.gcCount = src.gcCount
		a.baseCardFirstCell = src.baseCardFirstCell
		a.resetDirtyBaseFrom(src)
		a.copyFinalizers(queued)
	} else {
		a.setLimit(limit)
	}

	a.limit = limit
	a.peakTop = a.top
	if a != src && a.heapLimit() == src.heapLimit() {
		a.gcThreshold = src.gcThreshold
		a.gcPending = src.gcPending
	} else {
		a.gcThreshold = computeNextThreshold(a.top, a.baseEnd, a.heapLimit())
		a.gcPending = a.top >= a.gcThreshold
	}
	a.gcZealCounter = 0
	a.gcZealSkip = 0
	a.clearGCScratch()
	return nil
}

// SealBaseImage marks all currently allocated cells [0, top) as a nonmoving,
// permanently retained base-image prefix so subsequent mark-compact collections
// skip sliding them (mutated base-image cells are still scanned and rewritten
// for outgoing dynamic references via the dirty-base card table).
func (a *Arena) SealBaseImage() {
	if a.top > a.baseEnd {
		a.baseEnd = a.top
	}
	a.rebuildBaseCards()
	a.peakTop = a.top
	a.gcCount = 0
	a.gcThreshold = computeNextThreshold(a.top, a.baseEnd, a.heapLimit())
	a.gcPending = a.top >= a.gcThreshold
}

func (a *Arena) rebuildBaseCards() {
	if a.baseEnd <= rootsCellSize {
		a.baseCardFirstCell = nil
		a.dirtyBase = nil
		return
	}
	numCards := uint32((uint64(a.baseEnd) + (1 << baseCardShift) - 1) >> baseCardShift)
	cards := make([]uint32, numCards)
	for cur := rootsCellSize; cur < a.baseEnd; {
		sz := a.CellSizeOf(cur)
		if sz < CellHeaderSize {
			break
		}
		c0 := cur >> baseCardShift
		end := uint64(cur) + uint64(sz)
		c1 := uint32((end - 1) >> baseCardShift)
		if c1 >= numCards {
			c1 = numCards - 1
		}
		for c := c0; c <= c1; c++ {
			if cards[c] == 0 {
				cards[c] = cur
			}
		}
		if end >= uint64(a.baseEnd) {
			break
		}
		cur = uint32(end)
	}
	a.baseCardFirstCell = cards
	numWords := int((numCards + 63) >> 6)
	if numWords <= len(a.dirtyBaseInline) {
		clear(a.dirtyBaseInline[:numWords])
		a.dirtyBase = a.dirtyBaseInline[:numWords]
	} else {
		a.dirtyBase = make([]uint64, numWords)
	}
}

func (a *Arena) markBaseDirty(off uint32) {
	if wi := off >> (baseCardShift + 6); off >= rootsCellSize && off < a.baseEnd && int(wi) < len(a.dirtyBase) {
		a.dirtyBase[wi] |= 1 << ((off >> baseCardShift) & 63)
	}
}

// UsedBytes returns the number of bytes currently allocated in the arena.
func (a *Arena) UsedBytes() uint32 { return a.top }

// PeakBytes returns the high-water mark of bytes allocated in the arena since
// creation, SealBaseImage, ResetFromBase, or RestoreSnapshot/CommitSnapshot.
func (a *Arena) PeakBytes() uint32 { return max(a.peakTop, a.top) }

// LimitBytes returns the hard arena memory limit in bytes.
func (a *Arena) LimitBytes() uint32 { return a.limit }

// heapLimit is the part of the memory budget not reserved by the pending queue.
func (a *Arena) heapLimit() uint32 {
	return a.limit - uint32(cap(a.gcFinalizers))*pendingFinalizerBytes
}

// RemainingBytes returns the remaining allocatable bytes before hitting the arena limit.
func (a *Arena) RemainingBytes() uint32 {
	limit := a.heapLimit()
	if a.top >= limit {
		return 0
	}
	return limit - a.top
}

// GCCount returns the total number of completed garbage collections.
func (a *Arena) GCCount() uint64 { return a.gcCount }

// BaseEnd returns the end offset of the sealed base-image prefix.
func (a *Arena) BaseEnd() uint32 { return a.baseEnd }

// Bytes returns the underlying arena byte slice for inline hot-path reads/writes.
// Callers must never retain the slice across operations that may grow or compact the arena.
func (a *Arena) Bytes() []byte { return a.buf }

// MaxWatchedPrototype returns the highest arena offset among watched builtin prototypes.
func (a *Arena) MaxWatchedPrototype() uint32 { return a.maxWatchedPrototype }

// GCPending reports whether the arena has reached its GC trigger threshold
// and should collect at the next VM safepoint.
func (a *Arena) GCPending() bool { return a.gcPending }

// GetRoot reads a traced uint32 cell handle from the fixed KindRoots cell.
func (a *Arena) GetRoot(slot RootSlot) uint32 {
	if slot >= numRootSlots {
		return NullOffset
	}
	return a.getU32(rootsSlotsOff + uint32(slot)*4)
}

// SetRoot stores a traced uint32 cell handle in the fixed KindRoots cell.
func (a *Arena) SetRoot(slot RootSlot, off uint32) {
	if slot >= numRootSlots {
		return
	}
	a.putU32(rootsSlotsOff+uint32(slot)*4, off)
}

// CellKindOf returns the CellKind recorded in the header of the cell at off.
func (a *Arena) CellKindOf(off uint32) CellKind {
	return CellKind(a.buf[off])
}

// CellSizeOf returns the 8-byte-aligned total size of the cell at off.
func (a *Arena) CellSizeOf(off uint32) uint32 {
	return LEU32(a.buf[off+4 : off+8])
}

// CellFlagsOf returns the 16-bit header flags of the cell at off.
func (a *Arena) CellFlagsOf(off uint32) uint16 {
	return LEU16(a.buf[off+2 : off+4])
}

// SetCellFlags updates the 16-bit header flags of the cell at off.
func (a *Arena) SetCellFlags(off uint32, flags uint16) {
	a.notePrototypeMutation(off)
	LEPutU16(a.buf[off+2:off+4], flags)
}

func (a *Arena) writeHeader(off uint32, kind CellKind, flags uint16, size uint32) {
	LEPutU64(a.buf[off:off+8], uint64(kind)|(uint64(flags)<<16)|(uint64(size)<<32))
}

func (a *Arena) isMarked(off uint32) bool {
	return (a.buf[off+1] & gcMarkBit) != 0
}

func (a *Arena) setMarked(off uint32) {
	a.buf[off+1] |= gcMarkBit
}

func (a *Arena) clearMarked(off uint32) {
	a.buf[off+1] &^= gcMarkBit
}

func (a *Arena) getU16(off uint32) uint16 {
	return LEU16(a.buf[off : off+2])
}

func (a *Arena) putU16(off uint32, v uint16) {
	LEPutU16(a.buf[off:off+2], v)
}

func (a *Arena) getU32(off uint32) uint32 {
	return LEU32(a.buf[off : off+4])
}

func (a *Arena) putU32(off uint32, v uint32) {
	LEPutU32(a.buf[off:], v)
	if off < a.baseEnd && v >= a.baseEnd {
		a.markBaseDirty(off)
	}
}

func (a *Arena) getU64(off uint32) uint64 {
	return LEU64(a.buf[off : off+8])
}

func (a *Arena) putU64(off uint32, v uint64) {
	LEPutU64(a.buf[off:off+8], v)
}

func (a *Arena) getVal(off uint32) value.Value {
	return value.Value(a.getU64(off))
}

func (a *Arena) putVal(off uint32, v value.Value) {
	LEPutU64(a.buf[off:], uint64(v))
	if off < a.baseEnd && v.IsRef() && uint32(v) >= a.baseEnd {
		a.markBaseDirty(off)
	}
}

//go:noinline
func (a *Arena) shouldZealOOM() bool {
	if a.gcZealSkip > 0 {
		a.gcZealSkip--
		return false
	}
	a.gcZealCounter++
	if a.gcZealCounter >= a.gcZeal {
		a.gcZealCounter = 0
		return true
	}
	return false
}

//go:noinline
func (a *Arena) growBuf(needed uint32) {
	limit := a.heapLimit()
	newLen := uint32(len(a.buf)) * 2
	if newLen < uint32(len(a.buf)) || newLen > limit {
		newLen = limit
	}
	if newLen < needed {
		newLen = needed
	}
	if newLen > limit {
		newLen = limit
	}
	next := make([]byte, newLen)
	copy(next[:a.top], a.buf[:a.top])
	a.buf = next
}

// allocRaw bump-allocates a zeroed cell of the given kind and size.
// It never triggers garbage collection mid-operation; if the allocation would
// exceed the budget remaining after queue storage, it returns libcm.ErrOutOfMemory.
func (a *Arena) allocRaw(kind CellKind, rawSize uint32) (uint32, error) {
	if rawSize < CellHeaderSize || rawSize > math.MaxUint32-7 {
		return NullOffset, libcm.ErrOutOfMemory
	}
	if a.gcZeal != 0 && a.shouldZealOOM() {
		return NullOffset, libcm.ErrOutOfMemory
	}
	size := Align8(rawSize)
	if size > a.RemainingBytes() {
		return NullOffset, libcm.ErrOutOfMemory
	}

	needed := a.top + size
	if needed > uint32(len(a.buf)) {
		a.growBuf(needed)
	}

	off := a.top
	a.top = needed
	// Invariant: buf[a.top:] is maintained zeroed by New, Clone, growth, and Collect.
	a.writeHeader(off, kind, 0, size)
	if a.top >= a.gcThreshold {
		a.gcPending = true
	}
	return off, nil
}

// AllocWithGC runs an allocation callback at a safepoint. If the callback fails
// with libcm.ErrOutOfMemory, AllocWithGC runs one mark-compact Collect cycle
// and retries the callback once. If it still fails, libcm.ErrOutOfMemory is returned.
func (a *Arena) AllocWithGC(
	extraRoots []uint32,
	updateExtra func(remap func(uint32) uint32),
	fn func() (uint32, error),
) (uint32, error) {
	off, err := fn()
	if err == nil || !errors.Is(err, libcm.ErrOutOfMemory) {
		return off, err
	}
	if err := a.Collect(extraRoots, updateExtra); err != nil {
		return NullOffset, err
	}
	return fn()
}
