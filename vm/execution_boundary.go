package vm

// A reentrant panic must not leave operands, handlers or native arguments
// belonging to the aborted call in the caller's execution state.
type executionBoundary struct {
	frames, stack, locals, tries, pending, nesting, nativeArgs int
	pv, po, ppv, ppo                                           int
}

func (vm *VM) executionBoundary(depth int) executionBoundary {
	b := executionBoundary{depth, len(vm.stack), len(vm.localsBuf), len(vm.tryStack), len(vm.pending), vm.nestingDepth, vm.nativeArgTop, len(vm.pinVals), len(vm.pinOffs), len(vm.pinnedVals), len(vm.pinnedOffs)}
	if depth < len(vm.frames) {
		f := &vm.frames[depth]
		b.stack = f.baseSP
		if f.baseLP >= 0 {
			b.locals = f.baseLP
		}
		for b.tries > 0 && vm.tryStack[b.tries-1].frameIdx >= depth {
			b.tries--
		}
		for b.pending > 0 && vm.pending[b.pending-1].frameIdx >= depth {
			b.pending--
		}
	}
	return b
}

func (b executionBoundary) restore(vm *VM) {
	if active := vm.arrayBatch; active.kind != 0 && b.frames > active.depth {
		// The batch owner is still executing. Save only its progress for
		// the ordinary callback-return path; never reuse its frame again.
		vm.abortedArrayBatch = active
	}
	vm.arrayBatch = arrayCallbackBatch{}
	if b.frames < len(vm.frames) {
		clear(vm.frames[b.frames:])
		vm.frames = vm.frames[:b.frames]
	}
	vm.stack = vm.stack[:b.stack]
	vm.localsBuf = vm.localsBuf[:b.locals]
	vm.tryStack = vm.tryStack[:b.tries]
	vm.pending = vm.pending[:b.pending]
	vm.nestingDepth = b.nesting
	vm.nativeArgTop = b.nativeArgs
	if len(vm.pinVals) > b.pv {
		vm.pinVals = vm.pinVals[:b.pv]
	}
	if len(vm.pinOffs) > b.po {
		vm.pinOffs = vm.pinOffs[:b.po]
	}
	if len(vm.pinnedVals) > b.ppv {
		clear(vm.pinnedVals[b.ppv:])
		vm.pinnedVals = vm.pinnedVals[:b.ppv]
	}
	if len(vm.pinnedOffs) > b.ppo {
		clear(vm.pinnedOffs[b.ppo:])
		vm.pinnedOffs = vm.pinnedOffs[:b.ppo]
	}
}
