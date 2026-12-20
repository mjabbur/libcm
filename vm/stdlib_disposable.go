package vm

import (
	"errors"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

const (
	slotDisposableStack      = "\x00disposableStack"
	slotAsyncDisposableStack = "\x00asyncDisposableStack"
)

// A capability owns an arena value array of triples (mode, resource, method).
// Both the capability and list use internal, snapshot-valid arena cells. The
// capability is separate from the JS receiver so move can transfer it and
// lexical scopes can use it without creating a JS stack instance.
type disposeMode int32

const (
	disposeSync disposeMode = iota
	disposeSyncAdopt
	disposeSyncDefer
	disposeAsync
	disposeAsyncAdopt
	disposeAsyncDefer
	disposeAsyncFromSync
	disposeRecordSize = 3
)

type disposalCompletion struct {
	val      value.Value
	throwing bool
}

func (vm *VM) newDisposeCapability() (value.Value, error) {
	off, err := vm.allocValueArray(1)
	if err != nil {
		return value.Undefined(), err
	}
	vm.arena.ValueArraySet(off, 0, value.Undefined())
	return value.InternalRef(off), nil
}

// getMethodAtom implements GetMethod after the property key has been interned.
func (vm *VM) getMethodAtom(receiver value.Value, key uint32) (value.Value, error) {
	method, err := vm.getPropertyAtom(receiver, key)
	if err != nil {
		return value.Undefined(), err
	}
	if method.IsUndefined() || method.IsNull() {
		return value.Undefined(), nil
	}
	if !vm.isCallable(method) {
		return value.Undefined(), vm.throwNewError("TypeError", "Disposal method is not callable")
	}
	return method, nil
}

func (vm *VM) addDisposableResource(capability, resource value.Value, async bool) error {
	defer vm.pinVal(&capability)()
	defer vm.pinVal(&resource)()
	if resource.IsUndefined() || resource.IsNull() {
		if async {
			return vm.pushDisposableResource(capability, resource, value.Undefined(), disposeAsync)
		}
		return nil
	}
	if !resource.IsObject() {
		return vm.throwNewError("TypeError", "Disposable resource must be an object")
	}
	mode := disposeSync
	if async {
		method, err := vm.getMethodAtom(resource, vm.getWellKnown(wkSymAsyncDispose))
		if err != nil {
			return err
		}
		if !method.IsUndefined() {
			return vm.pushDisposableResource(capability, resource, method, disposeAsync)
		}
		mode = disposeAsyncFromSync
	}
	method, err := vm.getMethodAtom(resource, vm.getWellKnown(wkSymDispose))
	if err != nil {
		return err
	}
	if method.IsUndefined() {
		return vm.throwNewError("TypeError", "Disposable resource has no disposal method")
	}
	return vm.pushDisposableResource(capability, resource, method, mode)
}

func (vm *VM) pushDisposableResource(capability, resource, method value.Value, mode disposeMode) error {
	if err := vm.chargeFuel(1); err != nil {
		return err
	}
	list := vm.arena.ValueArrayGet(capability.RefOffset(), 0)
	var length, capacity uint32
	if !list.IsUndefined() {
		length = vm.arena.ValueArrayLen(list.RefOffset())
		capacity = vm.arena.ValueArrayCap(list.RefOffset())
	}
	needed := length + disposeRecordSize
	off := list.RefOffset()
	if needed > capacity {
		if err := vm.chargeFuel(uint64(length) / 64); err != nil {
			return err
		}
		defer vm.pinVal(&capability)()
		defer vm.pinVal(&list)()
		defer vm.pinVal(&resource)()
		defer vm.pinVal(&method)()
		var err error
		off, err = vm.allocValueArrayCap(needed, max(needed, capacity*2))
		if err != nil {
			return err
		}
		for i := uint32(0); i < length; i++ {
			vm.arena.ValueArraySet(off, i, vm.arena.ValueArrayGet(list.RefOffset(), i))
		}
		vm.arena.ValueArraySet(capability.RefOffset(), 0, value.InternalRef(off))
	} else {
		vm.arena.SetValueArrayLen(off, needed)
	}
	vm.arena.ValueArraySet(off, length, value.Int32(int32(mode)))
	vm.arena.ValueArraySet(off, length+1, resource)
	vm.arena.ValueArraySet(off, length+2, method)
	return nil
}

func (vm *VM) takeDisposableResources(capability value.Value) value.Value {
	if capability.IsUndefined() {
		return value.Undefined()
	}
	off := capability.RefOffset()
	list := vm.arena.ValueArrayGet(off, 0)
	// Detach before invoking any callbacks.
	vm.arena.ValueArraySet(off, 0, value.Undefined())
	return list
}

func (vm *VM) popDisposableResource(list value.Value) (disposeMode, value.Value, value.Value) {
	off := list.RefOffset()
	idx := vm.arena.ValueArrayLen(off) - disposeRecordSize
	mode := disposeMode(vm.arena.ValueArrayGet(off, idx).AsInt32())
	resource := vm.arena.ValueArrayGet(off, idx+1)
	method := vm.arena.ValueArrayGet(off, idx+2)
	vm.arena.SetValueArrayLen(off, idx)
	return mode, resource, method
}

func (vm *VM) callDisposer(mode disposeMode, resource, method value.Value) (value.Value, error) {
	switch mode {
	case disposeSyncAdopt, disposeAsyncAdopt:
		return vm.callValue1(method, value.Undefined(), resource)
	case disposeSyncDefer, disposeAsyncDefer:
		return vm.callValue(method, value.Undefined(), nil)
	case disposeAsyncFromSync:
		return vm.callAsyncDisposeFromSync(resource, method)
	default:
		return vm.callValue(method, resource, nil)
	}
}

// CreateAsyncDisposeMethod wraps the sync call in a promise, but never
// assimilates its return value (even if that value is a promise or thenable).
func (vm *VM) callAsyncDisposeFromSync(resource, method value.Value) (value.Value, error) {
	defer vm.pinVal(&resource)()
	defer vm.pinVal(&method)()
	pid, promise, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinVal(&promise)()
	if _, err := vm.callValue(method, resource, nil); err != nil {
		if err := vm.rejectDisposalPromise(pid, err); err != nil {
			return value.Undefined(), err
		}
	} else {
		vm.fulfillPromise(pid, value.Undefined())
	}
	return promise, nil
}

func (vm *VM) recordDisposalError(completion *disposalCompletion, reason value.Value) error {
	if completion.throwing {
		combined, err := vm.newSuppressedError(reason, completion.val)
		if err != nil {
			return err
		}
		reason = combined
	}
	*completion = disposalCompletion{val: reason, throwing: true}
	return nil
}

func (vm *VM) disposeResourcesSync(capability value.Value, completion disposalCompletion) (value.Value, error) {
	defer vm.pinVal(&completion.val)()
	list := vm.takeDisposableResources(capability)
	defer vm.pinVal(&list)()
	for !list.IsUndefined() && vm.arena.ValueArrayLen(list.RefOffset()) != 0 {
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		mode, resource, method := vm.popDisposableResource(list)
		// callValue/callValue1 pin the method, receiver and arguments on entry.
		if _, err := vm.callDisposer(mode, resource, method); err != nil {
			if err := vm.accumulateDisposalError(&completion, err); err != nil {
				return value.Undefined(), err
			}
		}
	}
	if completion.throwing {
		return value.Undefined(), jsThrowSignal{val: completion.val}
	}
	return completion.val, nil
}

const (
	disposalThrowing uint32 = 1 << iota
	disposalNeedsAwait
	disposalHasAwaited
)

// The continuation uses the value fields already traced by promise reactions
// and serialized by snapshots. No Go closure retains arena references.
func disposalReaction(pid int32, list value.Value, completion disposalCompletion, flags uint32) promiseReaction {
	if completion.throwing {
		flags |= disposalThrowing
	}
	return promiseReaction{kind: reactDisposeResources, childPID: pid,
		onFulfilled: list, onRejected: completion.val, combinatorIdx: flags}
}

func (vm *VM) disposeResourcesAsync(capability value.Value, pid int32, completion disposalCompletion) error {
	list := vm.takeDisposableResources(capability)
	return vm.continueDisposeResources(disposalReaction(pid, list, completion, 0), promiseFulfilled, value.Undefined())
}

func (vm *VM) continueDisposeResources(r promiseReaction, state promiseState, val value.Value) error {
	list := r.onFulfilled
	defer vm.pinVal(&list)()
	completion := disposalCompletion{val: r.onRejected, throwing: r.combinatorIdx&disposalThrowing != 0}
	defer vm.pinVal(&completion.val)()
	flags := r.combinatorIdx &^ disposalThrowing
	if state == promiseRejected {
		if err := vm.recordDisposalError(&completion, val); err != nil {
			return err
		}
	}
	pid := r.childPID
	for {
		res, await, err := vm.nextDisposalAwait(&list, &completion, &flags)
		if err != nil {
			return err
		}
		if !await {
			break
		}
		awaited, _, err := vm.promiseResolveBuiltin(res)
		if err == nil {
			vm.attachReaction(awaited, disposalReaction(pid, list, completion, flags))
			return nil
		}
		if err := vm.accumulateDisposalError(&completion, err); err != nil {
			return err
		}
	}
	if completion.throwing {
		vm.rejectPromise(pid, completion.val)
	} else {
		vm.fulfillPromise(pid, completion.val)
	}
	return nil
}

// nextDisposalAwait performs the synchronous part of DisposeResources, stopping
// at the next Await (including Await(undefined) for an empty async record).
// Both the detached list and completion value are pinned by the caller.
func (vm *VM) nextDisposalAwait(list *value.Value, completion *disposalCompletion, flags *uint32) (value.Value, bool, error) {
	for !list.IsUndefined() && vm.arena.ValueArrayLen(list.RefOffset()) != 0 {
		off := list.RefOffset()
		mode := disposeMode(vm.arena.ValueArrayGet(off, vm.arena.ValueArrayLen(off)-disposeRecordSize).AsInt32())
		if mode < disposeAsync && *flags&(disposalNeedsAwait|disposalHasAwaited) == disposalNeedsAwait {
			*flags &^= disposalNeedsAwait
			return value.Undefined(), true, nil
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), false, err
		}
		mode, resource, method := vm.popDisposableResource(*list)
		if method.IsUndefined() {
			*flags |= disposalNeedsAwait
			continue
		}
		res, err := vm.callDisposer(mode, resource, method)
		if err != nil {
			if err := vm.accumulateDisposalError(completion, err); err != nil {
				return value.Undefined(), false, err
			}
		} else if mode >= disposeAsync {
			*flags |= disposalHasAwaited
			return res, true, nil
		}
	}
	if *flags&(disposalNeedsAwait|disposalHasAwaited) == disposalNeedsAwait {
		*flags &^= disposalNeedsAwait
		return value.Undefined(), true, nil
	}
	return value.Undefined(), false, nil
}

func (vm *VM) accumulateDisposalError(completion *disposalCompletion, err error) error {
	var sig jsThrowSignal
	if isFatalVMError(err) || !errors.As(err, &sig) {
		return err
	}
	return vm.recordDisposalError(completion, sig.val)
}

// A missing own slot means the wrong brand; an undefined slot means disposed.
func (vm *VM) requireDisposableStack(receiver value.Value, slot string, pending bool) (value.Value, error) {
	if receiver.IsObject() && vm.arena.CellKindOf(receiver.RefOffset()) == arena.KindObject {
		if capability, ok := vm.objectGetName(receiver.RefOffset(), slot); ok {
			if pending && capability.IsUndefined() {
				return value.Undefined(), vm.throwNewError("ReferenceError", "Disposable stack is already disposed")
			}
			if capability.IsUndefined() || (capability.IsInternal() &&
				vm.arena.CellKindOf(capability.RefOffset()) == arena.KindValueArray &&
				vm.arena.ValueArrayLen(capability.RefOffset()) == 1) {
				return capability, nil
			}
		}
	}
	return value.Undefined(), vm.throwNewError("TypeError", "Incompatible disposable stack receiver")
}

func (vm *VM) newDisposableStack(proto uint32, slot string, capability value.Value) (value.Value, error) {
	defer vm.pinOff(&proto)()
	defer vm.pinVal(&capability)()
	if capability.IsUndefined() {
		var err error
		capability, err = vm.newDisposeCapability()
		if err != nil {
			return value.Undefined(), err
		}
	}
	off, err := vm.allocObjectWithPropCap(proto, 1)
	if err != nil {
		return value.Undefined(), err
	}
	defer vm.pinOff(&off)()
	if err := vm.objectSetName(off, slot, capability); err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

func (vm *VM) initDisposableStacks() error {
	if err := vm.initDisposableStack(false, "DisposableStack", slotDisposableStack, "dispose", wkDisposableStackProto, wkDisposableStackCtor, wkSymDispose); err != nil {
		return err
	}
	return vm.initDisposableStack(true, "AsyncDisposableStack", slotAsyncDisposableStack, "disposeAsync", wkAsyncDisposableStackProto, wkAsyncDisposableStackCtor, wkSymAsyncDispose)
}

func (vm *VM) initDisposableStack(async bool, name, slot, disposeName string, wkProto, wkCtor, wkSymbol uint32) error {
	proto, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return err
	}
	vm.setWellKnown(wkProto, proto)
	defer vm.pinOff(&proto)()
	ctor, err := vm.registerNativeCtorWithNewTarget(name, 0, func(vm *VM, newTarget value.Value, _ []value.Value, isNew bool) (value.Value, error) {
		if !isNew {
			return value.Undefined(), vm.throwNewError("TypeError", "Constructor "+name+" requires 'new'")
		}
		proto, err := vm.getPrototypeFromNewTarget(newTarget, wkProto)
		if err != nil {
			return value.Undefined(), err
		}
		return vm.newDisposableStack(proto, slot, value.Undefined())
	})
	if err != nil {
		return err
	}
	vm.setWellKnown(wkCtor, ctor)
	defer vm.pinOff(&ctor)()
	if err := vm.linkBuiltinConstructorPrototype(ctor, wkProto); err != nil {
		return err
	}
	nameAtom, err := vm.internString(name)
	if err != nil {
		return err
	}
	defer vm.pinOff(&nameAtom)()
	if err := vm.objectDefineProp(vm.arena.GetRoot(arena.RootGlobalObject), nameAtom, value.ObjectRef(ctor), builtinMethodFlags); err != nil {
		return err
	}
	if err := vm.objectDefineProp(proto, vm.getWellKnown(wkSymToStringTag), value.StringRef(nameAtom), arena.PropFlagConfigurable); err != nil {
		return err
	}

	getDisposed, err := vm.registerNative("get disposed", func(vm *VM, receiver value.Value, _ []value.Value, _ bool) (value.Value, error) {
		capability, err := vm.requireDisposableStack(receiver, slot, false)
		return value.Bool(capability.IsUndefined()), err
	})
	if err != nil {
		return err
	}
	accessor, err := vm.allocAccessor(getDisposed, arena.NullOffset)
	if err != nil {
		return err
	}
	defer vm.pinOff(&accessor)()
	disposedAtom, err := vm.internString("disposed")
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(proto, disposedAtom, value.InternalRef(accessor), arena.PropFlagConfigurable|arena.PropFlagAccessor); err != nil {
		return err
	}

	if err := vm.setMethodLen(proto, "use", 1, func(vm *VM, receiver value.Value, args []value.Value, _ bool) (value.Value, error) {
		capability, err := vm.requireDisposableStack(receiver, slot, true)
		if err != nil {
			return value.Undefined(), err
		}
		resource := builtinArg(args, 0)
		defer vm.pinVal(&resource)()
		if err := vm.addDisposableResource(capability, resource, async); err != nil {
			return value.Undefined(), err
		}
		return resource, nil
	}); err != nil {
		return err
	}
	adoptMode, deferMode := disposeSyncAdopt, disposeSyncDefer
	if async {
		adoptMode, deferMode = disposeAsyncAdopt, disposeAsyncDefer
	}
	if err := vm.setMethodLen(proto, "adopt", 2, func(vm *VM, receiver value.Value, args []value.Value, _ bool) (value.Value, error) {
		capability, err := vm.requireDisposableStack(receiver, slot, true)
		if err != nil {
			return value.Undefined(), err
		}
		resource, method := builtinArg(args, 0), builtinArg(args, 1)
		if !vm.isCallable(method) {
			return value.Undefined(), vm.throwNewError("TypeError", "onDispose must be callable")
		}
		defer vm.pinVal(&resource)()
		if err := vm.pushDisposableResource(capability, resource, method, adoptMode); err != nil {
			return value.Undefined(), err
		}
		return resource, nil
	}); err != nil {
		return err
	}
	if err := vm.setMethodLen(proto, "defer", 1, func(vm *VM, receiver value.Value, args []value.Value, _ bool) (value.Value, error) {
		capability, err := vm.requireDisposableStack(receiver, slot, true)
		if err != nil {
			return value.Undefined(), err
		}
		method := builtinArg(args, 0)
		if !vm.isCallable(method) {
			return value.Undefined(), vm.throwNewError("TypeError", "onDispose must be callable")
		}
		return value.Undefined(), vm.pushDisposableResource(capability, value.Undefined(), method, deferMode)
	}); err != nil {
		return err
	}
	if err := vm.setMethod(proto, "move", func(vm *VM, receiver value.Value, _ []value.Value, _ bool) (value.Value, error) {
		defer vm.pinVal(&receiver)()
		capability, err := vm.requireDisposableStack(receiver, slot, true)
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), err
		}
		moved, err := vm.newDisposableStack(vm.getWellKnown(wkProto), slot, capability)
		if err != nil {
			return value.Undefined(), err
		}
		defer vm.pinVal(&moved)()
		if err := vm.objectSetName(receiver.RefOffset(), slot, value.Undefined()); err != nil {
			return value.Undefined(), err
		}
		return moved, nil
	}); err != nil {
		return err
	}

	dispose, err := vm.registerNative(disposeName, func(vm *VM, receiver value.Value, _ []value.Value, _ bool) (value.Value, error) {
		return vm.disposeStack(receiver, slot, async)
	})
	if err != nil {
		return err
	}
	defer vm.pinOff(&dispose)()
	disposeAtom, err := vm.internString(disposeName)
	if err != nil {
		return err
	}
	if err := vm.objectDefineProp(proto, disposeAtom, value.ObjectRef(dispose), builtinMethodFlags); err != nil {
		return err
	}
	return vm.objectDefineProp(proto, vm.getWellKnown(wkSymbol), value.ObjectRef(dispose), builtinMethodFlags)
}

func (vm *VM) disposeStack(receiver value.Value, slot string, async bool) (value.Value, error) {
	defer vm.pinVal(&receiver)()
	result, pid := value.Undefined(), int32(-1)
	defer vm.pinVal(&result)()
	if async {
		var err error
		pid, result, err = vm.newPromise()
		if err != nil {
			return value.Undefined(), err
		}
	}
	capability, err := vm.requireDisposableStack(receiver, slot, false)
	if err != nil {
		if async {
			err = vm.rejectDisposalPromise(pid, err)
		}
		return result, err
	}
	if capability.IsUndefined() {
		if async {
			vm.fulfillPromise(pid, value.Undefined())
		}
		return result, nil
	}
	defer vm.pinVal(&capability)()
	if err := vm.objectSetName(receiver.RefOffset(), slot, value.Undefined()); err != nil {
		return value.Undefined(), err
	}
	completion := disposalCompletion{val: value.Undefined()}
	if async {
		err := vm.disposeResourcesAsync(capability, pid, completion)
		return result, err
	}
	return vm.disposeResourcesSync(capability, completion)
}

func (vm *VM) rejectDisposalPromise(pid int32, err error) error {
	var sig jsThrowSignal
	if isFatalVMError(err) || !errors.As(err, &sig) {
		return err
	}
	vm.rejectPromise(pid, sig.val)
	return nil
}
