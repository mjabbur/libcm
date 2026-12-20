package vm

import (
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) execAddDisposableResource(async bool) error {
	base := len(vm.stack) - 2
	if !async && (vm.stack[base].IsNull() || vm.stack[base].IsUndefined()) {
		return nil
	}
	if vm.stack[base+1].IsUndefined() {
		capability, err := vm.newDisposeCapability()
		if err != nil {
			return err
		}
		vm.stack[base+1] = capability
	}
	return vm.addDisposableResource(vm.stack[base+1], vm.stack[base], async)
}

func (vm *VM) scopeDisposalPending(frameIdx, finallyPC int) *pendingCompletion {
	if len(vm.pending) != 0 {
		p := &vm.pending[len(vm.pending)-1]
		if p.frameIdx == frameIdx && p.finallyPC == finallyPC {
			return p
		}
	}
	return nil
}

func (vm *VM) execScopeDisposal(op compiler.Opcode, frameIdx, finallyPC int) error {
	if op == compiler.OpDisposeNext {
		return vm.execDisposeNext(frameIdx, finallyPC)
	}
	completion := disposalCompletion{val: value.Undefined()}
	if p := vm.scopeDisposalPending(frameIdx, finallyPC); p != nil && p.kind == compThrow {
		completion = disposalCompletion{val: p.val, throwing: true}
	}
	base := len(vm.stack) - 1
	capability := vm.stack[base]
	if op == compiler.OpDisposeResources {
		if !capability.IsUndefined() {
			if _, err := vm.disposeResourcesSync(capability, completion); err != nil {
				// A disposal throw overrides the pending return/jump, or
				// carries the original throw as part of its completion.
				vm.discardScopeDisposalPending(frameIdx, finallyPC)
				return err
			}
		}
		vm.stack = vm.stack[:base]
		return nil
	}
	vm.stack[base] = vm.takeDisposableResources(capability)
	vm.stack = append(vm.stack, value.Int32(disposalFlags(completion, 0)), completion.val)
	return nil
}

func disposalFlags(completion disposalCompletion, flags uint32) int32 {
	if completion.throwing {
		flags |= disposalThrowing
	}
	return int32(flags)
}

func (vm *VM) discardScopeDisposalPending(frameIdx, finallyPC int) {
	if vm.scopeDisposalPending(frameIdx, finallyPC) != nil {
		vm.pending = vm.pending[:len(vm.pending)-1]
	}
}

func (vm *VM) execDisposeNext(frameIdx, finallyPC int) error {
	base := len(vm.stack) - 3
	list := vm.stack[base]
	flags := uint32(vm.stack[base+1].AsInt32())
	completion := disposalCompletion{val: vm.stack[base+2], throwing: flags&disposalThrowing != 0}
	defer vm.pinVal(&list)()
	defer vm.pinVal(&completion.val)()
	awaited, await, err := vm.nextDisposalAwait(&list, &completion, &flags)
	if err != nil {
		return err
	}
	if await {
		vm.stack[base+1] = value.Int32(disposalFlags(completion, flags))
		vm.stack[base+2] = completion.val
		vm.stack = append(vm.stack, awaited, value.Bool(true))
		return nil
	}
	vm.stack = vm.stack[:base]
	if completion.throwing {
		vm.discardScopeDisposalPending(frameIdx, finallyPC)
		return jsThrowSignal{val: completion.val}
	}
	vm.stack = append(vm.stack, value.Bool(false))
	return nil
}

func (vm *VM) execDisposeRejected() error {
	base := len(vm.stack) - 5
	flags := uint32(vm.stack[base+1].AsInt32())
	completion := disposalCompletion{val: vm.stack[base+2], throwing: flags&disposalThrowing != 0}
	if err := vm.recordDisposalError(&completion, vm.stack[base+4]); err != nil {
		return err
	}
	vm.stack[base+1] = value.Int32(disposalFlags(completion, flags))
	vm.stack[base+2] = completion.val
	vm.stack = vm.stack[:base+3]
	return nil
}
