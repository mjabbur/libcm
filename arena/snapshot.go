package arena

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

// Snapshot captures the complete serializable state of an Arena.
// All heap objects, strings, and the interned atom table live inside LiveBytes.
type Snapshot struct {
	Limit       uint32
	Top         uint32
	BaseEnd     uint32
	GCThreshold uint32
	GCPending   bool
	GCCount     uint64
	LiveBytes   []byte // exact copy of buf[:top]
}

// ExportSnapshot returns a self-contained copy of the arena's live state.
func (a *Arena) ExportSnapshot() Snapshot {
	live := make([]byte, a.top)
	copy(live, a.buf[:a.top])
	return Snapshot{
		Limit:       a.limit,
		Top:         a.top,
		BaseEnd:     a.baseEnd,
		GCThreshold: a.gcThreshold,
		GCPending:   a.gcPending,
		GCCount:     a.gcCount,
		LiveBytes:   live,
	}
}

func validateSnapshotHeader(s Snapshot) error {
	if s.Limit < MinMemoryLimit || (s.Limit&7) != 0 {
		return fmt.Errorf("%w: invalid arena limit %d", libcm.ErrSnapshotCorrupt, s.Limit)
	}
	if s.Top < rootsCellSize || s.Top > s.Limit || (s.Top&7) != 0 {
		return fmt.Errorf("%w: invalid arena top %d (limit %d)", libcm.ErrSnapshotCorrupt, s.Top, s.Limit)
	}
	if uint64(len(s.LiveBytes)) != uint64(s.Top) {
		return fmt.Errorf("%w: arena live byte length %d != top %d", libcm.ErrSnapshotCorrupt, len(s.LiveBytes), s.Top)
	}
	if s.BaseEnd < rootsCellSize || s.BaseEnd > s.Top || (s.BaseEnd&7) != 0 {
		return fmt.Errorf("%w: invalid arena baseEnd %d (top %d)", libcm.ErrSnapshotCorrupt, s.BaseEnd, s.Top)
	}
	return nil
}

// RestoreSnapshot validates s and reconstructs an independent Arena from it.
// Returns libcm.ErrSnapshotCorrupt if any structural or bounds invariant fails.
func RestoreSnapshot(s Snapshot) (*Arena, error) {
	if err := validateSnapshotHeader(s); err != nil {
		return nil, err
	}
	const stackStartWords = 512 // covers up to 256 KiB arena on the stack
	var stackStarts [stackStartWords]uint64
	numWords := int((uint64(s.Top) + 511) >> 9)
	var starts []uint64
	if numWords <= stackStartWords {
		starts = stackStarts[:numWords]
	} else {
		starts = make([]uint64, numWords)
	}
	return restoreSnapshotInto(s, starts)
}

// RestoreSnapshotWithStarts validates s, reconstructs an independent Arena from it,
// and returns the cell-start bitset (reusing startsBuf when large enough).
func RestoreSnapshotWithStarts(s Snapshot, startsBuf []uint64) (*Arena, []uint64, error) {
	if err := validateSnapshotHeader(s); err != nil {
		return nil, nil, err
	}
	numWords := int((uint64(s.Top) + 511) >> 9)
	var starts []uint64
	if cap(startsBuf) >= numWords {
		starts = startsBuf[:numWords]
		clear(starts)
	} else {
		starts = make([]uint64, numWords)
	}
	a, err := restoreSnapshotInto(s, starts)
	if err != nil {
		return nil, nil, err
	}
	return a, starts, nil
}

// SnapshotBufferLen returns the backing buffer size that RestoreSnapshot /
// CommitSnapshot allocates for a snapshot with the given top and memory limit.
func SnapshotBufferLen(top, limit uint32) uint32 {
	const restoreHeadroom uint32 = 4096
	bufLen := top
	if bufLen < initialBufSize {
		bufLen = initialBufSize
	}
	if limit >= top && limit-top >= restoreHeadroom {
		wanted64 := (uint64(top) + uint64(restoreHeadroom) + 4095) &^ 4095
		if wanted64 > uint64(limit) {
			wanted64 = uint64(limit)
		}
		if uint32(wanted64) > bufLen {
			bufLen = uint32(wanted64)
		}
	} else {
		bufLen = limit
	}
	if bufLen > limit {
		bufLen = limit
	}
	if bufLen < top {
		bufLen = top
	}
	return bufLen
}

// ValidateSnapshotForRestore validates s and returns a read-only Arena view
// backed directly by s.LiveBytes together with the cell-start bitset (reusing
// startsBuf when large enough), avoiding any arena buffer allocation until
// CommitSnapshot / NewCommittedSnapshot is called after all higher-level checks pass.
//
// Callers MUST treat the returned Arena as strictly read-only and MUST NOT
// retain or install it directly (it aliases s.LiveBytes).
func ValidateSnapshotForRestore(s Snapshot, startsBuf []uint64) (*Arena, []uint64, error) {
	a := &Arena{}
	starts, _, _, err := ValidateSnapshotInto(a, s, startsBuf, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return a, starts, nil
}

// ValidateSnapshotInto initializes dst as a read-only Arena view backed directly
// by s.LiveBytes together with the cell-start bitset (reusing startsBuf when large
// enough), avoiding heap allocation of a temporary Arena wrapper during restore.
//
// If internalPTBuf is non-nil (typically a stack-backed slice for VM restore), Pass 2
// additionally enforces VM property-slot hygiene (no non-accessor internal refs on
// non-internal keys, no accessors on '\x00'-prefixed internal keys), records in
// internalPTBits which KindPropTable cells contain at least one '\x00'-prefixed key,
// and appends into vmOffsBuf the cell offsets that require VM-level validation.
//
// Callers MUST treat dst as strictly read-only and MUST NOT retain or install it
// directly (it aliases s.LiveBytes).
func ValidateSnapshotInto(dst *Arena, s Snapshot, startsBuf, internalPTBuf []uint64, vmOffsBuf []uint32) ([]uint64, []uint64, []uint32, error) {
	if err := validateSnapshotHeader(s); err != nil {
		return nil, nil, nil, err
	}
	numWords := int((uint64(s.Top) + 511) >> 9)
	var starts []uint64
	if cap(startsBuf) >= numWords {
		starts = startsBuf[:numWords]
		clear(starts)
	} else {
		starts = make([]uint64, numWords)
	}
	var internalPTBits []uint64
	if internalPTBuf != nil {
		if cap(internalPTBuf) >= numWords {
			internalPTBits = internalPTBuf[:numWords]
			clear(internalPTBits)
		} else {
			internalPTBits = make([]uint64, numWords)
		}
	}
	vmOffs, err := validateLiveCellsBounded(s.LiveBytes, s.Top, s.BaseEnd, starts, internalPTBits, vmOffsBuf)
	if err != nil {
		return nil, nil, nil, err
	}
	*dst = Arena{
		buf:         s.LiveBytes,
		limit:       s.Limit,
		top:         s.Top,
		peakTop:     s.Top,
		baseEnd:     s.BaseEnd,
		gcThreshold: s.GCThreshold,
		gcPending:   s.GCPending,
		gcCount:     s.GCCount,
	}
	return starts, internalPTBits, vmOffs, nil
}

// CommitSnapshot atomically installs a previously validated Snapshot s into a
// under targetLimit (already aligned and >= max(MinMemoryLimit, s.Top)).
// When a.buf has sufficient capacity and does not alias s.LiveBytes, the backing
// buffer is reused in place with tail-only zeroing.
func (a *Arena) CommitSnapshot(s Snapshot, targetLimit uint32) {
	bufLen := SnapshotBufferLen(s.Top, targetLimit)
	canReuse := cap(a.buf) >= int(bufLen)
	if canReuse && len(s.LiveBytes) > 0 && cap(a.buf) > 0 && &a.buf[:1][0] == &s.LiveBytes[0] {
		canReuse = false
	}
	if canReuse {
		buf := a.buf[:bufLen]
		copy(buf[:s.Top], s.LiveBytes)
		if bufLen > s.Top {
			clear(buf[s.Top:bufLen])
		}
		a.buf = buf
	} else {
		buf := make([]byte, bufLen)
		copy(buf[:s.Top], s.LiveBytes)
		a.buf = buf
	}
	a.limit = targetLimit
	a.top = s.Top
	a.peakTop = s.Top
	a.baseEnd = s.BaseEnd
	if targetLimit == s.Limit {
		threshold := s.GCThreshold
		if threshold < s.Top {
			threshold = s.Top
		}
		if threshold > targetLimit {
			threshold = targetLimit
		}
		a.gcThreshold = threshold
		a.gcPending = s.GCPending
	} else {
		a.gcThreshold = computeNextThreshold(s.Top, s.BaseEnd, targetLimit)
		a.gcPending = s.Top >= a.gcThreshold
	}
	a.gcCount = s.GCCount
	a.gcZealCounter = 0
	a.gcZealSkip = 0
	a.baseCardFirstCell = nil
	clear(a.dirtyBase)
	a.dirtyBase = nil
	a.dirtyBaseInline = [dirtyBaseInlineWords]uint64{}
	a.clearGCScratch()
	a.gcFinalizers = nil
	a.gcFinalizerHead = 0
}

// NewCommittedSnapshot allocates a single independent Arena for a previously
// validated Snapshot s under targetLimit (already aligned and >= max(MinMemoryLimit, s.Top)).
func NewCommittedSnapshot(s Snapshot, targetLimit uint32) *Arena {
	a := &Arena{}
	a.CommitSnapshot(s, targetLimit)
	return a
}

func restoreSnapshotInto(s Snapshot, starts []uint64) (*Arena, error) {
	// Validate the permanent KindRoots cell at offset 0 and walk every cell in [0, top)
	// enforcing per-kind minimum sizes, internal bounds, cell-start boundaries, and references.
	if _, err := validateLiveCellsBounded(s.LiveBytes, s.Top, s.BaseEnd, starts, nil, nil); err != nil {
		return nil, err
	}

	return NewCommittedSnapshot(s, s.Limit), nil
}

func setCellStart(starts []uint64, off uint32) {
	slot := off >> 3
	starts[slot>>6] |= uint64(1) << (slot & 63)
}

func hasCellStart(starts []uint64, top, off uint32) bool {
	if off >= top || (off&7) != 0 {
		return false
	}
	slot := off >> 3
	return (starts[slot>>6] & (uint64(1) << (slot & 63))) != 0
}

func validateLiveCellsBounded(live []byte, top, baseEnd uint32, starts, internalPTBits []uint64, vmOffs []uint32) ([]uint32, error) {
	if len(live) < int(rootsCellSize) || (top&7) != 0 {
		return nil, fmt.Errorf("%w: arena shorter than roots cell", libcm.ErrSnapshotCorrupt)
	}
	live = live[:top]
	if top > 0 {
		_ = starts[(top-1)>>9]
	}
	rootKind := CellKind(live[0])
	rootSize := binary.LittleEndian.Uint32(live[4:8])
	if rootKind != KindRoots || rootSize != rootsCellSize {
		return nil, fmt.Errorf("%w: invalid roots cell header (kind=%d size=%d)", libcm.ErrSnapshotCorrupt, rootKind, rootSize)
	}

	symCounter := binary.LittleEndian.Uint32(live[rootsSymbolCounterOff : rootsSymbolCounterOff+4])
	const maxStackSymBits = 1024 // covers symIDs 1..1024 on the stack
	var seenSymBits [maxStackSymBits / 64]uint64
	var seenSymIDs map[uint32]struct{}

	var off uint32
	for off < top {
		hdr := binary.LittleEndian.Uint64(live[off : off+8])
		kind := CellKind(hdr)
		size := uint32(hdr >> 32)
		if kind == KindInvalid || kind > KindProxy || byte(hdr>>8) != 0 {
			if kind == KindInvalid || kind > KindProxy {
				return nil, fmt.Errorf("%w: invalid cell kind %d at offset %d", libcm.ErrSnapshotCorrupt, kind, off)
			}
			return nil, fmt.Errorf("%w: non-zero gcBits %d at offset %d", libcm.ErrSnapshotCorrupt, byte(hdr>>8), off)
		}
		if size < CellHeaderSize || (size&7) != 0 || size > top-off {
			return nil, fmt.Errorf("%w: invalid cell size %d at offset %d (top %d)", libcm.ErrSnapshotCorrupt, size, off, top)
		}
		// GC scans the base and compactable suffix separately. The boundary
		// may be at Top (an empty suffix) but never in the middle of a cell.
		if off < baseEnd && size > baseEnd-off {
			return nil, fmt.Errorf("%w: arena baseEnd %d splits the cell at %d", libcm.ErrSnapshotCorrupt, baseEnd, off)
		}
		// Inline the four most frequent cell kinds in Pass 1 to avoid ~2,000 non-inlined calls.
		switch kind {
		case KindObject:
			if size != objCellSize {
				return nil, fmt.Errorf("%w: KindObject at %d invalid size %d (want %d)", libcm.ErrSnapshotCorrupt, off, size, objCellSize)
			}
		case KindString:
			if size < strBaseSize {
				return nil, fmt.Errorf("%w: KindString at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, strBaseSize)
			}
			lh := binary.LittleEndian.Uint64(live[off+strLenOff : off+strLenOff+8])
			byteLen := uint32(lh)
			if uint64(strBaseSize)+uint64(byteLen) > uint64(size) {
				return nil, fmt.Errorf("%w: KindString at %d byteLen %d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, byteLen, size)
			}
			if uint32(lh>>32) != fnv1aStringContinue(2166136261, live[off+strDataOff:off+strDataOff+byteLen]) {
				return nil, fmt.Errorf("%w: invalid string hash at %d", libcm.ErrSnapshotCorrupt, off)
			}
		case KindPropTable:
			if size < ptBaseSize {
				return nil, fmt.Errorf("%w: KindPropTable at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, ptBaseSize)
			}
			cc := binary.LittleEndian.Uint64(live[off+ptCountOff : off+ptCountOff+8])
			count := uint32(cc)
			capVal := uint32(cc >> 32)
			if capVal == 0 || (capVal&(capVal-1)) != 0 || count > capVal || uint64(ptBaseSize)+uint64(capVal)*uint64(ptEntrySize) > uint64(size) {
				return nil, fmt.Errorf("%w: KindPropTable at %d invalid count=%d cap=%d size=%d", libcm.ErrSnapshotCorrupt, off, count, capVal, size)
			}
		case KindValueArray:
			if size < vaBaseSize {
				return nil, fmt.Errorf("%w: KindValueArray at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, vaBaseSize)
			}
			nc := binary.LittleEndian.Uint64(live[off+vaLenOff : off+vaLenOff+8])
			n := uint32(nc)
			capVal := uint32(nc >> 32)
			if n > capVal || capVal > maxValueArrayCap || uint64(vaBaseSize)+uint64(capVal)*8 > uint64(size) {
				return nil, fmt.Errorf("%w: KindValueArray at %d invalid len=%d cap=%d size=%d", libcm.ErrSnapshotCorrupt, off, n, capVal, size)
			}
		default:
			if err := validateCellBounds(live, off, kind, size); err != nil {
				return nil, err
			}
			if kind == KindSymbol {
				symID := binary.LittleEndian.Uint32(live[off+symIDOff : off+symIDOff+4])
				if symID == 0 || symID > symCounter {
					return nil, fmt.Errorf("%w: KindSymbol at %d has invalid symID %d (counter=%d)", libcm.ErrSnapshotCorrupt, off, symID, symCounter)
				}
				if symID <= maxStackSymBits {
					bitIdx := symID - 1
					word := bitIdx >> 6
					mask := uint64(1) << (bitIdx & 63)
					if (seenSymBits[word] & mask) != 0 {
						return nil, fmt.Errorf("%w: duplicate KindSymbol symID %d at offset %d", libcm.ErrSnapshotCorrupt, symID, off)
					}
					seenSymBits[word] |= mask
				} else {
					if seenSymIDs == nil {
						seenSymIDs = make(map[uint32]struct{}, 16)
					}
					if _, dup := seenSymIDs[symID]; dup {
						return nil, fmt.Errorf("%w: duplicate KindSymbol symID %d at offset %d", libcm.ErrSnapshotCorrupt, symID, off)
					}
					seenSymIDs[symID] = struct{}{}
				}
			}
		}
		setCellStart(starts, off)
		off += size
	}
	if off != top {
		return nil, fmt.Errorf("%w: cell walk ended at %d != top %d", libcm.ErrSnapshotCorrupt, off, top)
	}

	// Pass 2: validate KindRoots slots and internal cell references against exact cell starts.
	// RootAtomTable is validated completely in KindRoots (offset 0), so skip scanning it again.
	var scratch validateRefScratch
	collectVM := internalPTBits != nil
	atomTableOff := binary.LittleEndian.Uint32(live[rootsSlotsOff+uint32(RootAtomTable)*4 : rootsSlotsOff+uint32(RootAtomTable)*4+4])
	for off = 0; off < top; {
		hdr := binary.LittleEndian.Uint64(live[off : off+8])
		kind := CellKind(hdr)
		size := uint32(hdr >> 32)
		switch kind {
		case KindString, KindFree, KindByteArray, KindBigInt:
			off += size
			continue
		case KindObject:
			pp := binary.LittleEndian.Uint64(live[off+objProtoOff : off+objProtoOff+8])
			proto := uint32(pp)
			pt := uint32(pp >> 32)
			if !isObjLikeCellRefValid(live, starts, top, proto) || !isCellRefValid(live, starts, top, pt, KindPropTable) {
				return nil, fmt.Errorf("%w: invalid ref in KindObject at %d", libcm.ErrSnapshotCorrupt, off)
			}
			if collectVM && (pt != NullOffset || uint16(hdr>>16) != 0) {
				vmOffs = append(vmOffs, off)
			}
		case KindPropTable:
			if err := validatePropTableRefs(live, starts, internalPTBits, top, off, &scratch); err != nil {
				return nil, err
			}
		case KindValueArray:
			if off != atomTableOff {
				nc := binary.LittleEndian.Uint64(live[off+vaLenOff : off+vaLenOff+8])
				n := uint32(nc)
				capVal := uint32(nc >> 32)
				base := off + vaDataOff
				slots := live[base : base+capVal*8]
				nBytes := int(n) * 8
				for o := 0; o+8 <= nBytes; o += 8 {
					raw := binary.LittleEndian.Uint64(slots[o : o+8])
					if raw >= 0xFFF8_0008_0000_0000 && !isValRefValid(live, starts, top, raw) {
						return nil, fmt.Errorf("%w: invalid ref in KindValueArray at %d[%d]", libcm.ErrSnapshotCorrupt, off, o>>3)
					}
				}
				capBytes := len(slots)
				for o := nBytes; o+8 <= capBytes; o += 8 {
					if binary.LittleEndian.Uint64(slots[o:o+8]) != 0 {
						return nil, fmt.Errorf("%w: non-zero tail slot in KindValueArray at %d[%d]", libcm.ErrSnapshotCorrupt, off, o>>3)
					}
				}
			}
		case KindArray:
			pe := binary.LittleEndian.Uint64(live[off+arrProtoOff : off+arrProtoOff+8])
			lp := binary.LittleEndian.Uint64(live[off+arrLenOff : off+arrLenOff+8])
			proto := uint32(pe)
			elems := uint32(pe >> 32)
			arrLen := uint32(lp)
			pt := uint32(lp >> 32)
			if !isObjLikeCellRefValid(live, starts, top, proto) || !isCellRefValid(live, starts, top, elems, KindValueArray) || !isCellRefValid(live, starts, top, pt, KindPropTable) {
				return nil, fmt.Errorf("%w: invalid ref in KindArray at %d", libcm.ErrSnapshotCorrupt, off)
			}
			if elems != NullOffset {
				vaLen := binary.LittleEndian.Uint32(live[elems+vaLenOff : elems+vaLenOff+4])
				if vaLen > arrLen {
					return nil, fmt.Errorf("%w: KindArray at %d backing len %d > array len %d", libcm.ErrSnapshotCorrupt, off, vaLen, arrLen)
				}
			}
			if collectVM && pt != NullOffset {
				vmOffs = append(vmOffs, off)
			}
		case KindSymbol:
			desc := binary.LittleEndian.Uint32(live[off+symDescOff : off+symDescOff+4])
			if !isCellRefValid(live, starts, top, desc, KindString) {
				return nil, fmt.Errorf("%w: invalid desc ref in KindSymbol at %d", libcm.ErrSnapshotCorrupt, off)
			}
		case KindAccessor:
			gs := binary.LittleEndian.Uint64(live[off+accGetterOff : off+accGetterOff+8])
			g := uint32(gs)
			s := uint32(gs >> 32)
			if !snapshotCallableHandle(live, starts, top, g) || !snapshotCallableHandle(live, starts, top, s) {
				return nil, fmt.Errorf("%w: invalid ref in KindAccessor at %d", libcm.ErrSnapshotCorrupt, off)
			}
		default:
			if err := validateCellRefs(live, starts, internalPTBits, top, off, kind, &scratch); err != nil {
				return nil, err
			}
			if collectVM && (kind == KindFuncTemplate || kind == KindClosure || kind == KindFinalizationRegistry) {
				vmOffs = append(vmOffs, off)
			}
		}
		off += size
	}
	return vmOffs, nil
}

func validateCellBounds(live []byte, off uint32, kind CellKind, size uint32) error {
	switch kind {
	case KindRoots:
		if off != 0 || size != rootsCellSize {
			return fmt.Errorf("%w: invalid KindRoots at offset %d (size=%d)", libcm.ErrSnapshotCorrupt, off, size)
		}
	case KindFree:
		// CellHeaderSize already enforced.
	case KindString:
		if size < strBaseSize {
			return fmt.Errorf("%w: KindString at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, strBaseSize)
		}
		byteLen := binary.LittleEndian.Uint32(live[off+strLenOff : off+strLenOff+4])
		if uint64(strBaseSize)+uint64(byteLen) > uint64(size) {
			return fmt.Errorf("%w: KindString at %d byteLen %d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, byteLen, size)
		}
		if binary.LittleEndian.Uint32(live[off+strHashOff:]) != fnv1aStringContinue(2166136261, live[off+strDataOff:off+strDataOff+byteLen]) {
			return fmt.Errorf("%w: invalid string hash at %d", libcm.ErrSnapshotCorrupt, off)
		}

	case KindValueArray:
		if size < vaBaseSize {
			return fmt.Errorf("%w: KindValueArray at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, vaBaseSize)
		}
		vaLen := binary.LittleEndian.Uint32(live[off+vaLenOff : off+vaLenOff+4])
		vaCap := binary.LittleEndian.Uint32(live[off+vaCapOff : off+vaCapOff+4])
		if vaLen > vaCap || vaCap > maxValueArrayCap || uint64(vaBaseSize)+uint64(vaCap)*8 > uint64(size) {
			return fmt.Errorf("%w: KindValueArray at %d len=%d cap=%d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, vaLen, vaCap, size)
		}
	case KindByteArray:
		if size < baBaseSize {
			return fmt.Errorf("%w: KindByteArray at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, baBaseSize)
		}
		if binary.LittleEndian.Uint32(live[off+baReservedOff:]) != 0 {
			return fmt.Errorf("%w: KindByteArray at %d has nonzero reserved field", libcm.ErrSnapshotCorrupt, off)
		}
		byteLen := binary.LittleEndian.Uint32(live[off+baLenOff : off+baLenOff+4])
		if uint64(baBaseSize)+uint64(byteLen) > uint64(size) {
			return fmt.Errorf("%w: KindByteArray at %d byteLen %d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, byteLen, size)
		}
	case KindPropTable:
		if size < ptBaseSize {
			return fmt.Errorf("%w: KindPropTable at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, ptBaseSize)
		}
		count := binary.LittleEndian.Uint32(live[off+ptCountOff : off+ptCountOff+4])
		capVal := binary.LittleEndian.Uint32(live[off+ptCapOff : off+ptCapOff+4])
		if capVal == 0 || (capVal&(capVal-1)) != 0 || count > capVal || uint64(ptBaseSize)+uint64(capVal)*uint64(ptEntrySize) > uint64(size) {
			return fmt.Errorf("%w: KindPropTable at %d count=%d cap=%d invalid for cell size %d", libcm.ErrSnapshotCorrupt, off, count, capVal, size)
		}
	case KindObject:
		if size < objCellSize {
			return fmt.Errorf("%w: KindObject at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, objCellSize)
		}
	case KindArray:
		if size < arrCellSize {
			return fmt.Errorf("%w: KindArray at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, arrCellSize)
		}
	case KindBoxCell:
		if size != boxCellSize {
			return fmt.Errorf("%w: KindBoxCell at %d size %d != %d", libcm.ErrSnapshotCorrupt, off, size, boxCellSize)
		}
	case KindFuncTemplate:
		if size < ftCellSize {
			return fmt.Errorf("%w: KindFuncTemplate at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, ftCellSize)
		}
	case KindClosure:
		if size < clCellSize {
			return fmt.Errorf("%w: KindClosure at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, clCellSize)
		}
	case KindFrameSlice:
		if size < fsBaseSize {
			return fmt.Errorf("%w: KindFrameSlice at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, fsBaseSize)
		}
		count := binary.LittleEndian.Uint32(live[off+fsCountOff : off+fsCountOff+4])
		if uint64(fsBaseSize)+uint64(count)*8 > uint64(size) {
			return fmt.Errorf("%w: KindFrameSlice at %d count=%d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, count, size)
		}
	case KindHostCall:
		if size < hcCellSize {
			return fmt.Errorf("%w: KindHostCall at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, hcCellSize)
		}
	case KindSymbol:
		if size < symCellSize {
			return fmt.Errorf("%w: KindSymbol at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, symCellSize)
		}
		const validSymFlags uint16 = SymFlagHasDesc | SymFlagRegistered | SymFlagPrivate
		flags := binary.LittleEndian.Uint16(live[off+2 : off+4])
		if (flags&^validSymFlags) != 0 || ((flags&SymFlagPrivate) != 0 && (flags&SymFlagRegistered) != 0) {
			return fmt.Errorf("%w: KindSymbol at %d has invalid flags 0x%x", libcm.ErrSnapshotCorrupt, off, flags)
		}
		desc := binary.LittleEndian.Uint32(live[off+symDescOff : off+symDescOff+4])
		if ((flags & SymFlagHasDesc) != 0) != (desc != NullOffset) {
			return fmt.Errorf("%w: KindSymbol at %d flags 0x%x inconsistent with desc %d", libcm.ErrSnapshotCorrupt, off, flags, desc)
		}
	case KindAccessor:
		if size != accCellSize {
			return fmt.Errorf("%w: KindAccessor at %d size %d != %d", libcm.ErrSnapshotCorrupt, off, size, accCellSize)
		}
	case KindBigInt:
		if size < biBaseSize {
			return fmt.Errorf("%w: KindBigInt at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, biBaseSize)
		}
		byteLen := binary.LittleEndian.Uint32(live[off+biLenOff : off+biLenOff+4])
		sign := binary.LittleEndian.Uint32(live[off+biSignOff : off+biSignOff+4])
		if sign > 1 || byteLen > MaxBigIntBytes || uint64(biBaseSize)+uint64(byteLen) > uint64(size) {
			return fmt.Errorf("%w: KindBigInt at %d byteLen=%d sign=%d invalid for cell size %d", libcm.ErrSnapshotCorrupt, off, byteLen, sign, size)
		}
		if byteLen == 0 && sign != 0 {
			return fmt.Errorf("%w: KindBigInt at %d non-zero sign for zero magnitude", libcm.ErrSnapshotCorrupt, off)
		}
		if byteLen > 0 && live[off+biDataOff] == 0 {
			return fmt.Errorf("%w: KindBigInt at %d non-canonical leading zero byte", libcm.ErrSnapshotCorrupt, off)
		}
	case KindWeakMap:
		if size < wmBaseSize {
			return fmt.Errorf("%w: KindWeakMap at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, wmBaseSize)
		}
		count := binary.LittleEndian.Uint32(live[off+wmCountOff : off+wmCountOff+4])
		capVal := binary.LittleEndian.Uint32(live[off+wmCapOff : off+wmCapOff+4])
		if count > capVal || uint64(wmBaseSize)+uint64(capVal)*uint64(wmEntrySize) > uint64(size) {
			return fmt.Errorf("%w: KindWeakMap at %d count=%d cap=%d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, count, capVal, size)
		}
	case KindWeakSet:
		if size < wsBaseSize {
			return fmt.Errorf("%w: KindWeakSet at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, wsBaseSize)
		}
		count := binary.LittleEndian.Uint32(live[off+wsCountOff : off+wsCountOff+4])
		capVal := binary.LittleEndian.Uint32(live[off+wsCapOff : off+wsCapOff+4])
		if count > capVal || uint64(wsBaseSize)+uint64(capVal)*uint64(wsEntrySize) > uint64(size) {
			return fmt.Errorf("%w: KindWeakSet at %d count=%d cap=%d exceeds cell size %d", libcm.ErrSnapshotCorrupt, off, count, capVal, size)
		}
	case KindWeakRef:
		if size < wrCellSize {
			return fmt.Errorf("%w: KindWeakRef at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, wrCellSize)
		}
	case KindFinalizationRegistry:
		if size < frBaseSize {
			return fmt.Errorf("%w: KindFinalizationRegistry at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, frBaseSize)
		}
		count := binary.LittleEndian.Uint32(live[off+frCountOff : off+frCountOff+4])
		capVal := binary.LittleEndian.Uint32(live[off+frCapOff : off+frCapOff+4])
		if capVal < 4 || count > capVal || uint64(frBaseSize)+uint64(capVal)*uint64(frEntrySize) != uint64(size) {
			return fmt.Errorf("%w: KindFinalizationRegistry at %d invalid count=%d cap=%d for cell size %d", libcm.ErrSnapshotCorrupt, off, count, capVal, size)
		}
	case KindProxy:
		if size < proxyCellSize {
			return fmt.Errorf("%w: KindProxy at %d size %d < %d", libcm.ErrSnapshotCorrupt, off, size, proxyCellSize)
		}
	}
	return nil
}

func isCellRefValid(live []byte, starts []uint64, top, ref uint32, expectedKind CellKind) bool {
	if ref == NullOffset {
		return true
	}
	if !hasCellStart(starts, top, ref) {
		return false
	}
	k := CellKind(live[ref])
	if k == KindRoots || k == KindFree {
		return false
	}
	if expectedKind != KindInvalid && k != expectedKind {
		return false
	}
	return true
}

var valTagKindMask = [6]uint32{
	value.TagString - value.TagString:  1 << KindString,
	value.TagObject - value.TagString:  (1 << KindObject) | (1 << KindArray) | (1 << KindClosure) | (1 << KindProxy),
	value.TagHostRef - value.TagString: 0,
	value.TagInternal - value.TagString: (1 << KindValueArray) | (1 << KindByteArray) | (1 << KindPropTable) | (1 << KindBoxCell) |
		(1 << KindFuncTemplate) | (1 << KindFrameSlice) | (1 << KindHostCall) | (1 << KindAccessor) |
		(1 << KindWeakMap) | (1 << KindWeakSet) | (1 << KindWeakRef) | (1 << KindFinalizationRegistry),
	value.TagSymbol - value.TagString: 1 << KindSymbol,
	value.TagBigInt - value.TagString: 1 << KindBigInt,
}

func isValRefValid(live []byte, starts []uint64, top uint32, raw uint64) bool {
	hi := raw >> 32
	if hi < 0xFFF8_0008 {
		return true
	}
	if hi > 0xFFF8_000D {
		return hi >= 0xFFF9_0000
	}
	ref := uint32(raw)
	return ref != 0 && ref < top && ref&7 == 0 &&
		(starts[ref>>9]&(uint64(1)<<((ref>>3)&63))) != 0 &&
		(valTagKindMask[hi-0xFFF8_0008]&(uint32(1)<<live[ref])) != 0
}

func isWeakKeyValValid(live []byte, starts []uint64, top uint32, raw uint64, allowUndefined bool) bool {
	v := value.Value(raw)
	if v.IsUndefined() {
		return allowUndefined
	}
	if !v.IsObject() && !v.IsSymbol() {
		return false
	}
	if !isValRefValid(live, starts, top, raw) {
		return false
	}
	if v.IsSymbol() {
		ref := v.RefOffset()
		flags := binary.LittleEndian.Uint16(live[ref+2 : ref+4])
		if (flags & SymFlagRegistered) != 0 {
			return false
		}
	}
	return true
}

// FinalizationRegistry registrations contain JS values, never internal sentinels
// or handles. Require canonical tagged encodings so reference identity checks
// (including SameValue(target, heldValue)) can't be bypassed by padding bits.
func isFinalizationValueValid(live []byte, starts []uint64, top uint32, raw uint64) bool {
	v := value.Value(raw)
	switch v.Tag() {
	case value.TagNone:
		return v.IsFloat()
	case value.TagUndefined:
		return v == value.Undefined()
	case value.TagNull:
		return v == value.Null()
	case value.TagBool:
		return v == value.Bool(v.AsBool())
	case value.TagInt32:
		return v == value.Int32(v.AsInt32())
	case value.TagObject:
		return v == value.ObjectRef(v.RefOffset()) && isValRefValid(live, starts, top, raw)
	case value.TagSymbol:
		return v == value.SymbolRef(v.RefOffset()) && isValRefValid(live, starts, top, raw)
	case value.TagString:
		return v == value.StringRef(v.RefOffset()) && isValRefValid(live, starts, top, raw)
	case value.TagBigInt:
		return v == value.BigIntRef(v.RefOffset()) && isValRefValid(live, starts, top, raw)
	default:
		return false
	}
}

func expectedRootSlotKind(slot RootSlot) CellKind {
	switch slot {
	case RootAtomTable, RootMicrotaskQueue, RootPendingHostCalls:
		return KindValueArray
	case RootGlobalObject, RootObjectProto, RootFunctionProto, RootStringProto, RootErrorProto, RootPromiseProto:
		return KindObject
	case RootArrayProto:
		return KindArray
	default:
		// RootUser0 and RootUser1 are caller-defined at the arena layer and strictly
		// validated for expected CellKind and lengths at the VM layer.
		return KindInvalid
	}
}

func isObjLikeCellRefValid(live []byte, starts []uint64, top, ref uint32) bool {
	if ref == NullOffset {
		return true
	}
	if !isCellRefValid(live, starts, top, ref, KindInvalid) {
		return false
	}
	k := CellKind(live[ref])
	return k == KindObject || k == KindArray || k == KindClosure || k == KindProxy
}

// The key aliases validated, read-only snapshot bytes for the lifetime of a
// single validation pass. It is never retained in the restored arena.
func snapshotStringKey(live []byte, off uint32) string {
	n := binary.LittleEndian.Uint32(live[off+strLenOff:])
	return unsafe.String(unsafe.SliceData(live[off+strDataOff:off+strDataOff+n]), int(n))
}

func snapshotCallableHandle(live []byte, starts []uint64, top, off uint32) bool {
	if off == NullOffset {
		return true
	}
	if !isCellRefValid(live, starts, top, off, KindInvalid) {
		return false
	}
	// Native/bound objects and callable proxies use the same flag bit. Keep
	// these layout constants shared with the VM's runtime callability checks.
	flags := binary.LittleEndian.Uint16(live[off+2:])
	switch CellKind(live[off]) {
	case KindClosure:
		return true
	case KindObject:
		return flags&ObjectFlagNativeFn != 0
	case KindProxy:
		return flags&ProxyFlagCallable != 0
	default:
		return false
	}
}

type validateRefScratch struct {
	strOffs     [6]uint32
	strHashes   [6]uint32
	symOffs     [8]uint32
	seenInline  [256]uint64 // open-addressed table packing (hash<<32)|keyOff for up to 128 keys (<=50% load)
	seenHeap    []uint64
	stringsSeen map[string]struct{}
	symbolsSeen map[uint32]struct{}
}

func (s *validateRefScratch) propSeenTable(size uint32) []uint64 {
	if size <= uint32(len(s.seenInline)) {
		tab := s.seenInline[:size]
		clear(tab)
		return tab
	}
	if uint32(cap(s.seenHeap)) < size {
		s.seenHeap = make([]uint64, size)
	} else {
		s.seenHeap = s.seenHeap[:size]
		clear(s.seenHeap)
	}
	return s.seenHeap
}

func validatePropTableRefs(live []byte, starts, internalPTBits []uint64, top, off uint32, scratch *validateRefScratch) error {
	cc := binary.LittleEndian.Uint64(live[off+ptCountOff : off+ptCountOff+8])
	declaredCount := uint32(cc)
	capVal := uint32(cc >> 32)
	base := off + ptEntriesOff
	rem := live[base : base+capVal*ptEntrySize]
	if declaredCount == 0 {
		for len(rem) >= int(ptEntrySize) {
			kf := binary.LittleEndian.Uint64(rem[:8])
			rem = rem[ptEntrySize:]
			if kf == 0 {
				continue
			}
			if uint32(kf) != NullOffset {
				return fmt.Errorf("%w: inconsistent property count at %d", libcm.ErrSnapshotCorrupt, off)
			}
			if uint32(kf>>32)&(PropFlagLive|PropFlagAccessor) != 0 {
				return fmt.Errorf("%w: flags on empty property slot", libcm.ErrSnapshotCorrupt)
			}
		}
		return nil
	}
	var count uint32
	var strN int
	var seenTab []uint64
	var seenMask uint32
	var useStrMap bool
	var symN int
	var useSymMap bool
	hasInternalSlot := false
	checkVMProps := internalPTBits != nil
	for slotIdx := 0; len(rem) >= int(ptEntrySize); slotIdx++ {
		e := rem[:ptEntrySize]
		rem = rem[ptEntrySize:]
		kf := binary.LittleEndian.Uint64(e[0:8])
		if kf == 0 {
			continue
		}
		k := uint32(kf)
		flags := uint32(kf >> 32)
		if k == NullOffset {
			if flags&(PropFlagLive|PropFlagAccessor) != 0 {
				return fmt.Errorf("%w: flags on empty property slot", libcm.ErrSnapshotCorrupt)
			}
			continue
		}
		// uint64 arithmetic: k is entry content, so k+16 can wrap uint32 and
		// hasCellStart bounds the starts index before it is taken.
		if uint64(k)+16 > uint64(top) || !hasCellStart(starts, top, k) {
			return fmt.Errorf("%w: invalid key atom %d in KindPropTable at %d[%d]", libcm.ErrSnapshotCorrupt, k, off, slotIdx)
		}
		kh := live[k : k+16]
		kk := CellKind(kh[0])
		if kk != KindString && kk != KindSymbol {
			return fmt.Errorf("%w: invalid key atom %d in KindPropTable at %d[%d]", libcm.ErrSnapshotCorrupt, k, off, slotIdx)
		}
		if flags&PropFlagLive == 0 {
			return fmt.Errorf("%w: non-live keyed property", libcm.ErrSnapshotCorrupt)
		}
		count++
		if count > declaredCount {
			return fmt.Errorf("%w: inconsistent property count at %d", libcm.ErrSnapshotCorrupt, off)
		}
		isInternalKey := false
		var kLen uint32
		if kk == KindString {
			lenHash := binary.LittleEndian.Uint64(kh[8:16])
			kLen = uint32(lenHash)
			if checkVMProps && kLen > 0 && live[k+strDataOff] == 0 {
				isInternalKey = true
				hasInternalSlot = true
				if flags&PropFlagAccessor != 0 {
					return fmt.Errorf("%w: invalid internal property %q (key cell %d)", libcm.ErrSnapshotCorrupt, snapshotStringKey(live, k), k)
				}
			}
			if declaredCount > 1 {
				h := uint32(lenHash >> 32)
				if useStrMap {
					key := snapshotStringKey(live, k)
					if _, dup := scratch.stringsSeen[key]; dup {
						return fmt.Errorf("%w: duplicate property key", libcm.ErrSnapshotCorrupt)
					}
					scratch.stringsSeen[key] = struct{}{}
				} else if seenTab != nil {
					entry := uint64(h)<<32 | uint64(k)
					steps := 0
					for slot := h & seenMask; ; slot = (slot + 1) & seenMask {
						prev := seenTab[slot]
						if prev == 0 {
							seenTab[slot] = entry
							break
						}
						prevOff := uint32(prev)
						if prevOff == k || (uint32(prev>>32) == h && snapshotStringKey(live, prevOff) == snapshotStringKey(live, k)) {
							return fmt.Errorf("%w: duplicate property key", libcm.ErrSnapshotCorrupt)
						}
						steps++
						if steps > 32 {
							useStrMap = true
							if scratch.stringsSeen == nil {
								scratch.stringsSeen = make(map[string]struct{}, max(int(capVal), 32))
							} else {
								clear(scratch.stringsSeen)
							}
							for _, pe := range seenTab {
								if pe != 0 {
									scratch.stringsSeen[snapshotStringKey(live, uint32(pe))] = struct{}{}
								}
							}
							key := snapshotStringKey(live, k)
							if _, dup := scratch.stringsSeen[key]; dup {
								return fmt.Errorf("%w: duplicate property key", libcm.ErrSnapshotCorrupt)
							}
							scratch.stringsSeen[key] = struct{}{}
							break
						}
					}
				} else {
					for j := 0; j < strN; j++ {
						if scratch.strOffs[j] == k {
							return fmt.Errorf("%w: duplicate property key", libcm.ErrSnapshotCorrupt)
						}
						if scratch.strHashes[j] == h && snapshotStringKey(live, scratch.strOffs[j]) == snapshotStringKey(live, k) {
							return fmt.Errorf("%w: duplicate property key", libcm.ErrSnapshotCorrupt)
						}
					}
					if strN < len(scratch.strOffs) {
						scratch.strOffs[strN] = k
						scratch.strHashes[strN] = h
						strN++
					} else {
						tabSize := uint32(16)
						for need := declaredCount << 1; tabSize < need; {
							tabSize <<= 1
						}
						seenTab = scratch.propSeenTable(tabSize)
						seenMask = tabSize - 1
						for j := 0; j < strN; j++ {
							sh := scratch.strHashes[j]
							se := uint64(sh)<<32 | uint64(scratch.strOffs[j])
							for slot := sh & seenMask; ; slot = (slot + 1) & seenMask {
								if seenTab[slot] == 0 {
									seenTab[slot] = se
									break
								}
							}
						}
						entry := uint64(h)<<32 | uint64(k)
						for slot := h & seenMask; ; slot = (slot + 1) & seenMask {
							if seenTab[slot] == 0 {
								seenTab[slot] = entry
								break
							}
						}
					}
				}
			}
		} else if declaredCount > 1 {
			if !useSymMap {
				for j := 0; j < symN; j++ {
					if scratch.symOffs[j] == k {
						return fmt.Errorf("%w: duplicate symbol property key", libcm.ErrSnapshotCorrupt)
					}
				}
				if symN < len(scratch.symOffs) {
					scratch.symOffs[symN] = k
					symN++
				} else {
					useSymMap = true
					if scratch.symbolsSeen == nil {
						scratch.symbolsSeen = make(map[uint32]struct{}, 16)
					} else {
						clear(scratch.symbolsSeen)
					}
					for j := 0; j < symN; j++ {
						scratch.symbolsSeen[scratch.symOffs[j]] = struct{}{}
					}
					scratch.symbolsSeen[k] = struct{}{}
				}
			} else {
				if _, dup := scratch.symbolsSeen[k]; dup {
					return fmt.Errorf("%w: duplicate symbol property key", libcm.ErrSnapshotCorrupt)
				}
				scratch.symbolsSeen[k] = struct{}{}
			}
		}
		raw := binary.LittleEndian.Uint64(e[8:16])
		hi := raw >> 32
		if hi >= 0xFFF8_0008 {
			if hi <= 0xFFF8_000D {
				ref := uint32(raw)
				if ref == 0 || ref >= top || ref&7 != 0 ||
					(starts[ref>>9]&(uint64(1)<<((ref>>3)&63))) == 0 ||
					(valTagKindMask[hi-0xFFF8_0008]&(uint32(1)<<live[ref])) == 0 {
					return fmt.Errorf("%w: invalid value ref in KindPropTable at %d[%d]", libcm.ErrSnapshotCorrupt, off, slotIdx)
				}
			} else if hi < 0xFFF9_0000 {
				return fmt.Errorf("%w: invalid value ref in KindPropTable at %d[%d]", libcm.ErrSnapshotCorrupt, off, slotIdx)
			}
		}
		if flags&PropFlagAccessor != 0 {
			ref := uint32(raw)
			if hi != 0xFFF8_000B || ref == NullOffset || CellKind(live[ref]) != KindAccessor {
				return fmt.Errorf("%w: invalid property accessor at %d[%d]", libcm.ErrSnapshotCorrupt, off, slotIdx)
			}
		} else if hi == 0xFFF8_000B {
			if checkVMProps && !isInternalKey {
				return fmt.Errorf("%w: invalid internal property (key cell %d)", libcm.ErrSnapshotCorrupt, k)
			}
			if CellKind(live[uint32(raw)]) == KindFinalizationRegistry {
				// A registry data handle is not an ordinary property value.
				if kk != KindString ||
					kLen != uint32(len(WeakDataSlotName)) ||
					snapshotStringKey(live, k) != WeakDataSlotName {
					return fmt.Errorf("%w: misplaced FinalizationRegistry slot in KindPropTable at %d[%d]", libcm.ErrSnapshotCorrupt, off, slotIdx)
				}
			}
		}
	}
	if count != declaredCount {
		return fmt.Errorf("%w: inconsistent property count at %d", libcm.ErrSnapshotCorrupt, off)
	}
	if hasInternalSlot {
		setCellStart(internalPTBits, off)
	}
	return nil
}

func validateCellRefs(live []byte, starts, internalPTBits []uint64, top, off uint32, kind CellKind, scratch *validateRefScratch) error {
	live = live[:top]
	if top > 0 {
		_ = starts[(top-1)>>9]
	}
	switch kind {
	case KindRoots:
		for i := uint32(0); i < numRootSlots; i++ {
			slotOff := binary.LittleEndian.Uint32(live[rootsSlotsOff+i*4 : rootsSlotsOff+i*4+4])
			expectedKind := expectedRootSlotKind(RootSlot(i))
			if !isCellRefValid(live, starts, top, slotOff, expectedKind) {
				return fmt.Errorf("%w: invalid root slot[%d] offset %d (expected kind %d)", libcm.ErrSnapshotCorrupt, i, slotOff, expectedKind)
			}
			if RootSlot(i) == RootAtomTable {
				atomCount := binary.LittleEndian.Uint32(live[rootsAtomCountOff : rootsAtomCountOff+4])
				if slotOff == NullOffset {
					if atomCount != 0 {
						return fmt.Errorf("%w: non-zero atomCount %d with null RootAtomTable", libcm.ErrSnapshotCorrupt, atomCount)
					}
					continue
				}
				vaLen := binary.LittleEndian.Uint32(live[slotOff+vaLenOff : slotOff+vaLenOff+4])
				vaCap := binary.LittleEndian.Uint32(live[slotOff+vaCapOff : slotOff+vaCapOff+4])
				if vaLen == 0 || vaLen != vaCap || (vaLen&(vaLen-1)) != 0 {
					return fmt.Errorf("%w: invalid RootAtomTable len=%d cap=%d", libcm.ErrSnapshotCorrupt, vaLen, vaCap)
				}
				base := slotOff + vaDataOff
				slots := live[base : base+vaLen*8]
				var strCount, empty uint32
				for j := uint32(0); j < vaLen; j++ {
					raw := binary.LittleEndian.Uint64(slots[j*8 : j*8+8])
					if raw == 0 {
						empty = j
						continue
					}
					if raw>>32 != 0xFFF8_0008 {
						return fmt.Errorf("%w: non-string entry in RootAtomTable[%d]", libcm.ErrSnapshotCorrupt, j)
					}
					ref := uint32(raw)
					if ref == 0 || ref >= top || ref&7 != 0 ||
						(starts[ref>>9]&(uint64(1)<<((ref>>3)&63))) == 0 ||
						CellKind(live[ref]) != KindString {
						return fmt.Errorf("%w: invalid ref in KindValueArray at %d[%d]", libcm.ErrSnapshotCorrupt, slotOff, j)
					}
					strCount++
				}
				if atomCount != strCount || uint64(atomCount)*4 > uint64(vaLen)*3 {
					return fmt.Errorf("%w: invalid RootAtomTable occupancy: %d/%d (declared %d)", libcm.ErrSnapshotCorrupt, strCount, vaLen, atomCount)
				}
				// Rotate the probe table so its first index follows an empty slot. An
				// entry's home must be in the same occupied run, at or before the entry.
				// Any duplicate string has the same validated FNV-1a hash and therefore
				// the same home slot, so it must already lie in [home, i) within this run.
				mask := vaLen - 1
				start := (empty + 1) & mask
				runStart := uint32(0)
				var runMap map[string]struct{}
				for i := uint32(0); i < vaLen; i++ {
					j := (start + i) & mask
					raw := binary.LittleEndian.Uint64(slots[j*8:])
					if raw == 0 {
						runStart = i + 1
						if len(runMap) > 0 {
							clear(runMap)
						}
						continue
					}
					strOff := uint32(raw)
					h := binary.LittleEndian.Uint32(live[strOff+strHashOff:])
					home := (h - start) & mask
					if home < runStart || home > i {
						return fmt.Errorf("%w: duplicate or unreachable atom at slot %d", libcm.ErrSnapshotCorrupt, j)
					}
					if len(runMap) > 0 {
						key := snapshotStringKey(live, strOff)
						if _, dup := runMap[key]; dup {
							return fmt.Errorf("%w: duplicate or unreachable atom at slot %d", libcm.ErrSnapshotCorrupt, j)
						}
						runMap[key] = struct{}{}
					} else if i-home > 16 {
						if runMap == nil {
							runMap = make(map[string]struct{}, 32)
						}
						for k := runStart; k < i; k++ {
							po := uint32(binary.LittleEndian.Uint64(slots[((start+k)&mask)*8:]))
							runMap[snapshotStringKey(live, po)] = struct{}{}
						}
						key := snapshotStringKey(live, strOff)
						if _, dup := runMap[key]; dup {
							return fmt.Errorf("%w: duplicate or unreachable atom at slot %d", libcm.ErrSnapshotCorrupt, j)
						}
						runMap[key] = struct{}{}
					} else if home < i {
						for k := home; k < i; k++ {
							po := uint32(binary.LittleEndian.Uint64(slots[((start+k)&mask)*8:]))
							if po == strOff || (binary.LittleEndian.Uint32(live[po+strHashOff:]) == h && snapshotStringKey(live, po) == snapshotStringKey(live, strOff)) {
								return fmt.Errorf("%w: duplicate or unreachable atom at slot %d", libcm.ErrSnapshotCorrupt, j)
							}
						}
					}
				}
			}
		}
	case KindValueArray:
		n := binary.LittleEndian.Uint32(live[off+vaLenOff : off+vaLenOff+4])
		capVal := binary.LittleEndian.Uint32(live[off+vaCapOff : off+vaCapOff+4])
		base := off + vaDataOff
		slots := live[base : base+capVal*8]
		nBytes := int(n) * 8
		for o := 0; o+8 <= nBytes; o += 8 {
			raw := binary.LittleEndian.Uint64(slots[o : o+8])
			if value.Value(raw).Tag() >= value.TagString && !isValRefValid(live, starts, top, raw) {
				return fmt.Errorf("%w: invalid ref in KindValueArray at %d[%d]", libcm.ErrSnapshotCorrupt, off, o>>3)
			}
		}
		capBytes := len(slots)
		for o := nBytes; o+8 <= capBytes; o += 8 {
			if binary.LittleEndian.Uint64(slots[o:o+8]) != 0 {
				return fmt.Errorf("%w: non-zero tail slot in KindValueArray at %d[%d]", libcm.ErrSnapshotCorrupt, off, o>>3)
			}
		}
	case KindPropTable:
		return validatePropTableRefs(live, starts, internalPTBits, top, off, scratch)
	case KindObject:
		proto := binary.LittleEndian.Uint32(live[off+objProtoOff : off+objProtoOff+4])
		pt := binary.LittleEndian.Uint32(live[off+objPropTableOff : off+objPropTableOff+4])
		if !isObjLikeCellRefValid(live, starts, top, proto) || !isCellRefValid(live, starts, top, pt, KindPropTable) {
			return fmt.Errorf("%w: invalid ref in KindObject at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindArray:
		proto := binary.LittleEndian.Uint32(live[off+arrProtoOff : off+arrProtoOff+4])
		elems := binary.LittleEndian.Uint32(live[off+arrElemsOff : off+arrElemsOff+4])
		pt := binary.LittleEndian.Uint32(live[off+arrPropTableOff : off+arrPropTableOff+4])
		if !isObjLikeCellRefValid(live, starts, top, proto) || !isCellRefValid(live, starts, top, elems, KindValueArray) || !isCellRefValid(live, starts, top, pt, KindPropTable) {
			return fmt.Errorf("%w: invalid ref in KindArray at %d", libcm.ErrSnapshotCorrupt, off)
		}
		if elems != NullOffset {
			arrLen := binary.LittleEndian.Uint32(live[off+arrLenOff : off+arrLenOff+4])
			vaLen := binary.LittleEndian.Uint32(live[elems+vaLenOff : elems+vaLenOff+4])
			if vaLen > arrLen {
				return fmt.Errorf("%w: KindArray at %d backing len %d > array len %d", libcm.ErrSnapshotCorrupt, off, vaLen, arrLen)
			}
		}
	case KindBoxCell:
		raw := binary.LittleEndian.Uint64(live[off+boxValOff : off+boxValOff+8])
		if !isValRefValid(live, starts, top, raw) {
			return fmt.Errorf("%w: invalid value ref in KindBoxCell at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindFuncTemplate:
		nameAtom := binary.LittleEndian.Uint32(live[off+ftNameOff : off+ftNameOff+4])
		bytecode := binary.LittleEndian.Uint32(live[off+ftBytecodeOff : off+ftBytecodeOff+4])
		consts := binary.LittleEndian.Uint32(live[off+ftConstsOff : off+ftConstsOff+4])
		lines := binary.LittleEndian.Uint32(live[off+ftLinesOff : off+ftLinesOff+4])
		if !isCellRefValid(live, starts, top, nameAtom, KindString) ||
			!isCellRefValid(live, starts, top, bytecode, KindByteArray) ||
			!isCellRefValid(live, starts, top, consts, KindValueArray) ||
			(!isCellRefValid(live, starts, top, lines, KindValueArray) && !isCellRefValid(live, starts, top, lines, KindByteArray)) {
			return fmt.Errorf("%w: invalid ref in KindFuncTemplate at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindClosure:
		tmpl := binary.LittleEndian.Uint32(live[off+clTemplateOff : off+clTemplateOff+4])
		upvals := binary.LittleEndian.Uint32(live[off+clUpvaluesOff : off+clUpvaluesOff+4])
		proto := binary.LittleEndian.Uint32(live[off+clProtoOff : off+clProtoOff+4])
		pt := binary.LittleEndian.Uint32(live[off+clPropTableOff : off+clPropTableOff+4])
		if tmpl == NullOffset ||
			!isCellRefValid(live, starts, top, tmpl, KindFuncTemplate) ||
			!isCellRefValid(live, starts, top, upvals, KindValueArray) ||
			!isObjLikeCellRefValid(live, starts, top, proto) ||
			!isCellRefValid(live, starts, top, pt, KindPropTable) {
			return fmt.Errorf("%w: invalid ref in KindClosure at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindFrameSlice:
		n := binary.LittleEndian.Uint32(live[off+fsCountOff : off+fsCountOff+4])
		base := off + fsDataOff
		for i := uint32(0); i < n; i++ {
			raw := binary.LittleEndian.Uint64(live[base+i*8 : base+i*8+8])
			if !isValRefValid(live, starts, top, raw) {
				return fmt.Errorf("%w: invalid ref in KindFrameSlice at %d[%d]", libcm.ErrSnapshotCorrupt, off, i)
			}
		}
	case KindHostCall:
		nameAtom := binary.LittleEndian.Uint32(live[off+hcNameOff : off+hcNameOff+4])
		args := binary.LittleEndian.Uint32(live[off+hcArgsOff : off+hcArgsOff+4])
		promise := binary.LittleEndian.Uint32(live[off+hcPromiseOff : off+hcPromiseOff+4])
		if !isCellRefValid(live, starts, top, nameAtom, KindString) ||
			!isCellRefValid(live, starts, top, args, KindValueArray) ||
			!isCellRefValid(live, starts, top, promise, KindObject) {
			return fmt.Errorf("%w: invalid ref in KindHostCall at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindSymbol:
		desc := binary.LittleEndian.Uint32(live[off+symDescOff : off+symDescOff+4])
		if !isCellRefValid(live, starts, top, desc, KindString) {
			return fmt.Errorf("%w: invalid desc ref in KindSymbol at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindAccessor:
		g := binary.LittleEndian.Uint32(live[off+accGetterOff : off+accGetterOff+4])
		s := binary.LittleEndian.Uint32(live[off+accSetterOff : off+accSetterOff+4])
		if !snapshotCallableHandle(live, starts, top, g) || !snapshotCallableHandle(live, starts, top, s) {
			return fmt.Errorf("%w: invalid ref in KindAccessor at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindWeakMap:
		n := binary.LittleEndian.Uint32(live[off+wmCountOff : off+wmCountOff+4])
		base := off + wmDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*wmEntrySize
			kRaw := binary.LittleEndian.Uint64(live[eOff : eOff+8])
			vRaw := binary.LittleEndian.Uint64(live[eOff+8 : eOff+16])
			if !isWeakKeyValValid(live, starts, top, kRaw, false) || !isValRefValid(live, starts, top, vRaw) {
				return fmt.Errorf("%w: invalid ref in KindWeakMap at %d[%d]", libcm.ErrSnapshotCorrupt, off, i)
			}
		}
	case KindWeakSet:
		n := binary.LittleEndian.Uint32(live[off+wsCountOff : off+wsCountOff+4])
		base := off + wsDataOff
		for i := uint32(0); i < n; i++ {
			kRaw := binary.LittleEndian.Uint64(live[base+i*wsEntrySize : base+i*wsEntrySize+8])
			if !isWeakKeyValValid(live, starts, top, kRaw, false) {
				return fmt.Errorf("%w: invalid ref in KindWeakSet at %d[%d]", libcm.ErrSnapshotCorrupt, off, i)
			}
		}
	case KindWeakRef:
		tRaw := binary.LittleEndian.Uint64(live[off+wrTargetOff : off+wrTargetOff+8])
		if !isWeakKeyValValid(live, starts, top, tRaw, true) {
			return fmt.Errorf("%w: invalid target ref in KindWeakRef at %d", libcm.ErrSnapshotCorrupt, off)
		}
	case KindFinalizationRegistry:
		cbRaw := binary.LittleEndian.Uint64(live[off+frCallbackOff : off+frCallbackOff+8])
		cb := value.Value(cbRaw)
		if !cb.IsObject() || cb != value.ObjectRef(cb.RefOffset()) || !isValRefValid(live, starts, top, cbRaw) {
			return fmt.Errorf("%w: invalid callback ref in KindFinalizationRegistry at %d", libcm.ErrSnapshotCorrupt, off)
		}
		n := binary.LittleEndian.Uint32(live[off+frCountOff : off+frCountOff+4])
		capacity := binary.LittleEndian.Uint32(live[off+frCapOff : off+frCapOff+4])
		base := off + frDataOff
		for i := uint32(0); i < n; i++ {
			eOff := base + i*frEntrySize
			tRaw := binary.LittleEndian.Uint64(live[eOff : eOff+8])
			hvRaw := binary.LittleEndian.Uint64(live[eOff+8 : eOff+16])
			tokRaw := binary.LittleEndian.Uint64(live[eOff+16 : eOff+24])
			if !isWeakKeyValValid(live, starts, top, tRaw, false) ||
				!isFinalizationValueValid(live, starts, top, tRaw) ||
				!isFinalizationValueValid(live, starts, top, hvRaw) || tRaw == hvRaw ||
				!isWeakKeyValValid(live, starts, top, tokRaw, true) ||
				!isFinalizationValueValid(live, starts, top, tokRaw) {
				return fmt.Errorf("%w: invalid entry in KindFinalizationRegistry at %d[%d]", libcm.ErrSnapshotCorrupt, off, i)
			}
		}
		for o := base + n*frEntrySize; o < base+capacity*frEntrySize; o += 8 {
			if binary.LittleEndian.Uint64(live[o:o+8]) != 0 {
				return fmt.Errorf("%w: non-zero unused entry in KindFinalizationRegistry at %d", libcm.ErrSnapshotCorrupt, off)
			}
		}
	case KindProxy:
		target := binary.LittleEndian.Uint32(live[off+proxyTargetOff : off+proxyTargetOff+4])
		handler := binary.LittleEndian.Uint32(live[off+proxyHandlerOff : off+proxyHandlerOff+4])
		isObjCell := func(ref uint32) bool {
			if ref == NullOffset {
				return true
			}
			if !isCellRefValid(live, starts, top, ref, KindInvalid) {
				return false
			}
			k := CellKind(live[ref])
			return k == KindObject || k == KindArray || k == KindClosure || k == KindProxy
		}
		if (target == NullOffset) != (handler == NullOffset) || !isObjCell(target) || !isObjCell(handler) {
			return fmt.Errorf("%w: invalid ref in KindProxy at %d (target=%d handler=%d)", libcm.ErrSnapshotCorrupt, off, target, handler)
		}
		if target != NullOffset && (binary.LittleEndian.Uint16(live[off+2:])&ProxyFlagCallable != 0) != snapshotCallableHandle(live, starts, top, target) {
			return fmt.Errorf("%w: KindProxy %d callability disagrees with its target", libcm.ErrSnapshotCorrupt, off)
		}
	}
	return nil
}

// SetLimit updates the arena's hard memory limit (aligned down to 8 bytes).
// Returns libcm.ErrOutOfMemory if the new limit is below MinMemoryLimit or
// cannot hold the heap and pending finalizers.
func (a *Arena) SetLimit(memoryLimit uint32) error {
	limit := memoryLimit &^ 7
	if limit < MinMemoryLimit || limit < a.top+uint32(len(a.pendingFinalizers()))*pendingFinalizerBytes {
		return libcm.ErrOutOfMemory
	}
	a.setLimit(limit)
	a.gcThreshold = computeNextThreshold(a.top, a.baseEnd, a.heapLimit())
	a.gcPending = a.top >= a.gcThreshold
	return nil
}

// setLimit adjusts backing storage after the caller has checked that the
// allocated heap cells and pending finalizers fit in the new budget.
func (a *Arena) setLimit(limit uint32) {
	if limit-a.top < uint32(cap(a.gcFinalizers))*pendingFinalizerBytes {
		a.copyFinalizers(a.pendingFinalizers())
	}
	a.limit = limit
	if heapLimit := a.heapLimit(); uint32(len(a.buf)) > heapLimit {
		shrunk := make([]byte, heapLimit)
		copy(shrunk[:a.top], a.buf[:a.top])
		a.buf = shrunk
	}
}

// ValidCellStarts walks [0, top) and returns the set of exact cell-start offsets.
func (a *Arena) ValidCellStarts() map[uint32]struct{} {
	starts := make(map[uint32]struct{})
	var off uint32
	for off < a.top {
		if a.top-off < CellHeaderSize {
			break
		}
		sz := a.CellSizeOf(off)
		if sz < CellHeaderSize || (sz&7) != 0 || sz > a.top-off {
			break
		}
		starts[off] = struct{}{}
		off += sz
	}
	return starts
}

// IsValidCellStart reports whether off is in starts (a true cell-start boundary),
// is non-null (unless expectedKind == KindRoots), and matches expectedKind
// (or any non-invalid kind if expectedKind == KindInvalid).
func (a *Arena) IsValidCellStart(starts map[uint32]struct{}, off uint32, expectedKind CellKind) bool {
	if expectedKind != KindRoots && off == NullOffset {
		return false
	}
	if _, ok := starts[off]; !ok {
		return false
	}
	if (off&7) != 0 || off+CellHeaderSize > a.top {
		return false
	}
	k := CellKind(a.buf[off])
	if k == KindInvalid || k > KindProxy {
		return false
	}
	if expectedKind != KindInvalid && k != expectedKind {
		return false
	}
	return true
}

// IsValidCell reports whether off points to a valid 8-byte-aligned true cell-start header
// within [0, top) with the expected CellKind (or any non-invalid kind if expectedKind == KindInvalid).
func (a *Arena) IsValidCell(off uint32, expectedKind CellKind) bool {
	if (off&7) != 0 || off+CellHeaderSize > a.top {
		return false
	}
	if expectedKind != KindRoots && off == NullOffset {
		return false
	}
	var cur uint32
	for cur < off {
		if a.top-cur < CellHeaderSize {
			return false
		}
		sz := a.CellSizeOf(cur)
		if sz < CellHeaderSize || (sz&7) != 0 || sz > a.top-cur {
			return false
		}
		cur += sz
	}
	if cur != off {
		return false
	}
	k := CellKind(a.buf[off])
	if k == KindInvalid || k > KindProxy {
		return false
	}
	if expectedKind != KindInvalid && k != expectedKind {
		return false
	}
	return true
}
