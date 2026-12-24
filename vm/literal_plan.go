package vm

import (
	"math"
	"strconv"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// A literalPlan fuses a straight-line run of constant-key data definitions.
// The template sequence binds the plan to a site and GC epoch. Constants are
// weak arena values, also guarded by the frame's constant pool identity.
type literalPlan struct {
	seq       uint64
	constsOff uint32
	endPC     uint32
	steps     uint32
	fuel      uint32
	fields    [8]literalField
}

// A constant or an uncaptured local, optionally with immediate operations
// and a string prefix. No coercions, calls or allocating operations are allowed.
type literalField struct {
	header   uint64
	constant value.Value
	imm      [2]int32
	entry    uint16
	slot     uint16
	ops      [2]compiler.Opcode
	local    bool
	prefix   bool
}

// A zero endPC is a cached rejection. Only publish a skip target after
// checking the entire sequence, including all keys and descriptor flags.
func (vm *VM) prepareLiteralPlan(p *literalPlan, t *literalTemplate, f *callFrame) {
	*p = literalPlan{seq: t.seq, constsOff: f.constsOff}
	if f.proto.HasCapturedLocal {
		return
	}
	code := f.proto.Code
	pc := int(t.pc) + 1
	for i, key := range t.keys[:t.count] {
		if pc+3 > len(code) || compiler.Opcode(code[pc]) != compiler.OpPushConst ||
			vm.arena.ValueArrayGet(f.constsOff, uint32(readU16(code, pc+1))) != value.StringRef(key) {
			return
		}
		pc += 3
		field := &p.fields[i]
		size := p.decodeValue(vm.arena, field, code[pc:])
		if size == 0 {
			return
		}
		pc += size
		if pc+3 > len(code) || compiler.Opcode(code[pc]) != compiler.OpDefineProp || readU16(code, pc+1) != 7 {
			return
		}
		pc += 3
		field.header = uint64(key) | uint64(arena.PropFlagDefault|uint32(i+1)<<8)<<32
		field.entry = uint16(arena.PtEntriesOff + uint32(t.slots[i])*arena.PtEntrySize)
		p.steps += 2 // PushConst key + DefineProp
		p.fuel += uint32(t.costs[i])
	}
	p.fuel += p.steps // per-opcode charge, in addition to the extra charges above
	p.endPC = uint32(pc)
}

// decodeValue accepts a constant or a local with up to two integer operations.
// A string prefix is allowed only with a terminal Add (cache hit at run time).
// Return the number of bytes consumed, or zero to leave this site unfused.
func (p *literalPlan) decodeValue(a *arena.Arena, field *literalField, code []byte) int {
	if len(code) == 0 {
		return 0
	}
	pc := 0
	if compiler.Opcode(code[0]) == compiler.OpPushConst {
		if len(code) < 4 {
			return 0
		}
		field.constant = a.ValueArrayGet(p.constsOff, uint32(readU16(code, 1)))
		pc += 3
		p.steps++
		if compiler.Opcode(code[pc]) == compiler.OpDefineProp {
			return pc
		}
		if !field.constant.IsString() {
			return 0
		}
		field.prefix = true
	}
	op := compiler.Opcode(code[pc])
	if pc+op.InstSize() > len(code) {
		return 0
	}
	p.steps++
	n := 0
	switch op {
	case compiler.OpPushInt32:
		if field.prefix {
			return 0
		}
		field.constant = value.Int32(readI32(code, pc+1))
	case compiler.OpGetLocal, compiler.OpBitAndLocalInt32, compiler.OpMulLocalInt32, compiler.OpAddLocalInt32:
		field.local = true
		field.slot = readU16(code, pc+1)
		if op != compiler.OpGetLocal {
			field.ops[0], field.imm[0] = op, readI32(code, pc+3)
			p.fuel += 2 // local/immediate superinstruction
			n++
		}
	default:
		return 0
	}
	pc += op.InstSize()
	for ; n < len(field.ops) && pc+6 <= len(code) && compiler.Opcode(code[pc]) == compiler.OpPushInt32; n++ {
		op = compiler.Opcode(code[pc+5])
		switch op {
		case compiler.OpMod, compiler.OpAdd, compiler.OpStrictEq, compiler.OpStrictNeq:
			field.ops[n], field.imm[n] = op, readI32(code, pc+1)
		default:
			return 0
		}
		pc += 6
		p.steps += 2
	}
	if field.prefix {
		if pc >= len(code) || compiler.Opcode(code[pc]) != compiler.OpAdd {
			return 0
		}
		pc++
		p.steps++
	}
	return pc
}

// Only the caller can observe this new table. It clears the entries on any
// guard failure, then resumes normal execution immediately after NewObject.
func prefixInt32Digits(buf []byte, n int32) []byte {
	switch {
	case uint32(n) < 10:
		return append(buf, byte('0'+n))
	case uint32(n) < 100:
		return append(buf, byte('0'+n/10), byte('0'+n%10))
	case uint32(n) < 1000:
		return append(buf, byte('0'+n/100), byte('0'+(n/10)%10), byte('0'+n%10))
	case uint32(n) < 10000:
		return append(buf, byte('0'+n/1000), byte('0'+(n/100)%10), byte('0'+(n/10)%10), byte('0'+n%10))
	default:
		return strconv.AppendInt(buf, int64(n), 10)
	}
}

func (vm *VM) fillLiteral(p *literalPlan, t *literalTemplate, f *callFrame, pt []byte, fuel uint64) (uint64, bool) {
	cost := uint64(p.fuel)
	fields := p.fields[:t.count]
	var vals [8]value.Value
	var prefixN [8]int32
	var prefixMiss [8]bool
	var prefixCosts [8]uint64
	var prefixExtra uint32
	for i := range fields {
		field := &fields[i]
		v := field.constant
		if field.local {
			v = f.locals[field.slot]
			if v.IsTDZ() {
				return 0, false
			}
		}
		for j, op := range field.ops {
			if op == 0 {
				break
			}
			if !v.IsInt32() {
				return 0, false
			}
			a, b := v.AsInt32(), field.imm[j]
			switch op {
			case compiler.OpBitAndLocalInt32:
				v = value.Int32(a & b)
			case compiler.OpMulLocalInt32:
				r := int64(a) * int64(b)
				if r < math.MinInt32 || r > math.MaxInt32 || (r == 0 && (a|b) < 0) {
					return 0, false
				}
				v = value.Int32(int32(r))
			case compiler.OpAdd, compiler.OpAddLocalInt32:
				r := int64(a) + int64(b)
				if r < math.MinInt32 || r > math.MaxInt32 {
					return 0, false
				}
				v = value.Int32(int32(r))
			case compiler.OpMod:
				if a < 0 || b <= 0 {
					return 0, false
				}
				v = value.Int32(int32(uint32(a) % uint32(b)))
			case compiler.OpStrictEq:
				v = value.Bool(a == b)
			case compiler.OpStrictNeq:
				v = value.Bool(a != b)
			}
		}
		if field.prefix {
			hot := vm.hot
			if !v.IsInt32() || vm.promiseOOM {
				return 0, false
			}
			strOff := uint32(field.constant)
			n := v.AsInt32()
			if uint32(n) <= 255 && hot != nil && hot.strIntEpoch == vm.gcEpoch {
				e := &hot.strIntCache[((strOff>>3)+uint32(n))&255]
				if e.strOff == strOff && uint32(e.n) == uint32(n) {
					cost += uint64(e.cost)
					vals[i] = value.StringRef(e.resOff)
					continue
				}
			}
			if vm.arena.GCZeal() != 0 {
				return 0, false
			}
			var numBuf [12]byte
			digits := prefixInt32Digits(numBuf[:0], n)
			totalLen := uint64(vm.arena.StringLen(strOff)) + uint64(len(digits))
			if totalLen > uint64(math.MaxUint32-arena.StrDataOff-7) {
				return 0, false
			}
			ccost := 1 + totalLen/32
			cellSize := arena.Align8(arena.StrDataOff + uint32(totalLen))
			if prefixExtra > math.MaxUint32-cellSize {
				return 0, false
			}
			cost += ccost
			prefixExtra += cellSize
			prefixN[i] = n
			prefixCosts[i] = ccost
			prefixMiss[i] = true
			continue
		}
		vals[i] = v
	}
	if cost > fuel || vm.interrupted.Load() {
		return 0, false
	}
	if prefixExtra > 0 && !vm.arena.HasBumpHeadroom(prefixExtra) {
		return 0, false
	}
	for i := range fields {
		if !prefixMiss[i] {
			continue
		}
		field := &fields[i]
		strOff := uint32(field.constant)
		var numBuf [12]byte
		digits := prefixInt32Digits(numBuf[:0], prefixN[i])
		off, ok := vm.arena.TryAllocStringConcatASCII(strOff, digits)
		if !ok {
			return 0, false
		}
		vals[i] = value.StringRef(off)
		if hot := vm.hot; hot != nil && uint32(prefixN[i]) <= 255 && prefixCosts[i] <= 255 {
			if hot.strIntEpoch != vm.gcEpoch {
				clear(hot.strIntCache[:])
				hot.strIntEpoch = vm.gcEpoch
			}
			hot.strIntCache[((strOff>>3)+uint32(prefixN[i]))&255] = strIntCacheEntry{
				strOff: strOff,
				resOff: off,
				n:      uint8(prefixN[i]),
				cost:   uint8(prefixCosts[i]),
			}
		}
	}
	for i := range fields {
		field := &fields[i]
		start := uint32(field.entry)
		e := pt[start : start+arena.PtEntrySize]
		lePutU64(e[:8], field.header)
		lePutU64(e[8:], uint64(vals[i]))
	}
	lePutU32(pt[arena.PtCountOff:], uint32(t.count))
	lePutU32(pt[arena.PtNextOrderOff:], uint32(t.count))
	return cost, true
}
