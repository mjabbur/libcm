package vm

import (
	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
)

func (vm *VM) memoryBudget() uint32 {
	if vm.arena == nil {
		return vm.cfg.MemoryLimitBytes
	}
	return min(vm.cfg.MemoryLimitBytes, vm.arena.LimitBytes())
}

// Bound scratch space across reentrant operations, not just per allocation.
func (vm *VM) reserveHeapScratch(count, elemBytes uint64) (uint64, error) {
	limit := uint64(vm.memoryBudget())
	if vm.heapScratch > limit || count > (limit-vm.heapScratch)/elemBytes {
		vm.clearUnitCache()
		return 0, libcm.ErrOutOfMemory
	}
	bytes := count * elemBytes
	vm.heapScratch += bytes
	return bytes, nil
}

func (vm *VM) releaseHeapScratch(bytes uint64) { vm.heapScratch -= bytes }

func (vm *VM) localsLimit() int {
	return localsLimit(vm.memoryBudget())
}

func localsLimit(memoryBudget uint32) int {
	return int(min(8<<20, max(64<<10, memoryBudget/4))) / 8
}

func (vm *VM) chargeFrameLocals(need, count int) error {
	if need > vm.localsLimit()-vm.suspendedLocalSlots {
		vm.clearUnitCache()
		return libcm.ErrOutOfMemory
	}
	return vm.chargeFuel(1 + uint64(count)/16)
}

func (vm *VM) trimLocalsBuf(limit int) {
	if cap(vm.localsBuf) <= limit || len(vm.localsBuf) > limit {
		return
	}
	if len(vm.localsBuf) == 0 {
		vm.localsBuf = nil
		return
	}
	// Rebind each active frame's view of the buffer.
	vm.resizeLocalsBuf(len(vm.localsBuf), limit)
}

// SetLimit changes the arena limit and releases oversized reusable locals.
func (vm *VM) SetLimit(memoryLimit uint32) error {
	if len(vm.localsBuf)+vm.suspendedLocalSlots > localsLimit(memoryLimit) {
		return libcm.ErrOutOfMemory
	}
	if err := vm.arena.SetLimit(memoryLimit); err != nil {
		return err
	}
	vm.cfg.MemoryLimitBytes = vm.arena.LimitBytes()
	vm.trimLocalsBuf(vm.localsLimit())
	vm.clearUnitCache()
	return nil
}

func (vm *VM) setSuspendedLocals(sf *SuspendedFrame, locals []value.Value) {
	vm.suspendedLocalSlots += len(locals) - len(sf.Locals)
	sf.Locals = locals
}

func resetBuffer[T any](buf []T, limit int) []T {
	if cap(buf) > limit {
		return nil
	}
	clear(buf[:cap(buf)])
	return buf[:0]
}

func resetMap[K comparable, V any](m map[K]V, limit int) map[K]V {
	if len(m) > limit {
		return nil
	}
	clear(m)
	return m
}
