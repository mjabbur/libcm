package compiler

import (
	"fmt"
	"strings"
)

// Disassemble returns a deterministic human-readable disassembly of all functions
// in unit, suitable for golden tests and debugging.
func Disassemble(unit *CompiledUnit) string {
	if unit == nil || unit.Main == nil {
		return "<nil>"
	}
	var b strings.Builder
	disassembleFunc(&b, unit.Main, "0")
	return b.String()
}

// DisassembleFunc returns a deterministic disassembly of fn and its child functions.
func DisassembleFunc(fn *FuncProto) string {
	if fn == nil {
		return "<nil>"
	}
	var b strings.Builder
	disassembleFunc(&b, fn, "0")
	return b.String()
}

func disassembleFunc(b *strings.Builder, fn *FuncProto, path string) {
	name := fn.Name
	if name == "" {
		name = "<anonymous>"
	}
	var flags []string
	if fn.IsAsync {
		flags = append(flags, "async")
	}
	if fn.IsGenerator {
		flags = append(flags, "generator")
	}
	if fn.IsArrow {
		flags = append(flags, "arrow")
	}
	flagStr := ""
	if len(flags) > 0 {
		flagStr = " [" + strings.Join(flags, ",") + "]"
	}
	fmt.Fprintf(b, "func %s %s (params=%d, locals=%d, upvalues=%d)%s\n",
		path, name, fn.ParamCount, fn.LocalCount, len(fn.Upvalues), flagStr)

	if len(fn.Consts) > 0 {
		b.WriteString("  consts:\n")
		for i, c := range fn.Consts {
			fmt.Fprintf(b, "    [%d] %s\n", i, c.String())
		}
	}
	if len(fn.Upvalues) > 0 {
		b.WriteString("  upvalues:\n")
		for i, uv := range fn.Upvalues {
			kind := "upvalue"
			if uv.IsLocal {
				kind = "local"
			}
			fmt.Fprintf(b, "    [%d] %s (%s %d)\n", i, uv.Name, kind, uv.Index)
		}
	}

	b.WriteString("  code:\n")
	code := fn.Code
	for pc := 0; pc < len(code); {
		op := Opcode(code[pc])
		info := op.Info()
		size := op.InstSize()
		fmt.Fprintf(b, "    %04x: %-18s", pc, info.Name)
		if pc+size > len(code) {
			b.WriteString(" <truncated>\n")
			break
		}
		switch info.Format {
		case FmtNone:
			// no operands
		case FmtU16:
			v := readU16(code, pc+1)
			switch op {
			case OpPushConst, OpGetGlobal, OpGetGlobalSoft, OpSetGlobal, OpDeclareGlobal,
				OpGetProp, OpSetProp, OpDeleteProp, OpGetPropOpt, OpDefineMethod:
				fmt.Fprintf(b, " %d (%s)", v, constPreview(fn, v))
			case OpNewClosure:
				childName := "<invalid>"
				if int(v) < len(fn.ChildFuncs) {
					childName = fn.ChildFuncs[v].Name
					if childName == "" {
						childName = "<anonymous>"
					}
				}
				fmt.Fprintf(b, " func#%d (%s)", v, childName)
			case OpGetUpvalue, OpSetUpvalue, OpInitUpvalue, OpSetConstUpvalue:
				if int(v) < len(fn.Upvalues) {
					fmt.Fprintf(b, " %d (%s)", v, fn.Upvalues[v].Name)
				} else {
					fmt.Fprintf(b, " %d", v)
				}
			default:
				fmt.Fprintf(b, " %d", v)
			}
		case FmtI32:
			v := readI32(code, pc+1)
			fmt.Fprintf(b, " %d", v)
		case FmtU16U16:
			a := readU16(code, pc+1)
			c := readU16(code, pc+3)
			switch op {
			case OpNewRegExp:
				fmt.Fprintf(b, " %s / %s", constPreview(fn, a), constPreview(fn, c))
			case OpCallMethod, OpTailCallMethod:
				fmt.Fprintf(b, " %d (%s) argc=%d", a, constPreview(fn, a), c)
			default:
				fmt.Fprintf(b, " %d %d", a, c)
			}
		case FmtRel32:
			rel := readI32(code, pc+1)
			target := pc + size + int(rel)
			fmt.Fprintf(b, " -> %04x (rel=%+d)", target, rel)
		case FmtU16U16Rel32:
			a := readU16(code, pc+1)
			c := readU16(code, pc+3)
			rel := readI32(code, pc+5)
			target := pc + size + int(rel)
			if op == OpLtLocalLocalJumpFalse {
				fmt.Fprintf(b, " local=%d local=%d -> %04x (rel=%+d)", a, c, target, rel)
			} else {
				fmt.Fprintf(b, " tries=%d pops=%d -> %04x (rel=%+d)", a, c, target, rel)
			}
		case FmtU16I32:
			slot := readU16(code, pc+1)
			imm := readI32(code, pc+3)
			fmt.Fprintf(b, " local=%d imm=%d", slot, imm)
		case FmtU16Rel32:
			slot := readU16(code, pc+1)
			rel := readI32(code, pc+3)
			target := pc + size + int(rel)
			fmt.Fprintf(b, " local=%d -> %04x (rel=%+d)", slot, target, rel)
		case FmtU16I32Rel32:
			slot := readU16(code, pc+1)
			imm := readI32(code, pc+3)
			rel := readI32(code, pc+7)
			target := pc + size + int(rel)
			fmt.Fprintf(b, " local=%d imm=%d -> %04x (rel=%+d)", slot, imm, target, rel)
		case FmtRel32x2:
			catchRel := readI32(code, pc+1)
			finRel := readI32(code, pc+5)
			catchStr := "none"
			if catchRel != 0 {
				catchStr = fmt.Sprintf("%04x", pc+size+int(catchRel))
			}
			finStr := "none"
			if finRel != 0 {
				finStr = fmt.Sprintf("%04x", pc+size+int(finRel))
			}
			fmt.Fprintf(b, " catch=%s finally=%s", catchStr, finStr)
		}
		b.WriteByte('\n')
		pc += size
	}

	for i, child := range fn.ChildFuncs {
		b.WriteByte('\n')
		disassembleFunc(b, child, fmt.Sprintf("%s.%d", path, i))
	}
}

func constPreview(fn *FuncProto, idx uint16) string {
	if int(idx) >= len(fn.Consts) {
		return "<oob>"
	}
	return fn.Consts[idx].String()
}
