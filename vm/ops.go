package vm

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

func leU16(b []byte) uint16       { return arena.LEU16(b) }
func leU32(b []byte) uint32       { return arena.LEU32(b) }
func leU64(b []byte) uint64       { return arena.LEU64(b) }
func lePutU32(b []byte, v uint32) { arena.LEPutU32(b, v) }
func lePutU64(b []byte, v uint64) { arena.LEPutU64(b, v) }

func (vm *VM) tryGetOwnPropIC(protoKey, opPC, constsOff, off uint32) (value.Value, bool) {
	ic := &vm.hot.propIC[((protoKey*2654435761)^opPC)&255]
	siteKey := (uint64(protoKey) << 32) | uint64(opPC)
	envKey := (uint64(vm.gcEpoch) << 32) | uint64(constsOff)
	if ((ic.siteKey ^ siteKey) | (ic.envKey ^ envKey)) != 0 {
		return 0, false
	}
	buf := vm.arena.Bytes()
	if off == 0 || uint64(off)+uint64(arena.ObjCellSize) > uint64(len(buf)) || arena.CellKind(buf[off]) != arena.KindObject {
		return 0, false
	}
	tableOff := leU32(buf[off+arena.ObjPropTableOff:])
	entryOff := uint64(tableOff) + uint64(arena.PtEntriesOff) + uint64(ic.slot)*uint64(arena.PtEntrySize)
	if tableOff == 0 || entryOff+uint64(arena.PtEntrySize) > uint64(len(buf)) ||
		arena.CellKind(buf[tableOff]) != arena.KindPropTable ||
		ic.slot >= leU32(buf[uint64(tableOff)+uint64(arena.PtCapOff):]) {
		return 0, false
	}
	e := buf[entryOff : entryOff+uint64(arena.PtEntrySize)]
	const getMask = 0xFFFF_FFFF | (uint64(arena.PropFlagLive|arena.PropFlagAccessor) << 32)
	if (leU64(e[:8]) & getMask) != (uint64(ic.atom) | (uint64(arena.PropFlagLive) << 32)) {
		return 0, false
	}
	return value.Value(leU64(e[8:16])), true
}

func readU16(code []byte, off int) uint16 {
	_ = code[off+1]
	return uint16(code[off]) | uint16(code[off+1])<<8
}

func readI32(code []byte, off int) int32 {
	_ = code[off+3]
	return int32(uint32(code[off]) | uint32(code[off+1])<<8 | uint32(code[off+2])<<16 | uint32(code[off+3])<<24)
}

func (vm *VM) rollbackInitFrame(po, pv, baseLP int) {
	vm.pinOffs = vm.pinOffs[:po]
	vm.pinVals = vm.pinVals[:pv]
	vm.localsBuf = vm.localsBuf[:baseLP]
}

func (vm *VM) growLocalsBuf(need int) {
	newCap := cap(vm.localsBuf) * 2
	if newCap < 256 {
		newCap = 256
	}
	if newCap < need {
		newCap = need
	}
	vm.resizeLocalsBuf(need, min(newCap, vm.localsLimit()-vm.suspendedLocalSlots))
}

//go:noinline
func (vm *VM) resizeLocalsBuf(need, newCap int) {
	grown := make([]value.Value, need, newCap)
	copy(grown, vm.localsBuf)
	vm.localsBuf = grown
	for i := range vm.frames {
		if vm.frames[i].baseLP >= 0 {
			b := vm.frames[i].baseLP
			vm.frames[i].locals = vm.localsBuf[b : b+len(vm.frames[i].locals)]
		}
	}
}

// initFrame constructs a new callFrame for proto, initializing parameter slots,
// rest parameter arrays, TDZ/undefined locals, and BoxCells for captured locals.
func (vm *VM) initFrame(
	proto *compiler.FuncProto,
	protoBaseID uint32,
	closureOff uint32,
	constsOff uint32,
	thisVal value.Value,
	args []value.Value,
	isNew bool,
	newObj value.Value,
) (callFrame, error) {
	if len(vm.frames) >= int(vm.cfg.MaxCallDepth) {
		return callFrame{}, vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}

	return vm.initFrameLocals(proto, protoBaseID, closureOff, constsOff, thisVal, args, isNew, newObj)
}

// initFrameLocals initializes a new activation after its frame slot is reserved
// or made available by a tail call.
func (vm *VM) initFrameLocals(
	proto *compiler.FuncProto, protoBaseID, closureOff, constsOff uint32,
	thisVal value.Value, args []value.Value, isNew bool, newObj value.Value,
) (callFrame, error) {
	localCount := int(proto.LocalCount)
	baseLP := len(vm.localsBuf)
	var locals []value.Value
	if err := vm.chargeFrameLocals(baseLP+localCount, localCount); err != nil {
		return callFrame{}, err
	}
	if localCount > 0 {
		need := baseLP + localCount
		if cap(vm.localsBuf) >= need {
			vm.localsBuf = vm.localsBuf[:need]
		} else {
			vm.growLocalsBuf(need)
		}
		locals = vm.localsBuf[baseLP:need]
		// Initialize locals according to declaration kind:
		// parameters, var, and hoisted function declarations start as undefined;
		// lexical let/const declarations start in TDZ.
		tdz := proto.LocalTDZ
		for i := 0; i < localCount; i++ {
			if i < len(tdz) && tdz[i] {
				locals[i] = value.TDZ()
			} else {
				locals[i] = value.Undefined()
			}
		}
	}

	// Copy positional arguments into parameter slots.
	for i := 0; i < int(proto.ParamCount) && i < len(args); i++ {
		locals[i] = args[i]
	}

	hasRest := proto.HasRestParam && int(proto.ParamCount) < localCount
	hasArgsObj := proto.ArgumentsSlot >= 0 && int(proto.ArgumentsSlot) < localCount
	hasCaptured := proto.HasCapturedLocal

	if hasRest || hasArgsObj || hasCaptured {
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, closureOff, constsOff)
		vm.pinVals = append(vm.pinVals, thisVal, newObj)
		argsPinBase := len(vm.pinVals)
		if hasRest || hasArgsObj {
			vm.pinVals = append(vm.pinVals, args...)
		}

		// Populate rest parameter array if present.
		if hasRest {
			restCount := 0
			if len(args) > int(proto.ParamCount) {
				restCount = len(args) - int(proto.ParamCount)
			}
			arrOff, err := vm.allocArray(uint32(restCount))
			if err != nil {
				vm.rollbackInitFrame(po, pv, baseLP)
				return callFrame{}, err
			}
			arrPin := len(vm.pinOffs)
			vm.pinOffs = append(vm.pinOffs, arrOff)
			for i := int(proto.ParamCount); i < len(args); i++ {
				if _, err := vm.arrayPush(vm.pinOffs[arrPin], vm.pinVals[argsPinBase+i]); err != nil {
					vm.rollbackInitFrame(po, pv, baseLP)
					return callFrame{}, err
				}
			}
			vm.localsBuf[baseLP+int(proto.ParamCount)] = value.ObjectRef(vm.pinOffs[arrPin])
			vm.pinOffs = vm.pinOffs[:arrPin]
		}

		// Materialize strict-mode `arguments` object only when referenced by this function (or a nested arrow).
		if hasArgsObj {
			argsObj, err := vm.allocArgumentsObjectPinned(argsPinBase, len(args))
			if err != nil {
				vm.rollbackInitFrame(po, pv, baseLP)
				return callFrame{}, err
			}
			vm.localsBuf[baseLP+int(proto.ArgumentsSlot)] = argsObj
		}

		// Wrap captured locals in KindBoxCell so child closures share mutable references.
		if hasCaptured {
			for slot, captured := range proto.CapturedLocals {
				if !captured || slot >= localCount {
					continue
				}
				boxOff, err := vm.allocBoxCell(vm.localsBuf[baseLP+slot])
				if err != nil {
					vm.rollbackInitFrame(po, pv, baseLP)
					return callFrame{}, err
				}
				vm.localsBuf[baseLP+slot] = value.InternalRef(boxOff)
			}
		}

		closureOff = vm.pinOffs[po]
		constsOff = vm.pinOffs[po+1]
		thisVal = vm.pinVals[pv]
		newObj = vm.pinVals[pv+1]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if localCount > 0 {
			locals = vm.localsBuf[baseLP : baseLP+localCount]
		}
	}

	uvOff := arena.NullOffset
	if closureOff != arena.NullOffset {
		_, uvOff, _ = vm.arena.ClosureHandles(closureOff)
	}
	// Arrow functions inherit lexical `this` and `new.target` from the trailing slots of their upvalue array.
	newTarget := value.Undefined()
	if proto.IsArrow && uvOff != arena.NullOffset {
		uvLen := vm.arena.ValueArrayLen(uvOff)
		uvBase := uint32(len(proto.Upvalues))
		if uvLen >= uvBase+3 {
			thisBoxVal := vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
			if thisBoxVal.IsInternal() {
				newObj = thisBoxVal
				thisVal = vm.arena.BoxGet(thisBoxVal.RefOffset())
			} else {
				thisVal = thisBoxVal
			}
		} else if uvLen >= uvBase+2 {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen > uvBase {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvLen-1)
		}
	}

	return callFrame{
		proto:       proto,
		protoBaseID: protoBaseID,
		closureOff:  closureOff,
		uvOff:       uvOff,
		constsOff:   constsOff,
		pc:          0,
		baseSP:      len(vm.stack),
		baseLP:      baseLP,
		thisVal:     thisVal,
		locals:      locals,
		isNew:       isNew,
		newObj:      newObj,
		newTarget:   newTarget,
		suspendID:   -1,
	}, nil
}

// allocArgumentsObjectPinned materializes a strict-mode unmapped `arguments` object
// from args already pinned at vm.pinVals[argsPinBase : argsPinBase+argsLen].
func (vm *VM) allocArgumentsObjectPinned(argsPinBase, argsLen int) (value.Value, error) {
	objOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff)
	defer vm.popPinOffs(po)
	for i := 0; i < argsLen; i++ {
		kAtom, err := vm.internString(strconv.Itoa(i))
		if err != nil {
			return value.Undefined(), err
		}
		if err := vm.objectDefineProp(vm.pinOffs[po], kAtom, vm.pinVals[argsPinBase+i], arena.PropFlagWritable|arena.PropFlagEnumerable|arena.PropFlagConfigurable); err != nil {
			return value.Undefined(), err
		}
	}
	if err := vm.objectDefineProp(vm.pinOffs[po], vm.atoms.length, value.Int32(int32(argsLen)), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
		return value.Undefined(), err
	}
	iterSym := vm.getWellKnown(wkSymIterator)
	iterFn := vm.getWellKnown(wkArgumentsIterFn)
	if iterSym != arena.NullOffset && iterFn != arena.NullOffset {
		if err := vm.objectDefineProp(vm.pinOffs[po], iterSym, value.ObjectRef(iterFn), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
			return value.Undefined(), err
		}
	}
	if throwFn := vm.getWellKnown(wkThrowTypeErrorFn); throwFn != arena.NullOffset {
		accOff, err := vm.allocAccessor(throwFn, throwFn)
		if err != nil {
			return value.Undefined(), err
		}
		accPin := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, accOff)
		calleeAtom, err := vm.internString("callee")
		if err != nil {
			vm.pinOffs = vm.pinOffs[:accPin]
			return value.Undefined(), err
		}
		err = vm.objectDefineProp(vm.pinOffs[po], calleeAtom, value.InternalRef(vm.pinOffs[accPin]), arena.PropFlagAccessor)
		vm.pinOffs = vm.pinOffs[:accPin]
		if err != nil {
			return value.Undefined(), err
		}
	}
	_ = vm.objectSetName(vm.pinOffs[po], slotArguments, value.Bool(true))
	return value.ObjectRef(vm.pinOffs[po]), nil
}

// runLoop executes bytecode iteratively until len(vm.frames) == stopDepth.
// JS->JS calls push frames onto vm.frames with ZERO Go stack recursion.
func (vm *VM) runLoop(stopDepth int) (value.Value, error) {
	if vm.promiseOOM {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	if vm.prof != nil && vm.prof.mode != ProfileOff {
		return vm.runLoopWithProf(stopDepth)
	}
	if vm.restoredFromSnapshot {
		return vm.runLoopGuarded(stopDepth)
	}
	vm.nestingDepth++
	val, err := vm.runLoopImpl(stopDepth)
	vm.nestingDepth--
	if vm.promiseOOM {
		err = libcm.ErrOutOfMemory
	}
	if err != nil {
		vm.abandonArrayBatch(stopDepth)
	}
	return val, err
}

func (vm *VM) runLoopGuarded(stopDepth int) (retVal value.Value, retErr error) {
	saved := vm.executionBoundary(stopDepth)
	vm.nestingDepth++
	defer func() {
		vm.nestingDepth--
		if r := recover(); r != nil {
			saved.restore(vm)
			retVal = value.Undefined()
			retErr = fmt.Errorf("%w: execution invariant violation: %v", libcm.ErrSnapshotCorrupt, r)
		}
	}()
	return vm.runLoopImpl(stopDepth)
}

func (vm *VM) runLoopImpl(stopDepth int) (value.Value, error) {
	if vm.interrupted.Load() {
		return value.Undefined(), vm.interruptErr()
	}
	fuelLimit := vm.fuelLimit
	var fuelRem uint64
	if vm.fuelUsed < fuelLimit {
		fuelRem = fuelLimit - vm.fuelUsed
	} else {
		fuelLimit = vm.fuelUsed
		fuelRem = 0
	}
	stepCount := vm.stepCount

frames:
	for len(vm.frames) > stopDepth {
		frameIdx := len(vm.frames) - 1
		f := &vm.frames[frameIdx]
		code := f.proto.Code
		locals := f.locals
		pc := f.pc
		protoKey := f.protoBaseID + f.proto.ProtoID

		if vm.restoredFromSnapshot {
			protoIdx := int(f.protoBaseID + f.proto.ProtoID)
			if uint(protoIdx) >= uint(len(vm.codeValidated)) || !vm.codeValidated[protoIdx] {
				if err := vm.validateFrameCode(protoIdx, code); err != nil {
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					f.pc = pc
					return value.Undefined(), err
				}
			}
		}

		for {
			if fuelRem == 0 {
				return vm.failOutOfFuel(fuelLimit, 1, stepCount, f, pc)
			}
			fuelRem--
			stepCount++
			if stepCount&0x3F == 0 {
				if vm.interrupted.Load() || vm.arena.GCPending() {
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					f.pc = pc
					if vm.interrupted.Load() {
						return value.Undefined(), vm.interruptErr()
					}
					if err := vm.collectGC(); err != nil {
						return value.Undefined(), err
					}
					fuelLimit = vm.fuelLimit
					if vm.fuelUsed < fuelLimit {
						fuelRem = fuelLimit - vm.fuelUsed
					} else {
						fuelLimit = vm.fuelUsed
						fuelRem = 0
					}
				}
			}

			if uint(pc) >= uint(len(code)) {
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if pc < 0 {
					return value.Undefined(), corruptPCErr(pc)
				}
				f.pc = pc
				done, val, err := vm.handleReturn(stopDepth, value.Undefined())
				if err != nil {
					caught, settled, settledVal, outErr := vm.resolveExecError(stopDepth, err)
					if settled {
						return settledVal, nil
					}
					if caught {
						fuelLimit = vm.fuelLimit
						if vm.fuelUsed < fuelLimit {
							fuelRem = fuelLimit - vm.fuelUsed
						} else {
							fuelLimit = vm.fuelUsed
							fuelRem = 0
						}
						stepCount = vm.stepCount
						continue frames
					}
					return value.Undefined(), outErr
				}
				if done {
					return val, nil
				}
				fuelLimit = vm.fuelLimit
				if vm.fuelUsed < fuelLimit {
					fuelRem = fuelLimit - vm.fuelUsed
				} else {
					fuelLimit = vm.fuelUsed
					fuelRem = 0
				}
				stepCount = vm.stepCount
				continue frames
			}

			op := compiler.Opcode(code[pc])
			pc++

			var execErr error

			switch op {
			// ---- Constants & Literals ----
			case compiler.OpPushUndef:
				vm.stack = append(vm.stack, value.Undefined())
				continue
			case compiler.OpPushNull:
				vm.stack = append(vm.stack, value.Null())
				continue
			case compiler.OpPushTrue:
				vm.stack = append(vm.stack, value.Bool(true))
				continue
			case compiler.OpPushFalse:
				vm.stack = append(vm.stack, value.Bool(false))
				continue
			case compiler.OpPushHole:
				vm.stack = append(vm.stack, value.Hole())
				continue
			case compiler.OpPushInt32:
				b := code[pc : pc+4]
				n := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4
				vm.stack = append(vm.stack, value.Int32(n))
				continue
			case compiler.OpPushConst:
				idx := uint32(code[pc]) | uint32(code[pc+1])<<8
				pc += 2
				buf := vm.arena.Bytes()
				cOff := f.constsOff
				elemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(idx)*8
				var cv value.Value
				if cOff != 0 && elemOff+8 <= uint64(len(buf)) && idx < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
					cv = value.Value(leU64(buf[elemOff:]))
				} else {
					cv = value.Undefined()
				}
				vm.stack = append(vm.stack, cv)
				continue
			case compiler.OpNewObject:
				if off, endPC, steps, cost := vm.allocLiteralObjectFast(protoKey, uint32(pc-1), fuelRem); off != 0 {
					fuelRem -= cost
					stepCount += steps
					pc = endPC
					vm.stack = append(vm.stack, value.ObjectRef(off))
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				off, err := vm.allocLiteralObject(protoKey, uint32(pc-1), f.proto)
				if err != nil {
					execErr = err
				} else {
					fuelLimit, fuelRem = vm.syncFuelRem()
					vm.stack = append(vm.stack, value.ObjectRef(off))
					continue
				}
			case compiler.OpNewArray:
				count := int(uint16(code[pc+1])<<8 | uint16(code[pc]))
				pc += 2
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execNewArray(count)
				if execErr == nil {
					fuelLimit, fuelRem = vm.syncFuelRem()
					continue
				}
			case compiler.OpNewClosure:
				childIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				if fuelRem >= 3 {
					if clVal, ok := vm.tryMakeClosure1(f, childIdx); ok {
						fuelRem -= 3
						vm.stack = append(vm.stack, clVal)
						continue
					}
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				clVal, err := vm.makeClosure(frameIdx, childIdx)
				if err != nil {
					execErr = err
				} else {
					fuelLimit, fuelRem = vm.syncFuelRem()
					vm.stack = append(vm.stack, clVal)
					continue
				}

			// ---- Stack Operations ----
			case compiler.OpPop:
				vm.stack = vm.stack[:len(vm.stack)-1]
				continue
			case compiler.OpDup:
				vm.stack = append(vm.stack, vm.stack[len(vm.stack)-1])
				continue
			case compiler.OpDup2:
				n := len(vm.stack)
				vm.stack = append(vm.stack, vm.stack[n-2], vm.stack[n-1])
				continue
			case compiler.OpSwap:
				n := len(vm.stack)
				vm.stack[n-1], vm.stack[n-2] = vm.stack[n-2], vm.stack[n-1]
				continue
			case compiler.OpRot3:
				n := len(vm.stack)
				a, b, c := vm.stack[n-3], vm.stack[n-2], vm.stack[n-1]
				vm.stack[n-3], vm.stack[n-2], vm.stack[n-1] = c, a, b
				continue

			// ---- Variables & Upvalues ----
			case compiler.OpGetLocal:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				v := locals[slot]
				if !f.proto.HasCapturedLocal && pc+3 <= len(code) && compiler.Opcode(code[pc]) == compiler.OpGetProp &&
					v.IsObject() && (stepCount&0x3F) != 63 && fuelRem > 0 && (vm.prof == nil || vm.prof.mode == ProfileOff) {
					if pv, ok := vm.tryGetOwnPropIC(protoKey, uint32(pc), f.constsOff, uint32(v)); ok {
						fuelRem--
						stepCount++
						pc += 3
						vm.stack = append(vm.stack, pv)
						continue
					}
				}
				if v.IsInternal() && f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					v = vm.arena.BoxGet(v.RefOffset())
				}
				if v.IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
				} else {
					vm.stack = append(vm.stack, v)
					continue
				}
			case compiler.OpSetLocal:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				val := vm.stack[len(vm.stack)-1]
				cur := locals[slot]
				if cur.IsInternal() && f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					boxOff := cur.RefOffset()
					if vm.arena.BoxGet(boxOff).IsTDZ() {
						f.pc = pc
						vm.fuelUsed = fuelLimit - fuelRem
						vm.stepCount = stepCount
						execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
						break
					}
					vm.arena.BoxSet(boxOff, val)
					continue
				}
				if cur.IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
					break
				}
				locals[slot] = val
				continue
			case compiler.OpSetLocalPop:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				if locals[slot].IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
					break
				}
				if fuelRem == 0 {
					return vm.failOutOfFuel(fuelLimit, 1, stepCount, f, pc)
				}
				fuelRem--
				n := len(vm.stack)
				locals[slot] = vm.stack[n-1]
				vm.stack = vm.stack[:n-1]
				continue
			// ---- Perf Wave 2C: Fuel-exact uncaptured-local & numeric loop superinstructions ----
			case compiler.OpIncLocalInt32:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 6 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 6, stepCount, f, pc)
					}
					fuelRem -= 6
					n := v.AsInt32()
					if n < math.MaxInt32 {
						locals[slot] = value.Int32(n + 1)
					} else {
						locals[slot] = value.Number(float64(int64(n) + 1))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execIncLocalSlow(frameIdx, slot, v); err != nil {
					execErr = err
				}

			case compiler.OpIncLocalInt32Jump:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				rel := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 7 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 7, stepCount, f, pc)
					}
					fuelRem -= 7
					n := v.AsInt32()
					if n < math.MaxInt32 {
						locals[slot] = value.Int32(n + 1)
					} else {
						locals[slot] = value.Number(float64(int64(n) + 1))
					}
					pc += int(rel)
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execIncLocalSlow(frameIdx, slot, v); err != nil {
					execErr = err
					break
				}
				if vm.fuelUsed >= vm.fuelLimit {
					return vm.failOutOfFuel(vm.fuelUsed, 1, vm.stepCount, &vm.frames[frameIdx], pc)
				}
				vm.fuelUsed++
				vm.frames[frameIdx].pc = pc + int(rel)

			case compiler.OpLtLocalInt32JumpFalse:
				b := code[pc : pc+10]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				rel := int32(uint32(b[6]) | uint32(b[7])<<8 | uint32(b[8])<<16 | uint32(b[9])<<24)
				pc += 10
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 3 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 3, stepCount, f, pc)
					}
					fuelRem -= 3
					if !(v.AsInt32() < imm) {
						pc += int(rel)
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLtLocalInt32Slow(v, imm, rel); err != nil {
					execErr = err
				}

			case compiler.OpLtLocalLocalJumpFalse:
				opArgs := code[pc : pc+8]
				slotA := uint16(opArgs[0]) | uint16(opArgs[1])<<8
				slotB := uint16(opArgs[2]) | uint16(opArgs[3])<<8
				rel := int32(uint32(opArgs[4]) | uint32(opArgs[5])<<8 | uint32(opArgs[6])<<16 | uint32(opArgs[7])<<24)
				pc += 8
				a := locals[slotA]
				b := locals[slotB]
				if a.IsInt32() && b.IsInt32() {
					if fuelRem < 3 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 3, stepCount, f, pc)
					}
					fuelRem -= 3
					if !(a.AsInt32() < b.AsInt32()) {
						pc += int(rel)
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLtLocalLocalSlow(a, b, rel); err != nil {
					execErr = err
				}

			case compiler.OpAddLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					fuelRem -= 2
					s := int64(v.AsInt32()) + int64(imm)
					if s >= math.MinInt32 && s <= math.MaxInt32 {
						vm.stack = append(vm.stack, value.Int32(int32(s)))
					} else {
						vm.stack = append(vm.stack, value.Number(float64(s)))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpSubLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					fuelRem -= 2
					d := int64(v.AsInt32()) - int64(imm)
					if d >= math.MinInt32 && d <= math.MaxInt32 {
						vm.stack = append(vm.stack, value.Int32(int32(d)))
					} else {
						vm.stack = append(vm.stack, value.Number(float64(d)))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpMulLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					ai := v.AsInt32()
					p := int64(ai) * int64(imm)
					if p == 0 {
						if (ai | imm) < 0 {
							fuelRem -= 2
							vm.stack = append(vm.stack, value.Number(math.Copysign(0, -1)))
							continue
						}
					}
					if p >= math.MinInt32 && p <= math.MaxInt32 {
						// Guarded runtime arithmetic fusion: OpMulLocalInt32 + OpAdd with exact fuel & safepoint checks.
						if pc < len(code) && compiler.Opcode(code[pc]) == compiler.OpAdd && (stepCount+1)&0x3F != 0 && fuelRem >= 3 {
							if n := len(vm.stack); n > 0 {
								if top := vm.stack[n-1]; top.IsInt32() {
									s := int64(top.AsInt32()) + p
									if s >= math.MinInt32 && s <= math.MaxInt32 {
										fuelRem -= 3
										stepCount++
										pc++
										vm.stack[n-1] = value.Int32(int32(s))
										continue
									}
								}
							}
						}
						fuelRem -= 2
						vm.stack = append(vm.stack, value.Int32(int32(p)))
					} else {
						fuelRem -= 2
						vm.stack = append(vm.stack, value.Number(float64(p)))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpBitAndLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					fuelRem -= 2
					vm.stack = append(vm.stack, value.Int32(v.AsInt32()&imm))
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpUShrLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					fuelRem -= 2
					u := uint32(v.AsInt32()) >> (uint32(imm) & 0x1F)
					if u <= math.MaxInt32 {
						vm.stack = append(vm.stack, value.Int32(int32(u)))
					} else {
						vm.stack = append(vm.stack, value.Number(float64(u)))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpShrLocalInt32:
				b := code[pc : pc+6]
				slot := uint16(b[0]) | uint16(b[1])<<8
				imm := int32(uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16 | uint32(b[5])<<24)
				pc += 6
				v := locals[slot]
				if v.IsInt32() {
					if fuelRem < 2 {
						return vm.failOutOfFuel(fuelLimit-fuelRem, 2, stepCount, f, pc)
					}
					r := v.AsInt32() >> (uint32(imm) & 0x1F)
					// Guarded runtime arithmetic fusion: OpShrLocalInt32 + OpSub with exact fuel & safepoint checks.
					if pc < len(code) && compiler.Opcode(code[pc]) == compiler.OpSub && (stepCount+1)&0x3F != 0 && fuelRem >= 3 {
						if n := len(vm.stack); n > 0 {
							if top := vm.stack[n-1]; top.IsInt32() {
								d := int64(top.AsInt32()) - int64(r)
								if d >= math.MinInt32 && d <= math.MaxInt32 {
									fuelRem -= 3
									stepCount++
									pc++
									vm.stack[n-1] = value.Int32(int32(d))
									continue
								}
							}
						}
					}
					fuelRem -= 2
					vm.stack = append(vm.stack, value.Int32(r))
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				if err := vm.execLocalInt32Slow(op, v, imm); err != nil {
					execErr = err
				}

			case compiler.OpInitLocal:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				val := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				if cur := locals[slot]; cur.IsInternal() && f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					vm.arena.BoxSet(cur.RefOffset(), val)
				} else {
					locals[slot] = val
				}
				continue
			case compiler.OpCheckTDZ:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				v := locals[slot]
				if v.IsInternal() && f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					v = vm.arena.BoxGet(v.RefOffset())
				}
				if v.IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
				} else {
					continue
				}
			case compiler.OpReboxLocal:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				if cur := locals[slot]; cur.IsInternal() && f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					if fuelRem >= 9 && (stepCount&0x3F) <= 55 && pc+16 <= len(code) &&
						compiler.Opcode(code[pc]) == compiler.OpGetLocal && compiler.Opcode(code[pc+11]) == compiler.OpJump {
						if nextPC, ok := vm.tryReboxIncJump(code, pc, slot, locals, cur.RefOffset()); ok {
							fuelRem -= 9
							stepCount += 8
							pc = nextPC
							continue
						}
					}
					curVal := vm.arena.BoxGet(cur.RefOffset())
					if fuelRem > 0 {
						if newBox, ok := vm.arena.TryAllocBoxCell(curVal); ok {
							fuelRem--
							locals[slot] = value.InternalRef(newBox)
							continue
						}
					}
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					newBox, err := vm.allocBoxCell(curVal)
					if err != nil {
						execErr = err
						break
					}
					fuelLimit, fuelRem = vm.syncFuelRem()
					locals[slot] = value.InternalRef(newBox)
				}
				continue
			case compiler.OpResetLocal:
				slot := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				if f.proto.HasCapturedLocal && slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					newBox, err := vm.allocBoxCell(value.TDZ())
					if err != nil {
						execErr = err
						break
					}
					fuelLimit, fuelRem = vm.syncFuelRem()
					locals[slot] = value.InternalRef(newBox)
				} else {
					locals[slot] = value.TDZ()
				}
				continue
			case compiler.OpGetUpvalue:
				idx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				v := vm.arena.UpvalueBoxGet(f.uvOff, uint32(idx))
				if v.IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
				} else {
					vm.stack = append(vm.stack, v)
					continue
				}
			case compiler.OpSetUpvalue:
				idx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				val := vm.stack[len(vm.stack)-1]
				boxRef := vm.arena.ValueArrayGet(f.uvOff, uint32(idx))
				if vm.arena.BoxGet(boxRef.RefOffset()).IsTDZ() {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
				} else {
					vm.arena.BoxSet(boxRef.RefOffset(), val)
					continue
				}
			case compiler.OpInitUpvalue:
				idx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				val := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				boxRef := vm.arena.ValueArrayGet(f.uvOff, uint32(idx))
				vm.arena.BoxSet(boxRef.RefOffset(), val)
				continue
			case compiler.OpGetGlobal, compiler.OpGetGlobalSoft:
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				nameVal := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx))
				nameOff := nameVal.RefOffset()
				if nameOff == vm.atoms.this {
					tv := f.thisVal
					if (f.proto.IsDerivedCtor || f.proto.IsArrow) && f.newObj.IsInternal() {
						tv = vm.arena.BoxGet(f.newObj.RefOffset())
					}
					if tv.IsTDZ() {
						f.pc = pc
						vm.fuelUsed = fuelLimit - fuelRem
						vm.stepCount = stepCount
						execErr = vm.throwNewError("ReferenceError", "Must call super constructor in derived class before accessing 'this' or returning from derived constructor")
					} else {
						vm.stack = append(vm.stack, tv)
						continue
					}
					break
				}
				globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
				if v, fl, ok := vm.getGlobalFast(globalOff, nameOff); ok {
					if (fl & arena.PropFlagAccessor) == 0 {
						vm.stack = append(vm.stack, v)
						continue
					}
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.execGetGlobalAccessor(globalOff, v, fl)
				} else {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					execErr = vm.execGetGlobalInherited(globalOff, nameOff, op == compiler.OpGetGlobalSoft)
				}
			case compiler.OpSetGlobal:
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
				val := vm.stack[len(vm.stack)-1]
				globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
				if _, fl, ok := vm.arena.ObjectGetEntry(globalOff, nameOff); !ok {
					execErr = vm.execSetGlobalInherited(globalOff, nameOff)
				} else if (fl&(arena.PropFlagAccessor|arena.PropFlagWritable)) == arena.PropFlagWritable && (vm.arena.CellFlagsOf(globalOff)&objFlagFrozen) == 0 {
					execErr = vm.objectSet(globalOff, nameOff, val)
					if execErr == nil {
						fuelLimit, fuelRem = vm.syncFuelRem()
						continue
					}
				} else {
					execErr = vm.setPropertyAtom(value.ObjectRef(globalOff), nameOff, val)
				}
			case compiler.OpNop:
				pc += 2
				continue
			case compiler.OpCheckGlobalExists:
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
				globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
				_, _, ok := vm.arena.ObjectGetEntry(globalOff, nameOff)
				if ok {
					vm.stack = append(vm.stack, value.Bool(true))
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execCheckGlobalInherited(globalOff, nameOff)
			case compiler.OpSetGlobalChecked:
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				n := len(vm.stack)
				val := vm.stack[n-1]
				resolved := vm.stack[n-2].AsBool()
				vm.stack[n-2] = val
				vm.stack = vm.stack[:n-1]
				nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
				if !resolved {
					execErr = vm.throwNotDefinedErr(nameOff)
				} else {
					globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
					if _, fl, ok := vm.arena.ObjectGetEntry(globalOff, nameOff); !ok {
						execErr = vm.setPropertyAtom(value.ObjectRef(globalOff), nameOff, val)
					} else if (fl&(arena.PropFlagAccessor|arena.PropFlagWritable)) == arena.PropFlagWritable && (vm.arena.CellFlagsOf(globalOff)&objFlagFrozen) == 0 {
						execErr = vm.objectSet(globalOff, nameOff, val)
						if execErr == nil {
							fuelLimit, fuelRem = vm.syncFuelRem()
							continue
						}
					} else {
						execErr = vm.setPropertyAtom(value.ObjectRef(globalOff), nameOff, val)
					}
				}

			// ---- Properties & Elements ----
			case compiler.OpGetProp, compiler.OpGetPropOpt:
				opPC := uint32(pc - 1)
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				n := len(vm.stack)
				obj := vm.stack[n-1]
				if op == compiler.OpGetPropOpt && (obj.IsNull() || obj.IsUndefined()) {
					vm.stack[n-1] = value.Undefined()
					continue
				}
				var nameOff uint32
				if obj.IsObject() {
					off := uint32(obj)
					buf := vm.arena.Bytes()
					icIdx := ((protoKey * 2654435761) ^ opPC) & 255
					ic := &vm.hot.propIC[icIdx]
					siteKey := (uint64(protoKey) << 32) | uint64(opPC)
					envKey := (uint64(vm.gcEpoch) << 32) | uint64(f.constsOff)
					if ((ic.siteKey^siteKey)|(ic.envKey^envKey)) == 0 &&
						off != 0 && uint64(off)+uint64(arena.ObjCellSize) <= uint64(len(buf)) && arena.CellKind(buf[off]) == arena.KindObject {
						tableOff := leU32(buf[off+arena.ObjPropTableOff:])
						slot := ic.slot
						entryOff := uint64(tableOff) + uint64(arena.PtEntriesOff) + uint64(slot)*uint64(arena.PtEntrySize)
						if tableOff != 0 && entryOff+uint64(arena.PtEntrySize) <= uint64(len(buf)) &&
							arena.CellKind(buf[tableOff]) == arena.KindPropTable &&
							slot < leU32(buf[uint64(tableOff)+uint64(arena.PtCapOff):]) {
							e := buf[entryOff : entryOff+uint64(arena.PtEntrySize)]
							const getMask = 0xFFFF_FFFF | (uint64(arena.PropFlagLive|arena.PropFlagAccessor) << 32)
							if (leU64(e[:8]) & getMask) == (uint64(ic.atom) | (uint64(arena.PropFlagLive) << 32)) {
								vm.stack[n-1] = value.Value(leU64(e[8:16]))
								continue
							}
						}
					}
					cOff := f.constsOff
					cElemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(nameIdx)*8
					if cOff != 0 && cElemOff+8 <= uint64(len(buf)) && uint32(nameIdx) < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
						nameOff = value.Value(leU64(buf[cElemOff:])).RefOffset()
					}
					ck := arena.CellKind(buf[off])
					if ck == arena.KindArray && leU32(buf[off+arena.ArrPropTableOff:]) == arena.NullOffset {
						if nameOff == vm.atoms.length {
							if arrLen := leU32(buf[off+arena.ArrLenOff:]); arrLen <= math.MaxInt32 {
								vm.stack[n-1] = value.Int32(int32(arrLen))
								continue
							}
						} else {
							arrProto := leU32(buf[off+arena.ArrProtoOff:])
							if arrProto != arena.NullOffset {
								mic := &vm.hot.methodIC[((nameOff>>4)^(arrProto>>3))&63]
								if mic.gcEpoch == vm.gcEpoch && mic.mutationEpoch == vm.arena.PrototypeEpoch() &&
									mic.proto == arrProto && mic.atom == nameOff {
									vm.stack[n-1] = mic.callee
									continue
								}
								if mic = vm.builtinMethodEntry(arrProto, nameOff); mic != nil {
									vm.stack[n-1] = mic.callee
									continue
								}
							}
						}
					} else if ck == arena.KindObject {
						if v, fl, slot, ok := vm.arena.ObjectGetEntryWithSlot(off, nameOff); ok {
							if (fl & arena.PropFlagAccessor) == 0 {
								if nameOff != arena.NullOffset && arena.CellKind(buf[nameOff]) == arena.KindString {
									if b, hasB := vm.arena.StringFirstByte(nameOff); !hasB || b != 0 {
										*ic = propICEntry{
											siteKey: siteKey,
											envKey:  envKey,
											atom:    nameOff,
											slot:    slot,
										}
									}
								}
								vm.stack[n-1] = v
								continue
							}
						} else if v, ok := vm.tryGetObjectBuiltinMethod(off, nameOff); ok {
							vm.stack[n-1] = v
							continue
						}
					}
				} else {
					buf := vm.arena.Bytes()
					cOff := f.constsOff
					cElemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(nameIdx)*8
					if cOff != 0 && cElemOff+8 <= uint64(len(buf)) && uint32(nameIdx) < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
						nameOff = value.Value(leU64(buf[cElemOff:])).RefOffset()
					}
					if obj.IsString() && nameOff == vm.atoms.length {
						sOff := uint32(obj)
						sLen := leU32(buf[sOff+arena.StrLenOff:])
						if sLen == 0 {
							vm.stack[n-1] = value.Int32(0)
							continue
						}
						if sLen <= 8 {
							mask := uint64(0x8080808080808080) >> ((8 - sLen) * 8)
							if (leU64(buf[sOff+arena.StrDataOff:sOff+arena.StrDataOff+8]) & mask) == 0 {
								vm.stack[n-1] = value.Int32(int32(sLen))
								continue
							}
						} else if asciiLen, ok := vm.arena.StringASCIILen(sOff); ok && asciiLen <= math.MaxInt32 {
							vm.stack[n-1] = value.Int32(int32(asciiLen))
							continue
						}
					}
				}
				vm.stack = vm.stack[:n-1]
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execGetPropSlow(obj, nameOff)

			case compiler.OpSetProp:
				opPC := uint32(pc - 1)
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				n := len(vm.stack)
				val := vm.stack[n-1]
				obj := vm.stack[n-2]
				var nameOff uint32
				buf := vm.arena.Bytes()
				if fuelRem > 0 && obj.IsObject() && len(vm.modList) == 0 {
					off := uint32(obj)
					if off != 0 && uint64(off)+uint64(arena.ObjCellSize) <= uint64(len(buf)) &&
						arena.CellKind(buf[off]) == arena.KindObject &&
						(leU16(buf[off+2:])&(objFlagFrozen|objFlagNativeFn|objFlagTypedArray)) == 0 {
						icIdx := ((protoKey * 2654435761) ^ opPC) & 255
						ic := &vm.hot.propIC[icIdx]
						siteKey := (uint64(protoKey) << 32) | uint64(opPC)
						envKey := (uint64(vm.gcEpoch) << 32) | uint64(f.constsOff)
						if ((ic.siteKey ^ siteKey) | (ic.envKey ^ envKey)) == 0 {
							tableOff := leU32(buf[off+arena.ObjPropTableOff:])
							if off > vm.arena.MaxWatchedPrototype() && tableOff >= vm.arena.BaseEnd() {
								slot := ic.slot
								entryOff := uint64(tableOff) + uint64(arena.PtEntriesOff) + uint64(slot)*uint64(arena.PtEntrySize)
								if entryOff+uint64(arena.PtEntrySize) <= uint64(len(buf)) &&
									arena.CellKind(buf[tableOff]) == arena.KindPropTable &&
									slot < leU32(buf[uint64(tableOff)+uint64(arena.PtCapOff):]) {
									e := buf[entryOff : entryOff+uint64(arena.PtEntrySize)]
									const setWant = arena.PropFlagLive | arena.PropFlagWritable
									const setMask = 0xFFFF_FFFF | (uint64(setWant|arena.PropFlagAccessor) << 32)
									if (leU64(e[:8]) & setMask) == (uint64(ic.atom) | (uint64(setWant) << 32)) {
										lePutU64(e[8:16], uint64(val))
										fuelRem--
										vm.stack[n-2] = val
										vm.stack = vm.stack[:n-1]
										continue
									}
								}
							} else if vm.arena.ObjectSetOwnSlotWritable(off, ic.slot, ic.atom, val) {
								fuelRem--
								vm.stack[n-2] = val
								vm.stack = vm.stack[:n-1]
								continue
							}
						}
						cOff := f.constsOff
						cElemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(nameIdx)*8
						if cOff != 0 && cElemOff+8 <= uint64(len(buf)) && uint32(nameIdx) < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
							nameOff = value.Value(leU64(buf[cElemOff:])).RefOffset()
						}
						if b, hasB := vm.arena.StringFirstByte(nameOff); !hasB || b != 0 {
							if slot, ok := vm.arena.ObjectUpdateWritableWithSlot(off, nameOff, val); ok {
								*ic = propICEntry{
									siteKey: siteKey,
									envKey:  envKey,
									atom:    nameOff,
									slot:    slot,
								}
								fuelRem--
								vm.stack[n-2] = val
								vm.stack = vm.stack[:n-1]
								continue
							}
						}
					} else {
						cOff := f.constsOff
						cElemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(nameIdx)*8
						if cOff != 0 && cElemOff+8 <= uint64(len(buf)) && uint32(nameIdx) < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
							nameOff = value.Value(leU64(buf[cElemOff:])).RefOffset()
						}
					}
				} else {
					cOff := f.constsOff
					cElemOff := uint64(cOff) + uint64(arena.VaDataOff) + uint64(nameIdx)*8
					if cOff != 0 && cElemOff+8 <= uint64(len(buf)) && uint32(nameIdx) < leU32(buf[uint64(cOff)+uint64(arena.VaCapOff):]) {
						nameOff = value.Value(leU64(buf[cElemOff:])).RefOffset()
					}
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				execErr = vm.execSetPropSlow(obj, nameOff, val)

			case compiler.OpDefineProp:
				flBits := uint16(code[pc+1])<<8 | uint16(code[pc])
				pc += 2
				n := len(vm.stack)
				val := vm.stack[n-1]
				key := vm.stack[n-2]
				obj := vm.stack[n-3]
				if flBits == 7 && !vm.hasNonExtensible && len(vm.modList) == 0 {
					if hot := vm.hot; hot.openLitTop > 0 {
						i := hot.openLitTop - 1
						e := &hot.openLit[i]
						if e.matched && obj == value.ObjectRef(e.objOff) && e.epoch == vm.gcEpoch {
							t := &hot.litTemplates[e.tplIdx]
							step := e.count
							if step < e.want && t.seq == e.tplSeq {
								keyOff := t.keys[step]
								cost := uint64(t.costs[step])
								if key == value.StringRef(keyOff) && fuelRem >= cost {
									buf := vm.arena.Bytes()
									off, ptOff, capVal := e.objOff, e.ptOff, e.capVal
									if leU16(buf[off+2:])&objFlagFrozen == 0 && leU32(buf[off+arena.ObjPropTableOff:]) == ptOff {
										pt := buf[ptOff : ptOff+arena.PtEntriesOff+capVal*arena.PtEntrySize]
										if leU64(pt[arena.PtCountOff:]) == (uint64(step)|(uint64(capVal)<<32)) &&
											leU32(pt[arena.PtNextOrderOff:]) == uint32(step) {
											eOff := uint32(arena.PtEntriesOff) + uint32(t.slots[step])*uint32(arena.PtEntrySize)
											ent := pt[eOff : eOff+arena.PtEntrySize]
											if leU32(ent[0:4]) == arena.NullOffset {
												order := uint32(step) + 1
												lePutU64(ent[0:8], uint64(keyOff)|(uint64(arena.PropFlagDefault|(order<<8))<<32))
												lePutU64(ent[8:16], uint64(val))
												lePutU32(pt[arena.PtCountOff:], order)
												lePutU32(pt[arena.PtNextOrderOff:], order)
												e.count = step + 1
												if e.count == e.want {
													hot.openLitTop = i
												}
												fuelRem -= cost
												vm.stack = vm.stack[:n-2] // leave obj on stack
												continue
											}
										}
									}
								}
							}
						}
					}
				}
				if cost, ok := vm.tryDefineLiteralProp(obj, key, val, flBits, fuelRem); ok {
					fuelRem -= cost
					vm.stack = vm.stack[:n-2] // leave obj on stack
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2] // leave obj on stack
				execErr = vm.execDefineLiteralProp(obj, key, val, flBits)
			case compiler.OpGetElem, compiler.OpGetElemOpt:
				n := len(vm.stack)
				key := vm.stack[n-1]
				obj := vm.stack[n-2]
				if op == compiler.OpGetElemOpt && (obj.IsNull() || obj.IsUndefined()) {
					vm.stack[n-2] = value.Undefined()
					vm.stack = vm.stack[:n-1]
					continue
				}
				if key.IsInt32() {
					idx := key.AsInt32()
					if idx >= 0 && obj.IsObject() {
						off := obj.RefOffset()
						if vm.arena.CellKindOf(off) == arena.KindArray {
							if v, has := vm.arena.ArrayHasDenseElem(off, uint32(idx)); has {
								vm.stack[n-2] = v
								vm.stack = vm.stack[:n-1]
								continue
							}
						}
					}
				}
				vm.stack = vm.stack[:n-2]
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execGetElemSlow(obj, key)

			case compiler.OpGetElemMethod:
				if fuelRem < 3 {
					return vm.failOutOfFuel(fuelLimit-fuelRem, 3, stepCount, f, pc)
				}
				fuelRem -= 3
				n := len(vm.stack)
				key := vm.stack[n-1]
				obj := vm.stack[n-2]
				if key.IsInt32() {
					idx := key.AsInt32()
					if idx >= 0 && obj.IsObject() {
						off := obj.RefOffset()
						if vm.arena.CellKindOf(off) == arena.KindArray {
							if v, has := vm.arena.ArrayHasDenseElem(off, uint32(idx)); has {
								vm.stack[n-2] = v
								vm.stack[n-1] = obj
								continue
							}
						}
					}
				}
				vm.stack = vm.stack[:n-2]
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execGetElemMethodSlow(obj, key)

			case compiler.OpSetElem:
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execSetElem()

			case compiler.OpArrayPush:
				val := vm.stack[len(vm.stack)-1]
				arr := vm.stack[len(vm.stack)-2]
				vm.stack = vm.stack[:len(vm.stack)-1] // leave arr on stack
				if arr.IsObject() && vm.arena.CellKindOf(arr.RefOffset()) == arena.KindArray {
					f.pc = pc
					vm.fuelUsed = fuelLimit - fuelRem
					vm.stepCount = stepCount
					_, execErr = vm.arrayPush(arr.RefOffset(), val)
					if execErr == nil {
						fuelLimit, fuelRem = vm.syncFuelRem()
						continue
					}
				} else {
					continue
				}

			// ---- Arithmetic, Bitwise, Comparison, Logical ----
			case compiler.OpAdd:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					s := int64(a.AsInt32()) + int64(b.AsInt32())
					if s >= math.MinInt32 && s <= math.MaxInt32 {
						if pc+3 <= len(code) && compiler.Opcode(code[pc]) == compiler.OpSetLocalPop && (stepCount+1)&0x3F != 0 && fuelRem >= 2 {
							slot := uint16(code[pc+2])<<8 | uint16(code[pc+1])
							if !locals[slot].IsTDZ() {
								locals[slot] = value.Int32(int32(s))
								vm.stack = vm.stack[:n-2]
								fuelRem -= 2
								stepCount++
								pc += 3
								continue
							}
						}
						vm.stack[n-2] = value.Int32(int32(s))
					} else {
						vm.stack[n-2] = value.Number(float64(s))
					}
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(a.AsFloat64() + b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsString() && b.IsInt32() {
					bi := uint32(b.AsInt32())
					if hot := vm.hot; bi <= 255 && hot.strIntEpoch == vm.gcEpoch {
						strOff := uint32(a)
						e := &hot.strIntCache[((strOff>>3)+bi)&255]
						if e.strOff == strOff && uint32(e.n) == bi &&
							fuelRem >= uint64(e.cost) && !vm.interrupted.Load() && !vm.promiseOOM {
							fuelRem -= uint64(e.cost)
							vm.stack[n-2] = value.StringRef(e.resOff)
							vm.stack = vm.stack[:n-1]
							continue
						}
					}
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				res, err := vm.opAddSlow(a, b)
				if err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
					if !a.IsObject() && !b.IsObject() && !vm.promiseOOM {
						fuelLimit, fuelRem = vm.syncFuelRem()
						continue
					}
				}
			case compiler.OpSub:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					d := int64(a.AsInt32()) - int64(b.AsInt32())
					if d >= math.MinInt32 && d <= math.MaxInt32 {
						vm.stack[n-2] = value.Int32(int32(d))
					} else {
						vm.stack[n-2] = value.Number(float64(d))
					}
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(a.AsFloat64() - b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execArithSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpMul:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					ai, bi := a.AsInt32(), b.AsInt32()
					p := int64(ai) * int64(bi)
					if p == 0 {
						if (ai | bi) < 0 {
							vm.stack[n-2] = value.Number(math.Copysign(0, -1))
						} else {
							vm.stack[n-2] = value.Int32(0)
						}
					} else if p >= math.MinInt32 && p <= math.MaxInt32 {
						vm.stack[n-2] = value.Int32(int32(p))
					} else {
						vm.stack[n-2] = value.Number(float64(p))
					}
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(a.AsFloat64() * b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execArithSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpDiv:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(a.AsFloat64() / b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execArithSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpMod:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					ai, bi := a.AsInt32(), b.AsInt32()
					if ai >= 0 && bi > 0 {
						if (bi & (bi - 1)) == 0 {
							vm.stack[n-2] = value.Int32(ai & (bi - 1))
						} else {
							vm.stack[n-2] = value.Int32(int32(uint32(ai) % uint32(bi)))
						}
					} else if bi != 0 && !(ai == math.MinInt32 && bi == -1) {
						r := ai % bi
						if r == 0 && ai < 0 {
							vm.stack[n-2] = value.Number(math.Copysign(0, -1))
						} else {
							vm.stack[n-2] = value.Int32(r)
						}
					} else {
						vm.stack[n-2] = value.NumberOrInt32(math.Mod(float64(ai), float64(bi)))
					}
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(math.Mod(a.AsFloat64(), b.AsFloat64()))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execArithSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpNeg:
				av := vm.stack[len(vm.stack)-1]
				if av.IsInt32() {
					n := av.AsInt32()
					if n == 0 {
						vm.stack[len(vm.stack)-1] = value.Number(math.Copysign(0, -1))
					} else if n != math.MinInt32 {
						vm.stack[len(vm.stack)-1] = value.Int32(-n)
					} else {
						vm.stack[len(vm.stack)-1] = value.Number(-float64(n))
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				av, execErr = vm.toNumeric(av)
				if execErr != nil {
					break
				}
				if av.IsBigInt() {
					res, err := vm.opBigIntNeg(av)
					if err != nil {
						execErr = err
					} else {
						vm.stack[len(vm.stack)-1] = res
					}
				} else {
					vm.stack[len(vm.stack)-1] = value.NumberOrInt32(-av.AsFloat64())
				}
			case compiler.OpToNumeric:
				av := vm.stack[len(vm.stack)-1]
				if av.IsNumber() {
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				av, execErr = vm.toNumeric(av)
				if execErr == nil {
					vm.stack[len(vm.stack)-1] = av
				}
			case compiler.OpUnitInc, compiler.OpUnitDec:
				av := vm.stack[len(vm.stack)-1]
				if av.IsInt32() {
					n := av.AsInt32()
					if op == compiler.OpUnitInc {
						if n < math.MaxInt32 {
							vm.stack[len(vm.stack)-1] = value.Int32(n + 1)
						} else {
							vm.stack[len(vm.stack)-1] = value.Number(float64(int64(n) + 1))
						}
					} else {
						if n > math.MinInt32 {
							vm.stack[len(vm.stack)-1] = value.Int32(n - 1)
						} else {
							vm.stack[len(vm.stack)-1] = value.Number(float64(int64(n) - 1))
						}
					}
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				delta := int64(1)
				if op == compiler.OpUnitDec {
					delta = -1
				}
				if av.IsBigInt() {
					res, err := vm.opBigIntUnit(av, delta)
					if err != nil {
						execErr = err
					} else {
						vm.stack[len(vm.stack)-1] = res
					}
				} else {
					vm.stack[len(vm.stack)-1] = value.NumberOrInt32(av.AsFloat64() + float64(delta))
				}
			case compiler.OpNot:
				a := vm.stack[len(vm.stack)-1]
				vm.stack[len(vm.stack)-1] = value.Bool(!vm.isTruthy(a))
				continue
			case compiler.OpBitAnd:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Int32(a.AsInt32() & b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Int32(vm.toInt32(a) & vm.toInt32(b))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpBitOr:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Int32(a.AsInt32() | b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Int32(vm.toInt32(a) | vm.toInt32(b))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpBitXor:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Int32(a.AsInt32() ^ b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Int32(vm.toInt32(a) ^ vm.toInt32(b))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpShl:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Int32(a.AsInt32() << (uint32(b.AsInt32()) & 0x1F))
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Int32(vm.toInt32(a) << (vm.toUint32(b) & 0x1F))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpShr:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Int32(a.AsInt32() >> (uint32(b.AsInt32()) & 0x1F))
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Int32(vm.toInt32(a) >> (vm.toUint32(b) & 0x1F))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpUShr:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					u := uint32(a.AsInt32()) >> (uint32(b.AsInt32()) & 0x1F)
					if u <= math.MaxInt32 {
						vm.stack[n-2] = value.Int32(int32(u))
					} else {
						vm.stack[n-2] = value.Number(float64(u))
					}
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.NumberOrInt32(float64(vm.toUint32(a) >> (vm.toUint32(b) & 0x1F)))
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.execBitwiseSlow(op, a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, res)
				}
			case compiler.OpStrictEq:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				vm.stack[n-2] = value.Bool(vm.strictEqual(a, b))
				vm.stack = vm.stack[:n-1]
				continue
			case compiler.OpStrictNeq:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				vm.stack[n-2] = value.Bool(!vm.strictEqual(a, b))
				vm.stack = vm.stack[:n-1]
				continue
			case compiler.OpEq:
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				vm.stack = vm.stack[:n-2]
				if eq, err := vm.abstractEqual(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(eq))
				}
			case compiler.OpNeq:
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				vm.stack = vm.stack[:n-2]
				if eq, err := vm.abstractEqual(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(!eq))
				}
			case compiler.OpLt:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					if pc+5 <= len(code) && compiler.Opcode(code[pc]) == compiler.OpJumpIfFalse && (stepCount+1)&0x3F != 0 && fuelRem >= 1 {
						rel := int32(uint32(code[pc+1]) | uint32(code[pc+2])<<8 | uint32(code[pc+3])<<16 | uint32(code[pc+4])<<24)
						vm.stack = vm.stack[:n-2]
						fuelRem--
						stepCount++
						pc += 5
						if !(a.AsInt32() < b.AsInt32()) {
							pc += int(rel)
						}
						continue
					}
					vm.stack[n-2] = value.Bool(a.AsInt32() < b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Bool(a.AsFloat64() < b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.compareLtSlow(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(res))
				}
			case compiler.OpLte:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Bool(a.AsInt32() <= b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Bool(a.AsFloat64() <= b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.compareLteSlow(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(res))
				}
			case compiler.OpGt:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Bool(a.AsInt32() > b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Bool(a.AsFloat64() > b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.compareGtSlow(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(res))
				}
			case compiler.OpGte:
				n := len(vm.stack)
				a, b := vm.stack[n-2], vm.stack[n-1]
				if a.IsInt32() && b.IsInt32() {
					vm.stack[n-2] = value.Bool(a.AsInt32() >= b.AsInt32())
					vm.stack = vm.stack[:n-1]
					continue
				}
				if a.IsNumber() && b.IsNumber() {
					vm.stack[n-2] = value.Bool(a.AsFloat64() >= b.AsFloat64())
					vm.stack = vm.stack[:n-1]
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:n-2]
				if res, err := vm.compareGteSlow(a, b); err != nil {
					execErr = err
				} else {
					vm.stack = append(vm.stack, value.Bool(res))
				}

			// ---- Control Flow ----
			case compiler.OpJump:
				b := code[pc : pc+4]
				rel := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4 + int(rel)
				continue
			case compiler.OpJumpIfFalse:
				b := code[pc : pc+4]
				rel := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4
				cond := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				if !vm.isTruthy(cond) {
					pc += int(rel)
				}
				continue
			case compiler.OpJumpIfTrue:
				b := code[pc : pc+4]
				rel := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4
				cond := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				if vm.isTruthy(cond) {
					pc += int(rel)
				}
				continue
			case compiler.OpJumpIfNullish:
				b := code[pc : pc+4]
				rel := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4
				v := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				if v.IsNull() || v.IsUndefined() {
					pc += int(rel)
				}
				continue
			case compiler.OpJumpIfNotNullish:
				b := code[pc : pc+4]
				rel := int32(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
				pc += 4
				v := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				if !v.IsNull() && !v.IsUndefined() {
					pc += int(rel)
				}
				continue
			case compiler.OpThrow:
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				thrown := vm.stack[len(vm.stack)-1]
				vm.stack = vm.stack[:len(vm.stack)-1]
				execErr = jsThrowSignal{val: thrown}
			case compiler.OpReturn:
				retVal := vm.stack[len(vm.stack)-1]
				if !f.isNew && f.suspendID < 0 &&
					(len(vm.tryStack) == 0 || vm.tryStack[len(vm.tryStack)-1].frameIdx != frameIdx) &&
					(len(vm.pending) == 0 || vm.pending[len(vm.pending)-1].frameIdx != frameIdx) {
					baseSP := f.baseSP
					vm.stack = vm.stack[:baseSP]
					if frameIdx == stopDepth {
						if vm.arrayBatch.kind != 0 && vm.arrayBatch.depth == stopDepth {
							var mode uint8
							var batchErr error
							fuelRem, mode, batchErr = vm.advanceArrayBatch(f, locals, retVal, fuelLimit, fuelRem, stepCount)
							if mode == 2 {
								pc = 0
								continue
							}
							if mode == 1 {
								continue frames
							}
							return value.Undefined(), batchErr
						}
						if f.baseLP >= 0 {
							vm.localsBuf = vm.localsBuf[:f.baseLP]
						}
						vm.frames = vm.frames[:frameIdx]
						vm.fuelUsed = fuelLimit - fuelRem
						vm.stepCount = stepCount
						return retVal, nil
					}
					if f.baseLP >= 0 {
						vm.localsBuf = vm.localsBuf[:f.baseLP]
					}
					vm.frames = vm.frames[:frameIdx]
					vm.stack = append(vm.stack, retVal)
					continue frames
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				vm.stack = vm.stack[:len(vm.stack)-1]
				done, val, err := vm.handleReturn(stopDepth, retVal)
				if err != nil {
					execErr = err
				} else if done {
					return val, nil
				}
			case compiler.OpReturnUndef:
				if !f.isNew && f.suspendID < 0 &&
					(len(vm.tryStack) == 0 || vm.tryStack[len(vm.tryStack)-1].frameIdx != frameIdx) &&
					(len(vm.pending) == 0 || vm.pending[len(vm.pending)-1].frameIdx != frameIdx) {
					baseSP := f.baseSP
					vm.stack = vm.stack[:baseSP]
					if frameIdx == stopDepth {
						if vm.arrayBatch.kind != 0 && vm.arrayBatch.depth == stopDepth {
							var mode uint8
							var batchErr error
							fuelRem, mode, batchErr = vm.advanceArrayBatch(f, locals, value.Undefined(), fuelLimit, fuelRem, stepCount)
							if mode == 2 {
								pc = 0
								continue
							}
							if mode == 1 {
								continue frames
							}
							return value.Undefined(), batchErr
						}
						if f.baseLP >= 0 {
							vm.localsBuf = vm.localsBuf[:f.baseLP]
						}
						vm.frames = vm.frames[:frameIdx]
						vm.fuelUsed = fuelLimit - fuelRem
						vm.stepCount = stepCount
						return value.Undefined(), nil
					}
					if f.baseLP >= 0 {
						vm.localsBuf = vm.localsBuf[:f.baseLP]
					}
					vm.frames = vm.frames[:frameIdx]
					vm.stack = append(vm.stack, value.Undefined())
					continue frames
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				done, val, err := vm.handleReturn(stopDepth, value.Undefined())
				if err != nil {
					execErr = err
				} else if done {
					return val, nil
				}

			// ---- Calls ----
			case compiler.OpCall:
				argc := int(uint16(code[pc+1])<<8 | uint16(code[pc]))
				pc += 2
				f.pc = pc
				if argc == 0 {
					base := len(vm.stack) - 1
					if vm.tryFastCallJS0(base, vm.stack[base], value.Undefined()) {
						continue frames
					}
				}
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				base := len(vm.stack) - argc - 1
				callee := vm.stack[base]
				var args []value.Value
				natBase := -1
				if argc > 0 {
					if vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
						natBase = vm.nativeArgTop
						copy(vm.nativeArgBuf[natBase:natBase+argc], vm.stack[base+1:])
						vm.nativeArgTop = natBase + argc
						args = vm.nativeArgBuf[natBase : natBase+argc]
					} else {
						args = make([]value.Value, argc)
						copy(args, vm.stack[base+1:])
					}
				}
				vm.stack = vm.stack[:base]
				if callee.IsObject() {
					cOff := callee.RefOffset()
					ck := vm.arena.CellKindOf(cOff)
					if ck == arena.KindClosure {
						execErr = vm.invokeJSClosure(cOff, value.Undefined(), args)
						if natBase >= 0 {
							vm.nativeArgTop = natBase
						}
						break
					}
					if ck == arena.KindObject && (vm.arena.CellFlagsOf(cOff)&objFlagNativeFn) != 0 && (natBase >= 0 || argc == 0) {
						execErr = vm.invokeNativePinned(cOff, callee, value.Undefined(), args)
						if natBase >= 0 {
							vm.nativeArgTop = natBase
						}
						break
					}
				}
				execErr = vm.invokeCallable(callee, value.Undefined(), args, false)
				if natBase >= 0 {
					vm.nativeArgTop = natBase
				}
			case compiler.OpCallWithThis:
				argc := int(uint16(code[pc+1])<<8 | uint16(code[pc]))
				pc += 2
				base := len(vm.stack) - argc - 2
				callee := vm.stack[base]
				thisVal := vm.stack[base+1]
				if argc == 0 {
					f.pc = pc
					if vm.tryFastCallJS0(base, callee, thisVal) {
						continue frames
					}
				} else if argc <= 2 {
					if rem, ok := vm.tryFastCallWithThis(base, argc, fuelRem); ok {
						fuelRem = rem
						continue
					}
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execCallWithThis(base, argc)
				if execErr == nil && len(vm.frames) == frameIdx+1 && &vm.frames[frameIdx] == f &&
					(len(locals) == 0 || &f.locals[0] == &locals[0]) {
					fuelLimit, fuelRem = vm.syncFuelRem()
					stepCount = vm.stepCount
					continue
				}
			case compiler.OpCallMethod:
				nameIdx := uint16(code[pc+1])<<8 | uint16(code[pc])
				argc := int(uint16(code[pc+3])<<8 | uint16(code[pc+2]))
				pc += 4
				if argc == 1 {
					if rem, ok := vm.tryFastCallMethod1(f.constsOff, nameIdx, fuelRem); ok {
						fuelRem = rem
						continue
					}
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execCallMethod(f.constsOff, nameIdx, argc)
				if execErr == nil && len(vm.frames) == frameIdx+1 && &vm.frames[frameIdx] == f &&
					(len(locals) == 0 || &f.locals[0] == &locals[0]) {
					fuelLimit, fuelRem = vm.syncFuelRem()
					stepCount = vm.stepCount
					continue
				}
			case compiler.OpNew:
				argc := int(uint16(code[pc+1])<<8 | uint16(code[pc]))
				pc += 2
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execNew(argc)

			case compiler.OpGetIter, compiler.OpIterNext, compiler.OpIterResult, compiler.OpIterClose:
				if rem, ok := vm.tryFastIterOp(op, fuelRem); ok {
					fuelRem = rem
					continue
				}
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				execErr = vm.execIterOp(op)
				if execErr == nil {
					fuelLimit, fuelRem = vm.syncFuelRem()
					stepCount = vm.stepCount
					if len(vm.frames) == frameIdx+1 && &vm.frames[frameIdx] == f &&
						(len(locals) == 0 || &f.locals[0] == &locals[0]) {
						continue
					}
				}
			default:
				f.pc = pc
				vm.fuelUsed = fuelLimit - fuelRem
				vm.stepCount = stepCount
				var done bool
				var val value.Value
				done, val, execErr = vm.execColdOp(op, stopDepth, frameIdx, f, code)
				if done {
					return val, execErr
				}
			}

			if vm.promiseOOM {
				return value.Undefined(), libcm.ErrOutOfMemory
			}
			if execErr != nil {
				caught, settled, settledVal, outErr := vm.resolveExecError(stopDepth, execErr)
				if settled {
					return settledVal, nil
				}
				if !caught {
					return value.Undefined(), outErr
				}
			}
			fuelLimit = vm.fuelLimit
			if vm.fuelUsed < fuelLimit {
				fuelRem = fuelLimit - vm.fuelUsed
			} else {
				fuelLimit = vm.fuelUsed
				fuelRem = 0
			}
			stepCount = vm.stepCount
			continue frames
		}
	}
	vm.fuelUsed = fuelLimit - fuelRem
	vm.stepCount = stepCount
	return value.Undefined(), nil
}

//go:noinline
func corruptPCErr(pc int) error {
	return fmt.Errorf("%w: negative bytecode PC %d", libcm.ErrSnapshotCorrupt, pc)
}

//go:noinline
func corruptOpErr(pc int, op compiler.Opcode, codeLen int) error {
	return fmt.Errorf("%w: invalid bytecode instruction at PC %d (op=%s len=%d)", libcm.ErrSnapshotCorrupt, pc, op, codeLen)
}

//go:noinline
func (vm *VM) validateFrameCode(protoIdx int, code []byte) error {
	if err := validateProtoCode(code); err != nil {
		return err
	}
	if protoIdx >= 0 {
		if protoIdx >= len(vm.codeValidated) {
			grown := make([]bool, protoIdx+1)
			copy(grown, vm.codeValidated)
			vm.codeValidated = grown
		}
		vm.codeValidated[protoIdx] = true
	}
	return nil
}

func (vm *VM) syncFuelRem() (uint64, uint64) {
	lim := vm.fuelLimit
	if vm.fuelUsed < lim {
		return lim, lim - vm.fuelUsed
	}
	return vm.fuelUsed, 0
}

//go:noinline
func (vm *VM) failOutOfFuel(used, extra uint64, stepCount uint64, f *callFrame, pc int) (value.Value, error) {
	if next := used + extra; next > used {
		used = next
	} else {
		used = math.MaxUint64
	}
	vm.fuelUsed = used
	vm.stepCount = stepCount
	if f != nil {
		f.pc = pc
	}
	return value.Undefined(), libcm.ErrOutOfFuel
}

//go:noinline
func (vm *VM) resolveExecError(stopDepth int, execErr error) (caught, settled bool, settledVal value.Value, outErr error) {
	// Fatal budget & exit errors (ErrOutOfFuel, ErrOutOfMemory, exitSignal) ALWAYS bypass JS try/catch!
	if isFatalVMError(execErr) {
		return false, false, value.Undefined(), execErr
	}
	var sig jsThrowSignal
	if errors.As(execErr, &sig) {
		caught, settled, settledVal = vm.handleThrowEx(stopDepth, sig.val)
		if settled {
			return false, true, settledVal, nil
		}
		if caught {
			return true, false, value.Undefined(), nil
		}
		return false, false, value.Undefined(), sig
	}
	return false, false, value.Undefined(), execErr
}

//go:noinline
func (vm *VM) throwNotDefinedErr(nameOff uint32) error {
	return vm.throwNewError("ReferenceError", fmt.Sprintf("%s is not defined", vm.arena.ReadString(nameOff)))
}

//go:noinline
func (vm *VM) throwNonExtensiblePropErr(nameOff uint32) error {
	return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", vm.arena.ReadString(nameOff)))
}

//go:noinline
func (vm *VM) execGetGlobalAccessor(globalOff uint32, v value.Value, fl uint32) error {
	res, err := vm.resolvePropEntry(value.ObjectRef(globalOff), v, fl)
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, res)
	return nil
}

//go:noinline
func (vm *VM) execGetGlobalInherited(globalOff, nameOff uint32, soft bool) error {
	// Inherited properties may invoke proxy/accessor calls that move the atom.
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, nameOff)
	defer vm.popPinOffs(po)
	found, err := vm.opIn(value.StringRef(nameOff), value.ObjectRef(globalOff))
	nameOff = vm.pinOffs[po]
	if err != nil {
		return err
	}
	if found {
		return vm.execGetPropSlow(value.ObjectRef(vm.arena.GetRoot(arena.RootGlobalObject)), nameOff)
	}
	if !soft {
		return vm.throwNotDefinedErr(nameOff)
	}
	vm.stack = append(vm.stack, value.Undefined())
	return nil
}

//go:noinline
func (vm *VM) execCheckGlobalInherited(globalOff, nameOff uint32) error {
	ok, err := vm.opIn(value.StringRef(nameOff), value.ObjectRef(globalOff))
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, value.Bool(ok))
	return nil
}

//go:noinline
func (vm *VM) execSetGlobalInherited(globalOff, nameOff uint32) error {
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, nameOff)
	defer vm.popPinOffs(po)
	found, err := vm.opIn(value.StringRef(nameOff), value.ObjectRef(globalOff))
	nameOff = vm.pinOffs[po]
	if err != nil {
		return err
	}
	if !found {
		return vm.throwNotDefinedErr(nameOff)
	}
	// Reload the receiver and value after the potentially allocating lookup.
	val := vm.stack[len(vm.stack)-1]
	return vm.setPropertyAtom(value.ObjectRef(vm.arena.GetRoot(arena.RootGlobalObject)), nameOff, val)
}

// tryDefinePropSlow handles keys that could not be defined by the literal fast path.
// It does not collect or charge fuel; the caller only debits fuel on success.
//
//go:noinline
func (vm *VM) tryDefinePropSlow(off, keyOff uint32, val value.Value, flBits uint16, objProto, arrProto uint32) bool {
	keyAtom := keyOff
	if (vm.arena.CellFlagsOf(keyOff) & arena.StrFlagInterned) == 0 {
		var ok bool
		keyAtom, ok = vm.arena.FindInternedCell(keyOff)
		if !ok {
			return false
		}
	}
	flags := arena.PropFlagLive
	if flBits&1 != 0 {
		flags |= arena.PropFlagEnumerable
	}
	if flBits&2 != 0 {
		flags |= arena.PropFlagWritable
	}
	if flBits&4 != 0 {
		flags |= arena.PropFlagConfigurable
	}
	defined, err := vm.arena.ObjectDefinePropIfConfigurable(off, keyAtom, val, flags)
	if err != nil || !defined {
		return false
	}
	if (off == arrProto || off == objProto) && off != arena.NullOffset {
		if _, isIdx := vm.arena.StringParseArrayIndex(keyAtom); isIdx {
			vm.arrayProtoIndexDirty = true
		}
	}
	if flBits != 7 {
		keyAtom = arena.NullOffset
	}
	vm.noteOpenLitProp(off, keyAtom)
	return true
}

//go:noinline
func (vm *VM) execDefineLiteralProp(obj, key, val value.Value, flBits uint16) error {
	if err := vm.execDefineProp(obj, key, val, flBits); err != nil {
		return err
	}
	if n := len(vm.stack); n > 0 && vm.stack[n-1].IsObject() {
		vm.noteOpenLitProp(vm.stack[n-1].RefOffset(), arena.NullOffset)
	}
	return nil
}

//go:noinline
func (vm *VM) execGetPropSlow(obj value.Value, nameOff uint32) error {
	res, err := vm.getPropertyAtom(obj, nameOff)
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, res)
	return nil
}

//go:noinline
func (vm *VM) execSetPropSlow(obj value.Value, nameOff uint32, val value.Value) error {
	var err error
	if val.IsRef() {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		err = vm.setPropertyAtom(obj, nameOff, val)
		val = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
	} else {
		err = vm.setPropertyAtom(obj, nameOff, val)
	}
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, val)
	return nil
}

//go:noinline
func (vm *VM) execGetElemSlow(obj, key value.Value) error {
	res, err := vm.getElem(obj, key)
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, res)
	return nil
}

//go:noinline
func (vm *VM) execGetElemMethodSlow(obj, key value.Value) error {
	var res value.Value
	var err error
	if obj.IsRef() {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, obj)
		res, err = vm.getElem(obj, key)
		obj = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
	} else {
		res, err = vm.getElem(obj, key)
	}
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, res, obj)
	return nil
}

//go:noinline
func (vm *VM) execSetElem() error {
	val := vm.stack[len(vm.stack)-1]
	key := vm.stack[len(vm.stack)-2]
	obj := vm.stack[len(vm.stack)-3]
	vm.stack = vm.stack[:len(vm.stack)-3]
	var err error
	if val.IsRef() {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, val)
		err = vm.setElem(obj, key, val)
		val = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
	} else {
		err = vm.setElem(obj, key, val)
	}
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, val)
	return nil
}

//go:noinline
func (vm *VM) resolveCallMethod(recv value.Value, nameOff uint32, args []value.Value, pinArgs bool) (value.Value, value.Value, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, recv)
	if pinArgs {
		vm.pinVals = append(vm.pinVals, args...)
	}
	callee, err := vm.getPropertyAtom(recv, nameOff)
	recv = vm.pinVals[pv]
	if pinArgs {
		copy(args, vm.pinVals[pv+1:pv+1+len(args)])
	}
	vm.pinVals = vm.pinVals[:pv]
	return callee, recv, err
}

//go:noinline
func (vm *VM) execNewArray(count int) error {
	arrOff, err := vm.allocArray(uint32(count))
	if err != nil {
		return err
	}
	base := len(vm.stack) - count
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, arrOff)
	defer vm.popPinOffs(po)
	for i := 0; i < count; i++ {
		if err := vm.arraySet(vm.pinOffs[po], uint32(i), vm.stack[base+i]); err != nil {
			return err
		}
	}
	vm.stack = append(vm.stack[:base], value.ObjectRef(vm.pinOffs[po]))
	return nil
}

//go:noinline
func (vm *VM) execNew(argc int) error {
	base := len(vm.stack) - argc - 1
	ctor := vm.stack[base]
	var args []value.Value
	natBase := -1
	if argc > 0 {
		if vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
			natBase = vm.nativeArgTop
			copy(vm.nativeArgBuf[natBase:natBase+argc], vm.stack[base+1:])
			vm.nativeArgTop = natBase + argc
			args = vm.nativeArgBuf[natBase : natBase+argc]
		} else {
			args = make([]value.Value, argc)
			copy(args, vm.stack[base+1:])
		}
	}
	vm.stack = vm.stack[:base]
	err := vm.invokeCallable(ctor, value.Undefined(), args, true)
	if natBase >= 0 {
		vm.nativeArgTop = natBase
	}
	return err
}

//go:noinline
func (vm *VM) execIterOp(op compiler.Opcode) error {
	n := len(vm.stack) - 1
	arg := vm.stack[n]
	vm.stack = vm.stack[:n]
	switch op {
	case compiler.OpGetIter:
		itVal, err := vm.createIterator(arg)
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, itVal)
	case compiler.OpIterClose:
		return vm.iterClose(arg, false)
	case compiler.OpIterNext, compiler.OpIterResult:
		var val value.Value
		var done bool
		var err error
		if op == compiler.OpIterNext {
			val, done, err = vm.iterNext(arg)
		} else {
			val, done, err = vm.unpackIterResult(arg)
		}
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, val, value.Bool(done))
	}
	return nil
}

func (vm *VM) execIncLocalSlow(frameIdx int, slot uint16, v value.Value) error {
	if v.IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	vm.fuelUsed++ // OpToNumeric
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	av, err := vm.toNumeric(v)
	if err != nil {
		return err
	}
	vm.fuelUsed += 2 // OpDup + OpUnitInc
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	var nextVal value.Value
	if av.IsBigInt() {
		nextVal, err = vm.opBigIntUnit(av, 1)
		if err != nil {
			return err
		}
	} else {
		nextVal = value.NumberOrInt32(av.AsFloat64() + 1)
	}
	vm.fuelUsed++ // OpSetLocal
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	f := &vm.frames[frameIdx]
	locals := f.locals
	if locals[slot].IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	locals[slot] = nextVal
	vm.fuelUsed += 2 // OpPop + OpPop
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	return nil
}

func (vm *VM) execLtLocalInt32Slow(v value.Value, imm, rel int32) error {
	if v.IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	vm.fuelUsed += 2 // OpPushInt32 + OpLt
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	var res bool
	if v.IsNumber() {
		res = v.AsFloat64() < float64(imm)
	} else {
		var err error
		res, err = vm.compareLtSlow(v, value.Int32(imm))
		if err != nil {
			return err
		}
	}
	vm.fuelUsed++ // OpJumpIfFalse
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	if !res {
		vm.frames[len(vm.frames)-1].pc += int(rel)
	}
	return nil
}

func (vm *VM) execLtLocalLocalSlow(a, b value.Value, rel int32) error {
	if a.IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	vm.fuelUsed++ // OpGetLocal slotB
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	if b.IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	vm.fuelUsed++ // OpLt
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	var res bool
	if a.IsNumber() && b.IsNumber() {
		res = a.AsFloat64() < b.AsFloat64()
	} else {
		var err error
		res, err = vm.compareLtSlow(a, b)
		if err != nil {
			return err
		}
	}
	vm.fuelUsed++ // OpJumpIfFalse
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	if !res {
		vm.frames[len(vm.frames)-1].pc += int(rel)
	}
	return nil
}

func (vm *VM) execLocalInt32Slow(op compiler.Opcode, v value.Value, imm int32) error {
	if v.IsTDZ() {
		return vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
	}
	vm.fuelUsed += 2
	if vm.fuelUsed > vm.fuelLimit {
		return libcm.ErrOutOfFuel
	}
	switch op {
	case compiler.OpAddLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.NumberOrInt32(v.AsFloat64()+float64(imm)))
			return nil
		}
		res, err := vm.opAddSlow(v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	case compiler.OpSubLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.NumberOrInt32(v.AsFloat64()-float64(imm)))
			return nil
		}
		res, err := vm.execArithSlow(compiler.OpSub, v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	case compiler.OpMulLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.NumberOrInt32(v.AsFloat64()*float64(imm)))
			return nil
		}
		res, err := vm.execArithSlow(compiler.OpMul, v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	case compiler.OpBitAndLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.Int32(vm.toInt32(v)&imm))
			return nil
		}
		res, err := vm.execBitwiseSlow(compiler.OpBitAnd, v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	case compiler.OpUShrLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.NumberOrInt32(float64(vm.toUint32(v)>>(uint32(imm)&0x1F))))
			return nil
		}
		res, err := vm.execBitwiseSlow(compiler.OpUShr, v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	case compiler.OpShrLocalInt32:
		if v.IsNumber() {
			vm.stack = append(vm.stack, value.Int32(vm.toInt32(v)>>(uint32(imm)&0x1F)))
			return nil
		}
		res, err := vm.execBitwiseSlow(compiler.OpShr, v, value.Int32(imm))
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
	}
	return nil
}

// execColdOp keeps infrequent operations, including tail calls and decorators,
// off the main dispatch loop's stack frame.
//
//go:noinline
func (vm *VM) execColdOp(op compiler.Opcode, stopDepth, frameIdx int, f *callFrame, code []byte) (bool, value.Value, error) {
	var execErr error
	switch op {
	case compiler.OpNewRegExp:
		patIdx := readU16(code, f.pc)
		flagIdx := readU16(code, f.pc+2)
		f.pc += 4
		patOff := vm.arena.ValueArrayGet(f.constsOff, uint32(patIdx)).RefOffset()
		flagOff := vm.arena.ValueArrayGet(f.constsOff, uint32(flagIdx)).RefOffset()
		reVal, err := vm.newRegExpObjectFromArena(patOff, flagOff)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, reVal)
		}
	case compiler.OpRot3:
		n := len(vm.stack)
		a, b, c := vm.stack[n-3], vm.stack[n-2], vm.stack[n-1]
		vm.stack[n-3], vm.stack[n-2], vm.stack[n-1] = c, a, b
	case compiler.OpRot4:
		n := len(vm.stack)
		a, b, c, d := vm.stack[n-4], vm.stack[n-3], vm.stack[n-2], vm.stack[n-1]
		vm.stack[n-4], vm.stack[n-3], vm.stack[n-2], vm.stack[n-1] = d, a, b, c
	case compiler.OpSetConstLocal:
		slot := readU16(code, f.pc)
		f.pc += 2
		isTDZ := false
		if slot < uint16(len(f.proto.CapturedLocals)) && f.proto.CapturedLocals[slot] && f.locals[slot].IsInternal() {
			isTDZ = vm.arena.BoxGet(f.locals[slot].RefOffset()).IsTDZ()
		} else {
			isTDZ = f.locals[slot].IsTDZ()
		}
		if isTDZ {
			execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
		} else {
			execErr = vm.throwNewError("TypeError", "Assignment to constant variable.")
		}
	case compiler.OpSetConstUpvalue:
		idx := readU16(code, f.pc)
		f.pc += 2
		boxRef := vm.arena.ValueArrayGet(f.uvOff, uint32(idx))
		if vm.arena.BoxGet(boxRef.RefOffset()).IsTDZ() {
			execErr = vm.throwNewError("ReferenceError", "Cannot access variable before initialization")
		} else {
			execErr = vm.throwNewError("TypeError", "Assignment to constant variable.")
		}
	case compiler.OpDeclareGlobal:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		val := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
		if val.IsUndefined() {
			if !vm.arena.ObjectHas(globalOff, nameOff) {
				po := len(vm.pinOffs)
				vm.pinOffs = append(vm.pinOffs, globalOff, nameOff)
				ext, err := vm.isExtensibleVal(value.ObjectRef(globalOff))
				globalOff = vm.pinOffs[po]
				nameOff = vm.pinOffs[po+1]
				vm.pinOffs = vm.pinOffs[:po]
				if err != nil {
					execErr = err
				} else if !ext {
					execErr = vm.throwNewError("TypeError", "Cannot declare global variable on non-extensible global object")
				} else {
					execErr = vm.objectDefineProp(globalOff, nameOff, value.Undefined(), arena.PropFlagWritable|arena.PropFlagEnumerable)
				}
			}
		} else {
			_, curFl, hasOwn := vm.arena.ObjectGetEntry(globalOff, nameOff)
			if !hasOwn {
				po := len(vm.pinOffs)
				pv := len(vm.pinVals)
				vm.pinOffs = append(vm.pinOffs, globalOff, nameOff)
				vm.pinVals = append(vm.pinVals, val)
				ext, err := vm.isExtensibleVal(value.ObjectRef(globalOff))
				globalOff = vm.pinOffs[po]
				nameOff = vm.pinOffs[po+1]
				val = vm.pinVals[pv]
				vm.pinOffs = vm.pinOffs[:po]
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					execErr = err
				} else if !ext {
					execErr = vm.throwNewError("TypeError", "Cannot declare global function on non-extensible global object")
				} else {
					execErr = vm.objectDefineProp(globalOff, nameOff, val, arena.PropFlagWritable|arena.PropFlagEnumerable)
				}
			} else if (curFl&arena.PropFlagConfigurable) != 0 || ((curFl&arena.PropFlagAccessor) == 0 && (curFl&arena.PropFlagWritable) != 0 && (curFl&arena.PropFlagEnumerable) != 0) {
				execErr = vm.objectDefineProp(globalOff, nameOff, val, arena.PropFlagWritable|arena.PropFlagEnumerable)
			} else {
				execErr = vm.throwNewError("TypeError", fmt.Sprintf("Cannot redeclare global property %s", vm.arena.ReadString(nameOff)))
			}
		}
	case compiler.OpGetElemKeep:
		key := vm.stack[len(vm.stack)-1]
		obj := vm.stack[len(vm.stack)-2]
		if obj.IsNull() || obj.IsUndefined() {
			execErr = vm.throwNewError("TypeError", "Cannot read properties of null or undefined")
			break
		}
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, obj)
		ka, err := vm.propKeyAtom(key)
		obj = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			execErr = err
			break
		}
		propKey := vm.keyAtomToValue(ka)
		vm.stack[len(vm.stack)-1] = propKey
		res, err := vm.getElem(obj, propKey)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, res)
		}
	case compiler.OpDeleteProp:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		obj := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		ok, err := vm.deletePropertyAtom(obj, nameOff)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.Bool(ok))
		}
	case compiler.OpDeleteElem:
		key := vm.stack[len(vm.stack)-1]
		obj := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		ok, err := vm.deleteElem(obj, key)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.Bool(ok))
		}
	case compiler.OpArraySpread:
		iterSrc := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		arrIdx := len(vm.stack) - 1
		execErr = vm.spreadIntoArray(arrIdx, iterSrc)
	case compiler.OpObjectSpread:
		src := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		dstIdx := len(vm.stack) - 1
		execErr = vm.spreadIntoObject(dstIdx, src)
	case compiler.OpDefineMethod:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		fnVal := vm.stack[len(vm.stack)-1]
		objVal := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-1]
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		if !vm.isInternalKeyAtom(nameOff) {
			execErr = vm.objectDefineProp(objVal.RefOffset(), nameOff, fnVal, arena.PropFlagDefault)
		}
	case compiler.OpSetProto:
		protoVal := vm.stack[len(vm.stack)-1]
		objVal := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-1]
		if protoVal.IsObject() || protoVal.IsNull() {
			_, execErr = vm.setPrototypeOfBool(objVal, protoVal)
		}
	case compiler.OpExp:
		n := len(vm.stack)
		a, b := vm.stack[n-2], vm.stack[n-1]
		if a.IsNumber() && b.IsNumber() {
			vm.stack[n-2] = value.NumberOrInt32(jsPow(a.AsFloat64(), b.AsFloat64()))
			vm.stack = vm.stack[:n-1]
		} else {
			vm.stack = vm.stack[:n-2]
			if res, err := vm.execArithSlow(op, a, b); err != nil {
				execErr = err
			} else {
				vm.stack = append(vm.stack, res)
			}
		}
	case compiler.OpPos:
		av := vm.stack[len(vm.stack)-1]
		if av.IsObject() {
			av, execErr = vm.toPrimitive(av, "number")
			if execErr != nil {
				break
			}
		}
		if av.IsBigInt() {
			execErr = vm.throwNewError("TypeError", "Cannot convert a BigInt value to a number")
		} else if af, err := vm.toNumberVal(av); err != nil {
			execErr = err
		} else {
			vm.stack[len(vm.stack)-1] = value.NumberOrInt32(af)
		}
	case compiler.OpBitNot:
		av := vm.stack[len(vm.stack)-1]
		av, execErr = vm.toNumeric(av)
		if execErr != nil {
			break
		}
		if av.IsBigInt() {
			res, err := vm.opBigIntBitNot(av)
			if err != nil {
				execErr = err
			} else {
				vm.stack[len(vm.stack)-1] = res
			}
		} else {
			vm.stack[len(vm.stack)-1] = value.Int32(^vm.toInt32(av))
		}
	case compiler.OpTypeof:
		a := vm.stack[len(vm.stack)-1]
		sOff, err := vm.internString(vm.typeofVal(a))
		if err != nil {
			execErr = err
		} else {
			vm.stack[len(vm.stack)-1] = value.StringRef(sOff)
		}
	case compiler.OpInstanceof:
		rhs := vm.stack[len(vm.stack)-1]
		lhs := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		ok, err := vm.instanceofVal(lhs, rhs)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.Bool(ok))
		}
	case compiler.OpIn:
		rhs := vm.stack[len(vm.stack)-1]
		lhs := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		ok, err := vm.opIn(lhs, rhs)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.Bool(ok))
		}
	case compiler.OpVoid:
		vm.stack[len(vm.stack)-1] = value.Undefined()
	case compiler.OpPushTry:
		catchRel := readI32(code, f.pc)
		finRel := readI32(code, f.pc+4)
		f.pc += 8
		catchPC := -1
		if catchRel != 0 {
			catchPC = f.pc + int(catchRel)
		}
		finPC := -1
		if finRel != 0 {
			finPC = f.pc + int(finRel)
		}
		vm.tryStack = append(vm.tryStack, tryHandler{
			frameIdx:  frameIdx,
			sp:        len(vm.stack),
			catchPC:   catchPC,
			finallyPC: finPC,
		})
	case compiler.OpPopTry:
		if len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx == frameIdx {
			vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
		}
	case compiler.OpAddDisposableResource:
		async := readU16(code, f.pc) != 0
		f.pc += 2
		execErr = vm.execAddDisposableResource(async)
	case compiler.OpDisposeResources, compiler.OpBeginDisposeAsync, compiler.OpDisposeNext:
		rel := readI32(code, f.pc)
		f.pc += 4
		execErr = vm.execScopeDisposal(op, frameIdx, f.pc+int(rel))
	case compiler.OpDisposeRejected:
		execErr = vm.execDisposeRejected()
	case compiler.OpEndFinally, compiler.OpEndFinallyOverride:
		rel := readI32(code, f.pc)
		f.pc += 4
		thisFinallyPC := f.pc + int(rel)
		if op == compiler.OpEndFinallyOverride {
			supersededPC := thisFinallyPC
			thisFinallyPC = f.pc - op.InstSize()
			if n := len(vm.pending); n >= 2 {
				top, below := vm.pending[n-1], vm.pending[n-2]
				if top.frameIdx == frameIdx && top.finallyPC == thisFinallyPC &&
					below.frameIdx == frameIdx && below.finallyPC == supersededPC {
					vm.pending[n-2] = top
					vm.pending = vm.pending[:n-1]
				}
			}
		}
		if len(vm.pending) > 0 {
			top := vm.pending[len(vm.pending)-1]
			if top.frameIdx == frameIdx && top.finallyPC == thisFinallyPC {
				vm.pending = vm.pending[:len(vm.pending)-1]
				switch top.kind {
				case compReturn:
					done, val, err := vm.handleReturn(stopDepth, top.val)
					if err != nil {
						execErr = err
					} else if done {
						return true, val, nil
					}
				case compThrow:
					execErr = jsThrowSignal{val: top.val}
				case compJump:
					vm.handleUnwindJump(frameIdx, top.remainingTries, top.stackPops, top.targetPC)
				}
			}
		}
	case compiler.OpUnwindJump:
		tryCount := int(readU16(code, f.pc))
		stackPops := int(readU16(code, f.pc+2))
		rel := readI32(code, f.pc+4)
		f.pc += 8
		targetPC := f.pc + int(rel)
		vm.handleUnwindJump(frameIdx, tryCount, stackPops, targetPC)
	case compiler.OpPopPending:
		rel := readI32(code, f.pc)
		f.pc += 4
		thisFinallyPC := f.pc + int(rel)
		if len(vm.pending) > 0 {
			top := vm.pending[len(vm.pending)-1]
			if top.frameIdx == frameIdx && top.finallyPC == thisFinallyPC {
				vm.pending = vm.pending[:len(vm.pending)-1]
			}
		}
	case compiler.OpTailCall, compiler.OpTailCallWithThis, compiler.OpTailCallMethod, compiler.OpTailCallSpread:
		execErr = vm.execTailCall(op, frameIdx, code)
	case compiler.OpCallSpread:
		argsArr := vm.stack[len(vm.stack)-1]
		thisVal := vm.stack[len(vm.stack)-2]
		callee := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-3]
		args, spreadErr := vm.extractSpreadArgs(argsArr)
		if spreadErr != nil {
			execErr = spreadErr
		} else {
			execErr = vm.invokeCallable(callee, thisVal, args, false)
		}
	case compiler.OpNewSpread:
		argsArr := vm.stack[len(vm.stack)-1]
		ctor := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		args, spreadErr := vm.extractSpreadArgs(argsArr)
		if spreadErr != nil {
			execErr = spreadErr
		} else {
			execErr = vm.invokeCallable(ctor, value.Undefined(), args, true)
		}
	case compiler.OpNewTarget:
		vm.stack = append(vm.stack, f.newTarget)
	case compiler.OpThrowRefErr:
		execErr = vm.throwNewError("ReferenceError", "Unsupported reference to 'super'")
	case compiler.OpCopyParamVars:
		for _, cp := range f.proto.ParamToBodyCopies {
			val := f.locals[cp.ParamSlot]
			if int(cp.ParamSlot) < len(f.proto.CapturedLocals) && f.proto.CapturedLocals[cp.ParamSlot] && val.IsInternal() {
				val = vm.arena.BoxGet(val.RefOffset())
			}
			if int(cp.BodySlot) < len(f.proto.CapturedLocals) && f.proto.CapturedLocals[cp.BodySlot] && f.locals[cp.BodySlot].IsInternal() {
				vm.arena.BoxSet(f.locals[cp.BodySlot].RefOffset(), val)
			} else {
				f.locals[cp.BodySlot] = val
			}
		}
	case compiler.OpGetAsyncIter:
		iterable := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		itVal, err := vm.createAsyncIterator(iterable)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, itVal)
		}
	case compiler.OpAsyncIterNext:
		itVal := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		promVal, err := vm.asyncIterNext(itVal)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, promVal)
		}
	case compiler.OpToString:
		v := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		s, err := vm.toStringVal(v)
		if err != nil {
			execErr = err
		} else if sOff, err := vm.allocString(s); err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.StringRef(sOff))
		}
	case compiler.OpImportDynamic:
		optsVal := vm.stack[len(vm.stack)-1]
		specVal := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		referrer := vm.frameModuleID(f)
		pVal, err := vm.opImportCall(specVal, optsVal, referrer, compiler.ImportPhaseEval)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, pVal)
		}
	case compiler.OpImportDefer:
		optsVal := vm.stack[len(vm.stack)-1]
		specVal := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		referrer := vm.frameModuleID(f)
		pVal, err := vm.opImportCall(specVal, optsVal, referrer, compiler.ImportPhaseDefer)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, pVal)
		}
	case compiler.OpImportSource:
		optsVal := vm.stack[len(vm.stack)-1]
		specVal := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		referrer := vm.frameModuleID(f)
		pVal, err := vm.opImportCall(specVal, optsVal, referrer, compiler.ImportPhaseSource)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, pVal)
		}
	case compiler.OpImportMeta:
		metaVal, err := vm.opImportMeta(vm.frameModuleID(f))
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, metaVal)
		}
	case compiler.OpForInInit:
		obj := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		itVal, err := vm.forInInit(obj)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, itVal)
		}
	case compiler.OpForInNext:
		itVal := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		key, done, err := vm.iterNext(itVal)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, key, value.Bool(done))
		}

	// ---- Phase-4 Coroutines & Async ----
	case compiler.OpAwait:
		awaitedVal := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		done, res, err := vm.execAwait(stopDepth, awaitedVal)
		if err != nil {
			return true, value.Undefined(), err
		} else if done {
			return true, res, nil
		}
	case compiler.OpYield:
		yieldedVal := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		return true, value.Undefined(), vm.execYield(yieldedVal)
	case compiler.OpGenStart:
		return true, value.Undefined(), genStartSignal{}
	case compiler.OpIterCloseAbrupt:
		iterVal := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		execErr = vm.iterClose(iterVal, true)
	case compiler.OpSetFuncName:
		cidx := readU16(code, f.pc)
		f.pc += 2
		val := vm.stack[len(vm.stack)-1]
		nameStr := f.proto.Consts[cidx].Str
		execErr = vm.setAnonymousFuncName(val, nameStr)
	case compiler.OpSetFuncNameKey:
		val := vm.stack[len(vm.stack)-1]
		key := vm.stack[len(vm.stack)-2]
		nameStr := ""
		if key.IsString() {
			nameStr = vm.arena.ReadString(key.RefOffset())
		} else if key.IsSymbol() {
			if desc, ok := vm.symbolDescriptionString(key.RefOffset()); ok {
				nameStr = "[" + desc + "]"
			}
		}
		if nameStr != "" {
			execErr = vm.setAnonymousFuncName(val, nameStr)
		}
	case compiler.OpObjectRest:
		exclArr := vm.stack[len(vm.stack)-1]
		srcObj := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		res, err := vm.objectRestCopy(srcObj, exclArr)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, res)
		}
	case compiler.OpRequireObj:
		v := vm.stack[len(vm.stack)-1]
		if v.IsNull() || v.IsUndefined() {
			execErr = vm.throwNewError("TypeError", "Cannot destructure undefined or null")
		}

	case compiler.OpBuildTemplate:
		slotIdx := readU16(code, f.pc)
		f.pc += 2
		segCount := int(readU16(code, f.pc))
		f.pc += 2
		base := len(vm.stack) - segCount*2
		cookedOff, err := vm.allocArray(uint32(segCount))
		if err != nil {
			execErr = err
			break
		}
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, cookedOff, arena.NullOffset, arena.NullOffset)
		rawOff, err := vm.allocArray(uint32(segCount))
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			execErr = err
			break
		}
		vm.pinOffs[po+1] = rawOff
		for i := 0; i < segCount; i++ {
			if _, err := vm.arrayPush(vm.pinOffs[po], vm.stack[base+2*i]); err != nil {
				execErr = err
				break
			}
			if _, err := vm.arrayPush(vm.pinOffs[po+1], vm.stack[base+2*i+1]); err != nil {
				execErr = err
				break
			}
		}
		if execErr != nil {
			vm.pinOffs = vm.pinOffs[:po]
			break
		}
		rawAtom, err := vm.internString("raw")
		if err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			execErr = err
			break
		}
		vm.pinOffs[po+2] = rawAtom
		vm.arena.SetCellFlags(vm.pinOffs[po+1], vm.arena.CellFlagsOf(vm.pinOffs[po+1])|objFlagFrozen)
		if err := vm.objectDefineProp(vm.pinOffs[po], vm.pinOffs[po+2], value.ObjectRef(vm.pinOffs[po+1]), 0); err != nil {
			vm.pinOffs = vm.pinOffs[:po]
			execErr = err
			break
		}
		cookedOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
		vm.arena.SetCellFlags(cookedOff, vm.arena.CellFlagsOf(cookedOff)|objFlagFrozen)
		vm.stack = vm.stack[:base]
		tplVal := value.ObjectRef(cookedOff)
		vm.arena.ValueArraySet(f.constsOff, uint32(slotIdx), tplVal)
		vm.stack = append(vm.stack, tplVal)

	case compiler.OpToPropertyKey:
		v := vm.stack[len(vm.stack)-1]
		var ka uint32
		var err error
		if v.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, v)
			ka, err = vm.propKeyAtom(v)
			vm.pinVals = vm.pinVals[:pv]
		} else {
			ka, err = vm.propKeyAtom(v)
		}
		if err != nil {
			execErr = err
			break
		}
		vm.stack[len(vm.stack)-1] = vm.keyAtomToValue(ka)
	case compiler.OpYieldStar:
		iterable := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		err := vm.execYieldStar(iterable)
		if err != nil {
			var ys genYieldSignal
			if errors.As(err, &ys) {
				return true, value.Undefined(), err
			}
			execErr = err
		}

	// ---- Phase A1: Descriptors, Accessors, Classes, Super & Private Members ----
	case compiler.OpDefineAccessor:
		flBits := readU16(code, f.pc)
		f.pc += 2
		fnVal := vm.stack[len(vm.stack)-1]
		key := vm.stack[len(vm.stack)-2]
		obj := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-2] // leave obj on stack
		execErr = vm.execDefineAccessor(obj, key, fnVal, flBits)

	case compiler.OpSetupClass:
		flBits := readU16(code, f.pc)
		f.pc += 2
		hasSuper := (flBits & 1) != 0
		var superVal value.Value = value.Undefined()
		var ctorVal value.Value
		if hasSuper {
			superVal = vm.stack[len(vm.stack)-1]
			ctorVal = vm.stack[len(vm.stack)-2]
			vm.stack = vm.stack[:len(vm.stack)-2]
		} else {
			ctorVal = vm.stack[len(vm.stack)-1]
			vm.stack = vm.stack[:len(vm.stack)-1]
		}
		ctorOut, protoOut, err := vm.execSetupClass(ctorVal, superVal, hasSuper)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, ctorOut, protoOut)
		}

	case compiler.OpSuperCall:
		argc := int(readU16(code, f.pc))
		f.pc += 2
		base := len(vm.stack) - argc
		var args []value.Value
		if argc > 0 {
			args = make([]value.Value, argc)
			copy(args, vm.stack[base:])
		}
		vm.stack = vm.stack[:base]
		res, err := vm.execSuperCall(frameIdx, args)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, res)
		}

	case compiler.OpSuperCallSpread:
		argsArr := vm.stack[len(vm.stack)-1]
		vm.stack = vm.stack[:len(vm.stack)-1]
		args, spreadErr := vm.extractSpreadArgs(argsArr)
		if spreadErr != nil {
			execErr = spreadErr
		} else {
			res, err := vm.execSuperCall(frameIdx, args)
			if err != nil {
				execErr = err
			} else {
				vm.stack = append(vm.stack, res)
			}
		}

	case compiler.OpSuperGetProp:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		recv := vm.stack[len(vm.stack)-1]
		home := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		res, err := vm.execSuperGet(home, recv, nameOff)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, res)
		}

	case compiler.OpSuperGetElem:
		key := vm.stack[len(vm.stack)-1]
		recv := vm.stack[len(vm.stack)-2]
		home := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-3]
		if !home.IsObject() {
			execErr = vm.throwNewError("TypeError", "Cannot read properties of null (super)")
			break
		}
		superProto := vm.protoOf(home.RefOffset())
		if superProto == arena.NullOffset {
			execErr = vm.throwNewError("TypeError", "Cannot read properties of null (super)")
			break
		}
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, superProto)
		vm.pinVals = append(vm.pinVals, recv)
		keyAtom, err := vm.propKeyAtom(key)
		superProto = vm.pinOffs[po]
		recv = vm.pinVals[pv]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			execErr = err
		} else {
			res, err := vm.execSuperGetFromProto(superProto, recv, keyAtom)
			if err != nil {
				execErr = err
			} else {
				vm.stack = append(vm.stack, res)
			}
		}

	case compiler.OpSuperSetProp:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		val := vm.stack[len(vm.stack)-1]
		recv := vm.stack[len(vm.stack)-2]
		home := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-3]
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		var err error
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err = vm.execSuperSet(home, recv, nameOff, val)
			val = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
		} else {
			err = vm.execSuperSet(home, recv, nameOff, val)
		}
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, val)
		}

	case compiler.OpSuperSetElem:
		val := vm.stack[len(vm.stack)-1]
		key := vm.stack[len(vm.stack)-2]
		recv := vm.stack[len(vm.stack)-3]
		home := vm.stack[len(vm.stack)-4]
		vm.stack = vm.stack[:len(vm.stack)-4]
		if !home.IsObject() {
			execErr = vm.throwNewError("TypeError", "Cannot set properties of null (super)")
			break
		}
		superProto := vm.protoOf(home.RefOffset())
		if superProto == arena.NullOffset {
			execErr = vm.throwNewError("TypeError", "Cannot set properties of null (super)")
			break
		}
		po := len(vm.pinOffs)
		pv := len(vm.pinVals)
		vm.pinOffs = append(vm.pinOffs, superProto)
		vm.pinVals = append(vm.pinVals, recv, val)
		keyAtom, err := vm.propKeyAtom(key)
		superProto = vm.pinOffs[po]
		recv = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		vm.pinOffs = vm.pinOffs[:po]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			execErr = err
		} else {
			pv2 := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err = vm.execSuperSetFromProto(superProto, recv, keyAtom, val)
			val = vm.pinVals[pv2]
			vm.pinVals = vm.pinVals[:pv2]
			if err != nil {
				execErr = err
			} else {
				vm.stack = append(vm.stack, val)
			}
		}

	case compiler.OpNewPrivateSym:
		nameIdx := readU16(code, f.pc)
		f.pc += 2
		nameOff := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		symOff, err := vm.allocSymbol(nameOff, arena.SymFlagHasDesc|arena.SymFlagPrivate)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, value.SymbolRef(symOff))
		}

	case compiler.OpDefinePrivateField:
		flBits := readU16(code, f.pc)
		f.pc += 2
		val := vm.stack[len(vm.stack)-1]
		privSym := vm.stack[len(vm.stack)-2]
		obj := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-3]
		execErr = vm.execDefinePrivateField(obj, privSym, val, flBits)

	case compiler.OpGetPrivate:
		privSym := vm.stack[len(vm.stack)-1]
		obj := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		res, err := vm.execGetPrivate(obj, privSym)
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, res)
		}

	case compiler.OpSetPrivate:
		val := vm.stack[len(vm.stack)-1]
		privSym := vm.stack[len(vm.stack)-2]
		obj := vm.stack[len(vm.stack)-3]
		vm.stack = vm.stack[:len(vm.stack)-3]
		var err error
		if val.IsRef() {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, val)
			err = vm.execSetPrivate(obj, privSym, val)
			val = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
		} else {
			err = vm.execSetPrivate(obj, privSym, val)
		}
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, val)
		}

	case compiler.OpHasPrivate:
		obj := vm.stack[len(vm.stack)-1]
		privSym := vm.stack[len(vm.stack)-2]
		vm.stack = vm.stack[:len(vm.stack)-2]
		if !obj.IsObject() {
			execErr = vm.throwNewError("TypeError", "Cannot use 'in' operator to search for private field in non-object")
		} else {
			ck := vm.arena.CellKindOf(obj.RefOffset())
			var has bool
			if ck == arena.KindProxy {
				bagOff := vm.getProxyPrivBag(obj.RefOffset())
				has = bagOff != arena.NullOffset && vm.arena.ObjectHas(bagOff, privSym.RefOffset())
			} else {
				has = vm.arena.ObjectHas(obj.RefOffset(), privSym.RefOffset())
			}
			vm.stack = append(vm.stack, value.Bool(has))
		}

	case compiler.OpDecoratorMetadata:
		base := len(vm.stack) - 1
		out, err := vm.newDecoratorMetadata(vm.stack[base])
		if err != nil {
			execErr = err
		} else {
			vm.stack[base] = out
		}

	case compiler.OpPublishDecoratorMetadata:
		base := len(vm.stack) - 2
		execErr = vm.publishDecoratorMetadata(vm.stack[base], vm.stack[base+1])
		vm.stack = vm.stack[:base]

	case compiler.OpApplyDecorators:
		flags := readU16(code, f.pc)
		f.pc += 2
		base := len(vm.stack) - 5
		out, err := vm.applyDecorators(flags, vm.stack[base], vm.stack[base+1], vm.stack[base+2], vm.stack[base+3], vm.stack[base+4])
		vm.stack = vm.stack[:base]
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, out)
		}

	case compiler.OpDecoratorAddInitializer:
		base := len(vm.stack) - 2
		execErr = vm.decoratorAddInitializer(vm.stack[base], vm.stack[base+1])
		vm.stack = vm.stack[:base]

	case compiler.OpRunDecoratorInitializers:
		base := len(vm.stack) - 2
		_, execErr = vm.runDecoratorInitializers(vm.stack[base], vm.stack[base+1], value.Undefined(), false)
		vm.stack = vm.stack[:base]

	case compiler.OpTransformDecoratedValue:
		base := len(vm.stack) - 3
		out, err := vm.runDecoratorInitializers(vm.stack[base+1], vm.stack[base+2], vm.stack[base], true)
		vm.stack = vm.stack[:base]
		if err != nil {
			execErr = err
		} else {
			vm.stack = append(vm.stack, out)
		}

	default:
		return true, value.Undefined(), fmt.Errorf("%w: unknown opcode 0x%02x", libcm.ErrRuntime, uint8(op))
	}

	return false, value.Undefined(), execErr
}

// handleUnwindJump unwinds remainingTries tryHandlers for a break/continue
// jumping to targetPC, executing each intervening finally block in inner-to-outer
// order before popping outerStackPops and committing the jump.
func (vm *VM) handleUnwindJump(frameIdx int, remainingTries int, stackPops int, targetPC int) {
	f := &vm.frames[frameIdx]
	for remainingTries > 0 && len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx == frameIdx {
		h := vm.tryStack[len(vm.tryStack)-1]
		vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
		remainingTries--
		vm.stack = vm.stack[:h.sp]
		if h.finallyPC >= 0 {
			vm.pending = append(vm.pending, pendingCompletion{
				frameIdx:       frameIdx,
				finallyPC:      h.finallyPC,
				kind:           compJump,
				targetPC:       targetPC,
				remainingTries: remainingTries,
				stackPops:      stackPops,
			})
			f.pc = h.finallyPC
			return
		}
	}
	if stackPops > 0 && len(vm.stack) >= stackPops {
		vm.stack = vm.stack[:len(vm.stack)-stackPops]
	}
	f.pc = targetPC
}

// handleReturn handles OpReturn / OpReturnUndef, running any pending `finally` blocks
// in the current frame before actually popping the frame.
func (vm *VM) handleReturn(stopDepth int, retVal value.Value) (done bool, result value.Value, err error) {
	frameIdx := len(vm.frames) - 1
	f := &vm.frames[frameIdx]

	// Check for an active tryHandler with a finally block in this frame.
	for len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx == frameIdx {
		h := vm.tryStack[len(vm.tryStack)-1]
		vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
		if h.finallyPC >= 0 {
			vm.stack = vm.stack[:h.sp]
			vm.pending = append(vm.pending, pendingCompletion{
				frameIdx:  frameIdx,
				finallyPC: h.finallyPC,
				kind:      compReturn,
				val:       retVal,
			})
			f.pc = h.finallyPC
			return false, value.Undefined(), nil
		}
	}

	// Discard any pending completions belonging to this frame (e.g. return inside finally overrides prior throw/return).
	for len(vm.pending) > 0 && vm.pending[len(vm.pending)-1].frameIdx == frameIdx {
		vm.pending = vm.pending[:len(vm.pending)-1]
	}

	isNew := f.isNew
	isDerived := f.proto.IsDerivedCtor
	newObj := f.newObj
	if f.tailNewObj.IsObject() {
		newObj = f.tailNewObj
	}
	thisVal := f.thisVal
	suspendID := f.suspendID
	baseSP := f.baseSP
	if f.baseLP >= 0 {
		vm.localsBuf = vm.localsBuf[:f.baseLP]
	}
	vm.frames = vm.frames[:frameIdx]
	vm.stack = vm.stack[:baseSP]

	// For `new fn(...)`, if return value is not an object/closure/array, return the constructed newObj.
	// Checked after popping the constructor frame so [[Construct]] errors cannot be caught inside the constructor.
	if isNew && !retVal.IsObject() {
		if isDerived {
			if !retVal.IsUndefined() {
				return false, value.Undefined(), vm.throwNewError("TypeError", "Derived constructors may only return object or undefined")
			}
			boundThis := thisVal
			if newObj.IsInternal() {
				boundThis = vm.arena.BoxGet(newObj.RefOffset())
			}
			if boundThis.IsTDZ() {
				return false, value.Undefined(), vm.throwNewError("ReferenceError", "Must call super constructor in derived class before accessing 'this' or returning from derived constructor")
			}
			retVal = boundThis
		} else {
			retVal = newObj
		}
	}

	if suspendID >= 0 && int(suspendID) < len(vm.suspended) {
		sf := vm.suspended[suspendID]
		if sf.Kind == SuspendAsync {
			pid, initial := sf.PromiseID, sf.InitialCall
			// Keep a tombstone until resolution returns: a then getter may
			// execute JS and allocate more async frames in the meantime.
			vm.clearSuspendedState(sf)
			err := vm.resolvePromise(pid, retVal)
			if err != nil {
				return false, value.Undefined(), err
			}
			vm.recycleAsyncFrame(sf)
			if initial {
				pVal := value.ObjectRef(vm.promiseAt(pid).objOff)
				if len(vm.frames) == stopDepth {
					return true, pVal, nil
				}
				vm.stack = append(vm.stack, pVal)
				return false, value.Undefined(), nil
			}
			return true, value.Undefined(), nil
		}
		if sf.Kind == SuspendGenerator {
			vm.clearSuspendedState(sf)
			return true, retVal, nil
		}
		if sf.Kind == SuspendAsyncGenerator {
			reqPID := sf.PromiseID
			genObj := sf.DelegatedIter
			sf.PromiseID = -1
			vm.clearSuspendedState(sf)
			uGen := vm.pinVal(&genObj)
			resObj, err := vm.makeIterResult(retVal, true)
			uGen()
			if err != nil {
				return false, value.Undefined(), err
			}
			if reqPID >= 0 {
				vm.fulfillPromise(reqPID, resObj)
			}
			if err := vm.drainAsyncGenQueueObj(genObj, sf); err != nil {
				return false, value.Undefined(), err
			}
			return true, value.Undefined(), nil
		}
	}

	if len(vm.frames) == stopDepth {
		return true, retVal, nil
	}
	vm.stack = append(vm.stack, retVal)
	return false, value.Undefined(), nil
}

// handleThrowEx unwinds tryStack and frames up to stopDepth searching for a catch or finally handler,
// or an async function frame boundary (which rejects its returned Promise instead of throwing).
// Returns (caught, settled, settledVal):
//   - caught=true: execution should continue in runLoop (either inside catch/finally or after pushing rejected Promise to caller).
//   - settled=true: async frame at stopDepth absorbed the throw into its Promise; runLoop should return (settledVal, nil).
func (vm *VM) handleThrowEx(stopDepth int, thrown value.Value) (bool, bool, value.Value) {
	for len(vm.frames) > stopDepth {
		frameIdx := len(vm.frames) - 1
		f := &vm.frames[frameIdx]

		for len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx == frameIdx {
			h := vm.tryStack[len(vm.tryStack)-1]
			if h.catchPC >= 0 {
				// Enter catch block. Keep handler on tryStack with catchPC = -1
				// so OpPopTry at catch exit (or throw/return/break inside catch)
				// maintains a uniform tryStack invariant.
				vm.stack = vm.stack[:h.sp]
				vm.stack = append(vm.stack, thrown)
				f.pc = h.catchPC
				vm.tryStack[len(vm.tryStack)-1].catchPC = -1
				return true, false, value.Undefined()
			}
			// No catchPC (either try-finally or throw inside catch block).
			vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
			if h.finallyPC >= 0 {
				vm.stack = vm.stack[:h.sp]
				vm.pending = append(vm.pending, pendingCompletion{
					frameIdx:  frameIdx,
					finallyPC: h.finallyPC,
					kind:      compThrow,
					val:       thrown,
				})
				f.pc = h.finallyPC
				return true, false, value.Undefined()
			}
		}

		// Unwind this frame.
		for len(vm.pending) > 0 && vm.pending[len(vm.pending)-1].frameIdx == frameIdx {
			vm.pending = vm.pending[:len(vm.pending)-1]
		}
		suspendID := f.suspendID
		baseSP := f.baseSP
		if f.baseLP >= 0 {
			vm.localsBuf = vm.localsBuf[:f.baseLP]
		}
		vm.frames = vm.frames[:frameIdx]
		vm.stack = vm.stack[:baseSP]

		if suspendID >= 0 && int(suspendID) < len(vm.suspended) {
			sf := vm.suspended[suspendID]
			if sf.Kind == SuspendAsync {
				pid, initial := sf.PromiseID, sf.InitialCall
				vm.recycleAsyncFrame(sf)
				vm.rejectPromise(pid, thrown)
				if initial {
					pVal := value.ObjectRef(vm.promiseAt(pid).objOff)
					if len(vm.frames) == stopDepth {
						return false, true, pVal
					}
					vm.stack = append(vm.stack, pVal)
					return true, false, value.Undefined()
				}
				return false, true, value.Undefined()
			}
			if sf.Kind == SuspendGenerator {
				vm.clearSuspendedState(sf)
			}
			if sf.Kind == SuspendAsyncGenerator {
				reqPID := sf.PromiseID
				genObj := sf.DelegatedIter
				sf.PromiseID = -1
				vm.clearSuspendedState(sf)
				uGen := vm.pinVal(&genObj)
				if reqPID >= 0 {
					vm.rejectPromise(reqPID, thrown)
				}
				_ = vm.drainAsyncGenQueueObj(genObj, sf)
				uGen()
				return false, true, value.Undefined()
			}
		}
	}
	return false, false, value.Undefined()
}

// tryReboxIncJump fuses the standard captured for-let update sequence
// (OpReboxLocal(s) + OpGetLocal(s) + OpToNumeric + OpDup + OpUnitInc + OpSetLocal(s) + OpPop + OpPop + OpJump(rel))
// into a single int32 BoxCell allocation and jump with exact fuel & safepoint checks.
func (vm *VM) tryReboxIncJump(code []byte, pc int, slot uint16, locals []value.Value, oldBoxOff uint32) (int, bool) {
	b := code[pc : pc+16]
	if (uint16(b[2])<<8|uint16(b[1])) != slot ||
		compiler.Opcode(b[3]) != compiler.OpToNumeric ||
		compiler.Opcode(b[4]) != compiler.OpDup ||
		compiler.Opcode(b[5]) != compiler.OpUnitInc ||
		compiler.Opcode(b[6]) != compiler.OpSetLocal ||
		(uint16(b[8])<<8|uint16(b[7])) != slot ||
		compiler.Opcode(b[9]) != compiler.OpPop ||
		compiler.Opcode(b[10]) != compiler.OpPop {
		return 0, false
	}
	curVal := vm.arena.BoxGet(oldBoxOff)
	if !curVal.IsInt32() {
		return 0, false
	}
	n := curVal.AsInt32()
	if n >= math.MaxInt32 {
		return 0, false
	}
	newBox, ok := vm.arena.TryAllocBoxCell(value.Int32(n + 1))
	if !ok {
		return 0, false
	}
	locals[slot] = value.InternalRef(newBox)
	rel := int32(uint32(b[12]) | uint32(b[13])<<8 | uint32(b[14])<<16 | uint32(b[15])<<24)
	return pc + 16 + int(rel), true
}

// tryMakeClosure1 fast-allocates a 1-upvalue local-capture closure without spilling VM loop state.
func (vm *VM) tryMakeClosure1(f *callFrame, childIdx uint16) (value.Value, bool) {
	childProto := f.proto.ChildFuncs[childIdx]
	if len(childProto.Upvalues) != 1 || !childProto.Upvalues[0].IsLocal ||
		(childProto.IsArrow && childProto.NeedsArrowEnv) {
		return value.Undefined(), false
	}
	childProtoID := uint16(f.protoBaseID + childProto.ProtoID)
	te := &vm.hot.tmplCache[childProtoID&63]
	if te.epoch != vm.gcEpoch || te.id != childProtoID || te.tmplOff == arena.NullOffset || te.fnProto == arena.NullOffset {
		return value.Undefined(), false
	}
	clOff, ok := vm.arena.TryAllocClosure1(te.tmplOff, te.fnProto, f.locals[childProto.Upvalues[0].Index])
	if !ok {
		return value.Undefined(), false
	}
	return value.ObjectRef(clOff), true
}

// tryFastCallJS0 pushes a FastInvoke 0-arg JS closure frame without spilling fuel/stepCount.
func (vm *VM) tryFastCallJS0(base int, callee, thisVal value.Value) bool {
	if !callee.IsObject() {
		return false
	}
	cOff := callee.RefOffset()
	if vm.arena.CellKindOf(cOff) != arena.KindClosure {
		return false
	}
	tmplOff, uvOff := vm.arena.ClosureTemplateAndUpvals(cOff)
	protoID := vm.arena.CellFlagsOf(tmplOff)
	proto := vm.protoByID(uint32(protoID))
	if !proto.FastInvoke || (proto.IsArrow && proto.NeedsArrowEnv) ||
		len(vm.frames) >= int(vm.cfg.MaxCallDepth) {
		return false
	}
	constsOff := uint32(arena.NullOffset)
	if len(proto.Consts) > 0 {
		hot := vm.hot
		epoch := vm.gcEpoch
		te := &hot.tmplCache[protoID&63]
		if te.epoch == epoch && te.id == protoID && te.constsOff != arena.NullOffset {
			constsOff = te.constsOff
		} else {
			_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
			if te.epoch != epoch || te.id != protoID {
				te.fnProto = arena.NullOffset
				te.extraSlots = 0xFF
			}
			te.id = protoID
			te.epoch = epoch
			te.tmplOff = tmplOff
			te.constsOff = constsOff
		}
	}
	vm.stack = vm.stack[:base]
	n := len(vm.frames)
	if n < cap(vm.frames) {
		vm.frames = vm.frames[:n+1]
		cf := &vm.frames[n]
		cf.proto = proto
		cf.protoBaseID = uint32(protoID) - proto.ProtoID
		cf.closureOff = cOff
		cf.uvOff = uvOff
		cf.constsOff = constsOff
		cf.pc = 0
		cf.baseSP = base
		cf.baseLP = -1
		cf.locals = nil
		cf.thisVal = thisVal
		cf.isNew = false
		cf.newObj = value.Undefined()
		cf.tailNewObj = value.Undefined()
		cf.newTarget = value.Undefined()
		cf.suspendID = -1
		return true
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       proto,
		protoBaseID: uint32(protoID) - proto.ProtoID,
		closureOff:  cOff,
		uvOff:       uvOff,
		constsOff:   constsOff,
		pc:          0,
		baseSP:      base,
		baseLP:      -1,
		thisVal:     thisVal,
		newObj:      value.Undefined(),
		tailNewObj:  value.Undefined(),
		newTarget:   value.Undefined(),
		suspendID:   -1,
	})
	return true
}

// tryFastArrayPushMethod executes arr.push(arg0) without spilling VM loop state.
func (vm *VM) tryFastArrayPushMethod(constsOff uint32, nameIdx uint16) bool {
	if vm.arrayProtoIndexDirty || vm.restoredFromSnapshot || (vm.prof != nil && vm.prof.mode != ProfileOff) {
		return false
	}
	hot := vm.hot
	if hot.arrPushEpoch != vm.gcEpoch || hot.arrPushProtoEpoch != vm.arena.PrototypeEpoch() ||
		vm.arena.ValueArrayGetRef(constsOff, uint32(nameIdx)) != hot.arrPushAtom {
		return false
	}
	arrProto := hot.arrPushProto
	objProto := hot.methodProtos[0]
	buf := vm.arena.Bytes()
	if leU32(buf[arrProto+arena.ArrProtoOff:]) != objProto || leU32(buf[objProto+arena.ObjProtoOff:]) != arena.NullOffset {
		return false
	}
	base := len(vm.stack) - 2
	recv := vm.stack[base]
	if !recv.IsObject() {
		return false
	}
	newLen, ok := vm.arena.TryPushDenseArray(
		recv.RefOffset(),
		hot.arrPushProto,
		objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable,
		uint32(sparseDenseIndexLimit-1),
		vm.stack[base+1],
	)
	if !ok {
		return false
	}
	vm.stack[base] = value.Int32(int32(newLen))
	vm.stack = vm.stack[:base+1]
	return true
}

// makeClosure allocates a KindClosure for childIdx of the current frame's FuncProto.
func (vm *VM) makeClosure(frameIdx int, childIdx uint16) (value.Value, error) {
	f := &vm.frames[frameIdx]
	childProto := f.proto.ChildFuncs[childIdx]

	// O(1) lookup via compile-time pre-order ProtoID + unit base offset.
	childProtoID := uint16(f.protoBaseID + childProto.ProtoID)

	hot := vm.hot
	te := &hot.tmplCache[childProtoID&63]

	uvCount := uint32(len(childProto.Upvalues))
	extraArrowSlots := uint32(0)
	if childProto.IsArrow && childProto.NeedsArrowEnv {
		if te.epoch == vm.gcEpoch && te.id == childProtoID && te.extraSlots != 0xFF {
			extraArrowSlots = uint32(te.extraSlots)
		} else if f.proto.IsDerivedCtor && f.newObj.IsInternal() {
			extraArrowSlots = 3
		} else if f.proto.IsArrow && f.uvOff != arena.NullOffset && vm.arena.ValueArrayLen(f.uvOff) >= uint32(len(f.proto.Upvalues))+3 {
			extraArrowSlots = 3
		} else {
			extraArrowSlots = 2
		}
	}

	var uvOff uint32
	if uvCount == 1 && extraArrowSlots == 0 && childProto.Upvalues[0].IsLocal {
		var err error
		uvOff, err = vm.allocValueArray(1)
		if err != nil {
			return value.Undefined(), err
		}
		vm.arena.ValueArraySet(uvOff, 0, vm.frames[frameIdx].locals[childProto.Upvalues[0].Index])
	} else if uvCount+extraArrowSlots > 0 {
		var err error
		uvOff, err = vm.allocValueArray(uvCount + extraArrowSlots)
		if err != nil {
			return value.Undefined(), err
		}
		// Refresh f after potential GC.
		f = &vm.frames[frameIdx]
		for i, desc := range childProto.Upvalues {
			if desc.IsLocal {
				vm.arena.ValueArraySet(uvOff, uint32(i), f.locals[desc.Index])
			} else {
				vm.arena.ValueArraySet(uvOff, uint32(i), vm.arena.ValueArrayGet(f.uvOff, uint32(desc.Index)))
			}
		}
		if extraArrowSlots == 3 {
			if f.proto.IsDerivedCtor {
				vm.arena.ValueArraySet(uvOff, uvCount, f.newObj)
				vm.arena.ValueArraySet(uvOff, uvCount+1, f.newTarget)
				vm.arena.ValueArraySet(uvOff, uvCount+2, value.ObjectRef(f.closureOff))
			} else {
				pBase := uint32(len(f.proto.Upvalues))
				vm.arena.ValueArraySet(uvOff, uvCount, vm.arena.ValueArrayGet(f.uvOff, pBase))
				vm.arena.ValueArraySet(uvOff, uvCount+1, f.newTarget)
				vm.arena.ValueArraySet(uvOff, uvCount+2, vm.arena.ValueArrayGet(f.uvOff, pBase+2))
			}
		} else if extraArrowSlots == 2 {
			vm.arena.ValueArraySet(uvOff, uvCount, f.thisVal)
			vm.arena.ValueArraySet(uvOff, uvCount+1, f.newTarget)
		}
	}

	epoch := vm.gcEpoch
	var tmplOff, fnProto uint32
	if te.epoch == epoch && te.id == childProtoID && te.tmplOff != arena.NullOffset && te.fnProto != arena.NullOffset {
		tmplOff = te.tmplOff
		fnProto = te.fnProto
	} else {
		if te.epoch == epoch && te.id == childProtoID && te.tmplOff != arena.NullOffset {
			tmplOff = te.tmplOff
		} else {
			tmplOff = vm.getTemplateOff(childProtoID)
		}
		if childProto.IsAsync && childProto.IsGenerator {
			fnProto = vm.getWellKnown(wkAsyncGeneratorFunctionProto)
		} else if childProto.IsGenerator {
			fnProto = vm.getWellKnown(wkGeneratorFunctionProto)
		} else if childProto.IsAsync {
			fnProto = vm.getWellKnown(wkAsyncFunctionProto)
		} else if hot.fnProtoEpoch == epoch && hot.fnProtoCache != arena.NullOffset {
			fnProto = hot.fnProtoCache
		} else {
			fnProto = vm.arena.GetRoot(arena.RootFunctionProto)
			hot.fnProtoCache = fnProto
			hot.fnProtoEpoch = epoch
		}
		if tmplOff != arena.NullOffset {
			if te.epoch != epoch || te.id != childProtoID {
				te.constsOff = arena.NullOffset
			}
			te.id = childProtoID
			te.epoch = epoch
			te.tmplOff = tmplOff
			te.fnProto = fnProto
			te.extraSlots = uint8(extraArrowSlots)
		}
	}
	clOff, err := vm.allocClosure(tmplOff, uvOff, fnProto)
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(clOff), nil
}

// invokeCallable invokes callee (KindClosure or native KindObject) from bytecode.
// For JS closures, it pushes a frame onto vm.frames (ZERO Go recursion!).
// For native Go functions, it calls the native handler and pushes the result onto vm.stack.
func (vm *VM) invokeJSClosure(off uint32, thisVal value.Value, args []value.Value) error {
	tmplOff, uvOff, _ := vm.arena.ClosureHandles(off)
	protoID := vm.arena.CellFlagsOf(tmplOff)
	proto := vm.protoByID(uint32(protoID))
	if !proto.FastInvoke {
		return vm.invokeJSClosureSlow(proto, protoID, off, tmplOff, thisVal, args)
	}
	if len(vm.frames) >= int(vm.cfg.MaxCallDepth) {
		return vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	constsOff := uint32(arena.NullOffset)
	if len(proto.Consts) > 0 {
		hot := vm.hot
		epoch := vm.gcEpoch
		te := &hot.tmplCache[protoID&63]
		if te.epoch == epoch && te.id == protoID && te.constsOff != arena.NullOffset {
			constsOff = te.constsOff
		} else {
			_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
			if te.epoch != epoch || te.id != protoID {
				te.fnProto = arena.NullOffset
				te.extraSlots = 0xFF
			}
			te.id = protoID
			te.epoch = epoch
			te.tmplOff = tmplOff
			te.constsOff = constsOff
		}
	}
	newTarget := value.Undefined()
	newObj := value.Undefined()
	if proto.IsArrow && proto.NeedsArrowEnv && uvOff != arena.NullOffset {
		uvLen := vm.arena.ValueArrayLen(uvOff)
		uvBase := uint32(len(proto.Upvalues))
		if uvLen >= uvBase+3 {
			thisBoxVal := vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
			if thisBoxVal.IsInternal() {
				newObj = thisBoxVal
				thisVal = vm.arena.BoxGet(thisBoxVal.RefOffset())
			} else {
				thisVal = thisBoxVal
			}
		} else if uvLen >= uvBase+2 {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen > uvBase {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvLen-1)
		}
	}
	n := len(vm.frames)
	if n < cap(vm.frames) {
		vm.frames = vm.frames[:n+1]
		cf := &vm.frames[n]
		cf.proto = proto
		cf.protoBaseID = uint32(protoID) - proto.ProtoID
		cf.closureOff = off
		cf.uvOff = uvOff
		cf.constsOff = constsOff
		cf.pc = 0
		cf.baseSP = len(vm.stack)
		cf.baseLP = -1
		cf.locals = nil
		cf.thisVal = thisVal
		cf.isNew = false
		cf.newObj = newObj
		cf.tailNewObj = value.Undefined()
		cf.newTarget = newTarget
		cf.suspendID = -1
		return nil
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       proto,
		protoBaseID: uint32(protoID) - proto.ProtoID,
		closureOff:  off,
		uvOff:       uvOff,
		constsOff:   constsOff,
		pc:          0,
		baseSP:      len(vm.stack),
		baseLP:      -1,
		thisVal:     thisVal,
		isNew:       false,
		newObj:      newObj,
		newTarget:   newTarget,
		suspendID:   -1,
	})
	return nil
}

func (vm *VM) invokeJSClosureSlow(proto *compiler.FuncProto, protoID uint16, off, tmplOff uint32, thisVal value.Value, args []value.Value) error {
	if proto.IsClassCtor {
		name := proto.Name
		if name == "" {
			name = "<anonymous>"
		}
		return vm.throwNewError("TypeError", fmt.Sprintf("Class constructor %s cannot be invoked without 'new'", name))
	}
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	if proto.IsAsync && proto.IsGenerator {
		genVal, err := vm.startAsyncGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, genVal)
		return nil
	}
	if proto.IsAsync {
		beforeLen := len(vm.frames)
		pid, err := vm.startAsyncFrame(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
		if err != nil {
			return err
		}
		if len(vm.frames) == beforeLen {
			vm.stack = append(vm.stack, value.ObjectRef(vm.promiseAt(pid).objOff))
		}
		return nil
	}
	if proto.IsGenerator {
		genVal, err := vm.startGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, genVal)
		return nil
	}
	frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args, false, value.Undefined())
	if err != nil {
		return err
	}
	vm.frames = append(vm.frames, frame)
	return nil
}

func (vm *VM) invokeNativePinned(off uint32, callee, thisVal value.Value, pinnedArgs []value.Value) error {
	hot := vm.hot
	epoch := vm.gcEpoch
	ne := &hot.nativeCache[(off>>4)&63]
	var nid int
	var special bool
	var fn nativeFn
	if ne.off == off && ne.epoch == epoch {
		nid = int(ne.nid)
		special = ne.special
		fn = ne.fn
	} else {
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return vm.throwNewError("TypeError", "invalid native function")
		}
		nid = int(nidVal.AsInt32())
		entry, ok := vm.nativeAt(nid)
		if !ok {
			return vm.throwNewError("TypeError", "unknown native function")
		}
		id32 := int32(nid)
		special = id32 == vm.boundNativeID ||
			id32 == vm.resolveNativeID || id32 == vm.rejectNativeID ||
			id32 == vm.finallyPassNativeID || id32 == vm.revokeProxyNativeID ||
			id32 == vm.capExecNativeID || id32 == vm.combElemNativeID
		fn = entry.fn
		ne.fn = fn
		ne.off = off
		ne.epoch = epoch
		ne.nid = id32
		ne.special = special
	}
	if special {
		if int32(nid) == vm.boundNativeID {
			return vm.invokeCallableWithNewTarget(callee, thisVal, value.Undefined(), pinnedArgs, false)
		}
		if res, handled, err := vm.invokePromiseInternalNative(int32(nid), off, pinnedArgs); handled {
			if err != nil {
				return err
			}
			vm.stack = append(vm.stack, res)
			return nil
		}
	}
	var res value.Value
	var err error
	if vm.prof == nil || vm.prof.mode == ProfileOff {
		res, err = fn(vm, thisVal, pinnedArgs, false)
	} else {
		entry, _ := vm.nativeAt(nid) // validated on cache fill
		res, err = vm.invokeHostEntryProfiled(entry, thisVal, pinnedArgs, false)
	}
	if err != nil {
		return err
	}
	vm.stack = append(vm.stack, res)
	return nil
}

const maxBoundArgs = 65536

// unwrapBoundFunc iteratively unwraps a chain of Function.prototype.bind wrappers,
// charging fuel per hop and bounding chain length to prevent Go stack overflow.
func (vm *VM) unwrapBoundFunc(callee, thisVal, newTarget value.Value, args []value.Value, isNew bool) (
	target, effThis, effNewTarget value.Value,
	combinedArgs []value.Value,
	unwrapped bool,
	err error,
) {
	cur := callee
	effThis = thisVal
	effNewTarget = newTarget
	maxHops := int(vm.cfg.MaxCallDepth)
	if maxHops < 64 {
		maxHops = 64
	}
	var boundArgArrays []uint32
	totalArgs := len(args)
	hops := 0
	for cur.IsObject() {
		off := cur.RefOffset()
		if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) == 0 {
			break
		}
		nextTarget, hasBound := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget)
		if !hasBound {
			break
		}
		hops++
		if hops > maxHops {
			return value.Undefined(), value.Undefined(), value.Undefined(), nil, false, vm.throwNewError("RangeError", "Maximum call stack size exceeded")
		}
		if err := vm.chargeFuel(1); err != nil {
			return value.Undefined(), value.Undefined(), value.Undefined(), nil, false, err
		}
		bThis, _ := vm.arena.ObjectGet(off, vm.atoms.slotBoundThis)
		effThis = bThis
		if isNew && (effNewTarget.IsUndefined() || effNewTarget == cur) {
			effNewTarget = nextTarget
		}
		bArgsVal, _ := vm.arena.ObjectGet(off, vm.atoms.slotBoundArgs)
		if bArgsVal.IsObject() && vm.arena.CellKindOf(bArgsVal.RefOffset()) == arena.KindArray {
			bn := vm.arena.ArrayLen(bArgsVal.RefOffset())
			if bn > 0 {
				if uint64(totalArgs)+uint64(bn) > maxBoundArgs {
					return value.Undefined(), value.Undefined(), value.Undefined(), nil, false, vm.throwNewError("RangeError", "Maximum bound argument count exceeded")
				}
				boundArgArrays = append(boundArgArrays, bArgsVal.RefOffset())
				totalArgs += int(bn)
			}
		}
		cur = nextTarget
	}
	if hops == 0 {
		return callee, thisVal, newTarget, args, false, nil
	}
	if isNew && !vm.isConstructor(cur) {
		return value.Undefined(), value.Undefined(), value.Undefined(), nil, false, vm.throwNewError("TypeError", "function is not a constructor")
	}
	if len(boundArgArrays) == 0 {
		return cur, effThis, effNewTarget, args, true, nil
	}
	combined := make([]value.Value, 0, totalArgs)
	for i := len(boundArgArrays) - 1; i >= 0; i-- {
		arrOff := boundArgArrays[i]
		bn := vm.arena.ArrayLen(arrOff)
		for j := uint32(0); j < bn; j++ {
			combined = append(combined, vm.arena.ArrayGet(arrOff, j))
		}
	}
	combined = append(combined, args...)
	return cur, effThis, effNewTarget, combined, true, nil
}

func (vm *VM) invokeCallable(callee, thisVal value.Value, args []value.Value, isNew bool) error {
	return vm.invokeCallableWithNewTarget(callee, thisVal, value.Undefined(), args, isNew)
}

func (vm *VM) invokeCallableWithNewTarget(callee, thisVal, newTarget value.Value, args []value.Value, isNew bool) error {
	if !callee.IsObject() {
		return vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
	}
	var err error
	callee, thisVal, newTarget, args, _, err = vm.unwrapBoundFunc(callee, thisVal, newTarget, args, isNew)
	if err != nil {
		return err
	}
	if !callee.IsObject() {
		return vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
	}
	off := callee.RefOffset()
	kind := vm.arena.CellKindOf(off)

	if kind == arena.KindProxy {
		if isNew {
			if newTarget.IsUndefined() {
				newTarget = callee
			}
			res, err := vm.proxyConstruct(off, args, newTarget)
			if err != nil {
				return err
			}
			vm.stack = append(vm.stack, res)
			return nil
		}
		res, err := vm.proxyApply(off, thisVal, args)
		if err != nil {
			return err
		}
		vm.stack = append(vm.stack, res)
		return nil
	}

	if kind == arena.KindClosure {
		if !isNew {
			return vm.invokeJSClosure(off, thisVal, args)
		}
		tmplOff, _, _ := vm.arena.ClosureHandles(off)
		protoID := vm.arena.CellFlagsOf(tmplOff)
		proto := vm.protoByID(uint32(protoID))
		if proto.IsClassCtor && !isNew {
			name := proto.Name
			if name == "" {
				name = "<anonymous>"
			}
			return vm.throwNewError("TypeError", fmt.Sprintf("Class constructor %s cannot be invoked without 'new'", name))
		}
		if isNew && (proto.IsArrow || proto.IsAsync || proto.IsGenerator || proto.IsMethod) {
			return vm.throwNewError("TypeError", "function is not a constructor")
		}
		_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
		if proto.IsAsync && proto.IsGenerator {
			genVal, err := vm.startAsyncGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
			if err != nil {
				return err
			}
			vm.stack = append(vm.stack, genVal)
			return nil
		}
		if proto.IsAsync {
			beforeLen := len(vm.frames)
			pid, err := vm.startAsyncFrame(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
			if err != nil {
				return err
			}
			if len(vm.frames) == beforeLen {
				// Rejected synchronously during frame init: push the rejected Promise.
				vm.stack = append(vm.stack, value.ObjectRef(vm.promiseAt(pid).objOff))
			}
			return nil
		}
		if proto.IsGenerator {
			genVal, err := vm.startGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
			if err != nil {
				return err
			}
			vm.stack = append(vm.stack, genVal)
			return nil
		}
		newObj := value.Undefined()
		if isNew {
			if newTarget.IsUndefined() {
				newTarget = callee
			}
			pvPin := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, callee, newTarget)
			if len(args) > 0 {
				vm.pinVals = append(vm.pinVals, args...)
			}
			if proto.IsDerivedCtor {
				thisBoxOff, err := vm.allocBoxCell(value.TDZ())
				callee = vm.pinVals[pvPin]
				newTarget = vm.pinVals[pvPin+1]
				if len(args) > 0 {
					copy(args, vm.pinVals[pvPin+2:pvPin+2+len(args)])
				}
				vm.pinVals = vm.pinVals[:pvPin]
				if err != nil {
					return err
				}
				off = callee.RefOffset()
				tmplOff, _, _ = vm.arena.ClosureHandles(off)
				_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
				thisVal = value.TDZ()
				newObj = value.InternalRef(thisBoxOff)
			} else {
				pv, err := vm.getPropertyAtom(newTarget, vm.atoms.prototype)
				if err != nil {
					vm.pinVals = vm.pinVals[:pvPin]
					return err
				}
				newTarget = vm.pinVals[pvPin+1]
				objProto := vm.arena.GetRoot(arena.RootObjectProto)
				if pv.IsObject() {
					objProto = pv.RefOffset()
				} else if err := vm.checkFunctionRealm(newTarget); err != nil {
					vm.pinVals = vm.pinVals[:pvPin]
					return err
				}
				objOff, err := vm.allocObject(objProto)
				callee = vm.pinVals[pvPin]
				newTarget = vm.pinVals[pvPin+1]
				if len(args) > 0 {
					copy(args, vm.pinVals[pvPin+2:pvPin+2+len(args)])
				}
				vm.pinVals = vm.pinVals[:pvPin]
				if err != nil {
					return err
				}
				off = callee.RefOffset()
				tmplOff, _, _ = vm.arena.ClosureHandles(off)
				_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
				newObj = value.ObjectRef(objOff)
				thisVal = newObj
			}
		}
		pv := len(vm.pinVals)
		pinNewTarget := !proto.IsArrow && !newTarget.IsUndefined()
		if pinNewTarget {
			vm.pinVals = append(vm.pinVals, newTarget)
		}
		frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args, isNew, newObj)
		if pinNewTarget {
			newTarget = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
		}
		if err != nil {
			return err
		}
		if !proto.IsArrow {
			frame.newTarget = newTarget
		}
		vm.frames = append(vm.frames, frame)
		return nil
	}

	if kind == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return vm.throwNewError("TypeError", "invalid native function")
		}
		nid := int(nidVal.AsInt32())
		entry, ok := vm.nativeAt(nid)
		if !ok {
			return vm.throwNewError("TypeError", "unknown native function")
		}

		if isNew && !entry.isCtor {
			return vm.throwNewError("TypeError", fmt.Sprintf("%s is not a constructor", entry.name))
		}

		var pvCtor int
		pinCtor := isNew && !entry.handlesNewTarget
		if pinCtor {
			pvCtor = len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, callee, newTarget)
		}
		pinnedArgs := args
		natBase := -1
		savedVals := -1
		if len(args) > 0 {
			if vm.nativeArgTop+len(args) <= len(vm.nativeArgBuf) {
				natBase = vm.nativeArgTop
				copy(vm.nativeArgBuf[natBase:natBase+len(args)], args)
				vm.nativeArgTop = natBase + len(args)
				pinnedArgs = vm.nativeArgBuf[natBase : natBase+len(args)]
			} else {
				savedVals = len(vm.pinnedVals)
				heapArgs := make([]value.Value, len(args))
				copy(heapArgs, args)
				for i := range heapArgs {
					vm.pinnedVals = append(vm.pinnedVals, &heapArgs[i])
				}
				pinnedArgs = heapArgs
			}
		}

		if int32(nid) == vm.resolveNativeID || int32(nid) == vm.rejectNativeID ||
			int32(nid) == vm.finallyPassNativeID || int32(nid) == vm.revokeProxyNativeID ||
			int32(nid) == vm.capExecNativeID || int32(nid) == vm.combElemNativeID {
			if res, handled, err := vm.invokePromiseInternalNative(int32(nid), off, pinnedArgs); handled {
				if natBase >= 0 {
					vm.nativeArgTop = natBase
				} else if savedVals >= 0 {
					vm.pinnedVals = vm.pinnedVals[:savedVals]
				}
				if pinCtor {
					vm.pinVals = vm.pinVals[:pvCtor]
				}
				if err != nil {
					return err
				}
				vm.stack = append(vm.stack, res)
				return nil
			}
		}

		callThis := thisVal
		if isNew {
			if newTarget.IsObject() {
				callThis = newTarget
			} else {
				callThis = callee
			}
		}
		res, err := vm.invokeHostEntry(entry, callThis, pinnedArgs, isNew)
		if natBase >= 0 {
			vm.nativeArgTop = natBase
		} else if savedVals >= 0 {
			vm.pinnedVals = vm.pinnedVals[:savedVals]
		}
		if err != nil {
			if pinCtor {
				vm.pinVals = vm.pinVals[:pvCtor]
			}
			return err
		}
		if pinCtor {
			callee = vm.pinVals[pvCtor]
			newTarget = vm.pinVals[pvCtor+1]
			vm.pinVals = vm.pinVals[:pvCtor]
		}
		if isNew && !entry.handlesNewTarget && res.IsObject() && newTarget.IsObject() && newTarget != callee {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, res)
			propVal, err := vm.getPropertyAtom(newTarget, vm.atoms.prototype)
			res = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return err
			}
			if propVal.IsObject() {
				switch vm.arena.CellKindOf(res.RefOffset()) {
				case arena.KindObject:
					vm.arena.SetObjectProto(res.RefOffset(), propVal.RefOffset())
				case arena.KindArray:
					vm.arena.SetArrayProto(res.RefOffset(), propVal.RefOffset())
				}
			}
		}
		vm.stack = append(vm.stack, res)
		return nil
	}

	return vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
}

// callValue1 synchronously invokes a JS or native callable with a single argument,
// keeping the argument slice stack-allocated on the fast closure path.
func (vm *VM) callValue1(callee, thisVal, arg0 value.Value) (value.Value, error) {
	if callee.IsObject() {
		off := callee.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindClosure {
			stopDepth := len(vm.frames)
			tmplOff, _, _ := vm.arena.ClosureHandles(off)
			protoID := vm.arena.CellFlagsOf(tmplOff)
			proto := vm.protoByID(uint32(protoID))
			if !proto.IsClassCtor && !proto.IsAsync && !proto.IsGenerator {
				_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
				var one [1]value.Value
				one[0] = arg0
				frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, one[:], false, value.Undefined())
				if err != nil {
					return value.Undefined(), err
				}
				vm.frames = append(vm.frames, frame)
				return vm.runLoop(stopDepth)
			}
		}
	}
	return vm.callValue(callee, thisVal, []value.Value{arg0})
}

// simpleCallback caches invocation-local closure metadata for hot stdlib callbacks
// (Array.prototype.map/filter/reduce) without mutating shared FuncProtos or escaping to the Go heap.
type simpleCallback struct {
	proto      *compiler.FuncProto
	baseID     uint32
	epoch      uint32
	closureOff uint32
	constsOff  uint32
	uvOff      uint32
	thisVal    value.Value // resolved once for arrow lexical this, or cbThis
	newTarget  value.Value // resolved once for arrow lexical new.target, or undefined
	localCount int
	paramCount int
	initial    [8]value.Value // only immediates; safe across callback GCs
	valid      bool
	isArrow    bool
}

func (vm *VM) prepareSimpleCallback(cbVal, cbThis value.Value) simpleCallback {
	if !cbVal.IsObject() {
		return simpleCallback{}
	}
	off := cbVal.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindClosure {
		return simpleCallback{}
	}
	tmplOff, uvOff, _ := vm.arena.ClosureHandles(off)
	protoID := vm.arena.CellFlagsOf(tmplOff)
	proto := vm.protoByID(uint32(protoID))
	if proto.IsClassCtor || proto.IsAsync || proto.IsGenerator ||
		proto.HasRestParam || proto.ArgumentsSlot >= 0 || proto.HasCapturedLocal ||
		proto.LocalCount > 8 || proto.ParamCount > proto.LocalCount {
		return simpleCallback{}
	}
	thisVal := cbThis
	newTarget := value.Undefined()
	if proto.IsArrow && uvOff != arena.NullOffset {
		uvLen := vm.arena.ValueArrayLen(uvOff)
		uvBase := uint32(len(proto.Upvalues))
		if uvLen >= uvBase+3 {
			thisBoxVal := vm.arena.ValueArrayGet(uvOff, uvBase)
			if thisBoxVal.IsInternal() {
				// Derived-constructor arrow with boxed `this`: fall back to initFrame.
				return simpleCallback{}
			}
			thisVal = thisBoxVal
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen >= uvBase+2 {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen > uvBase {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvLen-1)
		}
	}
	var initial [8]value.Value
	localCount := int(proto.LocalCount)
	for i := range initial[:localCount] {
		initial[i] = value.Undefined()
		if i < len(proto.LocalTDZ) && proto.LocalTDZ[i] {
			initial[i] = value.TDZ()
		}
	}
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	return simpleCallback{
		proto:      proto,
		baseID:     uint32(protoID) - proto.ProtoID,
		epoch:      vm.gcEpoch,
		closureOff: off,
		constsOff:  constsOff,
		uvOff:      uvOff,
		thisVal:    thisVal,
		newTarget:  newTarget,
		localCount: localCount,
		paramCount: int(proto.ParamCount),
		initial:    initial,
		valid:      true,
		isArrow:    proto.IsArrow,
	}
}

func (vm *VM) refreshSimpleCallback(plan *simpleCallback, cbPin, cbThisPin int) {
	cbVal := vm.pinVals[cbPin]
	off := cbVal.RefOffset()
	tmplOff, uvOff, _ := vm.arena.ClosureHandles(off)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	plan.closureOff = off
	plan.uvOff = uvOff
	plan.constsOff = constsOff
	plan.epoch = vm.gcEpoch
	thisVal := value.Undefined()
	if cbThisPin >= 0 {
		thisVal = vm.pinVals[cbThisPin]
	}
	newTarget := value.Undefined()
	if plan.isArrow && uvOff != arena.NullOffset {
		uvLen := vm.arena.ValueArrayLen(uvOff)
		uvBase := uint32(len(plan.proto.Upvalues))
		if uvLen >= uvBase+3 {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen >= uvBase+2 {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvBase)
			newTarget = vm.arena.ValueArrayGet(uvOff, uvBase+1)
		} else if uvLen > uvBase {
			thisVal = vm.arena.ValueArrayGet(uvOff, uvLen-1)
		}
	}
	plan.thisVal = thisVal
	plan.newTarget = newTarget
}

func (vm *VM) callSimple3(plan *simpleCallback, cbPin, cbThisPin int, a0, a1, a2 value.Value) (value.Value, error) {
	stopDepth := len(vm.frames)
	if stopDepth >= int(vm.cfg.MaxCallDepth) {
		return value.Undefined(), vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	if vm.gcEpoch != plan.epoch {
		vm.refreshSimpleCallback(plan, cbPin, cbThisPin)
	}
	localCount := plan.localCount
	baseLP := len(vm.localsBuf)
	var locals []value.Value
	if err := vm.chargeFrameLocals(baseLP+localCount, localCount); err != nil {
		return value.Undefined(), err
	}
	if localCount > 0 {
		need := baseLP + localCount
		if cap(vm.localsBuf) >= need {
			vm.localsBuf = vm.localsBuf[:need]
		} else {
			vm.growLocalsBuf(need)
		}
		locals = vm.localsBuf[baseLP:need]
		nCopy := plan.paramCount
		if nCopy > 3 {
			nCopy = 3
		}
		if nCopy > 0 {
			locals[0] = a0
			if nCopy > 1 {
				locals[1] = a1
				if nCopy > 2 {
					locals[2] = a2
				}
			}
		}
		if nCopy < localCount {
			copy(locals[nCopy:], plan.initial[nCopy:localCount])
		}
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       plan.proto,
		protoBaseID: plan.baseID,
		closureOff:  plan.closureOff,
		uvOff:       plan.uvOff,
		constsOff:   plan.constsOff,
		pc:          0,
		baseSP:      len(vm.stack),
		baseLP:      baseLP,
		thisVal:     plan.thisVal,
		locals:      locals,
		isNew:       false,
		newObj:      value.Undefined(),
		newTarget:   plan.newTarget,
		suspendID:   -1,
	})
	return vm.runLoop(stopDepth)
}

func (vm *VM) callSimple4(plan *simpleCallback, cbPin int, a0, a1, a2, a3 value.Value) (value.Value, error) {
	stopDepth := len(vm.frames)
	if stopDepth >= int(vm.cfg.MaxCallDepth) {
		return value.Undefined(), vm.throwNewError("RangeError", "Maximum call stack size exceeded")
	}
	if vm.gcEpoch != plan.epoch {
		vm.refreshSimpleCallback(plan, cbPin, -1)
	}
	localCount := plan.localCount
	baseLP := len(vm.localsBuf)
	var locals []value.Value
	if err := vm.chargeFrameLocals(baseLP+localCount, localCount); err != nil {
		return value.Undefined(), err
	}
	if localCount > 0 {
		need := baseLP + localCount
		if cap(vm.localsBuf) >= need {
			vm.localsBuf = vm.localsBuf[:need]
		} else {
			vm.growLocalsBuf(need)
		}
		locals = vm.localsBuf[baseLP:need]
		nCopy := plan.paramCount
		if nCopy > 4 {
			nCopy = 4
		}
		if nCopy > 0 {
			locals[0] = a0
			if nCopy > 1 {
				locals[1] = a1
				if nCopy > 2 {
					locals[2] = a2
					if nCopy > 3 {
						locals[3] = a3
					}
				}
			}
		}
		if nCopy < localCount {
			copy(locals[nCopy:], plan.initial[nCopy:localCount])
		}
	}
	vm.frames = append(vm.frames, callFrame{
		proto:       plan.proto,
		protoBaseID: plan.baseID,
		closureOff:  plan.closureOff,
		uvOff:       plan.uvOff,
		constsOff:   plan.constsOff,
		pc:          0,
		baseSP:      len(vm.stack),
		baseLP:      baseLP,
		thisVal:     plan.thisVal,
		locals:      locals,
		isNew:       false,
		newObj:      value.Undefined(),
		newTarget:   plan.newTarget,
		suspendID:   -1,
	})
	return vm.runLoop(stopDepth)
}

// callValue3 synchronously invokes a JS or native callable with three arguments,
// keeping the argument slice stack-allocated on the fast closure path.
func (vm *VM) callValue3(callee, thisVal, arg0, arg1, arg2 value.Value) (value.Value, error) {
	if callee.IsObject() {
		off := callee.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindClosure {
			stopDepth := len(vm.frames)
			tmplOff, _, _ := vm.arena.ClosureHandles(off)
			protoID := vm.arena.CellFlagsOf(tmplOff)
			proto := vm.protoByID(uint32(protoID))
			if !proto.IsClassCtor && !proto.IsAsync && !proto.IsGenerator {
				_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
				var three [3]value.Value
				three[0] = arg0
				three[1] = arg1
				three[2] = arg2
				frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, three[:], false, value.Undefined())
				if err != nil {
					return value.Undefined(), err
				}
				vm.frames = append(vm.frames, frame)
				return vm.runLoop(stopDepth)
			}
		}
	}
	return vm.callValue(callee, thisVal, []value.Value{arg0, arg1, arg2})
}

// callValue4 synchronously invokes a JS or native callable with four arguments,
// keeping the argument slice stack-allocated on the fast closure path.
func (vm *VM) callValue4(callee, thisVal, arg0, arg1, arg2, arg3 value.Value) (value.Value, error) {
	if callee.IsObject() {
		off := callee.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindClosure {
			stopDepth := len(vm.frames)
			tmplOff, _, _ := vm.arena.ClosureHandles(off)
			protoID := vm.arena.CellFlagsOf(tmplOff)
			proto := vm.protoByID(uint32(protoID))
			if !proto.IsClassCtor && !proto.IsAsync && !proto.IsGenerator {
				_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
				var four [4]value.Value
				four[0] = arg0
				four[1] = arg1
				four[2] = arg2
				four[3] = arg3
				frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, four[:], false, value.Undefined())
				if err != nil {
					return value.Undefined(), err
				}
				vm.frames = append(vm.frames, frame)
				return vm.runLoop(stopDepth)
			}
		}
	}
	return vm.callValue(callee, thisVal, []value.Value{arg0, arg1, arg2, arg3})
}

// callValue synchronously invokes a JS or native callable from a native stdlib helper
// (e.g. Array.prototype.map/filter/reduce/sort). Bounded by Config.MaxCallDepth.
func (vm *VM) callValue(callee, thisVal value.Value, args []value.Value) (value.Value, error) {
	if !callee.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
	}
	var unwrapErr error
	callee, thisVal, _, args, _, unwrapErr = vm.unwrapBoundFunc(callee, thisVal, value.Undefined(), args, false)
	if unwrapErr != nil {
		return value.Undefined(), unwrapErr
	}
	if !callee.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
	}

	off := callee.RefOffset()
	kind := vm.arena.CellKindOf(off)

	if kind == arena.KindClosure {
		stopDepth := len(vm.frames)
		tmplOff, _, _ := vm.arena.ClosureHandles(off)
		protoID := vm.arena.CellFlagsOf(tmplOff)
		proto := vm.protoByID(uint32(protoID))
		if proto.IsClassCtor {
			name := proto.Name
			if name == "" {
				name = "<anonymous>"
			}
			return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("Class constructor %s cannot be invoked without 'new'", name))
		}
		_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
		if proto.IsAsync && proto.IsGenerator {
			return vm.startAsyncGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
		}
		if proto.IsAsync {
			pid, err := vm.startAsyncFrame(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
			if err != nil {
				return value.Undefined(), err
			}
			if len(vm.frames) == stopDepth {
				return value.ObjectRef(vm.promiseAt(pid).objOff), nil
			}
			return vm.runLoop(stopDepth)
		}
		if proto.IsGenerator {
			return vm.startGeneratorCall(proto, protoID, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args)
		}
		frame, err := vm.initFrame(proto, uint32(protoID)-proto.ProtoID, off, constsOff, thisVal, args, false, value.Undefined())
		if err != nil {
			return value.Undefined(), err
		}
		vm.frames = append(vm.frames, frame)
		return vm.runLoop(stopDepth)
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, callee, thisVal)
	pinnedArgs := args
	natBase := -1
	savedVals := -1
	if len(args) > 0 {
		if vm.nativeArgTop+len(args) <= len(vm.nativeArgBuf) {
			natBase = vm.nativeArgTop
			copy(vm.nativeArgBuf[natBase:natBase+len(args)], args)
			vm.nativeArgTop = natBase + len(args)
			pinnedArgs = vm.nativeArgBuf[natBase : natBase+len(args)]
		} else {
			savedVals = len(vm.pinnedVals)
			heapArgs := make([]value.Value, len(args))
			copy(heapArgs, args)
			for i := range heapArgs {
				vm.pinnedVals = append(vm.pinnedVals, &heapArgs[i])
			}
			pinnedArgs = heapArgs
		}
	}
	popCallPins := func() {
		if natBase >= 0 {
			vm.nativeArgTop = natBase
		} else if savedVals >= 0 {
			vm.pinnedVals = vm.pinnedVals[:savedVals]
		}
		vm.pinVals = vm.pinVals[:pv]
	}

	if kind == arena.KindProxy {
		res, err := vm.proxyApply(off, thisVal, pinnedArgs)
		popCallPins()
		return res, err
	}

	if kind == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
		nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			popCallPins()
			return value.Undefined(), vm.throwNewError("TypeError", "invalid native function")
		}
		nid := int(nidVal.AsInt32())
		entry, ok := vm.nativeAt(nid)
		if !ok {
			popCallPins()
			return value.Undefined(), vm.throwNewError("TypeError", "unknown native function")
		}
		if res, handled, err := vm.invokePromiseInternalNative(int32(nid), off, pinnedArgs); handled {
			popCallPins()
			return res, err
		}
		res, err := vm.invokeHostEntry(entry, thisVal, pinnedArgs, false)
		popCallPins()
		return res, err
	}

	callee = vm.pinVals[pv]
	popCallPins()
	return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(callee)))
}

// ---- JS Semantics Helpers ----

func (vm *VM) isTruthy(v value.Value) bool {
	if v.IsBool() {
		return v.AsBool()
	}
	if v.IsUndefined() || v.IsNull() || v.IsHole() || v.IsTDZ() {
		return false
	}
	if v.IsInt32() {
		return v.AsInt32() != 0
	}
	if v.IsFloat() {
		f := v.AsFloat64()
		return f != 0 && !math.IsNaN(f)
	}
	if v.IsString() {
		return vm.arena.StringLen(v.RefOffset()) > 0
	}
	if v.IsBigInt() {
		return !vm.bigIntIsZero(v)
	}
	return true
}

func (vm *VM) toNumber(v value.Value) float64 {
	if v.IsNumber() {
		return v.AsFloat64()
	}
	if v.IsUndefined() {
		return math.NaN()
	}
	if v.IsNull() {
		return 0
	}
	if v.IsBool() {
		if v.AsBool() {
			return 1
		}
		return 0
	}
	if v.IsString() {
		return parseJSNumberString(vm.arena.ReadString(v.RefOffset()))
	}
	if v.IsObject() {
		off := v.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagDate) != 0 {
			if ms, ok := vm.objectGetName(off, slotDateMs); ok {
				return ms.AsFloat64()
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindArray {
			n := vm.arena.ArrayLen(off)
			if n == 0 {
				return 0
			}
			if n == 1 {
				el := vm.arena.ArrayGet(off, 0)
				if el.IsUndefined() || el.IsNull() {
					return 0
				}
				return vm.toNumber(el)
			}
		}
	}
	return math.NaN()
}

func parseJSNumberString(s string) float64 {
	s = strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\uFEFF'
	})
	if s == "" {
		return 0
	}
	if s == "Infinity" || s == "+Infinity" {
		return math.Inf(1)
	}
	if s == "-Infinity" {
		return math.Inf(-1)
	}
	if strings.ContainsRune(s, '_') {
		return math.NaN()
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		n, err := strconv.ParseInt(s[2:], 16, 64)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}
	if strings.HasPrefix(s, "0b") || strings.HasPrefix(s, "0B") {
		n, err := strconv.ParseInt(s[2:], 2, 64)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}
	if strings.HasPrefix(s, "0o") || strings.HasPrefix(s, "0O") {
		n, err := strconv.ParseInt(s[2:], 8, 64)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}
	if !isValidJSDecimalString(s) {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return f
}

func isValidJSDecimalString(s string) bool {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		digits++
		i++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			digits++
			i++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

func (vm *VM) toInt32(v value.Value) int32 {
	if v.IsInt32() {
		return v.AsInt32()
	}
	f := vm.toNumber(v)
	if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
		return 0
	}
	f = math.Trunc(f)
	r := math.Mod(f, 4294967296.0)
	if r < 0 {
		r += 4294967296.0
	}
	if r >= 2147483648.0 {
		return int32(r - 4294967296.0)
	}
	return int32(r)
}

func (vm *VM) toUint32(v value.Value) uint32 {
	return uint32(vm.toInt32(v))
}

func formatJSNumber(f float64) string {
	return value.FormatNumber(f)
}

func (vm *VM) toNumeric(v value.Value) (value.Value, error) {
	if v.IsObject() {
		var err error
		v, err = vm.toPrimitive(v, "number")
		if err != nil {
			return value.Undefined(), err
		}
	}
	if v.IsSymbol() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert a Symbol value to a number")
	}
	if v.IsBigInt() {
		return v, nil
	}
	return value.NumberOrInt32(vm.toNumber(v)), nil
}

func (vm *VM) toNumericPair(a, b value.Value) (value.Value, value.Value, error) {
	if a.IsNumber() && b.IsNumber() {
		return a, b, nil
	}
	return vm.toNumericPairSlow(a, b)
}

func (vm *VM) toNumericPairSlow(a, b value.Value) (value.Value, value.Value, error) {
	uB := vm.pinVal(&b)
	var err error
	a, err = vm.toNumeric(a)
	uB()
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	uA := vm.pinVal(&a)
	b, err = vm.toNumeric(b)
	uA()
	if err != nil {
		return value.Undefined(), value.Undefined(), err
	}
	return a, b, nil
}

func (vm *VM) execArithSlow(op compiler.Opcode, av, bv value.Value) (value.Value, error) {
	av, bv, err := vm.toNumericPairSlow(av, bv)
	if err != nil {
		return value.Undefined(), err
	}
	if av.IsBigInt() || bv.IsBigInt() {
		if !av.IsBigInt() || !bv.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types, use explicit conversions")
		}
		switch op {
		case compiler.OpSub:
			return vm.opBigIntSub(av, bv)
		case compiler.OpMul:
			return vm.opBigIntMul(av, bv)
		case compiler.OpDiv:
			return vm.opBigIntDiv(av, bv)
		case compiler.OpMod:
			return vm.opBigIntMod(av, bv)
		case compiler.OpExp:
			return vm.opBigIntExp(av, bv)
		}
		return value.Undefined(), nil
	}
	af, bf := av.AsFloat64(), bv.AsFloat64()
	var res float64
	switch op {
	case compiler.OpSub:
		res = af - bf
	case compiler.OpMul:
		res = af * bf
	case compiler.OpDiv:
		res = af / bf
	case compiler.OpMod:
		res = math.Mod(af, bf)
	case compiler.OpExp:
		res = jsPow(af, bf)
	}
	return value.NumberOrInt32(res), nil
}

func (vm *VM) execBitwiseSlow(op compiler.Opcode, av, bv value.Value) (value.Value, error) {
	av, bv, err := vm.toNumericPairSlow(av, bv)
	if err != nil {
		return value.Undefined(), err
	}
	if av.IsBigInt() || bv.IsBigInt() {
		if op == compiler.OpUShr {
			return value.Undefined(), vm.throwNewError("TypeError", "BigInts have no unsigned right shift, use >> instead")
		}
		if !av.IsBigInt() || !bv.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types, use explicit conversions")
		}
		switch op {
		case compiler.OpBitAnd:
			return vm.opBigIntBitAnd(av, bv)
		case compiler.OpBitOr:
			return vm.opBigIntBitOr(av, bv)
		case compiler.OpBitXor:
			return vm.opBigIntBitXor(av, bv)
		case compiler.OpShl:
			return vm.opBigIntShl(av, bv)
		case compiler.OpShr:
			return vm.opBigIntShr(av, bv)
		}
		return value.Undefined(), nil
	}
	switch op {
	case compiler.OpBitAnd:
		return value.Int32(vm.toInt32(av) & vm.toInt32(bv)), nil
	case compiler.OpBitOr:
		return value.Int32(vm.toInt32(av) | vm.toInt32(bv)), nil
	case compiler.OpBitXor:
		return value.Int32(vm.toInt32(av) ^ vm.toInt32(bv)), nil
	case compiler.OpShl:
		return value.Int32(vm.toInt32(av) << (vm.toUint32(bv) & 0x1F)), nil
	case compiler.OpShr:
		return value.Int32(vm.toInt32(av) >> (vm.toUint32(bv) & 0x1F)), nil
	case compiler.OpUShr:
		return value.NumberOrInt32(float64(vm.toUint32(av) >> (vm.toUint32(bv) & 0x1F))), nil
	}
	return value.Undefined(), nil
}

const (
	maxApplyArgs            = 65536
	maxToStringNoAllocDepth = 64
	maxToStringNoAllocBytes = 256 * 1024
)

func (vm *VM) extractSpreadArgs(argsArr value.Value) ([]value.Value, error) {
	if !argsArr.IsObject() || vm.arena.CellKindOf(argsArr.RefOffset()) != arena.KindArray {
		return nil, nil
	}
	arrOff := argsArr.RefOffset()
	n := vm.arena.ArrayLen(arrOff)
	if n > maxApplyArgs {
		return nil, vm.throwNewError("RangeError", "Too many arguments passed to spread call")
	}
	if err := vm.chargeFuel(1 + uint64(n)/64); err != nil {
		return nil, err
	}
	args := make([]value.Value, n)
	for i := uint32(0); i < n; i++ {
		v := vm.arena.ArrayGet(arrOff, i)
		if v.IsHole() {
			v = value.Undefined()
		}
		args[i] = v
	}
	return args, nil
}

type toStringNoAllocState struct {
	maxBytes int
	depth    int
	visited  map[uint32]struct{}
}

func writeBoundedString(b *strings.Builder, s string, maxBytes int) {
	rem := maxBytes - b.Len()
	if rem <= 0 || len(s) == 0 {
		return
	}
	if len(s) <= rem {
		b.WriteString(s)
		return
	}
	// Truncate cleanly on a UTF-8 rune boundary.
	n := rem
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	b.WriteString(s[:n])
}

func (vm *VM) toStringNoAlloc(v value.Value) string {
	if v.IsString() {
		return vm.arena.ReadString(v.RefOffset())
	}
	if v.IsUndefined() {
		return "undefined"
	}
	if v.IsNull() {
		return "null"
	}
	if v.IsBool() {
		if v.AsBool() {
			return "true"
		}
		return "false"
	}
	if v.IsInt32() {
		return strconv.FormatInt(int64(v.AsInt32()), 10)
	}
	if v.IsFloat() {
		return formatJSNumber(v.AsFloat64())
	}
	if v.IsSymbol() {
		return vm.symbolToString(v.RefOffset())
	}
	if v.IsBigInt() {
		return vm.bigIntDiagnostic(v)
	}
	if !v.IsObject() {
		return ""
	}
	maxBytes := vm.maxGoAllocBytes()
	if maxBytes > maxToStringNoAllocBytes {
		maxBytes = maxToStringNoAllocBytes
	}
	var b strings.Builder
	st := toStringNoAllocState{maxBytes: maxBytes}
	vm.toStringNoAllocInto(v, &b, &st)
	return b.String()
}

func (vm *VM) toStringNoAllocInto(v value.Value, b *strings.Builder, st *toStringNoAllocState) {
	if b.Len() >= st.maxBytes {
		return
	}
	if v.IsString() {
		writeBoundedString(b, vm.arena.ReadString(v.RefOffset()), st.maxBytes)
		return
	}
	if v.IsUndefined() {
		writeBoundedString(b, "undefined", st.maxBytes)
		return
	}
	if v.IsNull() {
		writeBoundedString(b, "null", st.maxBytes)
		return
	}
	if v.IsBool() {
		if v.AsBool() {
			writeBoundedString(b, "true", st.maxBytes)
		} else {
			writeBoundedString(b, "false", st.maxBytes)
		}
		return
	}
	if v.IsInt32() {
		writeBoundedString(b, strconv.FormatInt(int64(v.AsInt32()), 10), st.maxBytes)
		return
	}
	if v.IsFloat() {
		writeBoundedString(b, formatJSNumber(v.AsFloat64()), st.maxBytes)
		return
	}
	if v.IsSymbol() {
		writeBoundedString(b, vm.symbolToString(v.RefOffset()), st.maxBytes)
		return
	}
	if v.IsBigInt() {
		writeBoundedString(b, vm.bigIntDiagnostic(v), st.maxBytes)
		return
	}
	if !v.IsObject() {
		return
	}
	off := v.RefOffset()
	switch vm.arena.CellKindOf(off) {
	case arena.KindArray:
		if st.depth >= maxToStringNoAllocDepth {
			return
		}
		if st.visited != nil {
			if _, seen := st.visited[off]; seen {
				return
			}
		} else {
			st.visited = make(map[uint32]struct{}, 4)
		}
		st.visited[off] = struct{}{}
		st.depth++
		defer func() {
			st.depth--
			delete(st.visited, off)
		}()
		n := vm.arena.ArrayLen(off)
		for i := uint32(0); i < n; i++ {
			if b.Len() >= st.maxBytes {
				break
			}
			if i > 0 {
				b.WriteByte(',')
				if b.Len() >= st.maxBytes {
					break
				}
			}
			el := vm.arena.ArrayGet(off, i)
			if !el.IsUndefined() && !el.IsNull() && !el.IsHole() {
				vm.toStringNoAllocInto(el, b, st)
			}
		}
	case arena.KindClosure:
		tmplOff, _, _ := vm.arena.ClosureHandles(off)
		pid := int(vm.arena.CellFlagsOf(tmplOff))
		if p, ok := vm.protoAt(pid); ok && p != nil && p.SourceText != "" {
			writeBoundedString(b, p.SourceText, st.maxBytes)
			return
		}
		writeBoundedString(b, "function () { [native code] }", st.maxBytes)
	case arena.KindProxy:
		if st.depth >= maxToStringNoAllocDepth {
			writeBoundedString(b, "[object Object]", st.maxBytes)
			return
		}
		cur := off
		for depth := 0; depth < maxToStringNoAllocDepth && vm.arena.CellKindOf(cur) == arena.KindProxy; depth++ {
			targetOff, handlerOff := vm.arena.ProxyHandles(cur)
			if targetOff == arena.NullOffset || handlerOff == arena.NullOffset {
				writeBoundedString(b, "[object Object]", st.maxBytes)
				return
			}
			cur = targetOff
		}
		if vm.arena.CellKindOf(cur) == arena.KindProxy {
			writeBoundedString(b, "[object Object]", st.maxBytes)
			return
		}
		st.depth++
		vm.toStringNoAllocInto(value.ObjectRef(cur), b, st)
		st.depth--
	case arena.KindObject:
		fl := vm.arena.CellFlagsOf(off)
		if fl&objFlagNativeFn != 0 {
			writeBoundedString(b, "function () { [native code] }", st.maxBytes)
			return
		}
		if fl&objFlagError != 0 || vm.hasProtoInChain(off, vm.arena.GetRoot(arena.RootErrorProto)) {
			vm.errorToStringNoAllocInto(off, b, st)
			return
		}
		if fl&objFlagDate != 0 {
			if s, err := vm.dateToISOString(off); err == nil {
				writeBoundedString(b, s, st.maxBytes)
				return
			}
			writeBoundedString(b, "Invalid Date", st.maxBytes)
			return
		}
		if fl&objFlagRegExp != 0 {
			if st.depth >= maxToStringNoAllocDepth {
				writeBoundedString(b, "/(?:)/", st.maxBytes)
				return
			}
			if st.visited != nil {
				if _, seen := st.visited[off]; seen {
					return
				}
			} else {
				st.visited = make(map[uint32]struct{}, 4)
			}
			st.visited[off] = struct{}{}
			st.depth++
			defer func() {
				st.depth--
				delete(st.visited, off)
			}()
			src, _ := vm.objectGetName(off, slotRegexSource)
			flg, _ := vm.objectGetName(off, slotRegexFlags)
			var srcB, flgB strings.Builder
			vm.toStringNoAllocInto(src, &srcB, st)
			vm.toStringNoAllocInto(flg, &flgB, st)
			writeBoundedString(b, "/"+escapeRegExpPattern(srcB.String())+"/"+canonicalRegExpFlags(flgB.String()), st.maxBytes)
			return
		}
		writeBoundedString(b, "[object Object]", st.maxBytes)
	}
}

func (vm *VM) hasProtoInChain(off, targetProto uint32) bool {
	if targetProto == arena.NullOffset {
		return false
	}
	cur := vm.protoOf(off)
	for steps := 0; cur != arena.NullOffset && steps < 64; steps++ {
		if cur == targetProto {
			return true
		}
		cur = vm.protoOf(cur)
	}
	return false
}

func (vm *VM) errorToStringNoAllocInto(off uint32, b *strings.Builder, st *toStringNoAllocState) {
	if b.Len() >= st.maxBytes || st.depth >= maxToStringNoAllocDepth {
		return
	}
	if st.visited != nil {
		if _, seen := st.visited[off]; seen {
			return
		}
	} else {
		st.visited = make(map[uint32]struct{}, 4)
	}
	st.visited[off] = struct{}{}
	st.depth++
	defer func() {
		st.depth--
		delete(st.visited, off)
	}()
	rem := st.maxBytes - b.Len()
	if rem <= 0 {
		return
	}
	name := "Error"
	if nv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.name); ok && !nv.IsUndefined() {
		var nb strings.Builder
		subSt := toStringNoAllocState{maxBytes: rem, depth: st.depth, visited: st.visited}
		vm.toStringNoAllocInto(nv, &nb, &subSt)
		name = nb.String()
	}
	msg := ""
	if mv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.message); ok && !mv.IsUndefined() {
		var mb strings.Builder
		subSt := toStringNoAllocState{maxBytes: rem, depth: st.depth, visited: st.visited}
		vm.toStringNoAllocInto(mv, &mb, &subSt)
		msg = mb.String()
	}
	if name == "" {
		writeBoundedString(b, msg, st.maxBytes)
		return
	}
	if msg == "" {
		writeBoundedString(b, name, st.maxBytes)
		return
	}
	writeBoundedString(b, name, st.maxBytes)
	writeBoundedString(b, ": ", st.maxBytes)
	writeBoundedString(b, msg, st.maxBytes)
}

func (vm *VM) toPrimitive(v value.Value, hint string) (value.Value, error) {
	if !v.IsObject() {
		return v, nil
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, v)
	defer vm.popPinVals(pv)
	sym := vm.getWellKnown(wkSymToPrimitive)
	if sym != arena.NullOffset {
		exotic, err := vm.getPropertyAtom(vm.pinVals[pv], sym)
		if err != nil {
			return value.Undefined(), err
		}
		if !exotic.IsUndefined() && !exotic.IsNull() {
			if !vm.isCallable(exotic) {
				return value.Undefined(), vm.throwNewError("TypeError", "Symbol.toPrimitive is not a function")
			}
			exIdx := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, exotic)
			hintAtom, err := vm.internString(hint)
			if err != nil {
				return value.Undefined(), err
			}
			var hintArg [1]value.Value
			hintArg[0] = value.StringRef(hintAtom)
			res, err := vm.callValue(vm.pinVals[exIdx], vm.pinVals[pv], hintArg[:])
			if err != nil {
				return value.Undefined(), err
			}
			if res.IsObject() {
				return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert object to primitive value")
			}
			return res, nil
		}
	}
	// ES §7.1.1.1 OrdinaryToPrimitive(input, hint)
	methodNames := [2]string{"valueOf", "toString"}
	if hint == "string" {
		methodNames = [2]string{"toString", "valueOf"}
	}
	for _, name := range methodNames {
		atom, err := vm.internString(name)
		if err != nil {
			return value.Undefined(), err
		}
		method, err := vm.getPropertyAtom(vm.pinVals[pv], atom)
		if err != nil {
			return value.Undefined(), err
		}
		if vm.isCallable(method) {
			mIdx := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, method)
			res, err := vm.callValue(vm.pinVals[mIdx], vm.pinVals[pv], nil)
			vm.pinVals = vm.pinVals[:mIdx]
			if err != nil {
				return value.Undefined(), err
			}
			if !res.IsObject() {
				return res, nil
			}
		}
	}
	return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert object to primitive value")
}

func (vm *VM) toNumberVal(v value.Value) (float64, error) {
	if v.IsObject() {
		var err error
		v, err = vm.toPrimitive(v, "number")
		if err != nil {
			return 0, err
		}
	}
	if v.IsSymbol() {
		return 0, vm.throwNewError("TypeError", "Cannot convert a Symbol value to a number")
	}
	if v.IsBigInt() {
		return 0, vm.throwNewError("TypeError", "Cannot convert a BigInt value to a number")
	}
	return vm.toNumber(v), nil
}

func (vm *VM) toStringVal(v value.Value) (string, error) {
	if v.IsObject() {
		var err error
		v, err = vm.toPrimitive(v, "string")
		if err != nil {
			return "", err
		}
	}
	if v.IsSymbol() {
		return "", vm.throwNewError("TypeError", "Cannot convert a Symbol value to a string")
	}
	if v.IsBigInt() {
		return vm.bigIntToString(v, 10)
	}
	return vm.toStringNoAlloc(v), nil
}

func (vm *VM) opAdd(a, b value.Value) (value.Value, error) {
	if a.IsInt32() && b.IsInt32() {
		s := int64(a.AsInt32()) + int64(b.AsInt32())
		if s >= math.MinInt32 && s <= math.MaxInt32 {
			return value.Int32(int32(s)), nil
		}
		return value.Number(float64(s)), nil
	}
	if a.IsNumber() && b.IsNumber() {
		return value.NumberOrInt32(a.AsFloat64() + b.AsFloat64()), nil
	}
	return vm.opAddSlow(a, b)
}

// concatStringInt32 formats directly into a stack buffer, without allocating an
// intermediate string. Decimal digits and '-' cannot form a surrogate pair.
func (vm *VM) concatStringInt32(strOff uint32, n int32, strFirst bool) (value.Value, error) {
	if strFirst && uint32(n) <= 255 && vm.hot != nil && vm.hot.strIntEpoch == vm.gcEpoch {
		e := &vm.hot.strIntCache[((strOff>>3)+uint32(n))&255]
		if e.strOff == strOff && e.n == uint8(n) {
			if err := vm.chargeFuel(uint64(e.cost)); err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(e.resOff), nil
		}
	}
	var numBuf [12]byte
	var digits []byte
	if uint32(n) < 10 {
		numBuf[0] = byte('0' + n)
		digits = numBuf[:1]
	} else if uint32(n) < 100 {
		numBuf[0] = byte('0' + n/10)
		numBuf[1] = byte('0' + n%10)
		digits = numBuf[:2]
	} else if uint32(n) < 1000 {
		numBuf[0] = byte('0' + n/100)
		numBuf[1] = byte('0' + (n/10)%10)
		numBuf[2] = byte('0' + n%10)
		digits = numBuf[:3]
	} else if uint32(n) < 10000 {
		numBuf[0] = byte('0' + n/1000)
		numBuf[1] = byte('0' + (n/100)%10)
		numBuf[2] = byte('0' + (n/10)%10)
		numBuf[3] = byte('0' + n%10)
		digits = numBuf[:4]
	} else {
		digits = strconv.AppendInt(numBuf[:0], int64(n), 10)
	}
	totalLen := uint64(vm.arena.StringLen(strOff)) + uint64(len(digits))
	cost := 1 + totalLen/32
	if err := vm.chargeFuel(cost); err != nil {
		return value.Undefined(), err
	}
	off, err := vm.arena.AllocStringConcatASCII(strOff, digits, strFirst)
	if err != nil {
		return vm.retryConcatStringASCII(strOff, digits, strFirst, err)
	}
	if strFirst && uint32(n) <= 255 && cost <= 255 && vm.hot != nil {
		hot := vm.hot
		if hot.strIntEpoch != vm.gcEpoch {
			clear(hot.strIntCache[:])
			hot.strIntEpoch = vm.gcEpoch
		}
		hot.strIntCache[((strOff>>3)+uint32(n))&255] = strIntCacheEntry{
			strOff: strOff,
			resOff: off,
			n:      uint8(n),
			cost:   uint8(cost),
		}
	}
	return value.StringRef(off), nil
}

//go:noinline
func (vm *VM) retryConcatStringASCII(strOff uint32, extra []byte, strFirst bool, err error) (value.Value, error) {
	if !errors.Is(err, libcm.ErrOutOfMemory) {
		return value.Undefined(), err
	}
	// The arena only schedules GC on allocation; the source needs pinning
	// here, where we actually collect and retry with the relocated offset.
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, strOff)
	err = vm.collectGC()
	strOff = vm.pinOffs[po]
	vm.pinOffs = vm.pinOffs[:po]
	if err != nil {
		return value.Undefined(), err
	}
	off, err := vm.arena.AllocStringConcatASCII(strOff, extra, strFirst)
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
}

func (vm *VM) opAddSlow(a, b value.Value) (value.Value, error) {
	if a.IsString() && b.IsInt32() {
		return vm.concatStringInt32(a.RefOffset(), b.AsInt32(), true)
	}
	if a.IsInt32() && b.IsString() {
		return vm.concatStringInt32(b.RefOffset(), a.AsInt32(), false)
	}
	return vm.opAddCoerced(a, b)
}

//go:noinline
func (vm *VM) opAddCoerced(a, b value.Value) (value.Value, error) {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, a, b)
	defer vm.popPinVals(pv)
	if a.IsObject() {
		var err error
		a, err = vm.toPrimitive(a, "default")
		if err != nil {
			return value.Undefined(), err
		}
		vm.pinVals[pv] = a
		b = vm.pinVals[pv+1]
	}
	if b.IsObject() {
		var err error
		b, err = vm.toPrimitive(b, "default")
		if err != nil {
			return value.Undefined(), err
		}
		vm.pinVals[pv+1] = b
		a = vm.pinVals[pv]
	}
	if a.IsSymbol() || b.IsSymbol() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot convert a Symbol value to a string")
	}
	if a.IsString() || b.IsString() {
		if a.IsString() && b.IsString() {
			totalLen := uint64(vm.arena.StringLen(a.RefOffset())) + uint64(vm.arena.StringLen(b.RefOffset()))
			if err := vm.chargeFuel(1 + totalLen/32); err != nil {
				return value.Undefined(), err
			}
			off, err := vm.arena.AllocStringConcat(a.RefOffset(), b.RefOffset())
			if errors.Is(err, libcm.ErrOutOfMemory) {
				if err := vm.collectGC(); err != nil {
					return value.Undefined(), err
				}
				a = vm.pinVals[pv]
				b = vm.pinVals[pv+1]
				off, err = vm.arena.AllocStringConcat(a.RefOffset(), b.RefOffset())
			}
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
		if b.IsInt32() {
			return vm.concatStringInt32(a.RefOffset(), b.AsInt32(), true)
		}
		if a.IsInt32() {
			return vm.concatStringInt32(b.RefOffset(), a.AsInt32(), false)
		}
		left, err := vm.toStringVal(a)
		if err != nil {
			return value.Undefined(), err
		}
		right, err := vm.toStringVal(b)
		if err != nil {
			return value.Undefined(), err
		}
		s := concatWTF8(left, right)
		off, err := vm.allocString(s)
		if err != nil {
			return value.Undefined(), err
		}
		return value.StringRef(off), nil
	}
	if a.IsBigInt() || b.IsBigInt() {
		if !a.IsBigInt() || !b.IsBigInt() {
			return value.Undefined(), vm.throwNewError("TypeError", "Cannot mix BigInt and other types, use explicit conversions")
		}
		return vm.opBigIntAdd(a, b)
	}
	if a.IsObject() || b.IsObject() {
		// Primitive conversion: for non-Date objects, default ToPrimitive is string if either is object.
		isADate := a.IsObject() && vm.arena.CellKindOf(a.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(a.RefOffset())&objFlagDate) != 0
		isBDate := b.IsObject() && vm.arena.CellKindOf(b.RefOffset()) == arena.KindObject && (vm.arena.CellFlagsOf(b.RefOffset())&objFlagDate) != 0
		if !isADate && !isBDate {
			s := vm.toStringNoAlloc(a) + vm.toStringNoAlloc(b)
			off, err := vm.allocString(s)
			if err != nil {
				return value.Undefined(), err
			}
			return value.StringRef(off), nil
		}
	}
	return value.NumberOrInt32(vm.toNumber(a) + vm.toNumber(b)), nil
}

func jsPow(base, exp float64) float64 {
	if math.IsNaN(exp) {
		return math.NaN()
	}
	if exp == 0 {
		return 1
	}
	if math.IsNaN(base) {
		return math.NaN()
	}
	if (base == 1 || base == -1) && math.IsInf(exp, 0) {
		return math.NaN()
	}
	return math.Pow(base, exp)
}

func (vm *VM) strictEqual(a, b value.Value) bool {
	if a.IsNumber() && b.IsNumber() {
		af := a.AsFloat64()
		bf := b.AsFloat64()
		if math.IsNaN(af) || math.IsNaN(bf) {
			return false
		}
		return af == bf
	}
	if a.IsString() && b.IsString() {
		return vm.arena.StringsEqual(a.RefOffset(), b.RefOffset())
	}
	if a.IsBigInt() && b.IsBigInt() {
		return vm.bigIntEqual(a, b)
	}
	return a == b
}

func (vm *VM) sameValue(a, b value.Value) bool {
	if a.IsNumber() && b.IsNumber() {
		af := a.AsFloat64()
		bf := b.AsFloat64()
		if math.IsNaN(af) && math.IsNaN(bf) {
			return true
		}
		if af == 0 && bf == 0 {
			return math.Signbit(af) == math.Signbit(bf)
		}
		return af == bf
	}
	if a.IsString() && b.IsString() {
		return vm.arena.StringsEqual(a.RefOffset(), b.RefOffset())
	}
	if a.IsBigInt() && b.IsBigInt() {
		return vm.bigIntEqual(a, b)
	}
	return a == b
}

func (vm *VM) sameValueZero(a, b value.Value) bool {
	if a == b {
		return true
	}
	if a.IsString() && b.IsString() {
		return vm.arena.StringsEqual(a.RefOffset(), b.RefOffset())
	}
	if a.IsBigInt() && b.IsBigInt() {
		return vm.bigIntEqual(a, b)
	}
	return a.SameValueZero(b)
}

func (vm *VM) abstractEqual(a, b value.Value) (bool, error) {
	if a.Tag() == b.Tag() || (a.IsNumber() && b.IsNumber()) {
		return vm.strictEqual(a, b), nil
	}
	if (a.IsNull() && b.IsUndefined()) || (a.IsUndefined() && b.IsNull()) {
		return true, nil
	}
	if a.IsObject() && (b.IsString() || b.IsNumber() || b.IsBigInt() || b.IsSymbol()) {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, b)
		pa, err := vm.toPrimitive(a, "default")
		b = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return false, err
		}
		if !pa.IsObject() {
			return vm.abstractEqual(pa, b)
		}
		return false, nil
	}
	if b.IsObject() && (a.IsString() || a.IsNumber() || a.IsBigInt() || a.IsSymbol()) {
		pv := len(vm.pinVals)
		vm.pinVals = append(vm.pinVals, a)
		pb, err := vm.toPrimitive(b, "default")
		a = vm.pinVals[pv]
		vm.pinVals = vm.pinVals[:pv]
		if err != nil {
			return false, err
		}
		if !pb.IsObject() {
			return vm.abstractEqual(a, pb)
		}
		return false, nil
	}
	if a.IsBigInt() && b.IsNumber() {
		return vm.bigIntEqualNumber(a, b.AsFloat64()), nil
	}
	if a.IsNumber() && b.IsBigInt() {
		return vm.bigIntEqualNumber(b, a.AsFloat64()), nil
	}
	if a.IsBigInt() && b.IsString() {
		bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(b.RefOffset())))
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		return vm.valueToBigInt(a).Cmp(bi) == 0, nil
	}
	if a.IsString() && b.IsBigInt() {
		bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(a.RefOffset())))
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		return bi.Cmp(vm.valueToBigInt(b)) == 0, nil
	}
	if a.IsNumber() && b.IsString() {
		return a.AsFloat64() == vm.toNumber(b), nil
	}
	if a.IsString() && b.IsNumber() {
		return vm.toNumber(a) == b.AsFloat64(), nil
	}
	if a.IsBool() {
		return vm.abstractEqual(value.NumberOrInt32(vm.toNumber(a)), b)
	}
	if b.IsBool() {
		return vm.abstractEqual(a, value.NumberOrInt32(vm.toNumber(b)))
	}
	return false, nil
}

func (vm *VM) compareLt(a, b value.Value) (bool, error) {
	if a.IsInt32() && b.IsInt32() {
		return a.AsInt32() < b.AsInt32(), nil
	}
	if a.IsNumber() && b.IsNumber() {
		return a.AsFloat64() < b.AsFloat64(), nil
	}
	return vm.compareLtSlow(a, b)
}

func (vm *VM) compareLtSlow(a, b value.Value) (bool, error) {
	uA := vm.pinVal(&a)
	defer uA()
	uB := vm.pinVal(&b)
	defer uB()
	if a.IsObject() {
		var err error
		a, err = vm.toPrimitive(a, "number")
		if err != nil {
			return false, err
		}
	}
	if b.IsObject() {
		var err error
		b, err = vm.toPrimitive(b, "number")
		if err != nil {
			return false, err
		}
	}
	return vm.compareLtPrimitives(a, b)
}

func (vm *VM) compareGtSlow(a, b value.Value) (bool, error) {
	uA := vm.pinVal(&a)
	defer uA()
	uB := vm.pinVal(&b)
	defer uB()
	if a.IsObject() {
		var err error
		a, err = vm.toPrimitive(a, "number")
		if err != nil {
			return false, err
		}
	}
	if b.IsObject() {
		var err error
		b, err = vm.toPrimitive(b, "number")
		if err != nil {
			return false, err
		}
	}
	return vm.compareLtPrimitives(b, a)
}

func (vm *VM) compareLtPrimitives(a, b value.Value) (bool, error) {
	if a.IsString() && b.IsString() {
		return compareStringUTF16(vm.arena.ReadString(a.RefOffset()), vm.arena.ReadString(b.RefOffset())) < 0, nil
	}
	if a.IsBigInt() && b.IsBigInt() {
		return vm.valueToBigInt(a).Cmp(vm.valueToBigInt(b)) < 0, nil
	}
	if a.IsBigInt() {
		if b.IsString() {
			bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(b.RefOffset())))
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
			return vm.valueToBigInt(a).Cmp(bi) < 0, nil
		}
		bf, err := vm.toNumberVal(b)
		if err != nil {
			return false, err
		}
		cmp, ok := vm.bigIntCmpNumber(a, bf)
		return ok && cmp < 0, nil
	}
	if b.IsBigInt() {
		if a.IsString() {
			bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(a.RefOffset())))
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
			return bi.Cmp(vm.valueToBigInt(b)) < 0, nil
		}
		af, err := vm.toNumberVal(a)
		if err != nil {
			return false, err
		}
		cmp, ok := vm.bigIntCmpNumber(b, af)
		return ok && cmp > 0, nil
	}
	af, err := vm.toNumberVal(a)
	if err != nil {
		return false, err
	}
	bf, err := vm.toNumberVal(b)
	if err != nil {
		return false, err
	}
	if math.IsNaN(af) || math.IsNaN(bf) {
		return false, nil
	}
	return af < bf, nil
}

func (vm *VM) compareLte(a, b value.Value) (bool, error) {
	if a.IsInt32() && b.IsInt32() {
		return a.AsInt32() <= b.AsInt32(), nil
	}
	if a.IsNumber() && b.IsNumber() {
		return a.AsFloat64() <= b.AsFloat64(), nil
	}
	return vm.compareLteSlow(a, b)
}

func (vm *VM) compareLteSlow(a, b value.Value) (bool, error) {
	uA := vm.pinVal(&a)
	defer uA()
	uB := vm.pinVal(&b)
	defer uB()
	if a.IsObject() {
		var err error
		a, err = vm.toPrimitive(a, "number")
		if err != nil {
			return false, err
		}
	}
	if b.IsObject() {
		var err error
		b, err = vm.toPrimitive(b, "number")
		if err != nil {
			return false, err
		}
	}
	return vm.compareLtePrimitives(a, b)
}

func (vm *VM) compareGteSlow(a, b value.Value) (bool, error) {
	uA := vm.pinVal(&a)
	defer uA()
	uB := vm.pinVal(&b)
	defer uB()
	if a.IsObject() {
		var err error
		a, err = vm.toPrimitive(a, "number")
		if err != nil {
			return false, err
		}
	}
	if b.IsObject() {
		var err error
		b, err = vm.toPrimitive(b, "number")
		if err != nil {
			return false, err
		}
	}
	return vm.compareLtePrimitives(b, a)
}

func (vm *VM) compareLtePrimitives(a, b value.Value) (bool, error) {
	if a.IsString() && b.IsString() {
		return compareStringUTF16(vm.arena.ReadString(a.RefOffset()), vm.arena.ReadString(b.RefOffset())) <= 0, nil
	}
	if a.IsBigInt() && b.IsBigInt() {
		return vm.valueToBigInt(a).Cmp(vm.valueToBigInt(b)) <= 0, nil
	}
	if a.IsBigInt() {
		if b.IsString() {
			bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(b.RefOffset())))
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
			return vm.valueToBigInt(a).Cmp(bi) <= 0, nil
		}
		bf, err := vm.toNumberVal(b)
		if err != nil {
			return false, err
		}
		cmp, ok := vm.bigIntCmpNumber(a, bf)
		return ok && cmp <= 0, nil
	}
	if b.IsBigInt() {
		if a.IsString() {
			bi, ok, err := vm.parseBigIntString(unsafeBytesString(vm.arena.StringBytes(a.RefOffset())))
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
			return bi.Cmp(vm.valueToBigInt(b)) <= 0, nil
		}
		af, err := vm.toNumberVal(a)
		if err != nil {
			return false, err
		}
		cmp, ok := vm.bigIntCmpNumber(b, af)
		return ok && cmp >= 0, nil
	}
	af, err := vm.toNumberVal(a)
	if err != nil {
		return false, err
	}
	bf, err := vm.toNumberVal(b)
	if err != nil {
		return false, err
	}
	if math.IsNaN(af) || math.IsNaN(bf) {
		return false, nil
	}
	return af <= bf, nil
}

func (vm *VM) typeofVal(v value.Value) string {
	if v.IsUndefined() {
		return "undefined"
	}
	if v.IsNull() {
		return "object"
	}
	if v.IsBool() {
		return "boolean"
	}
	if v.IsNumber() {
		return "number"
	}
	if v.IsString() {
		return "string"
	}
	if v.IsSymbol() {
		return "symbol"
	}
	if v.IsBigInt() {
		return "bigint"
	}
	if v.IsObject() {
		off := v.RefOffset()
		k := vm.arena.CellKindOf(off)
		if k == arena.KindClosure {
			return "function"
		}
		if k == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
			return "function"
		}
		if k == arena.KindProxy && (vm.arena.CellFlagsOf(off)&proxyFlagCallable) != 0 {
			return "function"
		}
		return "object"
	}
	return "undefined"
}

func (vm *VM) instanceofVal(lhs, rhs value.Value) (bool, error) {
	if !rhs.IsObject() {
		return false, vm.throwNewError("TypeError", "Right-hand side of 'instanceof' is not an object")
	}
	uLhs := vm.pinVal(&lhs)
	defer uLhs()
	uRhs := vm.pinVal(&rhs)
	defer uRhs()

	// Check Symbol.hasInstance first per ECMAScript InstanceofOperator.
	symHasInst := vm.getWellKnown(wkSymHasInstance)
	if symHasInst != arena.NullOffset {
		hasInstFn, err := vm.getPropertyAtom(rhs, symHasInst)
		if err != nil {
			return false, err
		}
		if !hasInstFn.IsUndefined() && !hasInstFn.IsNull() {
			if !vm.isCallable(hasInstFn) {
				return false, vm.throwNewError("TypeError", "Symbol.hasInstance is not a function")
			}
			res, err := vm.callValue(hasInstFn, rhs, []value.Value{lhs})
			if err != nil {
				return false, err
			}
			return vm.isTruthy(res), nil
		}
	}

	if !vm.isCallable(rhs) {
		return false, vm.throwNewError("TypeError", "Right-hand side of 'instanceof' is not callable")
	}
	return vm.ordinaryHasInstance(rhs, lhs)
}

// ordinaryHasInstance implements ES262 7.3.22 OrdinaryHasInstance(C, O).
func (vm *VM) ordinaryHasInstance(c, o value.Value) (bool, error) {
	if !vm.isCallable(c) {
		return false, nil
	}
	if c.IsObject() && vm.arena.CellKindOf(c.RefOffset()) == arena.KindObject {
		if target, hasBound := vm.arena.ObjectGet(c.RefOffset(), vm.atoms.slotBoundTarget); hasBound {
			if err := vm.chargeFuel(1); err != nil {
				return false, err
			}
			if vm.nestingDepth >= int(vm.cfg.MaxCallDepth) {
				return false, vm.throwNewError("RangeError", "Maximum call stack size exceeded")
			}
			vm.nestingDepth++
			res, err := vm.instanceofVal(o, target)
			vm.nestingDepth--
			return res, err
		}
	}
	if !o.IsObject() {
		return false, nil
	}
	uC := vm.pinVal(&c)
	defer uC()
	uO := vm.pinVal(&o)
	defer uO()

	protoVal, err := vm.getPropertyAtom(c, vm.atoms.prototype)
	if err != nil {
		return false, err
	}
	if !protoVal.IsObject() {
		return false, vm.throwNewError("TypeError", "Function has non-object prototype in instanceof check")
	}
	uProto := vm.pinVal(&protoVal)
	defer uProto()

	curVal, err := vm.getPrototypeOfVal(o)
	if err != nil {
		return false, err
	}
	uCur := vm.pinVal(&curVal)
	defer uCur()
	for steps := 0; curVal.IsObject() && steps < 256; steps++ {
		if curVal.RefOffset() == protoVal.RefOffset() {
			return true, nil
		}
		curVal, err = vm.getPrototypeOfVal(curVal)
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func (vm *VM) protoOf(off uint32) uint32 {
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject:
		return vm.arena.ObjectProto(off)
	case arena.KindArray:
		return vm.arena.ArrayProto(off)
	case arena.KindClosure:
		_, _, p := vm.arena.ClosureHandles(off)
		return p
	default:
		return arena.NullOffset
	}
}

func (vm *VM) opIn(lhs, rhs value.Value) (bool, error) {
	if !rhs.IsObject() {
		return false, vm.throwNewError("TypeError", "Cannot use 'in' operator to search in non-object")
	}
	pv, po := len(vm.pinVals), len(vm.pinOffs)
	vm.pinVals = append(vm.pinVals, lhs, rhs)
	defer vm.popPins(pv, po)
	var keyAtom uint32
	if lhs.IsSymbol() {
		keyAtom = lhs.RefOffset()
	} else {
		var keyStr string
		var err error
		if lhs.IsBigInt() {
			keyStr, err = vm.bigIntToString(lhs, 10)
			if err != nil {
				return false, err
			}
		} else {
			keyStr = vm.toStringNoAlloc(lhs)
		}
		if isInternalKey(keyStr) {
			return false, nil
		}
		keyAtom, err = vm.internString(keyStr)
		if err != nil {
			return false, err
		}
	}
	vm.pinOffs = append(vm.pinOffs, keyAtom)
	cur := vm.pinVals[pv+1].RefOffset()
	for steps := 0; cur != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(cur)
		if ck == arena.KindProxy {
			return vm.proxyHas(cur, vm.keyAtomToValue(keyAtom))
		}
		if ck == arena.KindArray {
			if vm.arena.ArrayPropTable(cur) != arena.NullOffset && vm.arena.ObjectHas(cur, keyAtom) {
				return true, nil
			}
			if vm.arena.CellKindOf(keyAtom) == arena.KindString {
				keyStr := vm.arena.ReadString(keyAtom)
				if keyStr == "length" {
					return true, nil
				}
				if idx, ok := parseArrayIndex(keyStr); ok {
					if _, has := vm.arena.ArrayHasDenseElem(cur, idx); has {
						return true, nil
					}
				}
			}
		}
		if len(vm.modList) > 0 && ck == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(cur); mod != nil {
				return vm.moduleNsHasProperty(mod, isDeferred, keyAtom)
			}
		}
		if ck == arena.KindObject && (vm.arena.CellFlagsOf(cur)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				if !isUint32 {
					return false, nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(cur)
				return !oob && idx < elemLen, nil
			}
		}
		if (ck == arena.KindObject || ck == arena.KindClosure) && vm.arena.ObjectHas(cur, keyAtom) {
			return true, nil
		}
		cur = vm.protoOf(cur)
	}
	return false, nil
}

// ---- Property & Element Access ----

func parseArrayIndex(s string) (uint32, bool) {
	if len(s) == 0 || len(s) > 10 {
		return 0, false
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + uint64(c-'0')
	}
	if n >= math.MaxUint32 {
		return 0, false
	}
	return uint32(n), true
}

func (vm *VM) getProp(obj value.Value, name string) (value.Value, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	keyAtom, err := vm.internString(name)
	if err != nil {
		return value.Undefined(), err
	}
	return vm.getPropertyAtom(obj, keyAtom)
}

func (vm *VM) propKeyAtom(key value.Value) (uint32, error) {
	if key.IsString() {
		return vm.internStringCell(key.RefOffset())
	}
	if key.IsSymbol() {
		return key.RefOffset(), nil
	}
	if key.IsObject() {
		prim, err := vm.toPrimitive(key, "string")
		if err != nil {
			return 0, err
		}
		if prim.IsSymbol() {
			return prim.RefOffset(), nil
		}
		if prim.IsString() {
			return vm.internStringCell(prim.RefOffset())
		}
		key = prim
	}
	s, err := vm.toStringVal(key)
	if err != nil {
		return 0, err
	}
	return vm.internString(s)
}

func (vm *VM) keyAtomLabel(keyAtom uint32) string {
	if vm.arena.CellKindOf(keyAtom) == arena.KindSymbol {
		return vm.symbolToString(keyAtom)
	}
	return vm.arena.ReadString(keyAtom)
}

func (vm *VM) isInternalKeyAtom(keyAtom uint32) bool {
	if vm.arena.CellKindOf(keyAtom) == arena.KindSymbol {
		return (vm.arena.CellFlagsOf(keyAtom) & arena.SymFlagPrivate) != 0
	}
	b, ok := vm.arena.StringFirstByte(keyAtom)
	return ok && b == 0
}

func (vm *VM) resolvePropEntry(receiver value.Value, val value.Value, flags uint32) (value.Value, error) {
	if (flags & arena.PropFlagAccessor) != 0 {
		if !val.IsInternal() {
			return value.Undefined(), nil
		}
		getter, _ := vm.arena.AccessorHandles(val.RefOffset())
		if getter == arena.NullOffset {
			return value.Undefined(), nil
		}
		return vm.callValue(value.ObjectRef(getter), receiver, nil)
	}
	return val, nil
}

// builtinMethod caches only immediate, ordinary, own data properties of the
// watched builtins. Callers must rule out receiver shadowing and virtual own
// properties first. Misses (including accessors, proxies and inherited methods)
// take the original lookup path, with all of its receiver and pinning rules.
func (vm *VM) builtinMethod(proto, atom uint32) (value.Value, bool) {
	if ic := vm.builtinMethodEntry(proto, atom); ic != nil {
		return ic.callee, true
	}
	return value.Undefined(), false
}

func (vm *VM) builtinMethodEntry(proto, atom uint32) *methodICEntry {
	if proto == arena.NullOffset {
		return nil
	}
	hot := vm.hot
	gcEpoch := vm.gcEpoch
	mutationEpoch := vm.arena.PrototypeEpoch()
	ic := &hot.methodIC[((atom>>4)^(proto>>3))&63]
	if ic.gcEpoch == gcEpoch && ic.mutationEpoch == mutationEpoch && ic.proto == proto && ic.atom == atom {
		return ic
	}
	return vm.fillBuiltinMethod(ic, proto, atom, gcEpoch)
}

func (vm *VM) ensureMethodProtosWatched(gcEpoch uint32) bool {
	hot := vm.hot
	if hot == nil {
		return false
	}
	if hot.methodProtoGC == gcEpoch {
		return true
	}
	hot.methodProtos = [10]uint32{
		vm.arena.GetRoot(arena.RootObjectProto), vm.arena.GetRoot(arena.RootArrayProto),
		vm.arena.GetRoot(arena.RootStringProto), vm.getWellKnown(wkMapProto), vm.getWellKnown(wkSetProto),
		vm.getWellKnown(wkArrayIteratorProto), vm.getWellKnown(wkIteratorProto),
		vm.getWellKnown(wkRegExpProto), vm.getWellKnown(wkPromiseProto), vm.getWellKnown(wkPromiseCtor),
	}
	for _, off := range hot.methodProtos {
		if off == arena.NullOffset {
			return false // bootstrap not yet complete
		}
	}
	vm.arena.WatchPrototypeSet(hot.methodProtos)
	hot.methodProtoGC = gcEpoch
	return true
}

//go:noinline
func (vm *VM) fillBuiltinMethod(ic *methodICEntry, proto, atom, gcEpoch uint32) *methodICEntry {
	hot := vm.hot
	if !vm.ensureMethodProtosWatched(gcEpoch) {
		return nil
	}
	// Object.prototype is watched for invalidation but not cached as a method
	// holder. Also leave namespace objects and synthetic string/index keys to
	// the original lookup path.
	w := &hot.methodProtos
	if (proto != w[1] && proto != w[2] && proto != w[3] && proto != w[4] &&
		proto != w[7] && proto != w[8] && proto != w[9]) || len(vm.modList) != 0 ||
		vm.arena.CellKindOf(atom) != arena.KindString || vm.isInternalKeyAtom(atom) || atom == vm.atoms.length {
		return nil
	}
	if _, ok := vm.arena.StringParseArrayIndex(atom); ok {
		return nil
	}
	if callee, flags, ok := vm.arena.ObjectGetEntry(proto, atom); ok && flags&arena.PropFlagAccessor == 0 && callee.IsObject() {
		nid := int32(-1)
		if off := callee.RefOffset(); vm.arena.CellKindOf(off) == arena.KindObject && vm.arena.CellFlagsOf(off)&objFlagNativeFn != 0 {
			if id, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID); ok && id.IsInt32() {
				nid = id.AsInt32()
			}
		}
		*ic = methodICEntry{nid: nid, mutationEpoch: vm.arena.PrototypeEpoch(), gcEpoch: gcEpoch, proto: proto, atom: atom, callee: callee}
		return ic
	}
	return nil
}

func (vm *VM) lookupProtoChainWithReceiver(proto uint32, keyAtom uint32, receiver value.Value) (value.Value, error) {
	if v, ok := vm.builtinMethod(proto, keyAtom); ok {
		return v, nil
	}
	for steps := 0; proto != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(proto)
		if ck == arena.KindProxy {
			return vm.proxyGet(proto, vm.keyAtomToValue(keyAtom), receiver)
		}
		if len(vm.modList) > 0 && ck == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(proto); mod != nil {
				return vm.moduleNsGet(mod, isDeferred, keyAtom, receiver)
			}
		}
		if ck == arena.KindObject || ck == arena.KindClosure || (ck == arena.KindArray && vm.arena.ArrayPropTable(proto) != arena.NullOffset) {
			if v, fl, ok := vm.arena.ObjectGetEntry(proto, keyAtom); ok {
				return vm.resolvePropEntry(receiver, v, fl)
			}
		}
		if ck == arena.KindArray && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if keyAtom == vm.atoms.length {
				return value.NumberOrInt32(float64(vm.arena.ArrayLen(proto))), nil
			}
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				if v, has := vm.arena.ArrayHasDenseElem(proto, idx); has {
					return v, nil
				}
			}
		}
		proto = vm.protoOf(proto)
	}
	return value.Undefined(), nil
}

func (vm *VM) lookupProtoForSet(proto uint32, keyAtom uint32) (value.Value, uint32, uint32, int) {
	isStr := vm.arena.CellKindOf(keyAtom) == arena.KindString
	for steps := 0; proto != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(proto)
		if ck == arena.KindProxy {
			return value.Undefined(), 0, proto, 2
		}
		if ck == arena.KindObject || ck == arena.KindClosure || (ck == arena.KindArray && vm.arena.ArrayPropTable(proto) != arena.NullOffset) {
			if v, fl, ok := vm.arena.ObjectGetEntry(proto, keyAtom); ok {
				return v, fl, proto, 1
			}
		}
		if ck == arena.KindObject && (vm.arena.CellFlagsOf(proto)&objFlagTypedArray) != 0 && isStr {
			if _, _, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				return value.Undefined(), 0, proto, 3
			}
		}
		if ck == arena.KindArray && isStr {
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				if v, has := vm.arena.ArrayHasDenseElem(proto, idx); has {
					return v, arena.PropFlagDefault, proto, 1
				}
			}
		}
		proto = vm.protoOf(proto)
	}
	return value.Undefined(), 0, arena.NullOffset, 0
}

func (vm *VM) lookupProtoChainEntry(proto uint32, keyAtom uint32) (value.Value, uint32, bool) {
	for steps := 0; proto != arena.NullOffset && steps < 64; steps++ {
		ck := vm.arena.CellKindOf(proto)
		if ck == arena.KindObject || ck == arena.KindClosure || (ck == arena.KindArray && vm.arena.ArrayPropTable(proto) != arena.NullOffset) {
			if v, fl, ok := vm.arena.ObjectGetEntry(proto, keyAtom); ok {
				return v, fl, true
			}
		}
		if ck == arena.KindArray && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				if v, has := vm.arena.ArrayHasDenseElem(proto, idx); has {
					return v, arena.PropFlagDefault, true
				}
			}
		}
		proto = vm.protoOf(proto)
	}
	return value.Undefined(), 0, false
}

func (vm *VM) closureOwnNameAtom(clOff uint32) uint32 {
	tmplOff, _, _ := vm.arena.ClosureHandles(clOff)
	nameAtom, _, _, _ := vm.arena.FuncTemplateHandles(tmplOff)
	if nameAtom == arena.NullOffset {
		return vm.atoms.empty
	}
	s := vm.arena.ReadString(nameAtom)
	if s == "<arrow>" || s == "<method>" || s == "<accessor>" {
		return vm.atoms.empty
	}
	return nameAtom
}

// ensureClosureMeta lazily materializes own `length` and `name` properties on
// a KindClosure or native function KindObject with ES262 descriptor
// {writable: false, enumerable: false, configurable: true}.
// Safe across GC: pins clOff and returns the (possibly moved) offset.
func (vm *VM) ensureClosureMeta(clOff uint32) (uint32, error) {
	ck := vm.arena.CellKindOf(clOff)
	if ck == arena.KindObject {
		if (vm.arena.CellFlagsOf(clOff) & objFlagNativeFn) == 0 {
			return clOff, nil
		}
		if _, ok := vm.objectGetName(clOff, slotFuncName); ok {
			return clOff, nil
		}
		nidVal, ok := vm.arena.ObjectGet(clOff, vm.atoms.slotNativeID)
		if !ok || !nidVal.IsInt32() {
			return clOff, nil
		}
		nid := int(nidVal.AsInt32())
		entry, ok := vm.nativeAt(nid)
		if !ok {
			return clOff, nil
		}
		uCl := vm.pinOff(&clOff)
		defer uCl()
		if !vm.arena.ObjectHas(clOff, vm.atoms.length) {
			if err := vm.objectDefineProp(clOff, vm.atoms.length, value.Int32(entry.length), arena.PropFlagConfigurable); err != nil {
				return clOff, err
			}
		}
		if !vm.arena.ObjectHas(clOff, vm.atoms.name) {
			nameOff, err := vm.internString(entry.name)
			if err != nil {
				return clOff, err
			}
			if err := vm.objectDefineProp(clOff, vm.atoms.name, value.StringRef(nameOff), arena.PropFlagConfigurable); err != nil {
				return clOff, err
			}
		}
		if err := vm.objectSetName(clOff, slotFuncName, value.Bool(true)); err != nil {
			return clOff, err
		}
		return clOff, nil
	}
	if (vm.arena.CellFlagsOf(clOff) & closureFlagMetaInit) != 0 {
		return clOff, nil
	}
	uCl := vm.pinOff(&clOff)
	defer uCl()
	tmplOff, _, _ := vm.arena.ClosureHandles(clOff)
	proto := vm.protoByID(uint32(vm.arena.CellFlagsOf(tmplOff)))
	nameAtom := vm.closureOwnNameAtom(clOff)
	uName := vm.pinOff(&nameAtom)
	defer uName()
	if err := vm.objectDefineProp(clOff, vm.atoms.length, value.Int32(int32(proto.ExpectedArgs)), arena.PropFlagConfigurable); err != nil {
		return clOff, err
	}
	if err := vm.objectDefineProp(clOff, vm.atoms.name, value.StringRef(nameAtom), arena.PropFlagConfigurable); err != nil {
		return clOff, err
	}
	if proto.IsGenerator && !vm.arena.ObjectHas(clOff, vm.atoms.prototype) {
		protoBase := vm.getWellKnown(wkGeneratorProto)
		if proto.IsAsync {
			protoBase = vm.getWellKnown(wkAsyncGeneratorProto)
		}
		pObj, err := vm.allocObject(protoBase)
		if err != nil {
			return clOff, err
		}
		uP := vm.pinOff(&pObj)
		_ = vm.objectDefineProp(clOff, vm.atoms.prototype, value.ObjectRef(pObj), arena.PropFlagWritable)
		uP()
	}
	vm.arena.SetCellFlags(clOff, vm.arena.CellFlagsOf(clOff)|closureFlagMetaInit)
	return clOff, nil
}

func (vm *VM) getPropertyAtom(obj value.Value, keyAtom uint32) (value.Value, error) {
	return vm.getPropertyAtomWithReceiver(obj, keyAtom, obj)
}

func (vm *VM) getPropertyAtomWithReceiver(obj value.Value, keyAtom uint32, receiver value.Value) (value.Value, error) {
	if obj.IsNull() || obj.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("Cannot read properties of %s (reading '%s')", vm.toStringNoAlloc(obj), vm.keyAtomLabel(keyAtom)))
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return value.Undefined(), nil
	}
	isSymKey := vm.arena.CellKindOf(keyAtom) == arena.KindSymbol

	// Primitive property lookups (String, Number, Boolean, Symbol).
	if obj.IsString() {
		if !isSymKey {
			if keyAtom == vm.atoms.length {
				if asciiLen, ok := vm.arena.StringASCIILen(obj.RefOffset()); ok && asciiLen <= math.MaxInt32 {
					return value.Int32(int32(asciiLen)), nil
				}
				s := vm.arena.ReadString(obj.RefOffset())
				return value.Int32(int32(utf16Len(s))), nil
			}
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				s := vm.arena.ReadString(obj.RefOffset())
				if ch, ok := utf16CharAt(s, int(idx)); ok {
					sOff, err := vm.allocString(ch)
					if err != nil {
						return value.Undefined(), err
					}
					return value.StringRef(sOff), nil
				}
				return value.Undefined(), nil
			}
		}
		return vm.lookupProtoChainWithReceiver(vm.arena.GetRoot(arena.RootStringProto), keyAtom, receiver)
	}
	if obj.IsNumber() {
		return vm.lookupProtoChainWithReceiver(vm.getWellKnown(wkNumberProto), keyAtom, receiver)
	}
	if obj.IsBool() {
		return vm.lookupProtoChainWithReceiver(vm.getWellKnown(wkBooleanProto), keyAtom, receiver)
	}
	if obj.IsSymbol() {
		return vm.lookupProtoChainWithReceiver(vm.getWellKnown(wkSymbolProto), keyAtom, receiver)
	}
	if obj.IsBigInt() {
		return vm.lookupProtoChainWithReceiver(vm.getWellKnown(wkBigIntProto), keyAtom, receiver)
	}
	if !obj.IsObject() {
		return value.Undefined(), nil
	}

	off := obj.RefOffset()
	switch vm.arena.CellKindOf(off) {
	case arena.KindProxy:
		return vm.proxyGet(off, vm.keyAtomToValue(keyAtom), receiver)

	case arena.KindArray:
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if v, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
				return vm.resolvePropEntry(receiver, v, fl)
			}
		}
		if isSymKey {
			if keyAtom == vm.getWellKnown(wkSymIsConcatSpreadable) {
				fl := vm.arena.CellFlagsOf(off)
				if (fl & arrFlagConcatSpreadableSet) != 0 {
					return value.Bool((fl & arrFlagConcatSpreadableVal) != 0), nil
				}
			}
		} else {
			if keyAtom == vm.atoms.length {
				return value.NumberOrInt32(float64(vm.arena.ArrayLen(off))), nil
			}
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				if v, has := vm.arena.ArrayHasDenseElem(off, idx); has {
					return v, nil
				}
			}
		}
		return vm.lookupProtoChainWithReceiver(vm.arena.ArrayProto(off), keyAtom, receiver)

	case arena.KindClosure:
		if v, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			return vm.resolvePropEntry(receiver, v, fl)
		}
		if !isSymKey {
			if (vm.arena.CellFlagsOf(off) & closureFlagMetaInit) == 0 {
				if keyAtom == vm.atoms.length {
					tmplOff, _, _ := vm.arena.ClosureHandles(off)
					proto := vm.protoByID(uint32(vm.arena.CellFlagsOf(tmplOff)))
					return value.Int32(int32(proto.ExpectedArgs)), nil
				}
				if keyAtom == vm.atoms.name {
					return value.StringRef(vm.closureOwnNameAtom(off)), nil
				}
			}
			if keyAtom == vm.atoms.prototype {
				tmplOff, _, _ := vm.arena.ClosureHandles(off)
				proto := vm.protoByID(uint32(vm.arena.CellFlagsOf(tmplOff)))
				if proto.IsGenerator {
					pv := len(vm.pinVals)
					vm.pinVals = append(vm.pinVals, receiver)
					var err error
					off, err = vm.ensureClosureMeta(off)
					receiver = vm.pinVals[pv]
					vm.pinVals = vm.pinVals[:pv]
					if err != nil {
						return value.Undefined(), err
					}
					if v, ok := vm.arena.ObjectGet(off, vm.atoms.prototype); ok {
						return v, nil
					}
				} else if !proto.IsArrow && !proto.IsAsync && !proto.IsMethod {
					// Lazily create default .prototype object for regular functions.
					pv := len(vm.pinVals)
					vm.pinVals = append(vm.pinVals, obj)
					pObj, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
					obj = vm.pinVals[pv]
					if err != nil {
						vm.pinVals = vm.pinVals[:pv]
						return value.Undefined(), err
					}
					po := len(vm.pinOffs)
					vm.pinOffs = append(vm.pinOffs, pObj)
					_ = vm.objectDefineProp(pObj, vm.atoms.constructor, obj, arena.PropFlagWritable|arena.PropFlagConfigurable)
					pObj = vm.pinOffs[po]
					obj = vm.pinVals[pv]
					_ = vm.objectDefineProp(obj.RefOffset(), vm.atoms.prototype, value.ObjectRef(pObj), arena.PropFlagWritable)
					pObj = vm.pinOffs[po]
					vm.pinOffs = vm.pinOffs[:po]
					vm.pinVals = vm.pinVals[:pv]
					return value.ObjectRef(pObj), nil
				}
			}
		}
		_, _, proto := vm.arena.ClosureHandles(off)
		return vm.lookupProtoChainWithReceiver(proto, keyAtom, receiver)

	case arena.KindObject:
		if len(vm.modList) > 0 {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsGet(mod, isDeferred, keyAtom, receiver)
			}
		}
		fl := vm.arena.CellFlagsOf(off)
		if v, pFl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			return vm.resolvePropEntry(receiver, v, pFl)
		}
		// Integer-indexed exotic [[Get]] for TypedArray.
		if !isSymKey && fl&objFlagTypedArray != 0 {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				if !isUint32 {
					return value.Undefined(), nil
				}
				return vm.typedArrayGetElem(off, idx)
			}
		}
		if !isSymKey && (fl&objFlagNativeFn) != 0 && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
			if _, hasMeta := vm.objectGetName(off, slotFuncName); !hasMeta {
				if nidVal, ok := vm.arena.ObjectGet(off, vm.atoms.slotNativeID); ok && nidVal.IsInt32() {
					nid := int(nidVal.AsInt32())
					if entry, ok := vm.nativeAt(nid); ok {
						if keyAtom == vm.atoms.length {
							return value.Int32(entry.length), nil
						}
						nameOff, err := vm.internString(entry.name)
						if err != nil {
							return value.Undefined(), err
						}
						return value.StringRef(nameOff), nil
					}
				}
			}
		}
		if !isSymKey && (fl&objFlagIter) != 0 && vm.arena.ReadString(keyAtom) == "return" {
			if kv, ok := vm.objectGetName(off, slotIterKind); ok && kv.AsInt32() == iterKindAsyncFromSync {
				if cachedRet, ok := vm.objectGetName(off, slotIterNext); ok && cachedRet.IsObject() {
					return cachedRet, nil
				}
				if vm.getWellKnown(wkAsyncIterNextFn) != arena.NullOffset {
					po := len(vm.pinOffs)
					vm.pinOffs = append(vm.pinOffs, off)
					syncIter, _ := vm.objectGetName(vm.pinOffs[po], slotIterTarget)
					cachedNext, _ := vm.objectGetName(vm.pinOffs[po], slotIterExtra)
					pv := len(vm.pinVals)
					vm.pinVals = append(vm.pinVals, syncIter, cachedNext)

					hOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
					if err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					vm.pinOffs = append(vm.pinOffs, hOff)
					vm.arena.SetCellFlags(hOff, objFlagIter)
					if err := vm.objectSetName(vm.pinOffs[po+1], slotIterKind, value.Int32(iterKindAsyncFromSyncReturn)); err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					if err := vm.objectSetName(vm.pinOffs[po+1], slotIterTarget, vm.pinVals[pv]); err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					if err := vm.objectSetName(vm.pinOffs[po+1], slotIterExtra, vm.pinVals[pv+1]); err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					if err := vm.objectSetName(vm.pinOffs[po+1], "apply", value.ObjectRef(vm.getWellKnown(wkAsyncIterNextFn))); err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					pOff, err := vm.allocProxy(vm.getWellKnown(wkAsyncIterNextFn), vm.pinOffs[po+1])
					if err != nil {
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return value.Undefined(), err
					}
					vm.arena.SetCellFlags(pOff, proxyFlagCallable)
					retVal := value.ObjectRef(pOff)
					vm.pinVals = append(vm.pinVals, retVal)
					_ = vm.objectSetName(vm.pinOffs[po], slotIterNext, vm.pinVals[pv+2])
					retVal = vm.pinVals[pv+2]
					vm.pinVals = vm.pinVals[:pv]
					vm.pinOffs = vm.pinOffs[:po]
					return retVal, nil
				}
			}
		}
		return vm.lookupProtoChainWithReceiver(vm.arena.ObjectProto(off), keyAtom, receiver)
	}
	return value.Undefined(), nil
}

func (vm *VM) getElem(obj, key value.Value) (value.Value, error) {
	if obj.IsNull() || obj.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("Cannot read properties of %s", vm.toStringNoAlloc(obj)))
	}
	// Fast path for integer index on Array or String.
	if key.IsInt32() {
		n := key.AsInt32()
		if n >= 0 {
			if obj.IsObject() {
				off := obj.RefOffset()
				switch vm.arena.CellKindOf(off) {
				case arena.KindArray:
					if v, has := vm.arena.ArrayHasDenseElem(off, uint32(n)); has {
						return v, nil
					}
				case arena.KindObject:
					if (vm.arena.CellFlagsOf(off) & objFlagTypedArray) != 0 {
						return vm.typedArrayGetElem(off, uint32(n))
					}
				}
			}
			if obj.IsString() {
				s := vm.arena.ReadString(obj.RefOffset())
				if ch, ok := utf16CharAt(s, int(n)); ok {
					sOff, err := vm.allocString(ch)
					if err != nil {
						return value.Undefined(), err
					}
					return value.StringRef(sOff), nil
				}
				return value.Undefined(), nil
			}
		}
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, obj)
	keyAtom, err := vm.propKeyAtom(key)
	obj = vm.pinVals[pv]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return value.Undefined(), err
	}
	return vm.getPropertyAtom(obj, keyAtom)
}

func (vm *VM) arraySetSparse(obj value.Value, keyAtom, idx uint32, val value.Value) error {
	uObj := vm.pinVal(&obj)
	defer uObj()
	if err := vm.objectDefineProp(obj.RefOffset(), keyAtom, val, arena.PropFlagDefault); err != nil {
		return err
	}
	off := obj.RefOffset()
	if idx+1 > vm.arena.ArrayLen(off) {
		vm.arena.SetArrayLen(off, idx+1)
	}
	return nil
}

func (vm *VM) setPropertyAtom(obj value.Value, keyAtom uint32, val value.Value) error {
	if !obj.IsObject() {
		if !obj.IsNull() && !obj.IsUndefined() && !vm.isInternalKeyAtom(keyAtom) {
			var protoOff uint32 = arena.NullOffset
			switch {
			case obj.IsNumber():
				protoOff = vm.getWellKnown(wkNumberProto)
			case obj.IsString():
				protoOff = vm.arena.GetRoot(arena.RootStringProto)
			case obj.IsBool():
				protoOff = vm.getWellKnown(wkBooleanProto)
			case obj.IsSymbol():
				protoOff = vm.getWellKnown(wkSymbolProto)
			case obj.IsBigInt():
				protoOff = vm.getWellKnown(wkBigIntProto)
			}
			if protoOff != arena.NullOffset {
				pv := len(vm.pinVals)
				po := len(vm.pinOffs)
				vm.pinVals = append(vm.pinVals, obj, val)
				vm.pinOffs = append(vm.pinOffs, keyAtom)
				cur := protoOff
				for steps := 0; cur != arena.NullOffset && steps < 64; steps++ {
					ck := vm.arena.CellKindOf(cur)
					if ck == arena.KindProxy {
						ok, err := vm.proxySet(cur, vm.keyAtomToValue(vm.pinOffs[po]), vm.pinVals[pv+1], vm.pinVals[pv])
						keyAtom = vm.pinOffs[po]
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						if err != nil {
							return err
						}
						if !ok {
							return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
						}
						return nil
					}
					if pVal, pFl, ok := vm.arena.ObjectGetEntry(cur, vm.pinOffs[po]); ok {
						if (pFl & arena.PropFlagAccessor) != 0 {
							var setter uint32
							if pVal.IsInternal() {
								_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
							}
							recv := vm.pinVals[pv]
							vArg := vm.pinVals[pv+1]
							vm.pinVals = vm.pinVals[:pv]
							vm.pinOffs = vm.pinOffs[:po]
							if setter == arena.NullOffset {
								return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
							}
							_, err := vm.callValue(value.ObjectRef(setter), recv, []value.Value{vArg})
							return err
						}
						vm.pinVals = vm.pinVals[:pv]
						vm.pinOffs = vm.pinOffs[:po]
						return vm.throwNewError("TypeError", fmt.Sprintf("Cannot create property '%s' on %s", vm.keyAtomLabel(keyAtom), vm.toStringNoAlloc(obj)))
					}
					cur = vm.protoOf(cur)
				}
				vm.pinVals = vm.pinVals[:pv]
				vm.pinOffs = vm.pinOffs[:po]
			}
		}
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set properties of %s", vm.toStringNoAlloc(obj)))
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		return vm.setProxyPropertyAtom(off, keyAtom, val, obj)
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s' of frozen object", vm.keyAtomLabel(keyAtom)))
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				ok, err := vm.moduleNsSetProperty(mod, isDeferred, keyAtom, val)
				if err != nil {
					return err
				}
				if !ok {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s' of module namespace", vm.keyAtomLabel(keyAtom)))
				}
				return nil
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindClosure && keyAtom == vm.atoms.prototype {
			pv := len(vm.pinVals)
			po := len(vm.pinOffs)
			vm.pinVals = append(vm.pinVals, obj, val)
			vm.pinOffs = append(vm.pinOffs, keyAtom)
			err := vm.ensureClosurePrototype(off)
			obj = vm.pinVals[pv]
			val = vm.pinVals[pv+1]
			keyAtom = vm.pinOffs[po]
			vm.pinVals = vm.pinVals[:pv]
			vm.pinOffs = vm.pinOffs[:po]
			if err != nil {
				return err
			}
			off = obj.RefOffset()
		}
		if (vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
			pv := len(vm.pinVals)
			po := len(vm.pinOffs)
			vm.pinVals = append(vm.pinVals, obj, val)
			vm.pinOffs = append(vm.pinOffs, keyAtom)
			var err error
			off, err = vm.ensureClosureMeta(off)
			obj = vm.pinVals[pv]
			val = vm.pinVals[pv+1]
			keyAtom = vm.pinOffs[po]
			vm.pinVals = vm.pinVals[:pv]
			vm.pinOffs = vm.pinOffs[:po]
			if err != nil {
				return err
			}
		}
		if (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				if vm.isTypedArrayImmutable(off) {
					return vm.throwNewError("TypeError", "Cannot assign to element of TypedArray backed by an immutable ArrayBuffer")
				}
				if !isUint32 {
					kind, _, _, _ := vm.typedArrayRawInfo(off)
					if isBigIntTypedArray(kind) {
						_, err := vm.toBigIntVal(val)
						return err
					}
					_, err := vm.toNumberVal(val)
					return err
				}
				return vm.typedArraySetElem(off, idx, val)
			}
		}
		if curVal, curFl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			if (curFl & arena.PropFlagAccessor) != 0 {
				var setter uint32
				if curVal.IsInternal() {
					_, setter = vm.arena.AccessorHandles(curVal.RefOffset())
				}
				if setter == arena.NullOffset {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
				}
				_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
				return err
			}
			if (curFl & arena.PropFlagWritable) == 0 {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
			}
			return vm.objectSet(off, keyAtom, val)
		}
		// Check prototype chain for inherited setter, non-writable data property, Proxy, or TypedArray.
		if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
			switch pKind {
			case 2:
				return vm.setProxyPropertyAtom(specialOff, keyAtom, val, obj)
			case 3:
				if vm.isTypedArrayImmutable(specialOff) {
					return vm.throwNewError("TypeError", "Cannot assign to element of TypedArray backed by an immutable ArrayBuffer")
				}
				idx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
				if !isUint32 {
					return nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
				if oob || idx >= elemLen {
					return nil
				}
			case 1:
				if (pFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if pVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
					}
					_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
					return err
				}
				if (pFl & arena.PropFlagWritable) == 0 {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
				}
			}
		}
		pv := len(vm.pinVals)
		po := len(vm.pinOffs)
		vm.pinVals = append(vm.pinVals, obj, val)
		vm.pinOffs = append(vm.pinOffs, keyAtom)
		ext, err := vm.isExtensibleVal(obj)
		obj = vm.pinVals[pv]
		val = vm.pinVals[pv+1]
		keyAtom = vm.pinOffs[po]
		vm.pinVals = vm.pinVals[:pv]
		vm.pinOffs = vm.pinOffs[:po]
		if err != nil {
			return err
		}
		if !ext {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
		}
		return vm.objectSet(obj.RefOffset(), keyAtom, val)
	case arena.KindArray:
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if curVal, curFl, exists := vm.arena.ObjectGetEntry(off, keyAtom); exists {
				if (curFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if curVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(curVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
					}
					_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
					return err
				}
				if (curFl & arena.PropFlagWritable) == 0 {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
				}
				return vm.objectDefineProp(off, keyAtom, val, curFl)
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindSymbol {
			if keyAtom == vm.getWellKnown(wkSymIsConcatSpreadable) {
				fl := vm.arena.CellFlagsOf(off)
				if val.IsUndefined() {
					fl &^= arrFlagConcatSpreadableSet | arrFlagConcatSpreadableVal
				} else {
					fl |= arrFlagConcatSpreadableSet
					if vm.isTruthy(val) {
						fl |= arrFlagConcatSpreadableVal
					} else {
						fl &^= arrFlagConcatSpreadableVal
					}
				}
				vm.arena.SetCellFlags(off, fl)
				return nil
			}
			if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
				return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", vm.keyAtomLabel(keyAtom)))
			}
			return vm.objectSet(off, keyAtom, val)
		}
		keyStr := vm.arena.ReadString(keyAtom)
		if keyStr == "length" {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, obj, val)
			f1, err := vm.toNumberVal(val)
			if err != nil {
				vm.pinVals = vm.pinVals[:pv]
				return err
			}
			newLen := vm.toUint32(value.Number(f1))
			val = vm.pinVals[pv+1]
			f2, err := vm.toNumberVal(val)
			obj = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return err
			}
			off = obj.RefOffset()
			if math.IsNaN(f2) || math.IsInf(f2, 0) || f2 != float64(newLen) {
				return vm.throwNewError("RangeError", "Invalid array length")
			}
			if (vm.arena.CellFlagsOf(off) & arrFlagLengthNonWritable) != 0 {
				return vm.throwNewError("TypeError", "Cannot assign to read only property 'length'")
			}
			curLen := vm.arena.ArrayLen(off)
			if newLen < curLen {
				if !vm.arrayShrinkLength(off, newLen) {
					return vm.throwNewError("TypeError", "Cannot redefine non-configurable property")
				}
			} else if newLen > curLen {
				vm.arena.SetArrayLen(off, newLen)
			}
			return nil
		}
		if idx, ok := parseArrayIndex(keyStr); ok {
			_, hasOwn := vm.arena.ArrayHasDenseElem(off, idx)
			if !hasOwn {
				if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
					switch pKind {
					case 2:
						return vm.setProxyPropertyAtom(specialOff, keyAtom, val, obj)
					case 3:
						if vm.isTypedArrayImmutable(specialOff) {
							return vm.throwNewError("TypeError", "Cannot assign to element of TypedArray backed by an immutable ArrayBuffer")
						}
						cIdx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
						if !isUint32 {
							return nil
						}
						_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
						if oob || cIdx >= elemLen {
							return nil
						}
					case 1:
						if (pFl & arena.PropFlagAccessor) != 0 {
							var setter uint32
							if pVal.IsInternal() {
								_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
							}
							if setter == arena.NullOffset {
								return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
							}
							_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
							return err
						}
						if (pFl & arena.PropFlagWritable) == 0 {
							return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
						}
					}
				}
				off = obj.RefOffset()
			}
			if idx >= vm.arena.ArrayLen(off) {
				if (vm.arena.CellFlagsOf(off) & arrFlagLengthNonWritable) != 0 {
					return vm.throwNewError("TypeError", "Cannot add property, array length is not writable")
				}
				if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", keyStr))
				}
			} else if !hasOwn {
				if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", keyStr))
				}
			}
			if int64(idx) >= sparseDenseIndexLimit && int64(idx) > int64(vm.arena.ArrayDenseLen(off))+1024 {
				return vm.arraySetSparse(obj, keyAtom, idx, val)
			}
			return vm.arraySet(off, idx, val)
		}
		if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
			switch pKind {
			case 2:
				return vm.setProxyPropertyAtom(specialOff, keyAtom, val, obj)
			case 3:
				if vm.isTypedArrayImmutable(specialOff) {
					return vm.throwNewError("TypeError", "Cannot assign to element of TypedArray backed by an immutable ArrayBuffer")
				}
				idx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
				if !isUint32 {
					return nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
				if oob || idx >= elemLen {
					return nil
				}
			case 1:
				if (pFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if pVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set property %s which has only a getter", vm.keyAtomLabel(keyAtom)))
					}
					_, err := vm.callValue(value.ObjectRef(setter), obj, []value.Value{val})
					return err
				}
				if (pFl & arena.PropFlagWritable) == 0 {
					return vm.throwNewError("TypeError", fmt.Sprintf("Cannot assign to read only property '%s'", vm.keyAtomLabel(keyAtom)))
				}
			}
		}
		if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
			return vm.throwNewError("TypeError", fmt.Sprintf("Cannot add property %s, object is not extensible", keyStr))
		}
		return vm.objectSet(off, keyAtom, val)
	}
	return nil
}

func (vm *VM) setPropertyAtomBool(obj value.Value, keyAtom uint32, val, receiver value.Value) (bool, error) {
	if !obj.IsObject() {
		return false, nil
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return false, nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		return vm.proxySet(off, vm.keyAtomToValue(keyAtom), val, receiver)
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return false, nil
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				return vm.moduleNsSetProperty(mod, isDeferred, keyAtom, val)
			}
		}
		if vm.arena.CellKindOf(off) == arena.KindClosure && keyAtom == vm.atoms.prototype {
			pv := len(vm.pinVals)
			po := len(vm.pinOffs)
			vm.pinVals = append(vm.pinVals, obj, val, receiver)
			vm.pinOffs = append(vm.pinOffs, keyAtom)
			err := vm.ensureClosurePrototype(off)
			obj = vm.pinVals[pv]
			val = vm.pinVals[pv+1]
			receiver = vm.pinVals[pv+2]
			keyAtom = vm.pinOffs[po]
			vm.pinVals = vm.pinVals[:pv]
			vm.pinOffs = vm.pinOffs[:po]
			if err != nil {
				return false, err
			}
			off = obj.RefOffset()
		}
		if (vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
			uO := vm.pinVal(&obj)
			uK := vm.pinOff(&keyAtom)
			uV := vm.pinVal(&val)
			uR := vm.pinVal(&receiver)
			var err error
			off, err = vm.ensureClosureMeta(off)
			uR()
			uV()
			uK()
			uO()
			if err != nil {
				return false, err
			}
		}
		skipProtoLookup := false
		if (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				if vm.isTypedArrayImmutable(off) {
					return false, nil
				}
				if receiver.IsObject() && receiver.RefOffset() == off {
					if !isUint32 {
						kind, _, _, _ := vm.typedArrayRawInfo(off)
						if isBigIntTypedArray(kind) {
							if _, err := vm.toBigIntVal(val); err != nil {
								return false, err
							}
						} else {
							if _, err := vm.toNumberVal(val); err != nil {
								return false, err
							}
						}
						return true, nil
					}
					if err := vm.typedArraySetElem(off, idx, val); err != nil {
						return false, err
					}
					return true, nil
				}
				if !isUint32 {
					return true, nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
				if oob || idx >= elemLen {
					return true, nil
				}
				skipProtoLookup = true
			}
		}
		if !skipProtoLookup {
			if curVal, curFl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
				if (curFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if curVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(curVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return false, nil
					}
					_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
					return err == nil, err
				}
				if (curFl & arena.PropFlagWritable) == 0 {
					return false, nil
				}
			} else {
				if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
					switch pKind {
					case 2:
						return vm.proxySet(specialOff, vm.keyAtomToValue(keyAtom), val, receiver)
					case 3:
						if vm.isTypedArrayImmutable(specialOff) {
							return false, nil
						}
						idx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
						if receiver.IsObject() && receiver.RefOffset() == specialOff {
							if !isUint32 {
								kind, _, _, _ := vm.typedArrayRawInfo(specialOff)
								if isBigIntTypedArray(kind) {
									if _, err := vm.toBigIntVal(val); err != nil {
										return false, err
									}
								} else {
									if _, err := vm.toNumberVal(val); err != nil {
										return false, err
									}
								}
								return true, nil
							}
							if err := vm.typedArraySetElem(specialOff, idx, val); err != nil {
								return false, err
							}
							return true, nil
						}
						if !isUint32 {
							return true, nil
						}
						_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
						if oob || idx >= elemLen {
							return true, nil
						}
					case 1:
						if (pFl & arena.PropFlagAccessor) != 0 {
							var setter uint32
							if pVal.IsInternal() {
								_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
							}
							if setter == arena.NullOffset {
								return false, nil
							}
							_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
							return err == nil, err
						}
						if (pFl & arena.PropFlagWritable) == 0 {
							return false, nil
						}
					}
				}
			}
		}
		if !receiver.IsObject() {
			return false, nil
		}
		return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
	case arena.KindArray:
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if curVal, curFl, exists := vm.arena.ObjectGetEntry(off, keyAtom); exists {
				if (curFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if curVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(curVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return false, nil
					}
					_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
					return err == nil, err
				}
				if (curFl & arena.PropFlagWritable) == 0 {
					return false, nil
				}
				if !receiver.IsObject() || receiver.RefOffset() != off {
					return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
				}
				return true, vm.objectDefineProp(off, keyAtom, val, curFl)
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindSymbol {
			if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
				switch pKind {
				case 2:
					return vm.proxySet(specialOff, vm.keyAtomToValue(keyAtom), val, receiver)
				case 1:
					if (pFl & arena.PropFlagAccessor) != 0 {
						var setter uint32
						if pVal.IsInternal() {
							_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
						}
						if setter == arena.NullOffset {
							return false, nil
						}
						_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
						return err == nil, err
					}
					if (pFl & arena.PropFlagWritable) == 0 {
						return false, nil
					}
				}
			}
			if !receiver.IsObject() || receiver.RefOffset() != off {
				return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
			}
			if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
				return false, nil
			}
			return true, vm.objectSet(off, keyAtom, val)
		}
		keyStr := vm.arena.ReadString(keyAtom)
		if keyStr == "length" {
			if !receiver.IsObject() || receiver.RefOffset() != off {
				if (vm.arena.CellFlagsOf(off) & arrFlagLengthNonWritable) != 0 {
					return false, nil
				}
				return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
			}
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, obj, val)
			f1, err := vm.toNumberVal(val)
			if err != nil {
				vm.pinVals = vm.pinVals[:pv]
				return false, err
			}
			newLen := vm.toUint32(value.Number(f1))
			val = vm.pinVals[pv+1]
			f2, err := vm.toNumberVal(val)
			obj = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return false, err
			}
			off = obj.RefOffset()
			if math.IsNaN(f2) || math.IsInf(f2, 0) || f2 != float64(newLen) {
				return false, vm.throwNewError("RangeError", "Invalid array length")
			}
			if (vm.arena.CellFlagsOf(off) & arrFlagLengthNonWritable) != 0 {
				return false, nil
			}
			curLen := vm.arena.ArrayLen(off)
			if newLen < curLen {
				if !vm.arrayShrinkLength(off, newLen) {
					return false, nil
				}
			} else if newLen > curLen {
				vm.arena.SetArrayLen(off, newLen)
			}
			return true, nil
		}
		if idx, ok := parseArrayIndex(keyStr); ok {
			_, hasOwn := vm.arena.ArrayHasDenseElem(off, idx)
			if !hasOwn {
				if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
					switch pKind {
					case 2:
						return vm.proxySet(specialOff, vm.keyAtomToValue(keyAtom), val, receiver)
					case 3:
						if vm.isTypedArrayImmutable(specialOff) {
							return false, nil
						}
						cIdx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
						if receiver.IsObject() && receiver.RefOffset() == specialOff {
							if !isUint32 {
								kind, _, _, _ := vm.typedArrayRawInfo(specialOff)
								if isBigIntTypedArray(kind) {
									if _, err := vm.toBigIntVal(val); err != nil {
										return false, err
									}
								} else {
									if _, err := vm.toNumberVal(val); err != nil {
										return false, err
									}
								}
								return true, nil
							}
							if err := vm.typedArraySetElem(specialOff, cIdx, val); err != nil {
								return false, err
							}
							return true, nil
						}
						if !isUint32 {
							return true, nil
						}
						_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
						if oob || cIdx >= elemLen {
							return true, nil
						}
					case 1:
						if (pFl & arena.PropFlagAccessor) != 0 {
							var setter uint32
							if pVal.IsInternal() {
								_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
							}
							if setter == arena.NullOffset {
								return false, nil
							}
							_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
							return err == nil, err
						}
						if (pFl & arena.PropFlagWritable) == 0 {
							return false, nil
						}
					}
				}
				off = obj.RefOffset()
			}
			if !receiver.IsObject() || receiver.RefOffset() != off {
				return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
			}
			if idx >= vm.arena.ArrayLen(off) {
				if (vm.arena.CellFlagsOf(off) & (arrFlagNonExtensible | arrFlagLengthNonWritable)) != 0 {
					return false, nil
				}
			} else if !hasOwn {
				if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
					return false, nil
				}
			}
			if int64(idx) >= sparseDenseIndexLimit && int64(idx) > int64(vm.arena.ArrayDenseLen(off))+1024 {
				return true, vm.arraySetSparse(obj, keyAtom, idx, val)
			}
			return true, vm.arraySet(off, idx, val)
		}
		if pVal, pFl, specialOff, pKind := vm.lookupProtoForSet(vm.protoOf(off), keyAtom); pKind != 0 {
			switch pKind {
			case 2:
				return vm.proxySet(specialOff, vm.keyAtomToValue(keyAtom), val, receiver)
			case 3:
				if vm.isTypedArrayImmutable(specialOff) {
					return false, nil
				}
				cIdx, isUint32, _ := canonicalNumericIndexString(vm.arena.ReadString(keyAtom))
				if receiver.IsObject() && receiver.RefOffset() == specialOff {
					if !isUint32 {
						kind, _, _, _ := vm.typedArrayRawInfo(specialOff)
						if isBigIntTypedArray(kind) {
							if _, err := vm.toBigIntVal(val); err != nil {
								return false, err
							}
						} else {
							if _, err := vm.toNumberVal(val); err != nil {
								return false, err
							}
						}
						return true, nil
					}
					if err := vm.typedArraySetElem(specialOff, cIdx, val); err != nil {
						return false, err
					}
					return true, nil
				}
				if !isUint32 {
					return true, nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(specialOff)
				if oob || cIdx >= elemLen {
					return true, nil
				}
			case 1:
				if (pFl & arena.PropFlagAccessor) != 0 {
					var setter uint32
					if pVal.IsInternal() {
						_, setter = vm.arena.AccessorHandles(pVal.RefOffset())
					}
					if setter == arena.NullOffset {
						return false, nil
					}
					_, err := vm.callValue(value.ObjectRef(setter), receiver, []value.Value{val})
					return err == nil, err
				}
				if (pFl & arena.PropFlagWritable) == 0 {
					return false, nil
				}
			}
			off = obj.RefOffset()
		}
		if !receiver.IsObject() || receiver.RefOffset() != off {
			return vm.ordinarySetOnReceiver(receiver, keyAtom, val)
		}
		if (vm.arena.CellFlagsOf(off) & arrFlagNonExtensible) != 0 {
			return false, nil
		}
		return true, vm.objectSet(off, keyAtom, val)
	}
	return false, nil
}

func (vm *VM) ordinarySetOnReceiver(receiver value.Value, keyAtom uint32, val value.Value) (bool, error) {
	if !receiver.IsObject() {
		return false, nil
	}
	recOff := receiver.RefOffset()
	recKind := vm.arena.CellKindOf(recOff)
	if recKind == arena.KindProxy {
		uRec := vm.pinVal(&receiver)
		defer uRec()
		uKa := vm.pinOff(&keyAtom)
		defer uKa()
		uVal := vm.pinVal(&val)
		defer uVal()
		keyVal := vm.keyAtomToValue(keyAtom)
		existingDesc, err := vm.proxyGetOwnPropertyDescriptor(receiver.RefOffset(), keyVal)
		if err != nil {
			return false, err
		}
		descOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
		if err != nil {
			return false, err
		}
		uDesc := vm.pinOff(&descOff)
		defer uDesc()
		if existingDesc.IsObject() {
			uED := vm.pinVal(&existingDesc)
			getV, err := vm.getProp(existingDesc, "get")
			if err != nil {
				uED()
				return false, err
			}
			setV, err := vm.getProp(existingDesc, "set")
			if err != nil {
				uED()
				return false, err
			}
			if !getV.IsUndefined() || !setV.IsUndefined() {
				uED()
				return false, nil
			}
			writV, err := vm.getProp(existingDesc, "writable")
			uED()
			if err != nil {
				return false, err
			}
			if !vm.isTruthy(writV) {
				return false, nil
			}
			if err := vm.objectSetName(descOff, "value", val); err != nil {
				return false, err
			}
		} else {
			if err := vm.objectSetName(descOff, "value", val); err != nil {
				return false, err
			}
			if err := vm.objectSetName(descOff, "writable", value.Bool(true)); err != nil {
				return false, err
			}
			if err := vm.objectSetName(descOff, "enumerable", value.Bool(true)); err != nil {
				return false, err
			}
			if err := vm.objectSetName(descOff, "configurable", value.Bool(true)); err != nil {
				return false, err
			}
		}
		return vm.proxyDefineProperty(receiver.RefOffset(), vm.keyAtomToValue(keyAtom), value.ObjectRef(descOff))
	}
	if (vm.arena.CellFlagsOf(recOff) & objFlagFrozen) != 0 {
		return false, nil
	}
	if recKind == arena.KindObject && (vm.arena.CellFlagsOf(recOff)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
		if rIdx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
			if vm.isTypedArrayImmutable(recOff) || !isUint32 {
				return false, nil
			}
			_, _, _, recLen, recOOB := vm.typedArrayOutOfBounds(recOff)
			if recOOB || rIdx >= recLen {
				return false, nil
			}
			err := vm.typedArraySetElem(recOff, rIdx, val)
			return err == nil, err
		}
	}
	if recKind == arena.KindArray {
		if vm.arena.ArrayPropTable(recOff) != arena.NullOffset {
			if _, rFl, exists := vm.arena.ObjectGetEntry(recOff, keyAtom); exists {
				if (rFl&arena.PropFlagAccessor) != 0 || (rFl&arena.PropFlagWritable) == 0 {
					return false, nil
				}
				return true, vm.objectDefineProp(recOff, keyAtom, val, rFl)
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			keyStr := vm.arena.ReadString(keyAtom)
			if keyStr == "length" {
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, receiver, val)
				f1, err := vm.toNumberVal(val)
				if err != nil {
					vm.pinVals = vm.pinVals[:pv]
					return false, err
				}
				newLen := vm.toUint32(value.Number(f1))
				val = vm.pinVals[pv+1]
				f2, err := vm.toNumberVal(val)
				receiver = vm.pinVals[pv]
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					return false, err
				}
				recOff = receiver.RefOffset()
				if math.IsNaN(f2) || math.IsInf(f2, 0) || f2 != float64(newLen) {
					return false, vm.throwNewError("RangeError", "Invalid array length")
				}
				if (vm.arena.CellFlagsOf(recOff) & arrFlagLengthNonWritable) != 0 {
					return false, nil
				}
				curLen := vm.arena.ArrayLen(recOff)
				if newLen < curLen {
					if !vm.arrayShrinkLength(recOff, newLen) {
						return false, nil
					}
				} else if newLen > curLen {
					vm.arena.SetArrayLen(recOff, newLen)
				}
				return true, nil
			}
			if idx, ok := parseArrayIndex(keyStr); ok {
				if idx >= vm.arena.ArrayLen(recOff) {
					if (vm.arena.CellFlagsOf(recOff) & (arrFlagNonExtensible | arrFlagLengthNonWritable)) != 0 {
						return false, nil
					}
				} else if _, has := vm.arena.ArrayHasDenseElem(recOff, idx); !has {
					if (vm.arena.CellFlagsOf(recOff) & arrFlagNonExtensible) != 0 {
						return false, nil
					}
				}
				if int64(idx) >= sparseDenseIndexLimit && int64(idx) > int64(vm.arena.ArrayDenseLen(recOff))+1024 {
					return true, vm.arraySetSparse(receiver, keyAtom, idx, val)
				}
				return true, vm.arraySet(recOff, idx, val)
			}
		}
		if (vm.arena.CellFlagsOf(recOff) & arrFlagNonExtensible) != 0 {
			return false, nil
		}
		return true, vm.objectSet(recOff, keyAtom, val)
	}
	if _, rFl, exists := vm.arena.ObjectGetEntry(recOff, keyAtom); exists {
		if (rFl&arena.PropFlagAccessor) != 0 || (rFl&arena.PropFlagWritable) == 0 {
			return false, nil
		}
		return true, vm.objectSet(recOff, keyAtom, val)
	}
	uRec := vm.pinVal(&receiver)
	uKa := vm.pinOff(&keyAtom)
	uVal := vm.pinVal(&val)
	ext, err := vm.isExtensibleVal(receiver)
	uVal()
	uKa()
	uRec()
	if err != nil {
		return false, err
	}
	if !ext {
		return false, nil
	}
	return true, vm.objectSet(receiver.RefOffset(), keyAtom, val)
}

func (vm *VM) setElem(obj, key, val value.Value) error {
	if !obj.IsObject() {
		return vm.throwNewError("TypeError", fmt.Sprintf("Cannot set properties of %s", vm.toStringNoAlloc(obj)))
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		return vm.setElemSlow(obj, key, val)
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return vm.throwNewError("TypeError", "Cannot assign to property of frozen object")
	}
	if key.IsInt32() {
		n := key.AsInt32()
		if n >= 0 {
			switch vm.arena.CellKindOf(off) {
			case arena.KindArray:
				if vm.arena.ArrayPropTable(off) == arena.NullOffset &&
					(vm.arena.CellFlagsOf(off)&(arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
					(int64(n) < sparseDenseIndexLimit || int64(n) <= int64(vm.arena.ArrayDenseLen(off))+1024) {
					if _, has := vm.arena.ArrayHasDenseElem(off, uint32(n)); has || !vm.arrayProtoChainHasIndexProp(off) {
						return vm.arraySet(off, uint32(n), val)
					}
				}
			case arena.KindObject:
				if (vm.arena.CellFlagsOf(off) & objFlagTypedArray) != 0 {
					if vm.isTypedArrayImmutable(off) {
						return vm.throwNewError("TypeError", "Cannot assign to element of TypedArray backed by an immutable ArrayBuffer")
					}
					return vm.typedArraySetElem(off, uint32(n), val)
				}
			}
		}
	}
	return vm.setElemSlow(obj, key, val)
}

//go:noinline
func (vm *VM) setElemSlow(obj, key, val value.Value) error {
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, obj, val)
	keyAtom, err := vm.propKeyAtom(key)
	obj, val = vm.pinVals[pv], vm.pinVals[pv+1]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return err
	}
	return vm.setPropertyAtom(obj, keyAtom, val)
}

func (vm *VM) deletePropertyAtom(obj value.Value, keyAtom uint32) (bool, error) {
	if obj.IsNull() || obj.IsUndefined() {
		return false, vm.throwNewError("TypeError", "Cannot convert undefined or null to object")
	}
	if !obj.IsObject() {
		return true, nil
	}
	off := obj.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindProxy {
		uK := vm.pinOff(&keyAtom)
		ok, err := vm.proxyDeleteProperty(off, vm.keyAtomToValue(keyAtom))
		if err != nil {
			uK()
			return false, err
		}
		if !ok {
			label := vm.keyAtomLabel(keyAtom)
			uK()
			return false, vm.throwNewError("TypeError", fmt.Sprintf("'deleteProperty' on proxy: trap returned falsish for property '%s'", label))
		}
		uK()
		return true, nil
	}
	if (vm.arena.CellFlagsOf(off) & objFlagFrozen) != 0 {
		return false, vm.throwNewError("TypeError", "Cannot delete property of frozen object")
	}
	if vm.isInternalKeyAtom(keyAtom) {
		return true, nil
	}
	switch vm.arena.CellKindOf(off) {
	case arena.KindObject, arena.KindClosure:
		if len(vm.modList) > 0 && vm.arena.CellKindOf(off) == arena.KindObject {
			if mod, isDeferred := vm.findModuleNamespaceEx(off); mod != nil {
				uK := vm.pinOff(&keyAtom)
				ok, err := vm.moduleNsDeleteProperty(mod, isDeferred, keyAtom)
				if err != nil {
					uK()
					return false, err
				}
				if !ok {
					label := vm.keyAtomLabel(keyAtom)
					uK()
					return false, vm.throwNewError("TypeError", fmt.Sprintf("Cannot delete property '%s' of module namespace", label))
				}
				uK()
				return true, nil
			}
		}
		if (vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) && (keyAtom == vm.atoms.length || keyAtom == vm.atoms.name) {
			uK := vm.pinOff(&keyAtom)
			var err error
			off, err = vm.ensureClosureMeta(off)
			uK()
			if err != nil {
				return false, err
			}
		}
		if (vm.arena.CellFlagsOf(off)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
				if !isUint32 {
					return true, nil
				}
				_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(off)
				if oob || idx >= elemLen {
					return true, nil
				}
				return false, vm.throwNewError("TypeError", "Cannot delete property on TypedArray")
			}
		}
		if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
			if (fl & arena.PropFlagConfigurable) == 0 {
				return false, vm.throwNewError("TypeError", fmt.Sprintf("Cannot delete property '%s'", vm.keyAtomLabel(keyAtom)))
			}
			vm.arena.ObjectDelete(off, keyAtom)
		}
		return true, nil
	case arena.KindArray:
		if keyAtom == vm.atoms.length {
			return false, vm.throwNewError("TypeError", "Cannot delete property 'length'")
		}
		if vm.arena.ArrayPropTable(off) != arena.NullOffset {
			if _, fl, ok := vm.arena.ObjectGetEntry(off, keyAtom); ok {
				if (fl & arena.PropFlagConfigurable) == 0 {
					return false, vm.throwNewError("TypeError", fmt.Sprintf("Cannot delete property '%s'", vm.keyAtomLabel(keyAtom)))
				}
				vm.arena.ObjectDelete(off, keyAtom)
			}
		}
		if vm.arena.CellKindOf(keyAtom) == arena.KindString {
			if idx, ok := parseArrayIndex(vm.arena.ReadString(keyAtom)); ok && idx < vm.arena.ArrayLen(off) {
				vm.arena.ArrayClearDenseElem(off, idx)
			}
		}
		return true, nil
	}
	return true, nil
}

func (vm *VM) deleteElem(obj, key value.Value) (bool, error) {
	uObj := vm.pinVal(&obj)
	keyAtom, err := vm.propKeyAtom(key)
	uObj()
	if err != nil {
		return false, err
	}
	return vm.deletePropertyAtom(obj, keyAtom)
}

// ---- Spread & Iterators ----

func (vm *VM) ensureBuiltinIterPristine() bool {
	hot := vm.hot
	if hot == nil {
		return false
	}
	ep := vm.gcEpoch
	if !vm.ensureMethodProtosWatched(ep) {
		return false
	}
	mutEpoch := vm.arena.PrototypeEpoch()
	if hot.iterPristineGC == ep && hot.iterPristineEpoch == mutEpoch {
		return true
	}
	symIter := vm.getWellKnown(wkSymIterator)
	arrOK, mapOK, setOK := false, false, false
	if symIter != arena.NullOffset {
		if vm.arrayIterNativeID >= 0 {
			arrProto := hot.methodProtos[1]
			if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(arrProto, symIter); imOk &&
				(imFlags&arena.PropFlagAccessor) == 0 && imVal.IsObject() &&
				(imVal.RefOffset() == vm.getWellKnown(wkArrayValuesFn) || vm.isNativeWithID(imVal.RefOffset(), vm.arrayIterNativeID)) {
				arrOK = true
			}
		}
		if vm.mapIterNativeID >= 0 {
			mapProto := hot.methodProtos[3]
			if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(mapProto, symIter); imOk &&
				(imFlags&arena.PropFlagAccessor) == 0 && imVal.IsObject() &&
				vm.isNativeWithID(imVal.RefOffset(), vm.mapIterNativeID) {
				mapOK = true
			}
		}
		if vm.setIterNativeID >= 0 {
			setProto := hot.methodProtos[4]
			if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(setProto, symIter); imOk &&
				(imFlags&arena.PropFlagAccessor) == 0 && imVal.IsObject() &&
				vm.isNativeWithID(imVal.RefOffset(), vm.setIterNativeID) {
				setOK = true
			}
		}
	}
	hot.arrIterPristine = arrOK
	hot.mapIterPristine = mapOK
	hot.setIterPristine = setOK
	hot.mapIterProto = vm.getWellKnown(wkMapIteratorProto)
	hot.setIterProto = vm.getWellKnown(wkSetIteratorProto)
	hot.iterPristineGC = ep
	hot.iterPristineEpoch = mutEpoch
	return true
}

func (vm *VM) tryFastIterOp(op compiler.Opcode, fuelRem uint64) (uint64, bool) {
	switch op {
	case compiler.OpIterNext:
		return vm.tryFastIterNext(fuelRem)
	case compiler.OpGetIter:
		return vm.tryFastGetIter(fuelRem)
	case compiler.OpIterClose:
		return fuelRem, vm.tryFastIterClose()
	default:
		return fuelRem, false
	}
}

//go:noinline
func (vm *VM) tryFastGetIter(fuelRem uint64) (uint64, bool) {
	if fuelRem < 2 || vm.interrupted.Load() {
		return fuelRem, false
	}
	hot := vm.hot
	ep := vm.gcEpoch
	if hot.iterPristineGC != ep || hot.iterPristineEpoch != vm.arena.PrototypeEpoch() || !hot.arrIterPristine {
		return fuelRem, false
	}
	n := len(vm.stack) - 1
	iterable := vm.stack[n]
	if !iterable.IsObject() {
		return fuelRem, false
	}
	off := uint32(iterable)
	buf := vm.arena.Bytes()
	if uint64(off)+24 > uint64(len(buf)) || buf[off] != byte(arena.KindArray) ||
		leU32(buf[off+arena.ArrPropTableOff:]) != arena.NullOffset ||
		leU32(buf[off+arena.ArrProtoOff:]) != hot.methodProtos[1] {
		return fuelRem, false
	}
	itOff, ok := vm.arena.TryAllocIterObject4(
		hot.methodProtos[5],
		vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex,
		value.Int32(iterKindArray), iterable, value.Int32(0),
		objFlagIter,
	)
	if !ok {
		return fuelRem, false
	}
	vm.stack[n] = value.ObjectRef(itOff)
	return fuelRem - 2, true
}

//go:noinline
func (vm *VM) tryFastIterNext(fuelRem uint64) (uint64, bool) {
	n := len(vm.stack) - 1
	itVal := vm.stack[n]
	if !itVal.IsObject() {
		return fuelRem, false
	}
	off := uint32(itVal)
	buf := vm.arena.Bytes()
	if uint64(off)+uint64(arena.ObjCellSize) > uint64(len(buf)) || buf[off] != byte(arena.KindObject) ||
		(leU16(buf[off+2:])&objFlagIter) == 0 {
		return fuelRem, false
	}
	kindVal, target, idxVal, idxEntryOff, ok := vm.arena.IterStateGet(
		off, vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex,
	)
	if !ok || idxEntryOff == arena.NullOffset || !idxVal.IsInt32() || !kindVal.IsInt32() || !target.IsObject() {
		return fuelRem, false
	}
	idx := idxVal.AsInt32()
	if idx < 0 || idx == math.MaxInt32 {
		return fuelRem, false
	}
	tOff := uint32(target)
	switch kindVal.AsInt32() {
	case iterKindArray:
		if uint64(tOff)+24 > uint64(len(buf)) || buf[tOff] != byte(arena.KindArray) ||
			leU32(buf[tOff+arena.ArrPropTableOff:]) != arena.NullOffset {
			return fuelRem, false
		}
		el64 := leU64(buf[tOff+arena.ArrElemsOff:])
		elems, arrLen := uint32(el64), uint32(el64>>32)
		uIdx := uint32(idx)
		if uIdx >= arrLen || elems == arena.NullOffset || uIdx >= leU32(buf[elems+arena.VaLenOff:]) {
			return fuelRem, false
		}
		v := value.Value(leU64(buf[uint64(elems)+uint64(arena.VaDataOff)+uint64(uIdx)*8:]))
		if v.IsHole() {
			return fuelRem, false
		}
		vm.arena.SetPropEntryValue(idxEntryOff, value.Int32(idx+1))
		vm.stack[n] = v
		vm.stack = append(vm.stack, value.Bool(false))
		return fuelRem, true

	case iterKindSetValues:
		slotVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(tOff, vm.atoms.slotSetEntries)
		if !onlySlot || !slotVal.IsInternal() {
			return fuelRem, false
		}
		vaOff := slotVal.RefOffset()
		if uint64(vaOff)+uint64(arena.VaDataOff) > uint64(len(buf)) || buf[vaOff] != byte(arena.KindValueArray) {
			return fuelRem, false
		}
		vaLen := int32(min(leU32(buf[vaOff+arena.VaLenOff:]), leU32(buf[vaOff+arena.VaCapOff:])))
		vaData := uint64(vaOff) + uint64(arena.VaDataOff)
		for idx < vaLen {
			v := value.Value(leU64(buf[vaData+uint64(uint32(idx))*8:]))
			idx++
			if v.IsHole() {
				continue
			}
			vm.arena.SetPropEntryValue(idxEntryOff, value.Int32(idx))
			vm.stack[n] = v
			vm.stack = append(vm.stack, value.Bool(false))
			return fuelRem, true
		}
		return fuelRem, false

	case iterKindMapEntries:
		if fuelRem < 2 || vm.interrupted.Load() {
			return fuelRem, false
		}
		slotVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(tOff, vm.atoms.slotMapEntries)
		if !onlySlot || !slotVal.IsInternal() {
			return fuelRem, false
		}
		vaOff := slotVal.RefOffset()
		if uint64(vaOff)+uint64(arena.VaDataOff) > uint64(len(buf)) || buf[vaOff] != byte(arena.KindValueArray) {
			return fuelRem, false
		}
		vaLen := int32(min(leU32(buf[vaOff+arena.VaLenOff:]), leU32(buf[vaOff+arena.VaCapOff:])))
		vaData := uint64(vaOff) + uint64(arena.VaDataOff)
		for idx+1 < vaLen {
			offK := vaData + uint64(uint32(idx))*8
			k := value.Value(leU64(buf[offK:]))
			v := value.Value(leU64(buf[offK+8:]))
			idx += 2
			if k.IsHole() {
				continue
			}
			pairOff, allocOK := vm.arena.TryAllocPairArray(k, v)
			if !allocOK {
				return fuelRem, false
			}
			vm.arena.SetPropEntryValue(idxEntryOff, value.Int32(idx))
			vm.stack[n] = value.ObjectRef(pairOff)
			vm.stack = append(vm.stack, value.Bool(false))
			return fuelRem - 2, true
		}
		return fuelRem, false
	}
	return fuelRem, false
}

//go:noinline
func (vm *VM) tryFastIterClose() bool {
	n := len(vm.stack) - 1
	itVal := vm.stack[n]
	if !itVal.IsObject() {
		vm.stack = vm.stack[:n]
		return true
	}
	hot := vm.hot
	ep := vm.gcEpoch
	if hot.methodProtoGC != ep || hot.arrIterNoReturnGC != ep || hot.arrIterNoReturnEpoch != vm.arena.PrototypeEpoch() {
		return false
	}
	off := uint32(itVal)
	buf := vm.arena.Bytes()
	if uint64(off)+uint64(arena.ObjCellSize) > uint64(len(buf)) || buf[off] != byte(arena.KindObject) ||
		(leU16(buf[off+2:])&objFlagIter) == 0 || leU32(buf[off+arena.ObjProtoOff:]) != hot.methodProtos[5] {
		return false
	}
	ptOff := leU32(buf[off+arena.ObjPropTableOff:])
	if ptOff == arena.NullOffset || uint64(ptOff)+uint64(arena.PtEntriesOff) > uint64(len(buf)) ||
		leU32(buf[ptOff+arena.PtCountOff:]) != 3 {
		return false
	}
	kv, _, _, _, ok := vm.arena.IterStateGet(off, vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex)
	if !ok || !kv.IsInt32() || kv.AsInt32() == iterKindCustom {
		return false
	}
	vm.stack = vm.stack[:n]
	return true
}

func (vm *VM) createIterator(iterable value.Value) (value.Value, error) {
	if iterable.IsString() {
		return vm.newIteratorObject(iterKindString, iterable, 0, value.Undefined())
	}
	if iterable.IsObject() {
		off := iterable.RefOffset()
		ck := vm.arena.CellKindOf(off)
		if vm.ensureBuiltinIterPristine() {
			hot := vm.hot
			if ck == arena.KindArray {
				if hot.arrIterPristine && vm.arena.ArrayProto(off) == hot.methodProtos[1] &&
					(vm.arena.ArrayPropTable(off) == arena.NullOffset || !vm.arena.ObjectHas(off, vm.getWellKnown(wkSymIterator))) {
					itOff, err := vm.allocIterObject(hot.methodProtos[5], 4, iterKindArray, iterable, 0)
					if err != nil {
						return value.Undefined(), err
					}
					return value.ObjectRef(itOff), nil
				}
			} else if ck == arena.KindObject {
				fl := vm.arena.CellFlagsOf(off)
				if fl&(objFlagIter|objFlagGenerator) != 0 {
					return iterable, nil
				}
				if fl&objFlagMap != 0 && hot.mapIterPristine && hot.mapIterProto != arena.NullOffset &&
					vm.arena.ObjectProto(off) == hot.methodProtos[3] {
					if _, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotMapEntries); onlySlot || !vm.arena.ObjectHas(off, vm.getWellKnown(wkSymIterator)) {
						itOff, err := vm.allocIterObject(hot.mapIterProto, 4, iterKindMapEntries, iterable, 0)
						if err != nil {
							return value.Undefined(), err
						}
						return value.ObjectRef(itOff), nil
					}
				} else if fl&objFlagSet != 0 && hot.setIterPristine && hot.setIterProto != arena.NullOffset &&
					vm.arena.ObjectProto(off) == hot.methodProtos[4] {
					if _, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotSetEntries); onlySlot || !vm.arena.ObjectHas(off, vm.getWellKnown(wkSymIterator)) {
						itOff, err := vm.allocIterObject(hot.setIterProto, 4, iterKindSetValues, iterable, 0)
						if err != nil {
							return value.Undefined(), err
						}
						return value.ObjectRef(itOff), nil
					}
				}
			}
		}
		symIter := vm.getWellKnown(wkSymIterator)
		if ck == arena.KindArray {
			if symIter != arena.NullOffset && vm.arrayIterNativeID >= 0 {
				arrProto := vm.arena.GetRoot(arena.RootArrayProto)
				if vm.arena.ArrayProto(off) == arrProto &&
					(vm.arena.ArrayPropTable(off) == arena.NullOffset || !vm.arena.ObjectHas(off, symIter)) {
					if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(arrProto, symIter); imOk &&
						(imFlags&arena.PropFlagAccessor) == 0 &&
						imVal.IsObject() &&
						(imVal.RefOffset() == vm.getWellKnown(wkArrayValuesFn) || vm.isNativeWithID(imVal.RefOffset(), vm.arrayIterNativeID)) {
						return vm.newIteratorObject(iterKindArray, iterable, 0, value.Undefined())
					}
				}
			}
		} else if ck == arena.KindObject {
			fl := vm.arena.CellFlagsOf(off)
			if fl&(objFlagIter|objFlagGenerator) != 0 {
				return iterable, nil
			}
			if fl&objFlagMap != 0 {
				if symIter == arena.NullOffset {
					return vm.newIteratorObject(iterKindMapEntries, iterable, 0, value.Undefined())
				}
				if vm.mapIterNativeID >= 0 {
					mapProto := vm.getWellKnown(wkMapProto)
					if vm.arena.ObjectProto(off) == mapProto && !vm.arena.ObjectHas(off, symIter) {
						if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(mapProto, symIter); imOk &&
							(imFlags&arena.PropFlagAccessor) == 0 &&
							imVal.IsObject() &&
							vm.isNativeWithID(imVal.RefOffset(), vm.mapIterNativeID) {
							return vm.newIteratorObject(iterKindMapEntries, iterable, 0, value.Undefined())
						}
					}
				}
			} else if fl&objFlagSet != 0 {
				if symIter == arena.NullOffset {
					return vm.newIteratorObject(iterKindSetValues, iterable, 0, value.Undefined())
				}
				if vm.setIterNativeID >= 0 {
					setProto := vm.getWellKnown(wkSetProto)
					if vm.arena.ObjectProto(off) == setProto && !vm.arena.ObjectHas(off, symIter) {
						if imVal, imFlags, imOk := vm.arena.ObjectGetEntry(setProto, symIter); imOk &&
							(imFlags&arena.PropFlagAccessor) == 0 &&
							imVal.IsObject() &&
							vm.isNativeWithID(imVal.RefOffset(), vm.setIterNativeID) {
							return vm.newIteratorObject(iterKindSetValues, iterable, 0, value.Undefined())
						}
					}
				}
			}
		}
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, iterable, value.Undefined())
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	if iterable.IsObject() {
		off := iterable.RefOffset()
		switch vm.arena.CellKindOf(off) {
		case arena.KindArray:
			symIter := vm.getWellKnown(wkSymIterator)
			if symIter != arena.NullOffset {
				iterMethod, err := vm.getPropertyAtom(iterable, symIter)
				iterable = vm.pinVals[pv]
				if err != nil {
					return value.Undefined(), err
				}
				if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
					if !vm.isCallable(iterMethod) {
						return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
					}
					iterObj, err := vm.callValue(iterMethod, iterable, nil)
					if err != nil {
						return value.Undefined(), err
					}
					if !iterObj.IsObject() {
						return value.Undefined(), vm.throwNewError("TypeError", "Result of the Symbol.iterator method is not an object")
					}
					if vm.arena.CellKindOf(iterObj.RefOffset()) != arena.KindProxy &&
						(vm.arena.CellFlagsOf(iterObj.RefOffset())&(objFlagIter|objFlagGenerator)) != 0 {
						return iterObj, nil
					}
					vm.pinVals[pv+1] = iterObj
					nextFn, err := vm.getProp(iterObj, "next")
					iterObj = vm.pinVals[pv+1]
					if err != nil {
						return value.Undefined(), err
					}
					return vm.newIteratorObject(iterKindCustom, iterObj, 0, nextFn)
				}
			}
			return value.Undefined(), vm.throwNewError("TypeError", "object is not iterable")
		case arena.KindObject, arena.KindClosure, arena.KindProxy:
			ck := vm.arena.CellKindOf(off)
			if ck != arena.KindProxy {
				fl := vm.arena.CellFlagsOf(off)
				if fl&(objFlagIter|objFlagGenerator) != 0 {
					return iterable, nil
				}
			}
			// Check [Symbol.iterator] protocol first (including inherited class [Symbol.iterator]()).
			symIter := vm.getWellKnown(wkSymIterator)
			if symIter != arena.NullOffset {
				iterMethod, err := vm.getPropertyAtom(iterable, symIter)
				iterable = vm.pinVals[pv]
				if err != nil {
					return value.Undefined(), err
				}
				if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
					if !vm.isCallable(iterMethod) {
						return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
					}
					iterObj, err := vm.callValue(iterMethod, iterable, nil)
					if err != nil {
						return value.Undefined(), err
					}
					if !iterObj.IsObject() {
						return value.Undefined(), vm.throwNewError("TypeError", "Result of the Symbol.iterator method is not an object")
					}
					if vm.arena.CellKindOf(iterObj.RefOffset()) != arena.KindProxy &&
						(vm.arena.CellFlagsOf(iterObj.RefOffset())&(objFlagIter|objFlagGenerator)) != 0 {
						return iterObj, nil
					}
					vm.pinVals[pv+1] = iterObj
					nextFn, err := vm.getProp(iterObj, "next")
					iterObj = vm.pinVals[pv+1]
					if err != nil {
						return value.Undefined(), err
					}
					return vm.newIteratorObject(iterKindCustom, iterObj, 0, nextFn)
				}
			}
			// Fallback custom iterator protocol: object with a callable .next() method.
			nextFn, err := vm.getProp(iterable, "next")
			iterable = vm.pinVals[pv]
			if err != nil {
				if isFatalVMError(err) {
					return value.Undefined(), err
				}
			} else if vm.isCallable(nextFn) {
				return vm.newIteratorObject(iterKindCustom, iterable, 0, nextFn)
			}
		}
	} else if iterable.IsNumber() || iterable.IsBool() || iterable.IsSymbol() || iterable.IsBigInt() {
		if symIter := vm.getWellKnown(wkSymIterator); symIter != arena.NullOffset {
			iterMethod, err := vm.getPropertyAtom(iterable, symIter)
			iterable = vm.pinVals[pv]
			if err != nil {
				return value.Undefined(), err
			}
			if !iterMethod.IsUndefined() && !iterMethod.IsNull() {
				if !vm.isCallable(iterMethod) {
					return value.Undefined(), vm.throwNewError("TypeError", "Symbol.iterator is not a function")
				}
				iterObj, err := vm.callValue(iterMethod, iterable, nil)
				if err != nil {
					return value.Undefined(), err
				}
				if !iterObj.IsObject() {
					return value.Undefined(), vm.throwNewError("TypeError", "Result of the Symbol.iterator method is not an object")
				}
				if vm.arena.CellKindOf(iterObj.RefOffset()) != arena.KindProxy &&
					(vm.arena.CellFlagsOf(iterObj.RefOffset())&(objFlagIter|objFlagGenerator)) != 0 {
					return iterObj, nil
				}
				vm.pinVals[pv+1] = iterObj
				nextFn, err := vm.getProp(iterObj, "next")
				iterObj = vm.pinVals[pv+1]
				if err != nil {
					return value.Undefined(), err
				}
				return vm.newIteratorObject(iterKindCustom, iterObj, 0, nextFn)
			}
		}
	}
	return value.Undefined(), vm.throwNewError("TypeError", fmt.Sprintf("%s is not iterable", vm.toStringNoAlloc(iterable)))
}

func (vm *VM) newIteratorObject(kind int32, target value.Value, idx int32, extra value.Value) (value.Value, error) {
	var proto uint32
	var nextWK uint32 = wkIterNextFn
	hasOwnNext := true
	switch kind {
	case iterKindArray, iterKindArrayLike, iterKindArrayKeys, iterKindArrayEntries,
		iterKindTypedArray, iterKindTypedArrayKeys, iterKindTypedArrayEntries:
		proto = vm.getWellKnown(wkArrayIteratorProto)
		hasOwnNext = false
	case iterKindString:
		proto = vm.getWellKnown(wkStringIteratorProto)
		hasOwnNext = false
	case iterKindMapEntries, iterKindMapKeys, iterKindMapValues:
		proto = vm.getWellKnown(wkMapIteratorProto)
		hasOwnNext = false
	case iterKindSetValues, iterKindSetEntries:
		proto = vm.getWellKnown(wkSetIteratorProto)
		hasOwnNext = false
	case iterKindWrap:
		proto = vm.getWellKnown(wkWrapForValidIteratorProto)
		hasOwnNext = false
	case iterKindIterMap, iterKindIterFilter, iterKindIterTake, iterKindIterDrop, iterKindIterFlatMap, iterKindIterChunks, iterKindIterWindows, iterKindConcat:
		proto = vm.getWellKnown(wkIteratorHelperProto)
		hasOwnNext = false
	case iterKindRegExpMatchAll:
		proto = vm.getWellKnown(wkRegExpStringIteratorProto)
		hasOwnNext = false
	case iterKindAsyncFromSync:
		proto = vm.getWellKnown(wkAsyncIteratorProto)
		nextWK = wkAsyncIterNextFn
	default:
		proto = vm.getWellKnown(wkIteratorProto)
	}
	if proto == arena.NullOffset {
		proto = vm.arena.GetRoot(arena.RootObjectProto)
	}

	if extra.IsUndefined() && !hasOwnNext && kind != iterKindCustom {
		objOff, err := vm.allocIterObject(proto, 4, kind, target, idx)
		if err != nil {
			return value.Undefined(), err
		}
		return value.ObjectRef(objOff), nil
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, extra)
	defer func() { vm.pinVals = vm.pinVals[:pv] }()

	objOff, err := vm.allocIterObject(proto, 8, kind, target, idx)
	extra = vm.pinVals[pv]
	if err != nil {
		return value.Undefined(), err
	}
	po := len(vm.pinOffs)
	vm.pinOffs = append(vm.pinOffs, objOff)
	defer func() { vm.pinOffs = vm.pinOffs[:po] }()

	if !extra.IsUndefined() {
		if err := vm.objectSetName(objOff, slotIterExtra, extra); err != nil {
			return value.Undefined(), err
		}
		objOff = vm.pinOffs[po]
	}
	if hasOwnNext {
		if nextOff := vm.getWellKnown(nextWK); nextOff != arena.NullOffset {
			nextAtom, err := vm.internString("next")
			objOff = vm.pinOffs[po]
			if err != nil {
				return value.Undefined(), err
			}
			nextOff = vm.getWellKnown(nextWK)
			if err := vm.objectDefineProp(objOff, nextAtom, value.ObjectRef(nextOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
				return value.Undefined(), err
			}
			objOff = vm.pinOffs[po]
		}
	}
	switch kind {
	case iterKindCustom:
		if retOff := vm.getWellKnown(wkIterReturnFn); retOff != arena.NullOffset {
			retAtom, err := vm.internString("return")
			objOff = vm.pinOffs[po]
			if err != nil {
				return value.Undefined(), err
			}
			retOff = vm.getWellKnown(wkIterReturnFn)
			if err := vm.objectDefineProp(objOff, retAtom, value.ObjectRef(retOff), arena.PropFlagWritable|arena.PropFlagConfigurable); err != nil {
				return value.Undefined(), err
			}
			objOff = vm.pinOffs[po]
		}
	}
	return value.ObjectRef(objOff), nil
}

func (vm *VM) getIteratorDirect(iterVal value.Value) (value.Value, error) {
	if !iterVal.IsObject() {
		return value.Undefined(), vm.throwNewError("TypeError", "Iterator is not an object")
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	off := iterVal.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		kv, _ := vm.objectGetName(off, slotIterKind)
		if kv.AsInt32() == iterKindCustom {
			target, _ := vm.objectGetName(off, slotIterTarget)
			iterVal = target
		}
	}
	return vm.getProp(iterVal, "next")
}

func (vm *VM) iterStepWithNext(iterVal, nextFn value.Value) (value.Value, bool, error) {
	if !iterVal.IsObject() {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator is not an object")
	}
	off := iterVal.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		kv, _ := vm.arena.ObjectGet(off, vm.atoms.slotIterKind)
		if kv.AsInt32() != iterKindCustom {
			if nextFn.IsObject() && vm.isMatchingBuiltinIterNext(kv.AsInt32(), nextFn.RefOffset()) {
				return vm.iterNext(iterVal)
			}
		} else {
			target, _ := vm.arena.ObjectGet(off, vm.atoms.slotIterTarget)
			iterVal = target
		}
	}
	if !vm.isCallable(nextFn) {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator .next is not a function")
	}
	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, iterVal, nextFn)
	resObj, err := vm.callValue(nextFn, iterVal, nil)
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return value.Undefined(), true, err
	}
	if !resObj.IsObject() {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	pv = len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, resObj)
	doneVal, err := vm.getProp(resObj, "done")
	resObj = vm.pinVals[pv]
	if err != nil {
		vm.pinVals = vm.pinVals[:pv]
		return value.Undefined(), true, err
	}
	if vm.isTruthy(doneVal) {
		vm.pinVals = vm.pinVals[:pv]
		return value.Undefined(), true, nil
	}
	vVal, err := vm.getProp(resObj, "value")
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		return value.Undefined(), true, err
	}
	return vVal, false, nil
}

func (vm *VM) iterStepRaw(iterVal value.Value) (value.Value, bool, error) {
	if !iterVal.IsObject() {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator is not an object")
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	off := iterVal.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		kv, _ := vm.objectGetName(off, slotIterKind)
		if kv.AsInt32() != iterKindCustom {
			return vm.iterNext(iterVal)
		}
		target, _ := vm.objectGetName(off, slotIterTarget)
		iterVal = target
	}
	nextFn, err := vm.getProp(iterVal, "next")
	if err != nil {
		return value.Undefined(), true, err
	}
	if !vm.isCallable(nextFn) {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator .next is not a function")
	}
	resObj, err := vm.callValue(nextFn, iterVal, nil)
	if err != nil {
		return value.Undefined(), true, err
	}
	if !resObj.IsObject() {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	uR := vm.pinVal(&resObj)
	defer uR()
	doneVal, err := vm.getProp(resObj, "done")
	if err != nil {
		return value.Undefined(), true, err
	}
	if vm.isTruthy(doneVal) {
		return value.Undefined(), true, nil
	}
	vVal, err := vm.getProp(resObj, "value")
	if err != nil {
		return value.Undefined(), true, err
	}
	return vVal, false, nil
}

func (vm *VM) iterCloseBestEffort(iterVal value.Value) {
	if !iterVal.IsObject() {
		return
	}
	uIt := vm.pinVal(&iterVal)
	defer uIt()
	off := iterVal.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		kv, _ := vm.objectGetName(off, slotIterKind)
		switch kv.AsInt32() {
		case iterKindIterMap, iterKindIterFilter, iterKindIterTake, iterKindIterDrop, iterKindIterFlatMap, iterKindIterChunks, iterKindIterWindows, iterKindConcat:
			_, _ = vm.iterHelperReturn(iterVal)
			return
		case iterKindCustom:
			target, _ := vm.objectGetName(off, slotIterTarget)
			iterVal = target
		}
	}
	retFn, err := vm.getProp(iterVal, "return")
	if err == nil && vm.isCallable(retFn) {
		_, _ = vm.callValue(retFn, iterVal, nil)
	}
}

// iterClosePreservingErr closes iterVal on a non-fatal error path while pinning
// any jsThrowSignal payload across .return() so moving GC cannot corrupt it.
func (vm *VM) iterClosePreservingErr(iterVal value.Value, err error) error {
	if err == nil || isFatalVMError(err) {
		return err
	}
	var sig jsThrowSignal
	if errors.As(err, &sig) {
		uSig := vm.pinVal(&sig.val)
		vm.iterCloseBestEffort(iterVal)
		uSig()
		return sig
	}
	vm.iterCloseBestEffort(iterVal)
	return err
}

func (vm *VM) iterHelperReturn(itVal value.Value) (value.Value, error) {
	if !itVal.IsObject() || vm.arena.CellKindOf(itVal.RefOffset()) != arena.KindObject || (vm.arena.CellFlagsOf(itVal.RefOffset())&objFlagIter) == 0 {
		return value.Undefined(), vm.throwNewError("TypeError", "Iterator helper return called on incompatible receiver")
	}
	uIt := vm.pinVal(&itVal)
	defer uIt()
	off := itVal.RefOffset()
	kindVal, _ := vm.objectGetName(off, slotIterKind)
	kind := kindVal.AsInt32()
	switch kind {
	case iterKindIterMap, iterKindIterFilter, iterKindIterTake, iterKindIterDrop, iterKindIterFlatMap, iterKindIterChunks, iterKindIterWindows, iterKindConcat, iterKindCustom:
	default:
		return value.Undefined(), vm.throwNewError("TypeError", "Iterator helper return called on incompatible receiver")
	}
	idxVal, _ := vm.objectGetName(off, slotIterIndex)
	target, _ := vm.objectGetName(off, slotIterTarget)
	extra, _ := vm.objectGetName(off, slotIterExtra)
	uT := vm.pinVal(&target)
	defer uT()
	uE := vm.pinVal(&extra)
	defer uE()

	if kind == iterKindCustom {
		if target.IsObject() {
			retFn, err := vm.getProp(target, "return")
			if err != nil {
				return value.Undefined(), err
			}
			if !retFn.IsUndefined() && !retFn.IsNull() {
				if !vm.isCallable(retFn) {
					return value.Undefined(), vm.throwNewError("TypeError", "Iterator .return is not a function")
				}
				return vm.callValue(retFn, target, nil)
			}
		}
		return vm.makeIterResult(value.Undefined(), true)
	}

	if kind == iterKindConcat {
		state := idxVal.AsInt32()
		if state == -2 {
			return value.Undefined(), vm.throwNewError("TypeError", "Generator is already executing")
		}
		if state < 0 {
			return vm.makeIterResult(value.Undefined(), true)
		}
		if state == 0 {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
			return vm.makeIterResult(value.Undefined(), true)
		}
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-2))
		var closeErr error
		if extra.IsObject() && vm.arena.CellKindOf(extra.RefOffset()) == arena.KindArray {
			inner := vm.arena.ArrayGet(extra.RefOffset(), 2)
			_ = vm.arraySet(extra.RefOffset(), 2, value.Undefined())
			_ = vm.arraySet(extra.RefOffset(), 3, value.Undefined())
			if inner.IsObject() {
				closeErr = vm.iteratorCloseNormal(inner)
			}
		}
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
		if closeErr != nil {
			return value.Undefined(), closeErr
		}
		return vm.makeIterResult(value.Undefined(), true)
	}

	if idxVal.AsInt32() >= 0 {
		_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
		_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
		var innerCloseErr error
		if kind == iterKindIterFlatMap && extra.IsObject() && vm.arena.CellKindOf(extra.RefOffset()) == arena.KindArray {
			inner := vm.arena.ArrayGet(extra.RefOffset(), 1)
			if inner.IsObject() {
				innerCloseErr = vm.iteratorCloseNormal(inner)
			}
		}
		_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
		if innerCloseErr != nil {
			if target.IsObject() {
				vm.iterCloseBestEffort(target)
			}
			return value.Undefined(), innerCloseErr
		}
		if target.IsObject() {
			if err := vm.iteratorCloseNormal(target); err != nil {
				return value.Undefined(), err
			}
		}
	}
	return vm.makeIterResult(value.Undefined(), true)
}

func (vm *VM) isMatchingBuiltinIterNext(kind int32, nextOff uint32) bool {
	switch kind {
	case iterKindArray, iterKindArrayLike, iterKindArrayKeys, iterKindArrayEntries,
		iterKindTypedArray, iterKindTypedArrayKeys, iterKindTypedArrayEntries:
		return nextOff == vm.getWellKnown(wkArrayIterNextFn)
	case iterKindString:
		return nextOff == vm.getWellKnown(wkStringIterNextFn)
	case iterKindMapEntries, iterKindMapKeys, iterKindMapValues:
		return nextOff == vm.getWellKnown(wkMapIterNextFn)
	case iterKindSetValues, iterKindSetEntries:
		return nextOff == vm.getWellKnown(wkSetIterNextFn)
	case iterKindWrap:
		return false
	default:
		return nextOff == vm.getWellKnown(wkIterNextFn)
	}
}

func (vm *VM) markIterDone(iterOff uint32) {
	if !vm.arena.ObjectUpdateWritable(iterOff, vm.atoms.slotIterIndex, value.Int32(-1)) {
		po := len(vm.pinOffs)
		vm.pinOffs = append(vm.pinOffs, iterOff)
		_ = vm.objectSet(iterOff, vm.atoms.slotIterIndex, value.Int32(-1))
		iterOff = vm.pinOffs[po]
		vm.pinOffs = vm.pinOffs[:po]
	}
	if !vm.arena.ObjectUpdateWritable(iterOff, vm.atoms.slotIterTarget, value.Undefined()) {
		_ = vm.objectSet(iterOff, vm.atoms.slotIterTarget, value.Undefined())
	}
}

func (vm *VM) iterNext(itVal value.Value) (value.Value, bool, error) {
	if !itVal.IsObject() || (vm.arena.CellFlagsOf(itVal.RefOffset())&objFlagIter) == 0 {
		return value.Undefined(), true, vm.throwNewError("TypeError", "invalid iterator")
	}
	off := itVal.RefOffset()
	kindVal, target, idxVal, idxEntryOff, _ := vm.arena.IterStateGet(off, vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex)
	var idx64 int64
	if idxVal.IsInt32() {
		idx64 = int64(idxVal.AsInt32())
	} else if idxVal.IsNumber() {
		idx64 = int64(idxVal.AsFloat64())
	}
	if idx64 == -2 {
		return value.Undefined(), true, vm.throwNewError("TypeError", "Generator is already executing")
	}
	if idx64 < 0 {
		return value.Undefined(), true, nil
	}
	kind := kindVal.AsInt32()
	idx := int32(idx64)

	switch kind {
	case iterKindArray, iterKindMatchAll:
		if !target.IsObject() || vm.arena.CellKindOf(target.RefOffset()) != arena.KindArray {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		arrLen := int64(vm.arena.ArrayLen(target.RefOffset()))
		if idx64 >= arrLen {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		nextIdxVal := value.NumberOrInt32(float64(idx64 + 1))
		if idxEntryOff != arena.NullOffset {
			vm.arena.SetPropEntryValue(idxEntryOff, nextIdxVal)
		} else if !vm.arena.ObjectUpdateWritable(off, vm.atoms.slotIterIndex, nextIdxVal) {
			pv := len(vm.pinVals)
			vm.pinVals = append(vm.pinVals, target)
			err := vm.objectSet(off, vm.atoms.slotIterIndex, nextIdxVal)
			target = vm.pinVals[pv]
			vm.pinVals = vm.pinVals[:pv]
			if err != nil {
				return value.Undefined(), true, err
			}
		}
		if vm.arena.ArrayPropTable(target.RefOffset()) != arena.NullOffset {
			v, err := vm.getElem(target, value.NumberOrInt32(float64(idx64)))
			return v, false, err
		}
		v := vm.arena.ArrayGet(target.RefOffset(), uint32(idx64))
		if v.IsHole() {
			v, err := vm.getElem(target, value.NumberOrInt32(float64(idx64)))
			return v, false, err
		}
		return v, false, nil

	case iterKindMapEntries, iterKindMapKeys, iterKindMapValues:
		vaOff, ok := vm.getCollSlotVA(target.RefOffset(), vm.atoms.slotMapEntries)
		if !ok {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		vaLen := int32(vm.arena.ValueArrayLen(vaOff))
		for idx+1 < vaLen {
			k := vm.arena.ValueArrayGet(vaOff, uint32(idx))
			v := vm.arena.ValueArrayGet(vaOff, uint32(idx+1))
			idx += 2
			if k.IsHole() {
				continue
			}
			if idxEntryOff != arena.NullOffset {
				vm.arena.SetPropEntryValue(idxEntryOff, value.Int32(idx))
			} else if !vm.arena.ObjectUpdateWritable(off, vm.atoms.slotIterIndex, value.Int32(idx)) {
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, itVal, k, v)
				err := vm.objectSet(off, vm.atoms.slotIterIndex, value.Int32(idx))
				itVal = vm.pinVals[pv]
				k = vm.pinVals[pv+1]
				v = vm.pinVals[pv+2]
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					return value.Undefined(), true, err
				}
			}
			switch kind {
			case iterKindMapKeys:
				return k, false, nil
			case iterKindMapValues:
				return v, false, nil
			default:
				pairOff, err := vm.allocPairArray(k, v)
				if err != nil {
					return value.Undefined(), true, err
				}
				return value.ObjectRef(pairOff), false, nil
			}
		}
		vm.markIterDone(off)
		return value.Undefined(), true, nil

	case iterKindSetValues, iterKindSetEntries:
		vaOff, ok := vm.getCollSlotVA(target.RefOffset(), vm.atoms.slotSetEntries)
		if !ok {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		vaLen := int32(vm.arena.ValueArrayLen(vaOff))
		for idx < vaLen {
			v := vm.arena.ValueArrayGet(vaOff, uint32(idx))
			idx++
			if v.IsHole() {
				continue
			}
			if idxEntryOff != arena.NullOffset {
				vm.arena.SetPropEntryValue(idxEntryOff, value.Int32(idx))
			} else if !vm.arena.ObjectUpdateWritable(off, vm.atoms.slotIterIndex, value.Int32(idx)) {
				pv := len(vm.pinVals)
				vm.pinVals = append(vm.pinVals, itVal, v)
				err := vm.objectSet(off, vm.atoms.slotIterIndex, value.Int32(idx))
				itVal = vm.pinVals[pv]
				v = vm.pinVals[pv+1]
				vm.pinVals = vm.pinVals[:pv]
				if err != nil {
					return value.Undefined(), true, err
				}
			}
			if kind == iterKindSetEntries {
				pairOff, err := vm.allocPairArray(v, v)
				if err != nil {
					return value.Undefined(), true, err
				}
				return value.ObjectRef(pairOff), false, nil
			}
			return v, false, nil
		}
		vm.markIterDone(off)
		return value.Undefined(), true, nil
	}

	return vm.iterNextSlow(itVal, target, kind, idx, idx64)
}

// arrayIteratorLength follows ArrayIteratorPrototype.next: TypedArrays use
// their internal length and reject detached or out-of-bounds views, even when
// the iterator was created by a generic Array.prototype method.
func (vm *VM) arrayIteratorLength(target value.Value) (int64, error) {
	if vm.isTypedArray(target) {
		_, _, _, length, oob := vm.typedArrayOutOfBounds(target.RefOffset())
		if oob {
			return 0, vm.throwNewError("TypeError", "Cannot iterate over a detached or out-of-bounds TypedArray")
		}
		return int64(length), nil
	}
	length, err := vm.getPropertyAtom(target, vm.atoms.length)
	if err != nil {
		return 0, err
	}
	return vm.toLengthVal(length)
}

func (vm *VM) iterNextSlow(itVal, target value.Value, kind, idx int32, idx64 int64) (value.Value, bool, error) {
	off := itVal.RefOffset()
	if kind == iterKindKeysArray {
		if !target.IsObject() || vm.arena.CellKindOf(target.RefOffset()) != arena.KindArray {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		arrLen := int64(vm.arena.ArrayLen(target.RefOffset()))
		if extraVal, hasExtra := vm.objectGetName(off, slotIterExtra); hasExtra && extraVal.IsObject() {
			uIt := vm.pinVal(&itVal)
			uTarget := vm.pinVal(&target)
			uExtra := vm.pinVal(&extraVal)
			for idx64 < arrLen {
				v := vm.arena.ArrayGet(target.RefOffset(), uint32(idx64))
				idx64++
				uV := vm.pinVal(&v)
				exists := vm.forInKeyExists(extraVal, v)
				if exists {
					if err := vm.objectSet(itVal.RefOffset(), vm.atoms.slotIterIndex, value.NumberOrInt32(float64(idx64))); err != nil {
						uV()
						uExtra()
						uTarget()
						uIt()
						return value.Undefined(), true, err
					}
					res := v
					uV()
					uExtra()
					uTarget()
					uIt()
					return res, false, nil
				}
				uV()
			}
			uExtra()
			uTarget()
			uIt()
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		if idx64 >= arrLen {
			vm.markIterDone(off)
			return value.Undefined(), true, nil
		}
		if err := vm.objectSet(off, vm.atoms.slotIterIndex, value.NumberOrInt32(float64(idx64+1))); err != nil {
			return value.Undefined(), true, err
		}
		if vm.arena.ArrayPropTable(target.RefOffset()) != arena.NullOffset {
			v, err := vm.getElem(target, value.NumberOrInt32(float64(idx64)))
			return v, false, err
		}
		v := vm.arena.ArrayGet(target.RefOffset(), uint32(idx64))
		if v.IsHole() {
			v, err := vm.getElem(target, value.NumberOrInt32(float64(idx64)))
			return v, false, err
		}
		return v, false, nil
	}

	uIt := vm.pinVal(&itVal)
	defer uIt()

	switch kind {

	case iterKindArrayKeys:
		uTarget := vm.pinVal(&target)
		defer uTarget()
		var arrLen int64
		if target.IsObject() && vm.arena.CellKindOf(target.RefOffset()) == arena.KindArray {
			arrLen = int64(vm.arena.ArrayLen(target.RefOffset()))
		} else {
			var err error
			arrLen, err = vm.arrayIteratorLength(target)
			if err != nil {
				return value.Undefined(), true, err
			}
		}
		if arrLen <= 0 || idx64 >= arrLen {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.NumberOrInt32(float64(idx64+1))); err != nil {
			return value.Undefined(), true, err
		}
		return value.NumberOrInt32(float64(idx64)), false, nil

	case iterKindArrayEntries:
		uTarget := vm.pinVal(&target)
		defer uTarget()
		isArr := target.IsObject() && vm.arena.CellKindOf(target.RefOffset()) == arena.KindArray
		var arrLen int64
		if isArr {
			arrLen = int64(vm.arena.ArrayLen(target.RefOffset()))
		} else {
			var err error
			arrLen, err = vm.arrayIteratorLength(target)
			if err != nil {
				return value.Undefined(), true, err
			}
		}
		if arrLen <= 0 || idx64 >= arrLen {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		var el value.Value
		if isArr && vm.arena.ArrayPropTable(target.RefOffset()) == arena.NullOffset {
			el = vm.arena.ArrayGet(target.RefOffset(), uint32(idx64))
			if el.IsHole() {
				var err error
				el, err = vm.getElem(target, value.NumberOrInt32(float64(idx64)))
				if err != nil {
					return value.Undefined(), true, err
				}
			}
		} else {
			var err error
			el, err = vm.getElem(target, value.NumberOrInt32(float64(idx64)))
			if err != nil {
				return value.Undefined(), true, err
			}
		}
		uEl := vm.pinVal(&el)
		pairOff, err := vm.allocArray(2)
		uEl()
		if err != nil {
			return value.Undefined(), true, err
		}
		uP := vm.pinOff(&pairOff)
		_ = vm.arraySet(pairOff, 0, value.NumberOrInt32(float64(idx64)))
		_ = vm.arraySet(pairOff, 1, el)
		err = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.NumberOrInt32(float64(idx64+1)))
		uP()
		if err != nil {
			return value.Undefined(), true, err
		}
		return value.ObjectRef(pairOff), false, nil

	case iterKindArrayLike:
		uTarget := vm.pinVal(&target)
		defer uTarget()
		arrLen, err := vm.arrayIteratorLength(target)
		if err != nil {
			return value.Undefined(), true, err
		}
		if arrLen <= 0 || idx64 >= arrLen {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		v, err := vm.getElem(target, value.NumberOrInt32(float64(idx64)))
		if err != nil {
			return value.Undefined(), true, err
		}
		uV := vm.pinVal(&v)
		defer uV()
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.NumberOrInt32(float64(idx64+1))); err != nil {
			return value.Undefined(), true, err
		}
		return v, false, nil

	case iterKindString:
		if !target.IsString() {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		s := vm.arena.ReadString(target.RefOffset())
		if int(idx) >= len(s) {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		_, size := decodeWTF8Unit(s, int(idx))
		sOff, err := vm.allocString(s[idx : int(idx)+size])
		if err != nil {
			return value.Undefined(), true, err
		}
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+int32(size))); err != nil {
			return value.Undefined(), true, err
		}
		return value.StringRef(sOff), false, nil

	case iterKindGenerator:
		gid, ok := vm.getGeneratorID(itVal)
		if !ok {
			return value.Undefined(), true, vm.throwNewError("TypeError", "invalid generator iterator")
		}
		return vm.resumeGeneratorStep(gid, genResumeNext, value.Undefined())

	case iterKindCustom, iterKindWrap:
		nextFn, hasNext := vm.objectGetName(off, slotIterExtra)
		if !hasNext {
			var err error
			nextFn, err = vm.getProp(target, "next")
			if err != nil {
				return value.Undefined(), true, err
			}
		}
		resObj, err := vm.callValue(nextFn, target, nil)
		if err != nil {
			return value.Undefined(), true, err
		}
		if !resObj.IsObject() {
			return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator result is not an object")
		}
		uR := vm.pinVal(&resObj)
		defer uR()
		doneVal, err := vm.getProp(resObj, "done")
		if err != nil {
			return value.Undefined(), true, err
		}
		if vm.isTruthy(doneVal) {
			return value.Undefined(), true, nil
		}
		vVal, err := vm.getProp(resObj, "value")
		if err != nil {
			return value.Undefined(), true, err
		}
		return vVal, false, nil

	case iterKindTypedArray:
		_, _, _, taLenU, oob := vm.typedArrayOutOfBounds(target.RefOffset())
		if oob {
			return value.Undefined(), false, vm.throwNewError("TypeError", "TypedArray is detached or out-of-bounds")
		}
		if idx >= int32(taLenU) {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		v, err := vm.typedArrayGetElem(target.RefOffset(), uint32(idx))
		if err != nil {
			return value.Undefined(), true, err
		}
		uV := vm.pinVal(&v)
		err = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+1))
		uV()
		if err != nil {
			return value.Undefined(), true, err
		}
		return v, false, nil

	case iterKindTypedArrayKeys:
		_, _, _, taLenU, oob := vm.typedArrayOutOfBounds(target.RefOffset())
		if oob {
			return value.Undefined(), false, vm.throwNewError("TypeError", "TypedArray is detached or out-of-bounds")
		}
		if idx >= int32(taLenU) {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+1)); err != nil {
			return value.Undefined(), true, err
		}
		return value.Int32(idx), false, nil

	case iterKindTypedArrayEntries:
		_, _, _, taLenU, oob := vm.typedArrayOutOfBounds(target.RefOffset())
		if oob {
			return value.Undefined(), false, vm.throwNewError("TypeError", "TypedArray is detached or out-of-bounds")
		}
		if idx >= int32(taLenU) {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		v, err := vm.typedArrayGetElem(target.RefOffset(), uint32(idx))
		if err != nil {
			return value.Undefined(), true, err
		}
		uV := vm.pinVal(&v)
		pairOff, err := vm.allocArray(2)
		uV()
		if err != nil {
			return value.Undefined(), true, err
		}
		uP := vm.pinOff(&pairOff)
		_ = vm.arraySet(pairOff, 0, value.Int32(idx))
		_ = vm.arraySet(pairOff, 1, v)
		err = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+1))
		uP()
		if err != nil {
			return value.Undefined(), true, err
		}
		return value.ObjectRef(pairOff), false, nil

	case iterKindIterMap:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		mapper, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		uM := vm.pinVal(&mapper)
		defer uM()
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		var v value.Value
		var done bool
		var err error
		if hasNext {
			v, done, err = vm.iterStepWithNext(target, nextFn)
		} else {
			v, done, err = vm.iterStepRaw(target)
		}
		if err != nil {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			return value.Undefined(), true, err
		}
		if done {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			return value.Undefined(), true, nil
		}
		uV := vm.pinVal(&v)
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx+1)); err != nil {
			uV()
			return value.Undefined(), true, err
		}
		res, err := vm.callValue(mapper, value.Undefined(), []value.Value{v, value.Int32(idx)})
		uV()
		if err != nil {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			vm.iterCloseBestEffort(target)
			return value.Undefined(), true, err
		}
		return res, false, nil

	case iterKindIterFilter:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		pred, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		uP := vm.pinVal(&pred)
		defer uP()
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		cur := idx
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), true, err
			}
			var v value.Value
			var done bool
			var err error
			if hasNext {
				v, done, err = vm.iterStepWithNext(target, nextFn)
			} else {
				v, done, err = vm.iterStepRaw(target)
			}
			if err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				return value.Undefined(), true, err
			}
			if done {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				return value.Undefined(), true, nil
			}
			uV := vm.pinVal(&v)
			okVal, err := vm.callValue(pred, value.Undefined(), []value.Value{v, value.Int32(cur)})
			uV()
			cur++
			if err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				vm.iterCloseBestEffort(target)
				return value.Undefined(), true, err
			}
			if vm.isTruthy(okVal) {
				uVRet := vm.pinVal(&v)
				err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(cur))
				uVRet()
				if err != nil {
					return value.Undefined(), true, err
				}
				return v, false, nil
			}
		}

	case iterKindIterTake:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		remVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		rem := remVal.AsFloat64()
		if rem <= 0 {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
			if err := vm.iteratorCloseNormal(target); err != nil {
				return value.Undefined(), true, err
			}
			return value.Undefined(), true, nil
		}
		if !math.IsInf(rem, 1) {
			if err := vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Number(rem-1)); err != nil {
				return value.Undefined(), true, err
			}
		}
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		var v value.Value
		var done bool
		var err error
		if hasNext {
			v, done, err = vm.iterStepWithNext(target, nextFn)
		} else {
			v, done, err = vm.iterStepRaw(target)
		}
		if err != nil || done {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			return value.Undefined(), true, err
		}
		return v, false, nil

	case iterKindIterDrop:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		remVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		rem := remVal.AsFloat64()
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		for rem > 0 {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), true, err
			}
			var done bool
			var err error
			if hasNext {
				_, done, err = vm.iterStepWithNext(target, nextFn)
			} else {
				_, done, err = vm.iterStepRaw(target)
			}
			if err != nil || done {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				return value.Undefined(), true, err
			}
			if !math.IsInf(rem, 1) {
				rem--
			}
		}
		if err := vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Number(0)); err != nil {
			return value.Undefined(), true, err
		}
		var v value.Value
		var done bool
		var err error
		if hasNext {
			v, done, err = vm.iterStepWithNext(target, nextFn)
		} else {
			v, done, err = vm.iterStepRaw(target)
		}
		if err != nil || done {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			return value.Undefined(), true, err
		}
		return v, false, nil

	case iterKindIterFlatMap:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		cur := idx
		for {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), true, err
			}
			inner := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1)
			if !inner.IsUndefined() {
				innerNext := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2)
				var iv value.Value
				var idone bool
				var ierr error
				if !innerNext.IsUndefined() {
					iv, idone, ierr = vm.iterStepWithNext(inner, innerNext)
				} else {
					iv, idone, ierr = vm.iterStepRaw(inner)
				}
				if ierr != nil {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.arraySet(stateArrVal.RefOffset(), 1, value.Undefined())
					_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
					vm.iterCloseBestEffort(target)
					return value.Undefined(), true, ierr
				}
				if !idone {
					return iv, false, nil
				}
				_ = vm.arraySet(stateArrVal.RefOffset(), 1, value.Undefined())
				_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
			}
			var v value.Value
			var done bool
			var err error
			if hasNext {
				v, done, err = vm.iterStepWithNext(target, nextFn)
			} else {
				v, done, err = vm.iterStepRaw(target)
			}
			if err != nil || done {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				return value.Undefined(), true, err
			}
			mapper := vm.arena.ArrayGet(stateArrVal.RefOffset(), 0)
			uM := vm.pinVal(&mapper)
			mapped, err := vm.callValue(mapper, value.Undefined(), []value.Value{v, value.Int32(cur)})
			uM()
			cur++
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(cur))
			if err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				vm.iterCloseBestEffort(target)
				return value.Undefined(), true, err
			}
			uMapped := vm.pinVal(&mapped)
			var innerIter value.Value
			if mapped.IsObject() {
				innerIter, err = vm.createIterator(mapped)
			} else {
				err = vm.throwNewError("TypeError", "Iterator.prototype.flatMap mapper must return an iterable")
			}
			uMapped()
			if err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				vm.iterCloseBestEffort(target)
				return value.Undefined(), true, err
			}
			uInner := vm.pinVal(&innerIter)
			innerNext, err := vm.getIteratorDirect(innerIter)
			uInner()
			if err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				vm.iterCloseBestEffort(target)
				return value.Undefined(), true, err
			}
			_ = vm.arraySet(stateArrVal.RefOffset(), 1, innerIter)
			_ = vm.arraySet(stateArrVal.RefOffset(), 2, innerNext)
		}

	case iterKindIterChunks:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		sizeVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		chunkSize := int64(sizeVal.AsFloat64())
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		uNext := vm.pinVal(&nextFn)
		defer uNext()
		arrOff, err := vm.allocArray(4)
		if err != nil {
			return value.Undefined(), true, err
		}
		uArr := vm.pinOff(&arrOff)
		defer uArr()
		var count int64
		for count < chunkSize {
			if err := vm.chargeFuel(1); err != nil {
				return value.Undefined(), true, err
			}
			var v value.Value
			var done bool
			var stepErr error
			if hasNext {
				v, done, stepErr = vm.iterStepWithNext(target, nextFn)
			} else {
				v, done, stepErr = vm.iterStepRaw(target)
			}
			if stepErr != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
				return value.Undefined(), true, stepErr
			}
			if done {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
				if count > 0 {
					return value.ObjectRef(arrOff), false, nil
				}
				return value.Undefined(), true, nil
			}
			if _, err := vm.arrayPush(arrOff, v); err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
				vm.iterCloseBestEffort(target)
				return value.Undefined(), true, err
			}
			count++
		}
		return value.ObjectRef(arrOff), false, nil

	case iterKindIterWindows:
		if idx < 0 || !target.IsObject() {
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		winSize := int64(vm.arena.ArrayGet(stateArrVal.RefOffset(), 0).AsFloat64())
		allowPartial := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1).AsBool()
		bufVal := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2)
		if !bufVal.IsObject() || vm.arena.CellKindOf(bufVal.RefOffset()) != arena.KindArray {
			return value.Undefined(), true, nil
		}
		uBuf := vm.pinVal(&bufVal)
		defer uBuf()
		nextFn, hasNext := vm.objectGetName(itVal.RefOffset(), slotIterNext)
		uNext := vm.pinVal(&nextFn)
		defer uNext()

		copyWindowArray := func() (value.Value, error) {
			n := vm.arena.ArrayLen(bufVal.RefOffset())
			outOff, err := vm.allocArray(n)
			if err != nil {
				return value.Undefined(), err
			}
			uOut := vm.pinOff(&outOff)
			defer uOut()
			for i := uint32(0); i < n; i++ {
				if _, err := vm.arrayPush(outOff, vm.arena.ArrayGet(bufVal.RefOffset(), i)); err != nil {
					return value.Undefined(), err
				}
			}
			return value.ObjectRef(outOff), nil
		}

		curLen := int64(vm.arena.ArrayLen(bufVal.RefOffset()))
		if curLen == 0 {
			for curLen < winSize {
				if err := vm.chargeFuel(1); err != nil {
					return value.Undefined(), true, err
				}
				var v value.Value
				var done bool
				var stepErr error
				if hasNext {
					v, done, stepErr = vm.iterStepWithNext(target, nextFn)
				} else {
					v, done, stepErr = vm.iterStepRaw(target)
				}
				if stepErr != nil {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), true, stepErr
				}
				if done {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					if allowPartial && curLen > 0 {
						outArr, err := copyWindowArray()
						if err != nil {
							return value.Undefined(), true, err
						}
						return outArr, false, nil
					}
					return value.Undefined(), true, nil
				}
				if _, err := vm.arrayPush(bufVal.RefOffset(), v); err != nil {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					vm.iterCloseBestEffort(target)
					return value.Undefined(), true, err
				}
				curLen++
			}
			outArr, err := copyWindowArray()
			if err != nil {
				return value.Undefined(), true, err
			}
			return outArr, false, nil
		}

		// Subsequent step: shift sliding window by 1.
		var v value.Value
		var done bool
		var stepErr error
		if hasNext {
			v, done, stepErr = vm.iterStepWithNext(target, nextFn)
		} else {
			v, done, stepErr = vm.iterStepRaw(target)
		}
		if stepErr != nil || done {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			_ = vm.objectSetName(itVal.RefOffset(), slotIterTarget, value.Undefined())
			_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
			return value.Undefined(), true, stepErr
		}
		uV := vm.pinVal(&v)
		n := vm.arena.ArrayLen(bufVal.RefOffset())
		for i := uint32(0); i+1 < n; i++ {
			_ = vm.arraySet(bufVal.RefOffset(), i, vm.arena.ArrayGet(bufVal.RefOffset(), i+1))
		}
		if n > 0 {
			_ = vm.arraySet(bufVal.RefOffset(), n-1, v)
		}
		uV()
		outArr, err := copyWindowArray()
		if err != nil {
			vm.iterCloseBestEffort(target)
			return value.Undefined(), true, err
		}
		return outArr, false, nil

	case iterKindConcat:
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			return value.Undefined(), true, nil
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		if err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-2)); err != nil {
			return value.Undefined(), true, err
		}
		iterablesVAVal := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1)
		if !iterablesVAVal.IsInternal() {
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
			_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
			return value.Undefined(), true, nil
		}
		for {
			if err := vm.chargeFuel(1); err != nil {
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
				return value.Undefined(), true, err
			}
			inner := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2)
			if inner.IsUndefined() {
				posVal := vm.arena.ArrayGet(stateArrVal.RefOffset(), 0)
				pos := uint32(posVal.AsInt32())
				vaOff := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1).RefOffset()
				vaLen := vm.arena.ValueArrayLen(vaOff)
				if pos+1 >= vaLen {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), true, nil
				}
				iterable := vm.arena.ValueArrayGet(vaOff, pos)
				openMethod := vm.arena.ValueArrayGet(vaOff, pos+1)
				_ = vm.arraySet(stateArrVal.RefOffset(), 0, value.Int32(int32(pos+2)))
				uItb := vm.pinVal(&iterable)
				uOm := vm.pinVal(&openMethod)
				iterObj, err := vm.callValue(openMethod, iterable, nil)
				uOm()
				uItb()
				if err != nil {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), true, err
				}
				if !iterObj.IsObject() {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), true, vm.throwNewError("TypeError", "Iterator result is not an object")
				}
				uIo := vm.pinVal(&iterObj)
				nextFn, err := vm.getIteratorDirect(iterObj)
				uIo()
				if err != nil {
					_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
					_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
					return value.Undefined(), true, err
				}
				uIo2 := vm.pinVal(&iterObj)
				uNf := vm.pinVal(&nextFn)
				_ = vm.arraySet(stateArrVal.RefOffset(), 2, iterObj)
				_ = vm.arraySet(stateArrVal.RefOffset(), 3, nextFn)
				uNf()
				uIo2()
				inner = iterObj
			}
			innerNext := vm.arena.ArrayGet(stateArrVal.RefOffset(), 3)
			v, done, err := vm.iterStepWithNext(inner, innerNext)
			if err != nil {
				_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
				_ = vm.arraySet(stateArrVal.RefOffset(), 3, value.Undefined())
				_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(-1))
				_ = vm.objectSetName(itVal.RefOffset(), slotIterExtra, value.Undefined())
				return value.Undefined(), true, err
			}
			if done {
				_ = vm.arraySet(stateArrVal.RefOffset(), 2, value.Undefined())
				_ = vm.arraySet(stateArrVal.RefOffset(), 3, value.Undefined())
				continue
			}
			_ = vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(1))
			return v, false, nil
		}

	case iterKindRegExpMatchAll:
		if !target.IsObject() {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		uTarget := vm.pinVal(&target)
		defer uTarget()
		stateArrVal, _ := vm.objectGetName(itVal.RefOffset(), slotIterExtra)
		if !stateArrVal.IsObject() || vm.arena.CellKindOf(stateArrVal.RefOffset()) != arena.KindArray {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		uState := vm.pinVal(&stateArrVal)
		defer uState()
		sVal := vm.arena.ArrayGet(stateArrVal.RefOffset(), 0)
		global := vm.arena.ArrayGet(stateArrVal.RefOffset(), 1).AsBool()
		fullUnicode := vm.arena.ArrayGet(stateArrVal.RefOffset(), 2).AsBool()
		match, err := vm.regExpExecVal(target, sVal)
		if err != nil {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, err
		}
		if match.IsNull() {
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, nil
		}
		if !global {
			vm.markIterDone(itVal.RefOffset())
			return match, false, nil
		}
		uMatch := vm.pinVal(&match)
		matchStrVal, err := vm.getElem(match, value.Int32(0))
		if err != nil {
			uMatch()
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, err
		}
		matchStr, err := vm.toStringVal(matchStrVal)
		if err != nil {
			uMatch()
			vm.markIterDone(itVal.RefOffset())
			return value.Undefined(), true, err
		}
		if matchStr == "" {
			liVal, err := vm.getPropertyAtom(target, vm.atoms.lastIndex)
			if err != nil {
				uMatch()
				vm.markIterDone(itVal.RefOffset())
				return value.Undefined(), true, err
			}
			thisIndex, err := vm.toLengthVal(liVal)
			if err != nil {
				uMatch()
				vm.markIterDone(itVal.RefOffset())
				return value.Undefined(), true, err
			}
			s := vm.arena.ReadString(vm.arena.ArrayGet(stateArrVal.RefOffset(), 0).RefOffset())
			nextIndex := advanceStringIndexUTF16(s, thisIndex, fullUnicode)
			if err := vm.setPropertyAtom(target, vm.atoms.lastIndex, value.NumberOrInt32(float64(nextIndex))); err != nil {
				uMatch()
				vm.markIterDone(itVal.RefOffset())
				return value.Undefined(), true, err
			}
		}
		uMatch()
		return match, false, nil

	case iterKindURLParamsEntries, iterKindURLParamsKeys, iterKindURLParamsValues:
		pv, ok := vm.objectGetName(target.RefOffset(), slotURLParams)
		if !ok || !pv.IsInternal() {
			return value.Undefined(), true, nil
		}
		vaOff := pv.RefOffset()
		vaLen := int32(vm.arena.ValueArrayLen(vaOff))
		if idx+1 >= vaLen {
			return value.Undefined(), true, nil
		}
		kVal := vm.arena.ValueArrayGet(vaOff, uint32(idx))
		vVal := vm.arena.ValueArrayGet(vaOff, uint32(idx+1))
		idx += 2
		uK := vm.pinVal(&kVal)
		uV := vm.pinVal(&vVal)
		err := vm.objectSetName(itVal.RefOffset(), slotIterIndex, value.Int32(idx))
		uV()
		uK()
		if err != nil {
			return value.Undefined(), true, err
		}
		if kind == iterKindURLParamsKeys {
			return kVal, false, nil
		}
		if kind == iterKindURLParamsValues {
			return vVal, false, nil
		}
		uK2 := vm.pinVal(&kVal)
		uV2 := vm.pinVal(&vVal)
		pairOff, err := vm.allocArray(2)
		uV2()
		uK2()
		if err != nil {
			return value.Undefined(), true, err
		}
		uP := vm.pinOff(&pairOff)
		uK3 := vm.pinVal(&kVal)
		uV3 := vm.pinVal(&vVal)
		_ = vm.arraySet(pairOff, 0, kVal)
		_ = vm.arraySet(pairOff, 1, vVal)
		uV3()
		uK3()
		uP()
		return value.ObjectRef(pairOff), false, nil
	}

	return value.Undefined(), true, nil
}

func (vm *VM) forInInit(obj value.Value) (value.Value, error) {
	uObj := vm.pinVal(&obj)
	defer uObj()
	arrOff, err := vm.allocArray(4)
	if err != nil {
		return value.Undefined(), err
	}
	uArr := vm.pinOff(&arrOff)
	defer uArr()

	if obj.IsObject() {
		seen := make(map[string]struct{})
		cur := obj.RefOffset()
		uCur := vm.pinOff(&cur)
		defer uCur()
		for steps := 0; cur != arena.NullOffset && steps < 64; steps++ {
			switch vm.arena.CellKindOf(cur) {
			case arena.KindObject, arena.KindClosure:
				var keys []string
				if len(vm.modList) > 0 && vm.arena.CellKindOf(cur) == arena.KindObject {
					if m, isDeferred := vm.findModuleNamespaceEx(cur); m != nil {
						var kErr error
						keys, kErr = vm.moduleNsOwnStringKeysChecked(m, isDeferred)
						if kErr != nil {
							return value.Undefined(), kErr
						}
					} else {
						keys = vm.objectEnumStringKeys(cur)
					}
				} else {
					keys = vm.objectEnumStringKeys(cur)
				}
				if vm.arena.CellKindOf(cur) == arena.KindObject && (vm.arena.CellFlagsOf(cur)&objFlagTypedArray) != 0 {
					_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(cur)
					if !oob {
						for i := uint32(0); i < elemLen; i++ {
							ks := strconv.FormatUint(uint64(i), 10)
							if _, dup := seen[ks]; dup {
								continue
							}
							seen[ks] = struct{}{}
							sOff, err := vm.internString(ks)
							if err != nil {
								return value.Undefined(), err
							}
							if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
								return value.Undefined(), err
							}
						}
					}
				}
				names := make([]string, 0, len(keys))
				for _, ks := range keys {
					if _, dup := seen[ks]; dup {
						continue
					}
					seen[ks] = struct{}{}
					names = append(names, ks)
				}
				for _, ks := range vm.objectStringKeys(cur, false) {
					seen[ks] = struct{}{}
				}
				for _, ks := range names {
					sOff, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
			case arena.KindProxy:
				keys, err := vm.proxyOwnKeys(cur)
				if err != nil {
					return value.Undefined(), err
				}
				savedPins := len(vm.pinnedVals)
				for i := range keys {
					vm.pinnedVals = append(vm.pinnedVals, &keys[i])
				}
				for i := range keys {
					k := keys[i]
					if !k.IsString() {
						continue
					}
					ks := vm.arena.ReadString(k.RefOffset())
					if isInternalKey(ks) {
						continue
					}
					if _, dup := seen[ks]; dup {
						continue
					}
					desc, err := vm.proxyGetOwnPropertyDescriptor(cur, k)
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						return value.Undefined(), err
					}
					if !desc.IsObject() {
						continue
					}
					uDesc := vm.pinVal(&desc)
					enumVal, err := vm.getProp(desc, "enumerable")
					uDesc()
					if err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						return value.Undefined(), err
					}
					if !vm.isTruthy(enumVal) {
						continue
					}
					seen[ks] = struct{}{}
					if _, err := vm.arrayPush(arrOff, keys[i]); err != nil {
						vm.pinnedVals = vm.pinnedVals[:savedPins]
						return value.Undefined(), err
					}
				}
				protoVal, err := vm.proxyGetPrototypeOf(cur)
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				if err != nil {
					return value.Undefined(), err
				}
				if !protoVal.IsObject() {
					cur = arena.NullOffset
					continue
				}
				nextProto := protoVal.RefOffset()
				if nextProto == vm.arena.GetRoot(arena.RootObjectProto) ||
					nextProto == vm.arena.GetRoot(arena.RootArrayProto) ||
					nextProto == vm.arena.GetRoot(arena.RootFunctionProto) {
					cur = arena.NullOffset
					continue
				}
				cur = nextProto
				continue
			case arena.KindArray:
				n := vm.arena.ArrayDenseLen(cur)
				if arrLen := vm.arena.ArrayLen(cur); arrLen < n {
					n = arrLen
				}
				for i := uint32(0); i < n; i++ {
					if _, has := vm.arena.ArrayHasDenseElem(cur, i); !has {
						continue
					}
					ks := strconv.FormatUint(uint64(i), 10)
					if _, dup := seen[ks]; dup {
						continue
					}
					seen[ks] = struct{}{}
					sOff, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
				for _, ks := range vm.objectEnumStringKeys(cur) {
					if _, dup := seen[ks]; dup {
						continue
					}
					seen[ks] = struct{}{}
					sOff, err := vm.internString(ks)
					if err != nil {
						return value.Undefined(), err
					}
					if _, err := vm.arrayPush(arrOff, value.StringRef(sOff)); err != nil {
						return value.Undefined(), err
					}
				}
				for _, ks := range vm.objectStringKeys(cur, false) {
					seen[ks] = struct{}{}
				}
			}
			// Walk prototype chain (skipping built-in root prototypes unless they have user-defined enumerable properties).
			nextProto := vm.protoOf(cur)
			if nextProto == vm.arena.GetRoot(arena.RootObjectProto) ||
				nextProto == vm.arena.GetRoot(arena.RootArrayProto) ||
				nextProto == vm.arena.GetRoot(arena.RootFunctionProto) {
				if len(vm.objectEnumStringKeys(nextProto)) == 0 {
					break
				}
			}
			cur = nextProto
		}
	}
	return vm.newIteratorObject(iterKindKeysArray, value.ObjectRef(arrOff), 0, obj)
}

func (vm *VM) forInKeyExists(obj, keyVal value.Value) bool {
	if !obj.IsObject() || !keyVal.IsString() {
		return false
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uKey := vm.pinVal(&keyVal)
	defer uKey()
	cur := obj.RefOffset()
	uCur := vm.pinOff(&cur)
	defer uCur()
	for steps := 0; cur != arena.NullOffset && steps < 64; steps++ {
		keyAtom := keyVal.RefOffset()
		ck := vm.arena.CellKindOf(cur)
		switch ck {
		case arena.KindProxy:
			desc, err := vm.proxyGetOwnPropertyDescriptor(cur, keyVal)
			if err != nil {
				return false
			}
			if desc.IsObject() {
				return true
			}
			protoVal, err := vm.proxyGetPrototypeOf(cur)
			if err != nil || !protoVal.IsObject() {
				return false
			}
			cur = protoVal.RefOffset()
			continue
		case arena.KindArray:
			if idx, ok := vm.arena.StringParseArrayIndex(keyAtom); ok {
				if _, has := vm.arena.ArrayHasDenseElem(cur, idx); has {
					return true
				}
			}
			if vm.arena.ArrayPropTable(cur) != arena.NullOffset {
				if _, fl, ok := vm.arena.ObjectGetEntry(cur, keyAtom); ok {
					return (fl & arena.PropFlagEnumerable) != 0
				}
			}
		case arena.KindObject, arena.KindClosure:
			if len(vm.modList) > 0 && ck == arena.KindObject {
				if m, _ := vm.findModuleNamespaceEx(cur); m != nil {
					_, ok := m.exportBoxes[vm.arena.ReadString(keyAtom)]
					return ok
				}
			}
			if (vm.arena.CellFlagsOf(cur)&objFlagTypedArray) != 0 && vm.arena.CellKindOf(keyAtom) == arena.KindString {
				if idx, isUint32, isCanon := canonicalNumericIndexString(vm.arena.ReadString(keyAtom)); isCanon {
					if !isUint32 {
						return false
					}
					_, _, _, elemLen, oob := vm.typedArrayOutOfBounds(cur)
					return !oob && idx < elemLen
				}
			}
			if _, fl, ok := vm.arena.ObjectGetEntry(cur, keyAtom); ok {
				return (fl & arena.PropFlagEnumerable) != 0
			}
		}
		cur = vm.protoOf(cur)
	}
	return false
}

func (vm *VM) spreadIntoArray(arrStackIdx int, src value.Value) error {
	it, err := vm.createIterator(src)
	if err != nil {
		return err
	}
	uIt := vm.pinVal(&it)
	defer uIt()
	for {
		val, done, err := vm.iterNext(it)
		if err != nil {
			return err
		}
		if done {
			break
		}
		arrVal := vm.stack[arrStackIdx]
		if _, err := vm.arrayPush(arrVal.RefOffset(), val); err != nil {
			return err
		}
	}
	return nil
}

func (vm *VM) spreadIntoObject(dstStackIdx int, src value.Value) error {
	if src.IsNull() || src.IsUndefined() || !src.IsObject() {
		return nil
	}
	uSrc := vm.pinVal(&src)
	defer uSrc()
	srcOff := src.RefOffset()
	switch vm.arena.CellKindOf(srcOff) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(src.RefOffset())
		if err != nil {
			return err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			desc, err := vm.proxyGetOwnPropertyDescriptor(src.RefOffset(), keys[i])
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return err
			}
			if desc.IsUndefined() {
				continue
			}
			uDesc := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uDesc()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return err
			}
			if !vm.isTruthy(enumVal) {
				continue
			}
			val, err := vm.getElem(src, keys[i])
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return err
			}
			dstOff := vm.stack[dstStackIdx].RefOffset()
			if !vm.isInternalKeyAtom(keys[i].RefOffset()) {
				if err := vm.objectSet(dstOff, keys[i].RefOffset(), val); err != nil {
					vm.pinnedVals = vm.pinnedVals[:savedPins]
					return err
				}
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindObject, arena.KindClosure:
		keyNames := vm.objectEnumStringKeys(srcOff)
		for _, ks := range keyNames {
			keyAtom, err := vm.internString(ks)
			if err != nil {
				return err
			}
			uK := vm.pinOff(&keyAtom)
			val, err := vm.getPropertyAtom(src, keyAtom)
			if err != nil {
				uK()
				return err
			}
			dstOff := vm.stack[dstStackIdx].RefOffset()
			err = vm.objectSet(dstOff, keyAtom, val)
			uK()
			if err != nil {
				return err
			}
		}
		symKeys := vm.arena.ObjectSymbolKeysEnumerable(src.RefOffset())
		symVals := make([]value.Value, len(symKeys))
		for i, sk := range symKeys {
			symVals[i] = value.SymbolRef(sk)
		}
		savedPins := len(vm.pinnedVals)
		for i := range symVals {
			vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
		}
		for i := range symVals {
			val, err := vm.getPropertyAtom(src, symVals[i].RefOffset())
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return err
			}
			dstOff := vm.stack[dstStackIdx].RefOffset()
			if err := vm.objectSet(dstOff, symVals[i].RefOffset(), val); err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		n := vm.arena.ArrayLen(src.RefOffset())
		for i := uint32(0); i < n; i++ {
			keyAtom, err := vm.internString(strconv.FormatUint(uint64(i), 10))
			if err != nil {
				return err
			}
			// Fetch the element only after interning: internString can collect
			// and compact the arena, which remaps pinned references like src but
			// not independent local copies fetched beforehand.
			val := vm.arena.ArrayGet(src.RefOffset(), i)
			dstOff := vm.stack[dstStackIdx].RefOffset()
			if err := vm.objectSet(dstOff, keyAtom, val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (vm *VM) checkArrIterNoReturn() bool {
	gcEpoch := vm.gcEpoch
	if !vm.ensureMethodProtosWatched(gcEpoch) {
		return false
	}
	hot := vm.hot
	arrIterProto := hot.methodProtos[5]
	iterProto := hot.methodProtos[6]
	objProto := hot.methodProtos[0]
	if vm.arena.ObjectProto(arrIterProto) != iterProto ||
		vm.arena.ObjectProto(iterProto) != objProto ||
		vm.arena.ObjectProto(objProto) != arena.NullOffset {
		return false
	}
	var retAtom uint32
	var hasRetAtom bool
	if hot.returnEpoch == gcEpoch && (hot.returnAtom != arena.NullOffset || hot.returnAtomCount == vm.arena.AtomCount()) {
		retAtom = hot.returnAtom
		hasRetAtom = retAtom != arena.NullOffset
	} else {
		retAtom, hasRetAtom = vm.arena.FindInternedString("return")
		hot.returnAtom = retAtom
		hot.returnEpoch = gcEpoch
		hot.returnAtomCount = vm.arena.AtomCount()
	}
	if hasRetAtom {
		if vm.arena.ObjectHas(arrIterProto, retAtom) ||
			vm.arena.ObjectHas(iterProto, retAtom) ||
			vm.arena.ObjectHas(objProto, retAtom) {
			return false
		}
	}
	hot.arrIterNoReturnGC = gcEpoch
	hot.arrIterNoReturnEpoch = vm.arena.PrototypeEpoch()
	return true
}

func (vm *VM) iterClose(iterVal value.Value, abrupt bool) error {
	if !iterVal.IsObject() {
		return nil
	}
	target := iterVal
	if off := iterVal.RefOffset(); vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagIter) != 0 {
		hot := vm.hot
		if hot != nil && vm.arena.ObjectCount(off) == 3 {
			if kv, _, _, _, ok := vm.arena.IterStateGet(off, vm.atoms.slotIterKind, vm.atoms.slotIterTarget, vm.atoms.slotIterIndex); ok && kv.AsInt32() != iterKindCustom {
				if hot.methodProtoGC == vm.gcEpoch && vm.arena.ObjectProto(off) == hot.methodProtos[5] {
					if hot.arrIterNoReturnGC == vm.gcEpoch && hot.arrIterNoReturnEpoch == vm.arena.PrototypeEpoch() {
						return nil
					}
					if vm.checkArrIterNoReturn() {
						return nil
					}
				} else if vm.ensureMethodProtosWatched(vm.gcEpoch) && vm.arena.ObjectProto(off) == hot.methodProtos[5] {
					if vm.checkArrIterNoReturn() {
						return nil
					}
				}
			}
		}
		if kv, ok := vm.arena.ObjectGet(off, vm.atoms.slotIterKind); ok && kv.AsInt32() == iterKindCustom {
			if inner, ok := vm.arena.ObjectGet(off, vm.atoms.slotIterTarget); ok && inner.IsObject() {
				target = inner
			}
		}
	}

	var retAtom uint32
	var hasRetAtom bool
	if vm.hot != nil && vm.hot.returnEpoch == vm.gcEpoch && (vm.hot.returnAtom != arena.NullOffset || vm.hot.returnAtomCount == vm.arena.AtomCount()) {
		retAtom = vm.hot.returnAtom
		hasRetAtom = retAtom != arena.NullOffset
	} else {
		retAtom, hasRetAtom = vm.arena.FindInternedString("return")
		if vm.hot != nil {
			vm.hot.returnAtom = retAtom
			vm.hot.returnEpoch = vm.gcEpoch
			vm.hot.returnAtomCount = vm.arena.AtomCount()
		}
	}
	if !hasRetAtom && vm.arena.CellKindOf(target.RefOffset()) != arena.KindProxy {
		return nil
	}

	pv := len(vm.pinVals)
	vm.pinVals = append(vm.pinVals, target)
	var retFn value.Value
	var err error
	if hasRetAtom {
		retFn, err = vm.getPropertyAtom(target, retAtom)
	} else {
		retFn, err = vm.getProp(target, "return")
	}
	target = vm.pinVals[pv]
	vm.pinVals = vm.pinVals[:pv]
	if err != nil {
		if abrupt && !isFatalVMError(err) {
			return nil
		}
		return err
	}
	if retFn.IsUndefined() || retFn.IsNull() {
		return nil
	}
	if !vm.isCallable(retFn) {
		if abrupt {
			return nil
		}
		return vm.throwNewError("TypeError", "Iterator return is not a function")
	}
	res, err := vm.callValue(retFn, target, nil)
	if err != nil {
		if abrupt && !isFatalVMError(err) {
			return nil
		}
		return err
	}
	if !abrupt && !res.IsObject() {
		return vm.throwNewError("TypeError", "Iterator result is not an object")
	}
	return nil
}

func (vm *VM) setAnonymousFuncName(val value.Value, nameStr string) error {
	if !val.IsObject() || nameStr == "" {
		return nil
	}
	off := val.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindClosure {
		return nil
	}
	if _, _, hasOwn := vm.arena.ObjectGetEntry(off, vm.atoms.name); hasOwn {
		return nil
	}
	if vm.closureOwnNameAtom(off) != vm.atoms.empty {
		return nil
	}
	uOff := vm.pinOff(&off)
	defer uOff()
	var err error
	off, err = vm.ensureClosureMeta(off)
	if err != nil {
		return err
	}
	nameAtom, err := vm.internString(nameStr)
	if err != nil {
		return err
	}
	uName := vm.pinOff(&nameAtom)
	defer uName()
	return vm.objectDefineProp(off, vm.atoms.name, value.StringRef(nameAtom), arena.PropFlagConfigurable)
}

func (vm *VM) objectRestCopy(src, exclArr value.Value) (value.Value, error) {
	if src.IsNull() || src.IsUndefined() {
		return value.Undefined(), vm.throwNewError("TypeError", "Cannot destructure undefined or null")
	}
	uSrc := vm.pinVal(&src)
	defer uSrc()
	uExcl := vm.pinVal(&exclArr)
	defer uExcl()

	dstOff, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	uDst := vm.pinOff(&dstOff)
	defer uDst()

	exclStrs := make(map[string]struct{})
	var exclSyms []value.Value
	savedExclPins := len(vm.pinnedVals)
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedExclPins] }()
	if exclArr.IsObject() && vm.arena.CellKindOf(exclArr.RefOffset()) == arena.KindArray {
		n := vm.arena.ArrayLen(exclArr.RefOffset())
		// Preallocate so the pinned element addresses below stay valid across
		// appends, and pin each symbol immediately: toStringVal on a later key
		// can execute JS and collect, which remaps pinned values in place but
		// leaves unpinned copies stale.
		exclSyms = make([]value.Value, 0, n)
		for i := uint32(0); i < n; i++ {
			k := vm.arena.ArrayGet(exclArr.RefOffset(), i)
			if k.IsSymbol() {
				exclSyms = append(exclSyms, k)
				vm.pinnedVals = append(vm.pinnedVals, &exclSyms[len(exclSyms)-1])
			} else {
				ks, err := vm.toStringVal(k)
				if err != nil {
					return value.Undefined(), err
				}
				exclStrs[ks] = struct{}{}
			}
		}
	}
	isExcludedSym := func(symOff uint32) bool {
		for i := range exclSyms {
			if exclSyms[i].RefOffset() == symOff {
				return true
			}
		}
		return false
	}

	if src.IsString() {
		s := vm.arena.ReadString(src.RefOffset())
		n := utf16Len(s)
		for i := 0; i < n; i++ {
			ks := strconv.Itoa(i)
			if _, skip := exclStrs[ks]; skip {
				continue
			}
			ch, ok := utf16CharAt(s, i)
			if !ok {
				continue
			}
			keyAtom, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			uK := vm.pinOff(&keyAtom)
			chOff, err := vm.allocString(ch)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			err = vm.objectSet(dstOff, keyAtom, value.StringRef(chOff))
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
		return value.ObjectRef(dstOff), nil
	}
	if !src.IsObject() {
		return value.ObjectRef(dstOff), nil
	}

	switch vm.arena.CellKindOf(src.RefOffset()) {
	case arena.KindProxy:
		keys, err := vm.proxyOwnKeys(src.RefOffset())
		if err != nil {
			return value.Undefined(), err
		}
		savedPins := len(vm.pinnedVals)
		for i := range keys {
			vm.pinnedVals = append(vm.pinnedVals, &keys[i])
		}
		for i := range keys {
			if keys[i].IsSymbol() {
				if isExcludedSym(keys[i].RefOffset()) {
					continue
				}
			} else if keys[i].IsString() {
				if _, skip := exclStrs[vm.arena.ReadString(keys[i].RefOffset())]; skip {
					continue
				}
			}
			desc, err := vm.proxyGetOwnPropertyDescriptor(src.RefOffset(), keys[i])
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if desc.IsUndefined() {
				continue
			}
			uDesc := vm.pinVal(&desc)
			enumVal, err := vm.getProp(desc, "enumerable")
			uDesc()
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if !vm.isTruthy(enumVal) {
				continue
			}
			val, err := vm.getElem(src, keys[i])
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if err := vm.objectSet(dstOff, keys[i].RefOffset(), val); err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindObject, arena.KindClosure:
		keys := vm.objectEnumStringKeys(src.RefOffset())
		keyNames := make([]string, 0, len(keys))
		for _, ks := range keys {
			if _, skip := exclStrs[ks]; !skip {
				keyNames = append(keyNames, ks)
			}
		}
		for _, ks := range keyNames {
			keyAtom, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			uK := vm.pinOff(&keyAtom)
			val, err := vm.getPropertyAtom(src, keyAtom)
			if err != nil {
				uK()
				return value.Undefined(), err
			}
			err = vm.objectSet(dstOff, keyAtom, val)
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
		symKeys := vm.arena.ObjectSymbolKeysEnumerable(src.RefOffset())
		symVals := make([]value.Value, 0, len(symKeys))
		for _, sk := range symKeys {
			if !isExcludedSym(sk) {
				symVals = append(symVals, value.SymbolRef(sk))
			}
		}
		savedPins := len(vm.pinnedVals)
		for i := range symVals {
			vm.pinnedVals = append(vm.pinnedVals, &symVals[i])
		}
		for i := range symVals {
			val, err := vm.getPropertyAtom(src, symVals[i].RefOffset())
			if err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
			if err := vm.objectSet(dstOff, symVals[i].RefOffset(), val); err != nil {
				vm.pinnedVals = vm.pinnedVals[:savedPins]
				return value.Undefined(), err
			}
		}
		vm.pinnedVals = vm.pinnedVals[:savedPins]
	case arena.KindArray:
		n := vm.arena.ArrayLen(src.RefOffset())
		for i := uint32(0); i < n; i++ {
			ks := strconv.FormatUint(uint64(i), 10)
			if _, skip := exclStrs[ks]; skip {
				continue
			}
			keyAtom, err := vm.internString(ks)
			if err != nil {
				return value.Undefined(), err
			}
			uK := vm.pinOff(&keyAtom)
			// Fetch the element only after interning: internString can collect
			// and compact the arena, remapping pinned references like src but
			// not independent local copies fetched beforehand.
			val := vm.arena.ArrayGet(src.RefOffset(), i)
			err = vm.objectSet(dstOff, keyAtom, val)
			uK()
			if err != nil {
				return value.Undefined(), err
			}
		}
	}
	return value.ObjectRef(dstOff), nil
}

// ---- UTF-16 String Helpers ----

// decodeWTF8Unit decodes one WTF-8 code unit/point at s[pos:], recognizing
// 3-byte surrogate sequences (0xED 0xA0..0xBF 0x80..0xBF) as 0xD800..0xDFFF.
func decodeWTF8Unit(s string, pos int) (rune, int) {
	b0 := s[pos]
	if b0 < 0x80 {
		return rune(b0), 1
	}
	if b0 == 0xED && pos+2 < len(s) {
		b1 := s[pos+1]
		b2 := s[pos+2]
		if b1 >= 0xA0 && b1 <= 0xBF && b2 >= 0x80 && b2 <= 0xBF {
			cp := rune(0xD000 | (uint32(b1&0x3F) << 6) | uint32(b2&0x3F))
			return cp, 3
		}
	}
	return utf8.DecodeRuneInString(s[pos:])
}

func concatWTF8(a, b string) string {
	if len(a) >= 3 && len(b) >= 3 && a[len(a)-3] == 0xED && b[0] == 0xED {
		a1, a2 := a[len(a)-2], a[len(a)-1]
		b1, b2 := b[1], b[2]
		if a1 >= 0xA0 && a1 <= 0xAF && a2 >= 0x80 && a2 <= 0xBF &&
			b1 >= 0xB0 && b1 <= 0xBF && b2 >= 0x80 && b2 <= 0xBF {
			hi := uint32(0xD000 | (uint32(a1&0x3F) << 6) | uint32(a2&0x3F))
			lo := uint32(0xD000 | (uint32(b1&0x3F) << 6) | uint32(b2&0x3F))
			cp := rune(0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00))
			var buf [4]byte
			n := utf8.EncodeRune(buf[:], cp)
			return a[:len(a)-3] + string(buf[:n]) + b[3:]
		}
	}
	return a + b
}

func nextUTF16CodeUnit(s string, pos int, pending uint16) (unit uint16, newPos int, newPending uint16, ok bool) {
	if pending != 0 {
		return pending, pos, 0, true
	}
	if pos >= len(s) {
		return 0, pos, 0, false
	}
	r, sz := decodeWTF8Unit(s, pos)
	if r > 0xFFFF {
		r -= 0x10000
		return uint16(0xD800 + (r >> 10)), pos + sz, uint16(0xDC00 + (r & 0x3FF)), true
	}
	return uint16(r), pos + sz, 0, true
}

// compareStringUTF16 compares two strings lexicographically by UTF-16 code units
// (ECMAScript IsLessThan §7.2.13) with zero heap allocations.
func compareStringUTF16(a, b string) int {
	if a == b {
		return 0
	}
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	i := 0
	for i < minLen && a[i] < 0x80 && b[i] < 0x80 {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
		i++
	}
	if i == len(a) && i == len(b) {
		return 0
	}
	if i == len(a) {
		return -1
	}
	if i == len(b) {
		return 1
	}
	ia, ib := i, i
	var pendA, pendB uint16
	for {
		ua, nextA, nextPendA, okA := nextUTF16CodeUnit(a, ia, pendA)
		ub, nextB, nextPendB, okB := nextUTF16CodeUnit(b, ib, pendB)
		if !okA && !okB {
			return 0
		}
		if !okA {
			return -1
		}
		if !okB {
			return 1
		}
		if ua < ub {
			return -1
		}
		if ua > ub {
			return 1
		}
		ia, pendA = nextA, nextPendA
		ib, pendB = nextB, nextPendB
	}
}

func utf16Len(s string) int {
	// Fast path for pure ASCII strings.
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return len(s)
	}
	n := 0
	for pos := 0; pos < len(s); {
		r, sz := decodeWTF8Unit(s, pos)
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
		pos += sz
	}
	return n
}

func utf16CharAt(s string, idx int) (string, bool) {
	if idx < 0 {
		return "", false
	}
	// Fast path for ASCII.
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		if idx >= len(s) {
			return "", false
		}
		return s[idx : idx+1], true
	}
	pos := 0
	for byteOff := 0; byteOff < len(s); {
		r, sz := decodeWTF8Unit(s, byteOff)
		if pos == idx {
			if r > 0xFFFF {
				hi := uint32(0xD800 + ((r - 0x10000) >> 10))
				var buf [3]byte
				buf[0] = 0xE0 | byte(hi>>12)
				buf[1] = 0x80 | byte((hi>>6)&0x3F)
				buf[2] = 0x80 | byte(hi&0x3F)
				return string(buf[:]), true
			}
			return s[byteOff : byteOff+sz], true
		}
		if r > 0xFFFF {
			if pos+1 == idx {
				lo := uint32(0xDC00 + ((r - 0x10000) & 0x3FF))
				var buf [3]byte
				buf[0] = 0xE0 | byte(lo>>12)
				buf[1] = 0x80 | byte((lo>>6)&0x3F)
				buf[2] = 0x80 | byte(lo&0x3F)
				return string(buf[:]), true
			}
			pos += 2
		} else {
			pos++
		}
		byteOff += sz
	}
	return "", false
}

// utf16ToByteOffset converts a 0-based UTF-16 code-unit index into the
// corresponding UTF-8 byte offset in s. Returns (0, false) if u16Idx > utf16Len(s).
func utf16ToByteOffset(s string, u16Idx int) (int, bool) {
	if u16Idx <= 0 {
		return 0, true
	}
	curU16 := 0
	for byteOff := 0; byteOff < len(s); {
		if curU16 >= u16Idx {
			return byteOff, true
		}
		r, sz := decodeWTF8Unit(s, byteOff)
		if r > 0xFFFF {
			curU16 += 2
		} else {
			curU16++
		}
		byteOff += sz
	}
	if curU16 >= u16Idx {
		return len(s), true
	}
	return 0, false
}

// byteOffsetToUTF16 converts a UTF-8 byte offset in s into its UTF-16 code-unit index.
func byteOffsetToUTF16(s string, byteOff int) int {
	if byteOff <= 0 {
		return 0
	}
	if byteOff > len(s) {
		byteOff = len(s)
	}
	return utf16Len(s[:byteOff])
}

// advanceStringIndexUTF16 implements ES262 AdvanceStringIndex(S, index, unicode) in UTF-16 code units.
func advanceStringIndexUTF16(s string, index int64, unicode bool) int64 {
	if !unicode {
		return index + 1
	}
	length := int64(utf16Len(s))
	if index+1 >= length {
		return index + 1
	}
	byteOff, ok := utf16ToByteOffset(s, int(index))
	if !ok || byteOff >= len(s) {
		return index + 1
	}
	r, _ := decodeWTF8Unit(s, byteOff)
	if r > 0xFFFF {
		return index + 2
	}
	return index + 1
}
