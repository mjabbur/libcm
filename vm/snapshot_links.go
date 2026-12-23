package vm

import (
	"fmt"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func snapshotBoxRef(v value.Value, validCell func(uint32, arena.CellKind) bool) bool {
	off := v.RefOffset()
	return v == value.InternalRef(off) && validCell(off, arena.KindBoxCell)
}

type snapshotGenOwner struct {
	id  int32
	off uint32
}

type snapshotGeneratorLinks struct {
	state        *SnapshotState
	ownersInline [8]snapshotGenOwner
	ownersN      int
	owners       map[int32]uint32
	reqsInline   [8]int32
	reqsN        int
	requests     map[int32]bool
	resInline    [8]int32
	resN         int
	resumes      map[int32]bool
}

func (s *snapshotGeneratorLinks) ownerOf(gid int32) (uint32, bool) {
	if s.owners != nil {
		off, ok := s.owners[gid]
		return off, ok
	}
	for i := 0; i < s.ownersN; i++ {
		if s.ownersInline[i].id == gid {
			return s.ownersInline[i].off, true
		}
	}
	return 0, false
}

func (s *snapshotGeneratorLinks) hasResume(id int32) bool {
	if s.resumes != nil {
		return s.resumes[id]
	}
	for i := 0; i < s.resN; i++ {
		if s.resInline[i] == id {
			return true
		}
	}
	return false
}

func (s *snapshotGeneratorLinks) objectVal(off uint32, flags uint16, id value.Value, ok bool) error {
	if !ok || !id.IsInt32() {
		return fmt.Errorf("%w: invalid generator slot at %d", libcm.ErrSnapshotCorrupt, off)
	}
	gid := id.AsInt32()
	sf := s.state.suspendedSnapshot(gid)
	want := SuspendGenerator
	if flags&objFlagAsyncGen != 0 {
		want = SuspendAsyncGenerator
	}
	if !sf.Present || sf.Kind != uint8(want) {
		return fmt.Errorf("%w: generator object %d targets the wrong frame", libcm.ErrSnapshotCorrupt, off)
	}
	if s.owners != nil {
		if _, duplicate := s.owners[gid]; duplicate {
			return fmt.Errorf("%w: multiple generator objects own frame %d", libcm.ErrSnapshotCorrupt, gid)
		}
		s.owners[gid] = off
		return nil
	}
	for i := 0; i < s.ownersN; i++ {
		if s.ownersInline[i].id == gid {
			return fmt.Errorf("%w: multiple generator objects own frame %d", libcm.ErrSnapshotCorrupt, gid)
		}
	}
	if s.ownersN < len(s.ownersInline) {
		s.ownersInline[s.ownersN] = snapshotGenOwner{id: gid, off: off}
		s.ownersN++
		return nil
	}
	s.owners = make(map[int32]uint32, 16)
	for i := 0; i < s.ownersN; i++ {
		s.owners[s.ownersInline[i].id] = s.ownersInline[i].off
	}
	s.owners[gid] = off
	return nil
}

func (s *snapshotGeneratorLinks) object(a *arena.Arena, off uint32, flags uint16, atom uint32) error {
	id, desc, ok := a.ObjectGetEntry(off, atom)
	if !ok || desc&arena.PropFlagAccessor != 0 {
		return fmt.Errorf("%w: invalid generator slot at %d", libcm.ErrSnapshotCorrupt, off)
	}
	return s.objectVal(off, flags, id, true)
}

func (s *snapshotGeneratorLinks) claimPromise(id int32) error {
	p := s.state.promiseSnapshot(id)
	if !p.Present || p.State != uint8(promisePending) {
		return fmt.Errorf("%w: invalid or multiply owned async request promise %d", libcm.ErrSnapshotCorrupt, id)
	}
	if s.requests != nil {
		if s.requests[id] {
			return fmt.Errorf("%w: invalid or multiply owned async request promise %d", libcm.ErrSnapshotCorrupt, id)
		}
		s.requests[id] = true
		return nil
	}
	for i := 0; i < s.reqsN; i++ {
		if s.reqsInline[i] == id {
			return fmt.Errorf("%w: invalid or multiply owned async request promise %d", libcm.ErrSnapshotCorrupt, id)
		}
	}
	if s.reqsN < len(s.reqsInline) {
		s.reqsInline[s.reqsN] = id
		s.reqsN++
		return nil
	}
	s.requests = make(map[int32]bool, 16)
	for i := 0; i < s.reqsN; i++ {
		s.requests[s.reqsInline[i]] = true
	}
	s.requests[id] = true
	return nil
}

func (s *snapshotGeneratorLinks) resume(p PromiseSnapshot, f SuspendedFrameSnapshot) error {
	if p.State != uint8(promisePending) || f.State != uint8(SuspendSuspended) {
		return fmt.Errorf("%w: invalid or duplicate resume for frame %d", libcm.ErrSnapshotCorrupt, f.ID)
	}
	id := f.ID
	if s.resumes != nil {
		if s.resumes[id] {
			return fmt.Errorf("%w: invalid or duplicate resume for frame %d", libcm.ErrSnapshotCorrupt, id)
		}
		s.resumes[id] = true
		return nil
	}
	for i := 0; i < s.resN; i++ {
		if s.resInline[i] == id {
			return fmt.Errorf("%w: invalid or duplicate resume for frame %d", libcm.ErrSnapshotCorrupt, id)
		}
	}
	if s.resN < len(s.resInline) {
		s.resInline[s.resN] = id
		s.resN++
		return nil
	}
	s.resumes = make(map[int32]bool, 16)
	for i := 0; i < s.resN; i++ {
		s.resumes[s.resInline[i]] = true
	}
	s.resumes[id] = true
	return nil
}
