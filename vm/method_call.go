package vm

import (
	"bytes"

	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

type collectionMethodIDs struct {
	mapGet, mapSet, mapHas, mapDelete       int32
	setAdd, setHas, setDelete               int32
	arrayPush, arraySpecies                 int32
	strTrim, strSplit, strReplace, strMatch int32
	reTest                                  int32
	ready                                   bool
}

//go:noinline
func (vm *VM) execCallMethod(constsOff uint32, nameIdx uint16, argc int) error {
	base := len(vm.stack) - argc - 1
	recv := vm.stack[base]
	nameOff := vm.arena.ValueArrayGet(constsOff, uint32(nameIdx)).RefOffset()
	var callee value.Value
	var resolved bool
	// Only non-allocating lookups here: arguments are still rooted on the stack.
	if recv.IsObject() {
		off := recv.RefOffset()
		switch vm.arena.CellKindOf(off) {
		case arena.KindArray:
			if vm.arena.ArrayPropTable(off) == arena.NullOffset && nameOff != vm.atoms.length {
				if ic := vm.builtinMethodEntry(vm.arena.ArrayProto(off), nameOff); ic != nil {
					if argc == 1 && ic.nid == vm.collectionIDs.arrayPush && vm.collectionIDs.ready &&
						ic.proto == vm.hot.methodProtos[1] && !vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
						fl := vm.arena.CellFlagsOf(off)
						n := vm.arena.ArrayLen(off)
						if (fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
							!vm.arrayProtoChainHasIndexProp(off) && int64(n)+1 < sparseDenseIndexLimit {
							if hot := vm.hot; hot != nil {
								hot.arrPushAtom = nameOff
								hot.arrPushProto = ic.proto
								hot.arrPushEpoch = vm.gcEpoch
								hot.arrPushProtoEpoch = ic.mutationEpoch
							}
							arg0 := vm.stack[base+1]
							if err := vm.chargeFuel(1); err != nil {
								return err
							}
							if vm.arena.TryAppendDense(off, n, arg0) {
								vm.stack[base] = value.Int32(int32(n + 1))
								vm.stack = vm.stack[:base+1]
								return nil
							}
							// Refund the 1 fuel unit because vm.arrayPush charges 1 fuel unit.
							vm.fuelUsed--
							newLen, err := vm.arrayPush(off, arg0)
							vm.stack = vm.stack[:base]
							if err == nil {
								vm.stack = append(vm.stack, value.Int32(int32(newLen)))
							}
							return err
						}
					}
					callee, resolved = ic.callee, true
				}
			}
		case arena.KindObject:
			flags := vm.arena.CellFlagsOf(off)
			if flags&(objFlagMap|objFlagSet) != 0 {
				slotKey := vm.atoms.slotMapEntries
				if flags&objFlagSet != 0 {
					slotKey = vm.atoms.slotSetEntries
				}
				if slotVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, slotKey); onlySlot {
					if ic := vm.builtinMethodEntry(vm.arena.ObjectProto(off), nameOff); ic != nil {
						if ic.nid >= 0 && vm.collectionIDs.ready && !vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
							if handled, err := vm.execMapSetMethodFast(ic, flags, off, slotVal, true, base, argc); handled {
								return err
							}
						}
						callee, resolved = ic.callee, true
					}
					break
				}
			} else if flags&objFlagRegExp != 0 && nameOff != vm.atoms.lastIndex && vm.hasRegExpStandard3Props(off) {
				if ic := vm.builtinMethodEntry(vm.arena.ObjectProto(off), nameOff); ic != nil {
					if argc == 1 && ic.proto == vm.hot.methodProtos[7] && vm.collectionIDs.ready &&
						!vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
						arg0 := vm.stack[base+1]
						if arg0.IsString() {
							if ic.nid == vm.collectionIDs.reTest {
								if res, ok, err := vm.execRegExpTestUnmodified(off, arg0, ""); ok || err != nil {
									vm.stack = vm.stack[:base]
									if err == nil {
										vm.stack = append(vm.stack, res)
									}
									return err
								}
							} else if ic.nid == vm.reExecNativeID {
								res, err := vm.regExpBuiltinExecVal(recv, arg0, "")
								vm.stack = vm.stack[:base]
								if err == nil {
									vm.stack = append(vm.stack, res)
								}
								return err
							}
						}
					}
					callee, resolved = ic.callee, true
				}
				break
			} else if flags&objFlagPromise != 0 {
				if pidVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotPromiseID); onlySlot && pidVal.IsInt32() {
					if ic := vm.builtinMethodEntry(vm.arena.ObjectProto(off), nameOff); ic != nil {
						if ic.nid == vm.promiseThenNativeID && ic.proto == vm.hot.methodProtos[8] &&
							vm.collectionIDs.ready && !vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
							if _, _, protoPristine, _ := vm.ensurePromiseProtoPristine(); protoPristine {
								pid := pidVal.AsInt32()
								if pr := vm.promiseAt(pid); pr != nil && pr.objOff == off {
									onFul := value.Undefined()
									onRej := value.Undefined()
									if argc > 0 {
										onFul = vm.stack[base+1]
										if argc > 1 {
											onRej = vm.stack[base+2]
										}
									}
									// Arguments remain rooted on vm.stack during newPromise().
									childPID, childVal, err := vm.newPromise()
									if err != nil {
										vm.stack = vm.stack[:base]
										return err
									}
									if argc > 0 {
										onFul = vm.stack[base+1]
										if argc > 1 {
											onRej = vm.stack[base+2]
										}
									}
									vm.attachReaction(pid, promiseReaction{
										kind:        reactThen,
										childPID:    childPID,
										onFulfilled: onFul,
										onRejected:  onRej,
									})
									vm.stack[base] = childVal
									vm.stack = vm.stack[:base+1]
									return nil
								}
							}
						}
						callee, resolved = ic.callee, true
					}
					break
				}
			} else if flags&objFlagNativeFn != 0 && vm.hot != nil &&
				(vm.hot.methodProtoGC == vm.gcEpoch || vm.ensureMethodProtosWatched(vm.gcEpoch)) &&
				off == vm.hot.methodProtos[9] {
				if ic := vm.builtinMethodEntry(off, nameOff); ic != nil {
					if ic.nid == vm.promiseResolveNativeID && argc <= 1 && vm.collectionIDs.ready &&
						!vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
						arg0 := value.Undefined()
						if argc == 1 {
							arg0 = vm.stack[base+1]
						}
						if !arg0.IsObject() {
							_, pVal, err := vm.newFulfilledPromise(arg0)
							if err != nil {
								vm.stack = vm.stack[:base]
								return err
							}
							vm.stack[base] = pVal
							vm.stack = vm.stack[:base+1]
							return nil
						}
						if _, _, pristine := vm.getPristinePromiseID(arg0); pristine {
							vm.stack[base] = arg0
							vm.stack = vm.stack[:base+1]
							return nil
						}
					}
					callee, resolved = ic.callee, true
					break
				}
			}
			if c, fl, ok := vm.arena.ObjectGetEntry(off, nameOff); ok {
				if fl&arena.PropFlagAccessor == 0 {
					callee, resolved = c, true
				}
			} else if flags&(objFlagMap|objFlagSet) != 0 {
				if ic := vm.builtinMethodEntry(vm.arena.ObjectProto(off), nameOff); ic != nil {
					if ic.nid >= 0 && vm.collectionIDs.ready && !vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
						if handled, err := vm.execMapSetMethodFast(ic, flags, off, value.Undefined(), false, base, argc); handled {
							return err
						}
					}
					callee, resolved = ic.callee, true
				}
			}
		}
	} else if recv.IsString() && nameOff != vm.atoms.length {
		if ic := vm.builtinMethodEntry(vm.arena.GetRoot(arena.RootStringProto), nameOff); ic != nil {
			if vm.collectionIDs.ready && ic.proto == vm.hot.methodProtos[2] &&
				!vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
				switch ic.nid {
				case vm.collectionIDs.strTrim:
					if argc == 0 {
						if res, ok, err := vm.stringTrimASCIIFast(recv); ok || err != nil {
							vm.stack = vm.stack[:base]
							if err == nil {
								vm.stack = append(vm.stack, res)
							}
							return err
						}
					}
				case vm.collectionIDs.strSplit:
					if argc == 1 && vm.stack[base+1].IsString() {
						if res, ok, err := vm.stringSplitASCIIFast(recv, vm.stack[base+1], -1); ok || err != nil {
							vm.stack = vm.stack[:base]
							if err == nil {
								vm.stack = append(vm.stack, res)
							}
							return err
						}
					}
				case vm.collectionIDs.strReplace:
					if argc == 2 && vm.stack[base+1].IsObject() && vm.stack[base+2].IsString() {
						searchVal := vm.stack[base+1]
						replVal := vm.stack[base+2]
						if bytes.IndexByte(vm.arena.StringBytes(replVal.RefOffset()), '$') < 0 {
							if liVal, ok := vm.isUnmodifiedRegExpForStringReplace(searchVal.RefOffset()); ok {
								res, err := vm.regExpSymbolReplaceUnmodified(searchVal, recv, replVal, "", liVal)
								vm.stack = vm.stack[:base]
								if err == nil {
									vm.stack = append(vm.stack, res)
								}
								return err
							}
						}
					}
				case vm.collectionIDs.strMatch:
					if argc == 1 && vm.stack[base+1].IsObject() {
						rxVal := vm.stack[base+1]
						if liVal, ok := vm.isUnmodifiedRegExpForStringMatch(rxVal.RefOffset()); ok {
							res, err := vm.regExpSymbolMatchUnmodified(rxVal, recv, liVal)
							vm.stack = vm.stack[:base]
							if err == nil {
								vm.stack = append(vm.stack, res)
							}
							return err
						}
					}
				}
			}
			callee, resolved = ic.callee, true
		}
	}
	var args []value.Value
	natBase := -1
	if argc > 0 {
		if vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
			natBase = vm.nativeArgTop
			vm.nativeArgTop += argc
			args = vm.nativeArgBuf[natBase:vm.nativeArgTop]
		} else {
			args = make([]value.Value, argc)
		}
		copy(args, vm.stack[base+1:])
	}
	vm.stack = vm.stack[:base]
	var err error
	if !resolved {
		callee, recv, err = vm.resolveCallMethod(recv, nameOff, args, natBase < 0)
	}
	if err == nil {
		switch {
		case callee.IsObject() && vm.arena.CellKindOf(callee.RefOffset()) == arena.KindClosure:
			err = vm.invokeJSClosure(callee.RefOffset(), recv, args)
		case callee.IsObject() && vm.arena.CellKindOf(callee.RefOffset()) == arena.KindObject &&
			vm.arena.CellFlagsOf(callee.RefOffset())&objFlagNativeFn != 0 && (natBase >= 0 || argc == 0):
			err = vm.invokeNativePinned(callee.RefOffset(), callee, recv, args)
		default:
			err = vm.invokeCallable(callee, recv, args, false)
		}
	}
	if natBase >= 0 {
		vm.nativeArgTop = natBase
	}
	return err
}

func (vm *VM) execMapSetMethodFast(ic *methodICEntry, flags uint16, off uint32, slotVal value.Value, hasSlot bool, base, argc int) (bool, error) {
	recv := vm.stack[base]
	arg0, arg1 := value.Undefined(), value.Undefined()
	if argc > 0 {
		arg0 = vm.stack[base+1]
		if argc > 1 {
			arg1 = vm.stack[base+2]
		}
	}
	var res value.Value
	var ok bool
	var err error
	ids := &vm.collectionIDs
	if flags&objFlagMap != 0 && ic.proto == vm.hot.methodProtos[3] {
		switch ic.nid {
		case ids.mapGet:
			if hasSlot {
				if !vm.isValueArrayRef(slotVal) {
					res = value.Undefined()
				} else {
					res, _, err = vm.mapGetEntryVA(off, slotVal.RefOffset(), arg0)
				}
			} else {
				res, _, err = vm.mapGetEntry(off, arg0)
			}
		case ids.mapSet:
			if hasSlot {
				va := arena.NullOffset
				if vm.isValueArrayRef(slotVal) {
					va = slotVal.RefOffset()
				}
				res, err = vm.mapSetEntryValVA(recv, va, arg0, arg1)
			} else {
				res, err = vm.mapSetEntryVal(recv, arg0, arg1)
			}
		case ids.mapHas:
			if hasSlot {
				if !vm.isValueArrayRef(slotVal) {
					res = value.Bool(false)
				} else {
					_, ok, err = vm.mapGetEntryVA(off, slotVal.RefOffset(), arg0)
					res = value.Bool(ok)
				}
			} else {
				_, ok, err = vm.mapGetEntry(off, arg0)
				res = value.Bool(ok)
			}
		case ids.mapDelete:
			if hasSlot && !vm.isValueArrayRef(slotVal) {
				res = value.Bool(false)
			} else {
				ok, err = vm.mapDeleteEntry(off, arg0)
				res = value.Bool(ok)
			}
		default:
			return false, nil
		}
	} else if flags&objFlagSet != 0 && ic.proto == vm.hot.methodProtos[4] {
		switch ic.nid {
		case ids.setAdd:
			if hasSlot {
				va := arena.NullOffset
				if vm.isValueArrayRef(slotVal) {
					va = slotVal.RefOffset()
				}
				res, err = vm.setAddEntryValVA(recv, va, arg0)
			} else {
				res, err = vm.setAddEntryVal(recv, arg0)
			}
		case ids.setHas:
			if hasSlot {
				if !vm.isValueArrayRef(slotVal) {
					res = value.Bool(false)
				} else {
					ok, err = vm.setHasValueVA(off, slotVal.RefOffset(), arg0)
					res = value.Bool(ok)
				}
			} else {
				ok, err = vm.setHasValue(off, arg0)
				res = value.Bool(ok)
			}
		case ids.setDelete:
			if hasSlot && !vm.isValueArrayRef(slotVal) {
				res = value.Bool(false)
			} else {
				ok, err = vm.setRemoveValue(off, arg0)
				res = value.Bool(ok)
			}
		default:
			return false, nil
		}
	} else {
		return false, nil
	}
	// Mutating helpers return the reloaded receiver. The stack may have moved
	// during GC; never retain a slice of it across the call.
	vm.stack = vm.stack[:base]
	if err == nil {
		vm.stack = append(vm.stack, res)
	}
	return true, err
}

//go:noinline
func (vm *VM) getGlobalFast(globalOff, nameOff uint32) (value.Value, uint32, bool) {
	ge := &vm.hot.globalIC[(nameOff>>4)&7]
	if ge.gcEpoch == vm.gcEpoch && ge.nameOff == nameOff {
		if v, ok := vm.arena.ObjectGetOwnSlot(globalOff, uint32(ge.slot), nameOff); ok {
			return v, 0, true
		}
	}
	v, fl, slot, ok := vm.arena.ObjectGetEntryWithSlot(globalOff, nameOff)
	if ok && (fl&arena.PropFlagAccessor) == 0 && slot <= 0xFFFF {
		ge.nameOff = nameOff
		ge.slot = uint16(slot)
		ge.gcEpoch = vm.gcEpoch
	}
	return v, fl, ok
}

//go:noinline
func (vm *VM) execCallWithThis(base, argc int) error {
	callee := vm.stack[base]
	thisVal := vm.stack[base+1]
	if argc <= 2 && callee.IsObject() && thisVal.IsObject() && vm.collectionIDs.ready &&
		!vm.restoredFromSnapshot && (vm.prof == nil || vm.prof.mode == ProfileOff) {
		cOff := callee.RefOffset()
		ne := &vm.hot.nativeCache[(cOff>>4)&63]
		if ne.off == cOff && ne.epoch == vm.gcEpoch {
			if ne.nid == vm.promiseResolveNativeID && argc <= 1 {
				if thisVal.RefOffset() == vm.cachedPromiseCtor() {
					arg0 := value.Undefined()
					if argc == 1 {
						arg0 = vm.stack[base+2]
					}
					if !arg0.IsObject() {
						_, pVal, err := vm.newFulfilledPromise(arg0)
						if err != nil {
							vm.stack = vm.stack[:base]
							return err
						}
						vm.stack[base] = pVal
						vm.stack = vm.stack[:base+1]
						return nil
					}
					if _, _, pristine := vm.getPristinePromiseID(arg0); pristine {
						vm.stack[base] = arg0
						vm.stack = vm.stack[:base+1]
						return nil
					}
				}
			} else if res, handled, err := vm.execMapSetNativeWithThis(ne.nid, thisVal, base, argc); handled {
				vm.stack = vm.stack[:base]
				if err == nil {
					vm.stack = append(vm.stack, res)
				}
				return err
			}
		}
	}
	var args []value.Value
	natBase := -1
	if argc > 0 {
		if vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
			natBase = vm.nativeArgTop
			copy(vm.nativeArgBuf[natBase:natBase+argc], vm.stack[base+2:])
			vm.nativeArgTop = natBase + argc
			args = vm.nativeArgBuf[natBase : natBase+argc]
		} else {
			args = make([]value.Value, argc)
			copy(args, vm.stack[base+2:])
		}
	}
	vm.stack = vm.stack[:base]
	var err error
	if callee.IsObject() {
		cOff := callee.RefOffset()
		ck := vm.arena.CellKindOf(cOff)
		if ck == arena.KindClosure {
			err = vm.invokeJSClosure(cOff, thisVal, args)
		} else if ck == arena.KindObject && (vm.arena.CellFlagsOf(cOff)&objFlagNativeFn) != 0 && (natBase >= 0 || argc == 0) {
			err = vm.invokeNativePinned(cOff, callee, thisVal, args)
		} else {
			err = vm.invokeCallable(callee, thisVal, args, false)
		}
	} else {
		err = vm.invokeCallable(callee, thisVal, args, false)
	}
	if natBase >= 0 {
		vm.nativeArgTop = natBase
	}
	return err
}

func (vm *VM) execMapSetNativeWithThis(nid int32, thisVal value.Value, base, argc int) (value.Value, bool, error) {
	ids := &vm.collectionIDs
	off := thisVal.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject {
		return value.Undefined(), false, nil
	}
	flags := vm.arena.CellFlagsOf(off)
	arg0, arg1 := value.Undefined(), value.Undefined()
	if argc > 0 {
		arg0 = vm.stack[base+2]
		if argc > 1 {
			arg1 = vm.stack[base+3]
		}
	}
	switch nid {
	case ids.mapSet:
		if flags&objFlagMap == 0 {
			return value.Undefined(), false, nil
		}
		res, err := vm.mapSetEntryVal(thisVal, arg0, arg1)
		return res, true, err
	case ids.mapGet:
		if flags&objFlagMap == 0 {
			return value.Undefined(), false, nil
		}
		res, _, err := vm.mapGetEntry(off, arg0)
		return res, true, err
	case ids.mapHas:
		if flags&objFlagMap == 0 {
			return value.Undefined(), false, nil
		}
		_, ok, err := vm.mapGetEntry(off, arg0)
		return value.Bool(ok), true, err
	case ids.mapDelete:
		if flags&objFlagMap == 0 {
			return value.Undefined(), false, nil
		}
		ok, err := vm.mapDeleteEntry(off, arg0)
		return value.Bool(ok), true, err
	case ids.setAdd:
		if flags&objFlagSet == 0 {
			return value.Undefined(), false, nil
		}
		res, err := vm.setAddEntryVal(thisVal, arg0)
		return res, true, err
	case ids.setHas:
		if flags&objFlagSet == 0 {
			return value.Undefined(), false, nil
		}
		ok, err := vm.setHasValue(off, arg0)
		return value.Bool(ok), true, err
	case ids.setDelete:
		if flags&objFlagSet == 0 {
			return value.Undefined(), false, nil
		}
		ok, err := vm.setRemoveValue(off, arg0)
		return value.Bool(ok), true, err
	default:
		return value.Undefined(), false, nil
	}
}

func (vm *VM) tryGetObjectBuiltinMethod(off, nameOff uint32) (value.Value, bool) {
	if len(vm.modList) != 0 || nameOff == arena.NullOffset {
		return 0, false
	}
	buf := vm.arena.Bytes()
	if (leU16(buf[off+2:]) & (objFlagTypedArray | objFlagNativeFn | objFlagIter)) != 0 {
		return 0, false
	}
	objProto := leU32(buf[off+arena.ObjProtoOff:])
	if objProto == arena.NullOffset {
		return 0, false
	}
	mic := &vm.hot.methodIC[((nameOff>>4)^(objProto>>3))&63]
	if mic.gcEpoch == vm.gcEpoch && mic.mutationEpoch == vm.arena.PrototypeEpoch() &&
		mic.proto == objProto && mic.atom == nameOff {
		return mic.callee, true
	}
	if mic = vm.builtinMethodEntry(objProto, nameOff); mic != nil {
		return mic.callee, true
	}
	return 0, false
}

func (vm *VM) tryFastCallMethod1(constsOff uint32, nameIdx uint16, fuelRem uint64) (uint64, bool) {
	if fuelRem > 0 && vm.tryFastArrayPushMethod(constsOff, nameIdx) {
		return fuelRem - 1, true
	}
	return vm.tryFastMapSetLookupMethod1(constsOff, nameIdx, fuelRem)
}

func (vm *VM) tryFastCallWithThis(base, argc int, fuelRem uint64) (uint64, bool) {
	if argc == 1 {
		if fuelRem == 0 || !vm.collectionIDs.ready || vm.restoredFromSnapshot ||
			(vm.prof != nil && vm.prof.mode != ProfileOff) || vm.interrupted.Load() {
			return fuelRem, false
		}
		callee := vm.stack[base]
		thisVal := vm.stack[base+1]
		if !callee.IsObject() || !thisVal.IsObject() {
			return fuelRem, false
		}
		cOff := uint32(callee)
		hot := vm.hot
		ne := &hot.nativeCache[(cOff>>4)&63]
		if ne.off == cOff && ne.epoch == vm.gcEpoch && ne.nid == vm.collectionIDs.arrayPush {
			arrOff := uint32(thisVal)
			if !vm.arrayProtoIndexDirty && hot.rootProtosEpoch == vm.gcEpoch {
				arrProto := hot.rootArrayProtoOff
				objProto := hot.rootObjectProtoOff
				buf := vm.arena.Bytes()
				if leU32(buf[arrProto+arena.ArrProtoOff:]) == objProto && leU32(buf[objProto+arena.ObjProtoOff:]) == arena.NullOffset {
					if newLen, ok := vm.arena.TryPushDenseArray(
						arrOff,
						arrProto,
						objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable,
						uint32(sparseDenseIndexLimit-1),
						vm.stack[base+2],
					); ok {
						vm.stack[base] = value.Int32(int32(newLen))
						vm.stack = vm.stack[:base+1]
						return fuelRem - 1, true
					}
				}
			}
			if vm.arena.CellKindOf(arrOff) == arena.KindArray && vm.arena.ArrayPropTable(arrOff) == arena.NullOffset {
				fl := vm.arena.CellFlagsOf(arrOff)
				n := vm.arena.ArrayLen(arrOff)
				if (fl&(objFlagFrozen|arrFlagNonExtensible|arrFlagLengthNonWritable)) == 0 &&
					!vm.arrayProtoChainHasIndexProp(arrOff) && int64(n)+1 < sparseDenseIndexLimit &&
					vm.arena.TryAppendDense(arrOff, n, vm.stack[base+2]) {
					vm.stack[base] = value.Int32(int32(n + 1))
					vm.stack = vm.stack[:base+1]
					return fuelRem - 1, true
				}
			}
		}
		return fuelRem, false
	}
	if argc == 2 {
		return vm.tryFastMapSetWithThis(base, fuelRem)
	}
	return fuelRem, false
}

// tryFastMapSetLookupMethod1 executes pristine 1-arg Map.get/Map.has/Set.has and
// non-growing Set.add directly against the hot collection hash index without spilling VM loop state.
//
//go:noinline
func (vm *VM) tryFastMapSetLookupMethod1(constsOff uint32, nameIdx uint16, fuelRem uint64) (uint64, bool) {
	if !vm.collectionIDs.ready || vm.restoredFromSnapshot || vm.promiseOOM || (vm.prof != nil && vm.prof.mode != ProfileOff) {
		return fuelRem, false
	}
	base := len(vm.stack) - 2
	recv := vm.stack[base]
	if !recv.IsObject() {
		return fuelRem, false
	}
	off := uint32(recv)
	buf := vm.arena.Bytes()
	if uint64(off)+uint64(arena.ObjCellSize) > uint64(len(buf)) || buf[off] != byte(arena.KindObject) {
		return fuelRem, false
	}
	flags := leU16(buf[off+2:])
	if flags&(objFlagMap|objFlagSet) == 0 {
		return fuelRem, false
	}
	hot := vm.hot
	ep := vm.gcEpoch
	if hot.methodProtoGC != ep {
		return fuelRem, false
	}
	proto := leU32(buf[off+arena.ObjProtoOff:])
	var stride uint32
	var slotKey uint32
	if flags&objFlagMap != 0 {
		if proto != hot.methodProtos[3] {
			return fuelRem, false
		}
		stride = 2
		slotKey = vm.atoms.slotMapEntries
	} else {
		if proto != hot.methodProtos[4] {
			return fuelRem, false
		}
		stride = 1
		slotKey = vm.atoms.slotSetEntries
	}
	nameOff := vm.arena.ValueArrayGetRef(constsOff, uint32(nameIdx))
	ic := &hot.methodIC[((nameOff>>4)^(proto>>3))&63]
	if ic.gcEpoch != ep || ic.mutationEpoch != vm.arena.PrototypeEpoch() || ic.proto != proto || ic.atom != nameOff {
		return fuelRem, false
	}
	ids := &vm.collectionIDs
	nid := ic.nid
	if stride == 2 {
		if nid != ids.mapGet && nid != ids.mapHas {
			return fuelRem, false
		}
	} else if nid != ids.setHas && nid != ids.setAdd {
		return fuelRem, false
	}
	slotVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, slotKey)
	if !onlySlot || !slotVal.IsInternal() {
		return fuelRem, false
	}
	va := slotVal.RefOffset()
	idx := vm.lookupCollHot(off, va, stride)
	if idx == nil || vm.interrupted.Load() {
		return fuelRem, false
	}
	key := vm.stack[base+1]
	if nid == ids.setAdd && key.IsFloat() && key.AsFloat64() == 0 {
		key = value.Int32(0)
	}
	n := leU32(buf[va+arena.VaLenOff:])
	lookupCost := vm.collectionLookupCost(n, key)
	if fuelRem <= lookupCost {
		return fuelRem, false
	}
	buckets := idx.buckets
	mask := uint32(len(buckets) - 1)
	keyHash := vm.hashSameValueZero(key)
	hHi := uint64(keyHash) << 32
	b := keyHash & mask
	limit := min(31, len(buckets))
	vaData := uint64(va) + uint64(arena.VaDataOff)
	vaCap := leU32(buf[va+arena.VaCapOff:])
	found := false
	var pos uint32
	firstTomb := int32(-1)
	probed := false
	for probe := 0; probe < limit; probe++ {
		entry := buckets[b]
		if entry == 0 {
			probed = true
			break
		}
		slot := int32(entry)
		if slot < 0 {
			if firstTomb < 0 {
				firstTomb = int32(b)
			}
		} else if (entry & collBucketHashMask) == hHi {
			p := uint32(slot - 1)
			if p < vaCap {
				k := value.Value(leU64(buf[vaData+uint64(p)*8:]))
				if !k.IsHole() && vm.sameValueZero(k, key) {
					pos = p
					found = true
					probed = true
					break
				}
			}
		}
		b = (b + 1) & mask
	}
	if !probed {
		return fuelRem, false
	}
	var probeCost uint64
	if found {
		probeCost = 1 + uint64(pos)/64
	} else {
		probeCost = uint64(n+63) / 64
	}
	totalCost := lookupCost + probeCost
	if fuelRem < totalCost {
		return fuelRem, false
	}
	if nid == ids.setAdd {
		if !found {
			if n+1 > vaCap || (idx.used+1)*4 > uint32(len(buckets))*3 || va < vm.arena.BaseEnd() {
				return fuelRem, false
			}
			lePutU32(buf[va+arena.VaLenOff:], n+1)
			lePutU64(buf[vaData+uint64(n)*8:], uint64(key))
			packed := (uint64(keyHash) << 32) | uint64(n+1)
			if firstTomb >= 0 {
				buckets[firstTomb] = packed
			} else {
				buckets[b] = packed
				idx.used++
			}
			idx.liveCount++
		}
		vm.stack[base] = recv
		vm.stack = vm.stack[:base+1]
		return fuelRem - totalCost, true
	}
	var res value.Value
	if nid == ids.mapGet {
		if found && pos+1 < vaCap {
			res = value.Value(leU64(buf[vaData+uint64(pos+1)*8:]))
		} else {
			res = value.Undefined()
		}
	} else {
		res = value.Bool(found)
	}
	vm.stack[base] = res
	vm.stack = vm.stack[:base+1]
	return fuelRem - totalCost, true
}

// tryFastMapSetWithThis executes non-growing Map.prototype.set(k, v) via OpCallWithThis
// directly against the hot collection hash index without spilling VM loop state.
//
//go:noinline
func (vm *VM) tryFastMapSetWithThis(base int, fuelRem uint64) (uint64, bool) {
	if !vm.collectionIDs.ready || vm.restoredFromSnapshot || vm.promiseOOM || (vm.prof != nil && vm.prof.mode != ProfileOff) {
		return fuelRem, false
	}
	callee := vm.stack[base]
	thisVal := vm.stack[base+1]
	if !callee.IsObject() || !thisVal.IsObject() {
		return fuelRem, false
	}
	cOff := uint32(callee)
	hot := vm.hot
	ne := &hot.nativeCache[(cOff>>4)&63]
	if ne.off != cOff || ne.epoch != vm.gcEpoch || ne.nid != vm.collectionIDs.mapSet {
		return fuelRem, false
	}
	off := uint32(thisVal)
	buf := vm.arena.Bytes()
	if uint64(off)+uint64(arena.ObjCellSize) > uint64(len(buf)) || buf[off] != byte(arena.KindObject) ||
		(leU16(buf[off+2:])&objFlagMap) == 0 {
		return fuelRem, false
	}
	slotVal, onlySlot := vm.arena.ObjectOnlyInternalSlot(off, vm.atoms.slotMapEntries)
	if !onlySlot || !slotVal.IsInternal() {
		return fuelRem, false
	}
	va := slotVal.RefOffset()
	idx := vm.lookupCollHot(off, va, 2)
	if idx == nil || va < vm.arena.BaseEnd() || vm.interrupted.Load() {
		return fuelRem, false
	}
	key := vm.stack[base+2]
	if key.IsFloat() && key.AsFloat64() == 0 {
		key = value.Int32(0)
	}
	val := vm.stack[base+3]
	n := leU32(buf[va+arena.VaLenOff:])
	lookupCost := vm.collectionLookupCost(n, key)
	if fuelRem <= lookupCost {
		return fuelRem, false
	}
	buckets := idx.buckets
	mask := uint32(len(buckets) - 1)
	keyHash := vm.hashSameValueZero(key)
	hHi := uint64(keyHash) << 32
	b := keyHash & mask
	limit := min(31, len(buckets))
	vaData := uint64(va) + uint64(arena.VaDataOff)
	vaCap := leU32(buf[va+arena.VaCapOff:])
	found := false
	var pos uint32
	firstTomb := int32(-1)
	probed := false
	for probe := 0; probe < limit; probe++ {
		entry := buckets[b]
		if entry == 0 {
			probed = true
			break
		}
		slot := int32(entry)
		if slot < 0 {
			if firstTomb < 0 {
				firstTomb = int32(b)
			}
		} else if (entry & collBucketHashMask) == hHi {
			p := uint32(slot - 1)
			if p < vaCap {
				k := value.Value(leU64(buf[vaData+uint64(p)*8:]))
				if !k.IsHole() && vm.sameValueZero(k, key) {
					pos = p
					found = true
					probed = true
					break
				}
			}
		}
		b = (b + 1) & mask
	}
	if !probed {
		return fuelRem, false
	}
	var probeCost uint64
	if found {
		probeCost = 1 + uint64(pos)/64
	} else {
		if n+2 > vaCap || (idx.used+1)*4 > uint32(len(buckets))*3 {
			return fuelRem, false
		}
		probeCost = uint64(n+63) / 64
	}
	totalCost := lookupCost + probeCost
	if fuelRem < totalCost {
		return fuelRem, false
	}
	if found {
		lePutU64(buf[vaData+uint64(pos+1)*8:], uint64(val))
	} else {
		lePutU32(buf[va+arena.VaLenOff:], n+2)
		lePutU64(buf[vaData+uint64(n)*8:], uint64(key))
		lePutU64(buf[vaData+uint64(n+1)*8:], uint64(val))
		packed := (uint64(keyHash) << 32) | uint64(n+1)
		if firstTomb >= 0 {
			buckets[firstTomb] = packed
		} else {
			buckets[b] = packed
			idx.used++
		}
		idx.liveCount++
	}
	vm.stack[base] = thisVal
	vm.stack = vm.stack[:base+1]
	return fuelRem - totalCost, true
}
