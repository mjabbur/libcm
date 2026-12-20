package vm

import (
	"strings"
	"unsafe"

	"github.com/mjabbur/libcm/compiler"
)

const maxCachedUnits = 64

type unitCacheKey struct {
	mode          compiler.CompileMode
	src, filename string
}

func (vm *VM) unitCacheLimit() uint64 { return uint64(min(vm.memoryBudget()/8, 8<<20)) }

// Include compiler metadata, backing slices, and the source backing storage
// (some compiler strings may alias it). Module units are not cached here.
func approxUnitBytes(p *compiler.FuncProto) uint64 {
	if p == nil {
		return 0
	}
	n := uint64(unsafe.Sizeof(*p)) + uint64(cap(p.Code)+cap(p.CapturedLocals)+cap(p.LocalTDZ)+len(p.Name)+len(p.ModuleID))
	n += uint64(cap(p.Consts)) * uint64(unsafe.Sizeof(compiler.ConstValue{}))
	for _, c := range p.Consts {
		n += uint64(len(c.Str))
	}
	n += uint64(cap(p.Upvalues))*16 + uint64(cap(p.LineTable))*16 + uint64(cap(p.ChildFuncs))*8
	n += uint64(cap(p.ParamToBodyCopies))*8 + uint64(cap(p.GlobalLex))*16
	for _, name := range p.GlobalLex {
		n += uint64(len(name))
	}
	n += uint64(cap(p.DisposalLocals))*16 + uint64(cap(p.DisposalAwaitPCs))*8 + uint64(len(p.LiteralDataCounts))*32
	for _, child := range p.ChildFuncs {
		n += approxUnitBytes(child)
	}
	return n
}

func (vm *VM) cacheUnit(key unitCacheKey, cu cachedUnit) bool {
	limit := vm.unitCacheLimit()
	if cu.unit.Module != nil || uint64(len(key.src))+uint64(len(key.filename)) > limit {
		return false
	}
	cu.bytes = 256 + 2*(uint64(len(key.src))+uint64(len(key.filename))) + approxUnitBytes(cu.unit.Main)
	if cu.bytes > limit {
		return false
	}
	for len(vm.unitCacheOrder) >= maxCachedUnits || vm.unitCacheBytes > limit-cu.bytes {
		old := vm.unitCacheOrder[0]
		vm.unitCacheBytes -= vm.unitCache[old].bytes
		delete(vm.unitCache, old)
		copy(vm.unitCacheOrder, vm.unitCacheOrder[1:])
		vm.unitCacheOrder = vm.unitCacheOrder[:len(vm.unitCacheOrder)-1]
	}
	if vm.unitCache == nil {
		vm.unitCache = make(map[unitCacheKey]cachedUnit, 4)
	}
	// Clone only on admission: bounded keys cannot pin a caller's large substrings.
	key.src = strings.Clone(key.src)
	key.filename = strings.Clone(key.filename)
	vm.unitCacheOrder = append(vm.unitCacheOrder, key)
	vm.unitCache[key] = cu
	vm.unitCacheBytes += cu.bytes
	return true
}

func (vm *VM) clearUnitCache() {
	clear(vm.unitCache)
	clear(vm.unitCacheOrder)
	vm.unitCacheOrder = vm.unitCacheOrder[:0]
	vm.unitCacheBytes = 0
}
