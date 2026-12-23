//go:build amd64 || arm64 || 386 || riscv64 || ppc64le || mips64le || loong64 || wasm

package arena

import "unsafe"

// Native little-endian loads and stores with explicit bounds checks and inline
// cost <= 12 so Go inlines them even inside large functions (maxCost = 20).

func LEU16(b []byte) uint16 {
	_ = b[1]
	return *(*uint16)(unsafe.Pointer(&b[0]))
}

func LEU32(b []byte) uint32 {
	_ = b[3]
	return *(*uint32)(unsafe.Pointer(&b[0]))
}

func LEU64(b []byte) uint64 {
	_ = b[7]
	return *(*uint64)(unsafe.Pointer(&b[0]))
}

func LEPutU16(b []byte, v uint16) {
	_ = b[1]
	*(*uint16)(unsafe.Pointer(&b[0])) = v
}

func LEPutU32(b []byte, v uint32) {
	_ = b[3]
	*(*uint32)(unsafe.Pointer(&b[0])) = v
}

func LEPutU64(b []byte, v uint64) {
	_ = b[7]
	*(*uint64)(unsafe.Pointer(&b[0])) = v
}
