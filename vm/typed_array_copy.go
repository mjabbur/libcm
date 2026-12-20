package vm

import (
	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
)

func (vm *VM) newTypedArrayStorage(spec typedArraySpec, n uint32) (uint32, error) {
	if uint64(n) > maxAllocByteLen/uint64(spec.elemSize) {
		return arena.NullOffset, vm.throwNewError("RangeError", "Invalid typed array length")
	}
	if uint64(n)*uint64(spec.elemSize) > uint64(vm.memoryBudget()) {
		return arena.NullOffset, libcm.ErrOutOfMemory
	}
	buf, err := vm.newArrayBuffer(n * spec.elemSize)
	if err != nil {
		return arena.NullOffset, err
	}
	return vm.newTypedArrayView(spec.kind, buf, 0, n)
}

// No guest code or moving GC runs between obtaining and using these byte views.
func (vm *VM) copyTypedArrayElements(dstKind int32, dstBuf, dstByte uint32, srcKind int32, srcBuf, srcByte, n uint32) error {
	if isBigIntTypedArray(dstKind) != isBigIntTypedArray(srcKind) {
		return vm.throwNewError("TypeError", "Cannot mix BigInt and other types")
	}
	d, s := uint64(taSpecByKind(dstKind).elemSize), uint64(taSpecByKind(srcKind).elemSize)
	dEnd, sEnd := uint64(dstByte)+d*uint64(n), uint64(srcByte)+s*uint64(n)
	dst, src := vm.arrayBufferSlice(dstBuf), vm.arrayBufferSlice(srcBuf)
	if dEnd > uint64(len(dst)) || sEnd > uint64(len(src)) {
		return vm.throwNewError("RangeError", "offset is out of bounds")
	}
	dst, src = dst[dstByte:dEnd], src[srcByte:sEnd]
	if dstKind == srcKind || isBigIntTypedArray(dstKind) {
		return vm.copyTypedArrayBytes(dst, src, dstBuf == srcBuf && dstByte > srcByte && uint64(dstByte) < sEnd)
	}
	if dstBuf == srcBuf && uint64(dstByte) < sEnd && uint64(srcByte) < dEnd {
		// An element-width conversion can overwrite inputs needed later in
		// either direction; snapshot only the overlapping operation's source.
		bytes, err := vm.reserveHeapScratch(uint64(len(src)), 1)
		if err != nil {
			return err
		}
		defer vm.releaseHeapScratch(bytes)
		snap := make([]byte, len(src))
		if err := vm.copyTypedArrayBytes(snap, src, false); err != nil {
			return err
		}
		src = snap
	}
	for i := uint64(0); i < uint64(n); i++ {
		if i&31 == 0 {
			if err := vm.chargeFuel(1); err != nil {
				return err
			}
		}
		v := readTypedElem(src[i*s:i*s+s], srcKind)
		writeTypedElem(dst[i*d:i*d+d], dstKind, v.AsFloat64())
	}
	return nil
}

// Preserve memmove semantics across interruptible chunks.
func (vm *VM) copyTypedArrayBytes(dst, src []byte, backward bool) error {
	for off := 0; off < len(src); {
		n := min(1024, len(src)-off)
		if err := vm.chargeFuel(uint64(n+31) / 32); err != nil {
			return err
		}
		i := off
		if backward {
			i = len(src) - off - n
		}
		copy(dst[i:i+n], src[i:i+n])
		off += n
	}
	return nil
}
