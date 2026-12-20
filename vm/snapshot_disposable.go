package vm

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

const (
	syncStackModes  = 1<<disposeSync | 1<<disposeSyncAdopt | 1<<disposeSyncDefer
	asyncStackModes = 1<<disposeAsync | 1<<disposeAsyncAdopt | 1<<disposeAsyncDefer | 1<<disposeAsyncFromSync
	asyncScopeModes = 1<<disposeSync | 1<<disposeAsync | 1<<disposeAsyncFromSync
)

// restoredDisposal validates the arena cells that will be mutated by disposal
// operations. A capability owns its list until it is detached; neither cell
// may be shared by another capability or disposal continuation.
type restoredDisposal struct {
	arena     *arena.Arena
	validCell func(uint32, arena.CellKind) bool
	validRef  func(value.Value) bool
	owned     map[uint32]struct{}
}

func (d *restoredDisposal) claim(v value.Value) bool {
	if !v.IsInternal() || !d.validCell(v.RefOffset(), arena.KindValueArray) {
		return false
	}
	off := v.RefOffset()
	if _, ok := d.owned[off]; ok {
		return false
	}
	if d.owned == nil {
		d.owned = make(map[uint32]struct{})
	}
	d.owned[off] = struct{}{}
	return true
}

func (d *restoredDisposal) jsValue(v value.Value) bool {
	switch v.Tag() {
	case value.TagNone:
		return v.IsFloat()
	case value.TagUndefined, value.TagNull, value.TagBool, value.TagInt32,
		value.TagString, value.TagObject, value.TagSymbol, value.TagBigInt:
		return d.validRef(v)
	default:
		return false
	}
}

func (d *restoredDisposal) callable(v value.Value) bool {
	if !v.IsObject() || !d.validRef(v) {
		return false
	}
	off := v.RefOffset()
	k := d.arena.CellKindOf(off)
	flags := d.arena.CellFlagsOf(off)
	return k == arena.KindClosure || (k == arena.KindObject && flags&objFlagNativeFn != 0) ||
		(k == arena.KindProxy && flags&proxyFlagCallable != 0)
}

func (d *restoredDisposal) list(list value.Value, modes uint8) error {
	if !d.claim(list) {
		return fmt.Errorf("%w: invalid or shared disposal list", libcm.ErrSnapshotCorrupt)
	}
	off := list.RefOffset()
	n := d.arena.ValueArrayLen(off)
	if n%disposeRecordSize != 0 {
		return fmt.Errorf("%w: misaligned disposal list", libcm.ErrSnapshotCorrupt)
	}
	for i := uint32(0); i < n; i += disposeRecordSize {
		tag := d.arena.ValueArrayGet(off, i)
		if !tag.IsInt32() || tag.AsInt32() < int32(disposeSync) || tag.AsInt32() > int32(disposeAsyncFromSync) ||
			modes&(1<<tag.AsInt32()) == 0 {
			return fmt.Errorf("%w: disposal record[%d] invalid mode", libcm.ErrSnapshotCorrupt, i/disposeRecordSize)
		}
		resource := d.arena.ValueArrayGet(off, i+1)
		method := d.arena.ValueArrayGet(off, i+2)
		mode := disposeMode(tag.AsInt32())
		if mode == disposeAsync && method.IsUndefined() && (resource.IsUndefined() || resource.IsNull()) {
			continue // await using of a nullish value, with no disposer
		}
		var validResource bool
		switch mode {
		case disposeSyncAdopt, disposeAsyncAdopt:
			validResource = d.jsValue(resource)
		case disposeSyncDefer, disposeAsyncDefer:
			validResource = resource.IsUndefined()
		default:
			validResource = resource.IsObject() && d.validRef(resource)
		}
		if !validResource || !d.callable(method) {
			return fmt.Errorf("%w: disposal record[%d] invalid resource or method", libcm.ErrSnapshotCorrupt, i/disposeRecordSize)
		}
	}
	return nil
}

func (d *restoredDisposal) capability(capability value.Value, modes uint8) error {
	if capability.IsUndefined() {
		return nil
	}
	if !d.claim(capability) || d.arena.ValueArrayLen(capability.RefOffset()) != 1 {
		return fmt.Errorf("%w: invalid or shared disposal capability", libcm.ErrSnapshotCorrupt)
	}
	list := d.arena.ValueArrayGet(capability.RefOffset(), 0)
	if list.IsUndefined() {
		return nil
	}
	if err := d.list(list, modes); err != nil {
		return err
	}
	if d.arena.ValueArrayLen(list.RefOffset()) == 0 {
		return fmt.Errorf("%w: attached disposal list is empty", libcm.ErrSnapshotCorrupt)
	}
	return nil
}

func (d *restoredDisposal) stack(off, syncAtom, asyncAtom uint32) error {
	capability, flags, sync := d.arena.ObjectGetEntry(off, syncAtom)
	asyncCapability, asyncFlags, async := d.arena.ObjectGetEntry(off, asyncAtom)
	if sync && async || (flags|asyncFlags)&arena.PropFlagAccessor != 0 {
		return fmt.Errorf("%w: invalid disposable stack slots", libcm.ErrSnapshotCorrupt)
	}
	if sync {
		return d.capability(capability, syncStackModes)
	}
	if async {
		return d.capability(asyncCapability, asyncStackModes)
	}
	return nil
}

func (d *restoredDisposal) awaiting(flags uint32, completion value.Value) bool {
	return flags & ^(disposalThrowing|disposalNeedsAwait|disposalHasAwaited) == 0 &&
		flags&(disposalNeedsAwait|disposalHasAwaited) != disposalNeedsAwait &&
		((flags&disposalThrowing == 0 && completion.IsUndefined()) ||
			(flags&disposalThrowing != 0 && d.jsValue(completion)))
}

func (d *restoredDisposal) reaction(r ReactionSnapshot) error {
	// A disposal continuation stores its list, completion and flags in fields
	// otherwise used for promise handlers and combinator state.
	if r.CombinatorRef != -1 || r.AsyncFrameID != 0 || r.OnFinally != 0 ||
		!d.awaiting(r.CombinatorElemIdx, r.OnRejected) {
		return fmt.Errorf("%w: invalid disposal reaction state", libcm.ErrSnapshotCorrupt)
	}
	if r.OnFulfilled.IsUndefined() && r.CombinatorElemIdx == 0 {
		return nil // AsyncIterator.prototype[Symbol.asyncDispose] awaits without records.
	}
	return d.list(r.OnFulfilled, asyncStackModes)
}

func (d *restoredDisposal) frame(proto *compiler.FuncProto, f *SuspendedFrameSnapshot) error {
	for _, local := range proto.DisposalLocals {
		capability := f.Locals[local.Slot]
		if capability.IsTDZ() { // The declaration's scope hasn't been entered yet.
			continue
		}
		modes := uint8(1 << disposeSync)
		if local.Async {
			modes = asyncScopeModes
		}
		if err := d.capability(capability, modes); err != nil {
			return fmt.Errorf("disposal local %d: %w", local.Slot, err)
		}
	}
	if !slices.Contains(proto.DisposalAwaitPCs, int(f.PC)) {
		return nil
	}
	// The disposal await saves [list, flags, completion, awaited] at the end
	// of the operand stack, with a catch handler preserving that prefix.
	n := len(f.OperandStack)
	if n < 4 || len(f.TryStack) == 0 {
		return fmt.Errorf("%w: missing suspended disposal state", libcm.ErrSnapshotCorrupt)
	}
	h := f.TryStack[len(f.TryStack)-1]
	// emitAsyncDisposal emits PushTry, Dup, Await immediately before the resume PC.
	tryEnd := int(f.PC) - compiler.OpAwait.InstSize() - compiler.OpDup.InstSize()
	tryPC := tryEnd - compiler.OpPushTry.InstSize()
	catchPC := int32(tryEnd) + int32(binary.LittleEndian.Uint32(proto.Code[tryPC+1:]))
	if h.SP != int32(n) || h.CatchPC != catchPC || h.FinallyPC != -1 {
		return fmt.Errorf("%w: invalid suspended disposal handler", libcm.ErrSnapshotCorrupt)
	}
	flags := f.OperandStack[n-3]
	if !flags.IsInt32() || !d.awaiting(uint32(flags.AsInt32()), f.OperandStack[n-2]) {
		return fmt.Errorf("%w: invalid suspended disposal completion", libcm.ErrSnapshotCorrupt)
	}
	if !d.jsValue(f.OperandStack[n-1]) {
		return fmt.Errorf("%w: invalid suspended disposal awaited operand", libcm.ErrSnapshotCorrupt)
	}
	return d.list(f.OperandStack[n-4], asyncScopeModes)
}
