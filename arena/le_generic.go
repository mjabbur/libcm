//go:build !(amd64 || arm64 || 386 || riscv64 || ppc64le || mips64le || loong64 || wasm)

package arena

import "encoding/binary"

func LEU16(b []byte) uint16       { return binary.LittleEndian.Uint16(b) }
func LEU32(b []byte) uint32       { return binary.LittleEndian.Uint32(b) }
func LEU64(b []byte) uint64       { return binary.LittleEndian.Uint64(b) }
func LEPutU16(b []byte, v uint16) { binary.LittleEndian.PutUint16(b, v) }
func LEPutU32(b []byte, v uint32) { binary.LittleEndian.PutUint32(b, v) }
func LEPutU64(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }
