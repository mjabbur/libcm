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

type snapshotGeneratorLinks struct {
	state    *SnapshotState
	owners   map[int32]uint32
	requests map[int32]bool
	resumes  map[int32]bool
}

func (s *snapshotGeneratorLinks) object(a *arena.Arena, off uint32, flags uint16, atom uint32) error {
	id, desc, ok := a.ObjectGetEntry(off, atom)
	if !ok || !id.IsInt32() || desc&arena.PropFlagAccessor != 0 {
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
	if s.owners == nil {
		s.owners = make(map[int32]uint32)
	}
	if _, duplicate := s.owners[gid]; duplicate {
		return fmt.Errorf("%w: multiple generator objects own frame %d", libcm.ErrSnapshotCorrupt, gid)
	}
	s.owners[gid] = off
	return nil
}

func (s *snapshotGeneratorLinks) claimPromise(id int32) error {
	p := s.state.promiseSnapshot(id)
	if !p.Present || p.State != uint8(promisePending) || s.requests[id] {
		return fmt.Errorf("%w: invalid or multiply owned async request promise %d", libcm.ErrSnapshotCorrupt, id)
	}
	if s.requests == nil {
		s.requests = make(map[int32]bool)
	}
	s.requests[id] = true
	return nil
}

func (s *snapshotGeneratorLinks) resume(p PromiseSnapshot, f SuspendedFrameSnapshot) error {
	if p.State != uint8(promisePending) || f.State != uint8(SuspendSuspended) || s.resumes[f.ID] {
		return fmt.Errorf("%w: invalid or duplicate resume for frame %d", libcm.ErrSnapshotCorrupt, f.ID)
	}
	if s.resumes == nil {
		s.resumes = make(map[int32]bool)
	}
	s.resumes[f.ID] = true
	return nil
}
