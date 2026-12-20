package vm

import (
	"fmt"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
)

type snapshotStackState struct{ depth, handler int32 }

type snapshotJump struct{ finallyPC, targetPC, remaining, pops int32 }

type snapshotStackInfo struct {
	code        []byte
	states      []snapshotStackState
	suspensions map[int]snapshotStackState
	finallyEnds map[int]int
	jumps       map[snapshotJump]struct{}
}

// snapshotStackDepths walks the function's bytecode once, recording the stack
// height at each reachable suspension. At a suspension the VM has popped the
// awaited/yielded operand but has not yet pushed the resume value.
func snapshotStackDepths(code []byte) (*snapshotStackInfo, error) {
	// Zero depth denotes an operand byte (not an instruction boundary), -1
	// denotes an unvisited instruction. Visited depths are stored plus one.
	states := make([]snapshotStackState, len(code))
	info := &snapshotStackInfo{code: code, states: states, suspensions: make(map[int]snapshotStackState)}
	for pc := 0; pc < len(code); {
		op := compiler.Opcode(code[pc])
		size := op.InstSize()
		if size <= 0 || size > len(code)-pc {
			return nil, corruptOpErr(pc, op, len(code))
		}
		states[pc].depth = -1
		if op == compiler.OpEndFinally {
			if info.finallyEnds == nil {
				info.finallyEnds = make(map[int]int)
			}
			info.finallyEnds[pc+size+int(readI32(code, pc+1))] = pc
		}
		pc += size
	}
	var work []int
	var invalid bool
	visit := func(pc int, depth, handler int32) {
		if pc < 0 || pc >= len(states) || states[pc].depth == 0 || depth < 0 {
			invalid = true
			return
		}
		s := snapshotStackState{depth + 1, handler}
		if states[pc].depth == -1 {
			states[pc] = s
			work = append(work, pc)
		} else if states[pc] != s {
			invalid = true
		}
	}
	visit(0, 0, 0)
	for len(work) != 0 && !invalid {
		pc := work[len(work)-1]
		work = work[:len(work)-1]
		depth, handler := states[pc].depth-1, states[pc].handler
		op := compiler.Opcode(code[pc])
		next := pc + op.InstSize()
		pop, push := snapshotStackEffect(op, code[pc+1:next])
		if pop < 0 || depth < pop {
			return nil, fmt.Errorf("%w: invalid stack effect at PC %d (%s): have %d, need %d", libcm.ErrSnapshotCorrupt, pc, op, depth, pop)
		}
		out := depth - pop + push
		switch op {
		case compiler.OpAwait, compiler.OpYield, compiler.OpYieldStar:
			info.suspensions[next] = snapshotStackState{depth - 1, handler}
		case compiler.OpPushTry:
			// Seed exception/finally entry at the saved prefix height. Catch
			// retains the handler (with catching disabled) and adds the error.
			inner := int32(pc + 1)
			if rel := readI32(code, pc+1); rel != 0 {
				visit(next+int(rel), depth+1, -inner)
			}
			if rel := readI32(code, pc+5); rel != 0 {
				visit(next+int(rel), depth, handler)
			}
			handler = inner
		case compiler.OpPopTry:
			if handler != 0 {
				handler = states[snapshotHandlerPC(handler)].handler
			}
		case compiler.OpUnwindJump:
			// Each popped handler restores its saved prefix. Finally blocks
			// have their entry height already; model completion at the target.
			target := next + int(readI32(code, next-4))
			pops := int32(readU16(code, pc+3))
			for n := readU16(code, pc+1); n > 0 && handler != 0; n-- {
				hpc := snapshotHandlerPC(handler)
				h := states[hpc]
				if rel := readI32(code, hpc+5); rel != 0 {
					if info.jumps == nil {
						info.jumps = make(map[snapshotJump]struct{})
					}
					info.jumps[snapshotJump{int32(hpc+compiler.OpPushTry.InstSize()) + rel, int32(target), int32(n - 1), pops}] = struct{}{}
				}
				out, handler = h.depth-1, h.handler
			}
			visit(target, out-pops, handler)
			continue
		case compiler.OpJump, compiler.OpIncLocalInt32Jump:
			visit(next+int(readI32(code, next-4)), out, handler)
			continue
		case compiler.OpJumpIfFalse, compiler.OpJumpIfTrue, compiler.OpJumpIfNullish, compiler.OpJumpIfNotNullish,
			compiler.OpLtLocalInt32JumpFalse, compiler.OpLtLocalLocalJumpFalse:
			visit(next+int(readI32(code, next-4)), out, handler)
		case compiler.OpDisposeNext:
			// This compiler-emitted pair has two stack effects: on false
			// consume all three disposal slots; otherwise add the awaitable.
			if next+5 > len(code) || compiler.Opcode(code[next]) != compiler.OpJumpIfFalse {
				return nil, fmt.Errorf("%w: missing disposal branch at PC %d", libcm.ErrSnapshotCorrupt, next)
			}
			visit(next+5+int(readI32(code, next+1)), depth-3, handler)
			visit(next+5, depth+1, handler)
			continue
		case compiler.OpReturn, compiler.OpReturnUndef, compiler.OpThrow, compiler.OpThrowRefErr,
			compiler.OpSetConstLocal, compiler.OpSetConstUpvalue:
			continue
		}
		visit(next, out, handler)
	}
	if invalid {
		return nil, fmt.Errorf("%w: inconsistent bytecode stack at a control-flow edge", libcm.ErrSnapshotCorrupt)
	}
	return info, nil
}

func snapshotHandlerPC(id int32) int {
	if id < 0 {
		id = -id
	}
	return int(id - 1)
}

func (info *snapshotStackInfo) validate(f *SuspendedFrameSnapshot) error {
	st, ok := info.suspensions[int(f.PC)]
	if !ok || len(f.OperandStack) != int(st.depth) {
		return fmt.Errorf("%w: invalid operand stack depth %d at PC %d (expected %d, reachable=%t)", libcm.ErrSnapshotCorrupt, len(f.OperandStack), f.PC, st.depth, ok)
	}
	handler := st.handler
	for i := len(f.TryStack) - 1; i >= 0; i-- {
		if handler == 0 {
			return fmt.Errorf("%w: unexpected try handler", libcm.ErrSnapshotCorrupt)
		}
		pc := snapshotHandlerPC(handler)
		next := int32(pc + compiler.OpPushTry.InstSize())
		catchPC, finallyPC := int32(-1), int32(-1)
		if rel := readI32(info.code, pc+1); rel != 0 && handler > 0 {
			catchPC = next + rel
		}
		if rel := readI32(info.code, pc+5); rel != 0 {
			finallyPC = next + rel
		}
		h := f.TryStack[i]
		if h.FrameIdx != 0 || h.SP != info.states[pc].depth-1 || h.SP > st.depth || h.CatchPC != catchPC || h.FinallyPC != finallyPC {
			return fmt.Errorf("%w: try handler %d disagrees with bytecode at PC %d", libcm.ErrSnapshotCorrupt, i, pc)
		}
		handler = info.states[pc].handler
	}
	if handler != 0 {
		return fmt.Errorf("%w: missing try handlers", libcm.ErrSnapshotCorrupt)
	}
	end := len(info.code)
	last := -1
	for _, p := range f.Pending {
		start := int(p.FinallyPC)
		fin, ok := info.finallyEnds[start]
		if !ok || start <= last || start > int(f.PC) || fin < int(f.PC) || fin > end {
			return fmt.Errorf("%w: pending completion outside its finally block", libcm.ErrSnapshotCorrupt)
		}
		last, end = start, fin
		if compKind(p.Kind) == compJump {
			if _, ok := info.jumps[snapshotJump{p.FinallyPC, p.TargetPC, p.RemainingTries, p.StackPops}]; !ok {
				return fmt.Errorf("%w: pending jump does not match a bytecode unwind edge", libcm.ErrSnapshotCorrupt)
			}
		} else if p.TargetPC != 0 || p.RemainingTries != 0 || p.StackPops != 0 {
			return fmt.Errorf("%w: non-jump completion has jump metadata", libcm.ErrSnapshotCorrupt)
		}
	}
	return nil
}

// Stack inputs and outputs on the successful path, excluding special control
// flow modeled by snapshotStackDepths. Counts include operands that are peeked.
func snapshotStackEffect(op compiler.Opcode, operands []byte) (pop, push int32) {
	switch op {
	case compiler.OpPushUndef, compiler.OpPushNull, compiler.OpPushTrue, compiler.OpPushFalse,
		compiler.OpPushInt32, compiler.OpPushConst, compiler.OpPushHole, compiler.OpNewObject,
		compiler.OpNewRegExp, compiler.OpNewClosure, compiler.OpGetLocal, compiler.OpGetUpvalue,
		compiler.OpGetGlobal, compiler.OpGetGlobalSoft, compiler.OpNewPrivateSym, compiler.OpImportMeta,
		compiler.OpNewTarget, compiler.OpCheckGlobalExists, compiler.OpAddLocalInt32,
		compiler.OpSubLocalInt32, compiler.OpMulLocalInt32, compiler.OpBitAndLocalInt32,
		compiler.OpUShrLocalInt32, compiler.OpShrLocalInt32:
		return 0, 1
	case compiler.OpPop, compiler.OpInitLocal, compiler.OpInitUpvalue, compiler.OpDeclareGlobal,
		compiler.OpJumpIfFalse, compiler.OpJumpIfTrue, compiler.OpJumpIfNullish, compiler.OpJumpIfNotNullish,
		compiler.OpThrow, compiler.OpReturn, compiler.OpIterClose, compiler.OpIterCloseAbrupt,
		compiler.OpSetLocalPop, compiler.OpDisposeResources:
		return 1, 0
	case compiler.OpSetLocal, compiler.OpSetUpvalue, compiler.OpSetGlobal,
		compiler.OpGetProp, compiler.OpDeleteProp, compiler.OpGetPropOpt,
		compiler.OpNeg, compiler.OpPos, compiler.OpNot, compiler.OpBitNot, compiler.OpTypeof, compiler.OpVoid,
		compiler.OpGetIter, compiler.OpForInInit, compiler.OpAwait, compiler.OpYield, compiler.OpYieldStar,
		compiler.OpSuperCallSpread, compiler.OpGetAsyncIter, compiler.OpAsyncIterNext,
		compiler.OpToString, compiler.OpSetFuncName, compiler.OpRequireObj, compiler.OpToPropertyKey,
		compiler.OpToNumeric, compiler.OpUnitInc, compiler.OpUnitDec, compiler.OpDecoratorMetadata:
		return 1, 1
	case compiler.OpSetProp, compiler.OpGetElem, compiler.OpDeleteElem, compiler.OpGetElemOpt,
		compiler.OpArrayPush, compiler.OpArraySpread, compiler.OpObjectSpread, compiler.OpDefineMethod,
		compiler.OpAdd, compiler.OpSub, compiler.OpMul, compiler.OpDiv, compiler.OpMod, compiler.OpExp,
		compiler.OpBitAnd, compiler.OpBitOr, compiler.OpBitXor, compiler.OpShl, compiler.OpShr, compiler.OpUShr,
		compiler.OpEq, compiler.OpNeq, compiler.OpStrictEq, compiler.OpStrictNeq, compiler.OpLt,
		compiler.OpLte, compiler.OpGt, compiler.OpGte, compiler.OpInstanceof, compiler.OpIn,
		compiler.OpSuperGetProp, compiler.OpGetPrivate, compiler.OpHasPrivate, compiler.OpImportDynamic,
		compiler.OpObjectRest, compiler.OpNewSpread, compiler.OpSetProto, compiler.OpImportDefer,
		compiler.OpImportSource, compiler.OpSetGlobalChecked:
		return 2, 1
	case compiler.OpSetElem, compiler.OpCallSpread, compiler.OpTailCallSpread,
		compiler.OpDefineProp, compiler.OpDefineAccessor, compiler.OpSuperGetElem, compiler.OpSuperSetProp,
		compiler.OpSetPrivate, compiler.OpTransformDecoratedValue:
		return 3, 1
	case compiler.OpSuperSetElem:
		return 4, 1
	case compiler.OpDup, compiler.OpIterNext, compiler.OpForInNext, compiler.OpIterResult:
		return 1, 2
	case compiler.OpDup2:
		return 2, 4
	case compiler.OpSwap, compiler.OpGetElemMethod, compiler.OpSetFuncNameKey, compiler.OpAddDisposableResource:
		return 2, 2
	case compiler.OpGetElemKeep:
		return 2, 3
	case compiler.OpRot3:
		return 3, 3
	case compiler.OpRot4:
		return 4, 4
	case compiler.OpNewArray, compiler.OpSuperCall:
		return int32(readU16(operands, 0)), 1
	case compiler.OpCall, compiler.OpNew, compiler.OpTailCall:
		return int32(readU16(operands, 0)) + 1, 1
	case compiler.OpCallWithThis, compiler.OpTailCallWithThis:
		return int32(readU16(operands, 0)) + 2, 1
	case compiler.OpCallMethod, compiler.OpTailCallMethod:
		return int32(readU16(operands, 2)) + 1, 1
	case compiler.OpBuildTemplate:
		return int32(readU16(operands, 2)) * 2, 1
	case compiler.OpSetupClass:
		return 1 + int32(readU16(operands, 0)&1), 2
	case compiler.OpDefinePrivateField:
		return 3, 0
	case compiler.OpBeginDisposeAsync:
		return 1, 3
	case compiler.OpDisposeNext:
		return 3, 0 // branch-specific outputs handled by the caller
	case compiler.OpDisposeRejected:
		return 5, 3
	case compiler.OpPublishDecoratorMetadata, compiler.OpDecoratorAddInitializer, compiler.OpRunDecoratorInitializers:
		return 2, 0
	case compiler.OpApplyDecorators:
		return 5, 1
	case compiler.OpCheckTDZ, compiler.OpReboxLocal, compiler.OpResetLocal, compiler.OpJump,
		compiler.OpPushTry, compiler.OpPopTry, compiler.OpEndFinally, compiler.OpEndFinallyOverride,
		compiler.OpUnwindJump, compiler.OpPopPending, compiler.OpReturnUndef, compiler.OpGenStart,
		compiler.OpThrowRefErr, compiler.OpCopyParamVars, compiler.OpSetConstLocal, compiler.OpSetConstUpvalue,
		compiler.OpIncLocalInt32, compiler.OpLtLocalInt32JumpFalse, compiler.OpLtLocalLocalJumpFalse,
		compiler.OpIncLocalInt32Jump, compiler.OpNop:
		return 0, 0
	default:
		return -1, 0
	}
}
