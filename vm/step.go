package vm

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// Status describes the VM state returned by Step().
type Status uint8

const (
	StatusReady Status = iota
	StatusRunning
	StatusDone
	StatusIdle // paused waiting on >= 1 pending async host calls
	StatusOutOfFuel
	StatusOutOfMemory
	StatusInterrupted
)

func (s Status) String() string {
	switch s {
	case StatusReady:
		return "Ready"
	case StatusRunning:
		return "Running"
	case StatusDone:
		return "Done"
	case StatusIdle:
		return "Idle"
	case StatusOutOfFuel:
		return "OutOfFuel"
	case StatusOutOfMemory:
		return "OutOfMemory"
	case StatusInterrupted:
		return "Interrupted"
	default:
		return fmt.Sprintf("Status(%d)", uint8(s))
	}
}

// HostFunc is a synchronous @leaf Go host function exposed to guest JS/TS code.
type HostFunc func(vm *VM, args []value.Value) (value.Value, error)

// AsyncHostFunc is an optional handler for an asynchronous HostSlotID.
// When nil is passed to BindAsyncHostSlot, the slot uses the standard async
// PendingHostCall queue (identical to NewAsyncHostFunc).
type AsyncHostFunc = HostFunc

// HostSlotID identifies a stateless host-function slot registered on a VM or BaseImage.
// Every slot starts unbound after ResetFromBase and fails closed with ErrUnboundHostSlot
// until explicitly bound for the current run.
type HostSlotID uint32

// ErrUnboundHostSlot is returned when guest code invokes a HostSlotID that has not been
// bound on the current VM instance. It is a fatal VM error and bypasses JS try/catch.
var ErrUnboundHostSlot = errors.New("libcm: unbound host slot")

// PendingHostCall records an in-flight asynchronous host call awaiting resolution
// from the Go host while the VM is paused at StatusIdle.
type PendingHostCall struct {
	ID        uint32
	Name      string
	Args      []value.Value
	PromiseID int32
}

// exitSignal is an uncatchable internal error sentinel triggered by exit(code?).
type exitSignal struct {
	code int
}

func (e exitSignal) Error() string {
	return fmt.Sprintf("libcm: guest exited with code %d", e.code)
}

// RequestExit triggers clean early termination of the guest script.
// It bypasses JS try/catch/finally blocks while preserving emitted outputs and store writes.
func (vm *VM) RequestExit(code int) error {
	vm.exited = true
	vm.exitCode = code
	return exitSignal{code: code}
}

// StepCount returns the total number of bytecode dispatch steps executed by the VM
// since creation or the last ResetFromBase.
func (vm *VM) StepCount() uint64 { return vm.stepCount }

// Status returns the current lifecycle status of the VM.
func (vm *VM) Status() Status { return vm.status }

// Exited reports whether the last execution terminated via exit().
func (vm *VM) Exited() bool { return vm.exited }

// ExitCode returns the exit code passed to exit() (default 0).
func (vm *VM) ExitCode() int { return vm.exitCode }

// CollectGC forces a safepoint mark-compact garbage collection cycle. It
// returns libcm.ErrOutOfMemory if pending finalizers would exceed the budget.
func (vm *VM) CollectGC() error { return vm.collectGC() }

// SuspendedFrames returns the current slice of suspended frames (for inspection/snapshots).
func (vm *VM) SuspendedFrames() []*SuspendedFrame { return vm.suspended }

// PendingMicrotaskCount returns the number of queued microtasks.
func (vm *VM) PendingMicrotaskCount() int { return len(vm.microtasks) - vm.microtaskHead }

// ---- Host Function Registration & Async Host Call Table ----

// NewHostFunc creates a callable JS function backed by a synchronous Go HostFunc.
func (vm *VM) NewHostFunc(name string, fn HostFunc) (value.Value, error) {
	if fn == nil {
		return value.Undefined(), fmt.Errorf("libcm: nil host function %q", name)
	}
	off, err := vm.registerNativeKind(name, NativeHostSync, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return fn(vm, args)
	})
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

// RegisterHostFunc registers a synchronous Go HostFunc as a global variable.
func (vm *VM) RegisterHostFunc(name string, fn HostFunc) error {
	v, err := vm.NewHostFunc(name, fn)
	if err != nil {
		return err
	}
	return vm.SetGlobal(name, v)
}

// NewAsyncHostFunc creates a callable JS function that returns a Promise and
// records a PendingHostCall on the VM to be resolved when Step() returns StatusIdle.
func (vm *VM) NewAsyncHostFunc(name string) (value.Value, error) {
	off, err := vm.registerNativeKind(name, NativeHostAsync, func(vm *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
		return vm.queueAsyncHostCall(name, args)
	})
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

func (vm *VM) queueAsyncHostCall(name string, args []value.Value) (value.Value, error) {
	// Zero is the initial sentinel; issue IDs starting at 1. Keep a
	// strictly greater next ID representable even at exhaustion.
	id := max(vm.nextHostCallID, 1)
	if id == math.MaxUint32 {
		return value.Undefined(), libcm.ErrOutOfMemory
	}
	// Reserve before allocating. Gaps are harmless if allocation fails;
	// reusing an issued ID is not.
	vm.nextHostCallID = id + 1
	savedVals := len(vm.pinnedVals)
	argsCopy := make([]value.Value, len(args))
	copy(argsCopy, args)
	for i := range argsCopy {
		vm.pinnedVals = append(vm.pinnedVals, &argsCopy[i])
	}
	defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()

	pid, pVal, err := vm.newPromise()
	if err != nil {
		return value.Undefined(), err
	}
	vm.pendingHostCalls = append(vm.pendingHostCalls, PendingHostCall{
		ID:        id,
		Name:      name,
		Args:      argsCopy,
		PromiseID: pid,
	})
	return pVal, nil
}

// RegisterAsyncHostFunc registers an asynchronous host function as a global variable.
func (vm *VM) RegisterAsyncHostFunc(name string) error {
	v, err := vm.NewAsyncHostFunc(name)
	if err != nil {
		return err
	}
	return vm.SetGlobal(name, v)
}

// NewHostSlot allocates a stateless synchronous host-function slot on vm and returns
// its HostSlotID together with a callable JS function value backed by that slot.
// The slot starts unbound (invoking it fails closed with ErrUnboundHostSlot) until
// BindHostSlot is called. Slots created inside BuildBaseImageWithInit survive
// ResetFromBase with zero allocations while their bindings are cleared on every reset.
func (vm *VM) NewHostSlot(name string) (HostSlotID, value.Value, error) {
	return vm.newHostSlotKind(name, NativeHostSync)
}

// NewAsyncHostSlot allocates a stateless asynchronous host-function slot on vm.
// Like NewHostSlot, it starts unbound (failing closed with ErrUnboundHostSlot) until
// BindAsyncHostSlot (or BindHostSlot) is called on the active VM.
func (vm *VM) NewAsyncHostSlot(name string) (HostSlotID, value.Value, error) {
	return vm.newHostSlotKind(name, NativeHostAsync)
}

func (vm *VM) newHostSlotKind(name string, kind NativeKind) (HostSlotID, value.Value, error) {
	slotID := HostSlotID(len(vm.hostSlotNames))
	vm.hostSlotNames = append(vm.hostSlotNames, name)
	vm.hostSlots = append(vm.hostSlots, nil)

	id := vm.appendNative(nativeEntry{
		name:        name,
		kind:        kind,
		slotIDPlus1: uint32(slotID) + 1,
		fn: func(v *VM, _ value.Value, args []value.Value, _ bool) (value.Value, error) {
			if int(slotID) >= len(v.hostSlots) {
				return value.Undefined(), fmt.Errorf("%w: %s", ErrUnboundHostSlot, name)
			}
			fn := v.hostSlots[slotID]
			if fn == nil {
				return value.Undefined(), fmt.Errorf("%w: %s", ErrUnboundHostSlot, name)
			}
			return fn(v, args)
		},
	})
	off, err := vm.newNativeObjectLen(name, id, 0)
	if err != nil {
		return 0, value.Undefined(), err
	}
	return slotID, value.ObjectRef(off), nil
}

// BindHostSlot binds a per-run HostFunc into slot id on vm in O(1) with zero arena allocations.
func (vm *VM) BindHostSlot(id HostSlotID, fn HostFunc) error {
	if int(id) >= len(vm.hostSlots) {
		return fmt.Errorf("libcm: invalid host slot id %d (count=%d)", id, len(vm.hostSlots))
	}
	if fn == nil {
		return fmt.Errorf("libcm: nil host function for slot %d", id)
	}
	vm.hostSlots[id] = fn
	return nil
}

// BindAsyncHostSlot binds an async handler into slot id on vm.
// If fn is nil, the slot is bound to the standard async PendingHostCall queue
// (recording a PendingHostCall under the slot's registered name and returning a Promise).
func (vm *VM) BindAsyncHostSlot(id HostSlotID, fn AsyncHostFunc) error {
	if int(id) >= len(vm.hostSlots) {
		return fmt.Errorf("libcm: invalid host slot id %d (count=%d)", id, len(vm.hostSlots))
	}
	if fn != nil {
		vm.hostSlots[id] = fn
		return nil
	}
	name := ""
	if int(id) < len(vm.hostSlotNames) {
		name = vm.hostSlotNames[id]
	}
	vm.hostSlots[id] = func(v *VM, args []value.Value) (value.Value, error) {
		return v.queueAsyncHostCall(name, args)
	}
	return nil
}

// UnbindHostSlot clears slot id back to unbound (fail-closed ErrUnboundHostSlot).
func (vm *VM) UnbindHostSlot(id HostSlotID) error {
	if int(id) >= len(vm.hostSlots) {
		return fmt.Errorf("libcm: invalid host slot id %d (count=%d)", id, len(vm.hostSlots))
	}
	vm.hostSlots[id] = nil
	return nil
}

// HasPendingHostCalls reports whether any asynchronous host calls remain unresolved.
// Note: when a top-level async function (ModeAsyncFunction) settles while detached
// background async host calls are still outstanding, Step() returns StatusDone with
// the top-level result/error; callers should check HasPendingHostCalls() if they need
// to detect, drain, or cancel detached host operations.
func (vm *VM) HasPendingHostCalls() bool {
	return len(vm.pendingHostCalls) > 0
}

// PendingHostCallCount returns the number of currently unresolved async host calls.
func (vm *VM) PendingHostCallCount() int {
	return len(vm.pendingHostCalls)
}

// PendingHostCalls returns a copy of the currently pending async host calls.
func (vm *VM) PendingHostCalls() []PendingHostCall {
	if len(vm.pendingHostCalls) == 0 {
		return nil
	}
	out := make([]PendingHostCall, len(vm.pendingHostCalls))
	for i, c := range vm.pendingHostCalls {
		argsCopy := make([]value.Value, len(c.Args))
		copy(argsCopy, c.Args)
		c.Args = argsCopy
		out[i] = c
	}
	return out
}

// PendingHostCallByID returns a copy of the pending async host call with ID id,
// reading its live GC-remapped Args slice from the VM.
func (vm *VM) PendingHostCallByID(id uint32) (PendingHostCall, bool) {
	for _, c := range vm.pendingHostCalls {
		if c.ID == id {
			argsCopy := make([]value.Value, len(c.Args))
			copy(argsCopy, c.Args)
			c.Args = argsCopy
			return c, true
		}
	}
	return PendingHostCall{}, false
}

func (vm *VM) takePendingHostCall(callID uint32) (PendingHostCall, bool) {
	for i, c := range vm.pendingHostCalls {
		if c.ID == callID {
			copy(vm.pendingHostCalls[i:], vm.pendingHostCalls[i+1:])
			vm.pendingHostCalls[len(vm.pendingHostCalls)-1] = PendingHostCall{}
			vm.pendingHostCalls = vm.pendingHostCalls[:len(vm.pendingHostCalls)-1]
			return c, true
		}
	}
	return PendingHostCall{}, false
}

// ResolveHostCall resolves the Promise associated with callID with val.
func (vm *VM) ResolveHostCall(callID uint32, val value.Value) error {
	call, ok := vm.takePendingHostCall(callID)
	if !ok {
		return fmt.Errorf("libcm: unknown pending host call ID %d", callID)
	}
	return vm.resolvePromise(call.PromiseID, val)
}

// RejectHostCall rejects the Promise associated with callID with reason.
func (vm *VM) RejectHostCall(callID uint32, reason value.Value) error {
	call, ok := vm.takePendingHostCall(callID)
	if !ok {
		return fmt.Errorf("libcm: unknown pending host call ID %d", callID)
	}
	vm.rejectPromise(call.PromiseID, reason)
	return vm.promiseBudgetError()
}

// RejectHostCallError rejects the Promise associated with callID with a JS Error
// constructed from err.Error().
func (vm *VM) RejectHostCallError(callID uint32, err error) error {
	msg := "host call failed"
	if err != nil {
		msg = err.Error()
	}
	return vm.RejectHostCallTypedError(callID, "Error", msg)
}

// RejectHostCallTypedError rejects the Promise associated with callID with a JS
// error of the named constructor (e.g. "RangeError", "TypeError", "Error").
func (vm *VM) RejectHostCallTypedError(callID uint32, errName, msg string) error {
	call, ok := vm.takePendingHostCall(callID)
	if !ok {
		return fmt.Errorf("libcm: unknown pending host call ID %d", callID)
	}
	if errName == "" {
		errName = "Error"
	}
	errObj, err := vm.newErrorObject(errName, msg)
	if err != nil {
		return err
	}
	vm.rejectPromise(call.PromiseID, errObj)
	return vm.promiseBudgetError()
}

// ---- Step-Based Execution & Deadlock Detection ----

// Start compiles src under opts and prepares the initial execution frame.
// Call Step() to advance execution until StatusDone, StatusIdle, StatusOutOfFuel, or StatusOutOfMemory.
func (vm *VM) Start(src string, opts compiler.CompileOptions) (retErr error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				vm.resetAfterPanic()
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	if opts.MaxSourceBytes == 0 {
		opts.MaxSourceBytes = vm.cfg.EffectiveMaxSourceBytes()
	}
	if opts.MaxSourceBytes > 0 && len(src) > opts.MaxSourceBytes {
		return fmt.Errorf("%w: source size %d exceeds maximum %d bytes", libcm.ErrSyntax, len(src), opts.MaxSourceBytes)
	}
	if vm.unitCacheBytes > vm.unitCacheLimit() {
		vm.clearUnitCache()
	}
	cacheKey := unitCacheKey{mode: opts.Mode, src: src, filename: opts.Filename}
	cu, ok := vm.unitCache[cacheKey]
	if !ok {
		unit, err := compiler.Compile(src, opts)
		if err != nil {
			return err
		}
		cu = cachedUnit{unit: unit}
		ok = vm.cacheUnit(cacheKey, cu)
		if ok {
			cu = vm.unitCache[cacheKey]
		}
	}
	vm.lastSrc = src
	vm.scriptHashValid = false
	vm.scriptMode = opts.Mode
	vm.hasScript = true
	protoID, registered, err := vm.startUnitCached(cu)
	if err != nil {
		if errors.Is(err, libcm.ErrOutOfMemory) {
			vm.clearActiveExecution()
			vm.clearUnitCache()
		}
		return err
	}
	if ok && registered && !cu.registered {
		cu.protoID = protoID
		cu.registered = true
		vm.unitCache[cacheKey] = cu
	}
	return nil
}

// StartCompiled prepares execution of a pre-compiled unit without re-parsing.
// The same *compiler.CompiledUnit may be reused across fresh VMs and ResetFromBase VMs.
// Call Step() to advance execution until StatusDone, StatusIdle, StatusOutOfFuel,
// StatusOutOfMemory, or StatusInterrupted.
func (vm *VM) StartCompiled(unit *compiler.CompiledUnit) (retErr error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				vm.resetAfterPanic()
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	if unit == nil {
		return fmt.Errorf("libcm: nil compiled unit")
	}
	vm.lastSrc = ""
	vm.scriptHashValid = false
	vm.scriptMode = unit.Mode
	vm.hasScript = true
	return vm.startUnit(unit)
}

func (vm *VM) startUnit(unit *compiler.CompiledUnit) error {
	_, _, err := vm.startUnitCached(cachedUnit{unit: unit})
	return err
}

const (
	maxBoundChainDepth = 256
	maxBoundCallArgs   = 65536
)

type boundArgSeg struct {
	arrOff uint32
	length uint32
}

// unwrapBoundCall resolves nested bound function chains in O(N) without
// allocating on the arena, enforcing call-depth and total-argument budgets.
func (vm *VM) unwrapBoundCall(fn, thisVal value.Value, args []value.Value) (value.Value, value.Value, []value.Value, error) {
	maxDepth := int(vm.cfg.MaxCallDepth)
	if maxDepth <= 0 {
		maxDepth = maxBoundChainDepth
	}
	totalArgs := len(args)
	if totalArgs > maxBoundCallArgs {
		errObj, err := vm.newErrorObject("RangeError", "Too many arguments passed to bound function")
		if err != nil {
			return value.Undefined(), value.Undefined(), nil, err
		}
		return value.Undefined(), value.Undefined(), nil, vm.makeRuntimeError(errObj)
	}

	var boundSegs []boundArgSeg
	depth := 0
	for fn.IsObject() {
		off := fn.RefOffset()
		if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) == 0 {
			break
		}
		target, hasBound := vm.arena.ObjectGet(off, vm.atoms.slotBoundTarget)
		if !hasBound {
			break
		}
		depth++
		if depth > maxDepth {
			errObj, err := vm.newErrorObject("RangeError", "Maximum call stack size exceeded")
			if err != nil {
				return value.Undefined(), value.Undefined(), nil, err
			}
			return value.Undefined(), value.Undefined(), nil, vm.makeRuntimeError(errObj)
		}
		bThis, _ := vm.arena.ObjectGet(off, vm.atoms.slotBoundThis)
		bArgsVal, _ := vm.arena.ObjectGet(off, vm.atoms.slotBoundArgs)
		if bArgsVal.IsObject() && vm.arena.CellKindOf(bArgsVal.RefOffset()) == arena.KindArray {
			arrOff := bArgsVal.RefOffset()
			bn := vm.arena.ArrayLen(arrOff)
			if bn > 0 {
				if int(bn) > maxBoundCallArgs-totalArgs {
					errObj, err := vm.newErrorObject("RangeError", "Too many arguments passed to bound function")
					if err != nil {
						return value.Undefined(), value.Undefined(), nil, err
					}
					return value.Undefined(), value.Undefined(), nil, vm.makeRuntimeError(errObj)
				}
				totalArgs += int(bn)
				boundSegs = append(boundSegs, boundArgSeg{arrOff: arrOff, length: bn})
			}
		}
		fn = target
		thisVal = bThis
	}

	var callArgs []value.Value
	if totalArgs > 0 {
		callArgs = make([]value.Value, 0, totalArgs)
		for i := len(boundSegs) - 1; i >= 0; i-- {
			seg := boundSegs[i]
			for j := uint32(0); j < seg.length; j++ {
				callArgs = append(callArgs, vm.arena.ArrayGet(seg.arrOff, j))
			}
		}
		callArgs = append(callArgs, args...)
	}
	return fn, thisVal, callArgs, nil
}

// execTailCall decodes a call whose result is returned directly. The operands
// stay on the stack during any property lookup, then move to the pin stack
// before the activation can be discarded.
func (vm *VM) execTailCall(op compiler.Opcode, frameIdx int, code []byte) error {
	f := &vm.frames[frameIdx]
	n := len(vm.stack)
	var callee value.Value
	recv := value.Undefined()
	var args []value.Value
	var base int
	switch op {
	case compiler.OpTailCall:
		argc := int(readU16(code, f.pc))
		f.pc += 2
		base = n - argc - 1
		callee, args = vm.stack[base], vm.stack[base+1:]
	case compiler.OpTailCallWithThis:
		argc := int(readU16(code, f.pc))
		f.pc += 2
		base = n - argc - 2
		callee, recv, args = vm.stack[base], vm.stack[base+1], vm.stack[base+2:]
	case compiler.OpTailCallMethod:
		nameIdx, argc := readU16(code, f.pc), int(readU16(code, f.pc+2))
		f.pc += 4
		base = n - argc - 1
		recv = vm.stack[base]
		name := vm.arena.ValueArrayGet(f.constsOff, uint32(nameIdx)).RefOffset()
		resolved := false
		var resolvedNID int32 = -1
		if recv.IsObject() {
			rOff := recv.RefOffset()
			if vm.arena.CellKindOf(rOff) == arena.KindArray && vm.arena.ArrayPropTable(rOff) == arena.NullOffset && name != vm.atoms.length {
				if ic := vm.builtinMethodEntry(vm.arena.ArrayProto(rOff), name); ic != nil {
					callee, resolved, resolvedNID = ic.callee, true, ic.nid
				}
			}
		}
		if !resolved {
			var err error
			callee, err = vm.getPropertyAtom(recv, name)
			if err != nil {
				return err
			}
			recv = vm.stack[base]
		}
		args = vm.stack[base+1 : n]
		if resolved && resolvedNID >= 0 && resolvedNID != vm.boundNativeID &&
			callee.IsObject() && vm.nativeArgTop+argc <= len(vm.nativeArgBuf) {
			cOff := callee.RefOffset()
			var natArgs []value.Value
			natBase := vm.nativeArgTop
			if argc > 0 {
				vm.nativeArgTop = natBase + argc
				natArgs = vm.nativeArgBuf[natBase:vm.nativeArgTop]
				copy(natArgs, args)
			}
			vm.stack = vm.stack[:base]
			err := vm.invokeNativePinned(cOff, callee, recv, natArgs)
			vm.nativeArgTop = natBase
			return err
		}
	case compiler.OpTailCallSpread:
		base = n - 3
		var err error
		args, err = vm.extractSpreadArgs(vm.stack[n-1])
		if err != nil {
			return err
		}
		callee, recv = vm.stack[base], vm.stack[base+1]
	}

	pinBase := len(vm.pinVals)
	defer func() { vm.pinVals = vm.pinVals[:pinBase] }()
	vm.pinVals = append(vm.pinVals, callee, recv)
	vm.pinVals = append(vm.pinVals, args...)
	vm.stack = vm.stack[:base]
	callee, recv, args, err := vm.resolveTailCallee(pinBase)
	if err != nil {
		return err
	}
	if callee.IsObject() {
		off := callee.RefOffset()
		if vm.arena.CellKindOf(off) == arena.KindClosure {
			tmplOff, _, _ := vm.arena.ClosureHandles(off)
			protoID := uint32(vm.arena.CellFlagsOf(tmplOff))
			proto := vm.protoByID(protoID)
			if !proto.IsAsync && !proto.IsGenerator && !proto.IsClassCtor {
				_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
				return vm.replaceTailFrame(frameIdx, proto, protoID-proto.ProtoID, off, constsOff, recv, args)
			}
		}
	}
	// Native functions and suspending calls use the ordinary call path;
	// the continuation already emitted by the compiler returns the result.
	return vm.invokeCallable(callee, recv, args, false)
}

// resolveTailCallee iteratively dispatches bound calls and proxy [[Call]]s.
// Count nested proxies for the usual internal call-depth budget, but release
// that nesting before entering the final callee (including an apply trap).
func (vm *VM) resolveTailCallee(pinBase int) (value.Value, value.Value, []value.Value, error) {
	depth := vm.nestingDepth
	defer func() { vm.nestingDepth = depth }()
	for {
		callee, recv, _, args, _, err := vm.unwrapBoundFunc(vm.pinVals[pinBase], vm.pinVals[pinBase+1],
			value.Undefined(), vm.pinVals[pinBase+2:], false)
		if err != nil || !callee.IsObject() || vm.arena.CellKindOf(callee.RefOffset()) != arena.KindProxy {
			return callee, recv, args, err
		}
		if err := vm.beginProxyOp(); err != nil {
			return value.Undefined(), value.Undefined(), nil, err
		}
		// Trap lookup can re-enter JS and grow pinVals. Pass a stable
		// slice whose entries resolveProxyApply pins by address.
		callee, recv, args, err = vm.resolveProxyApply(callee.RefOffset(), recv, append([]value.Value(nil), args...))
		if err != nil {
			return value.Undefined(), value.Undefined(), nil, err
		}
		vm.pinVals = append(vm.pinVals[:pinBase], callee, recv)
		vm.pinVals = append(vm.pinVals, args...)
	}
}

func (vm *VM) replaceTailFrame(frameIdx int, proto *compiler.FuncProto, protoBaseID, closureOff, constsOff uint32, recv value.Value, args []value.Value) error {
	if vm.arrayBatch.kind != 0 && vm.arrayBatch.depth == frameIdx {
		vm.arrayBatch.replaced = true
	}
	f := &vm.frames[frameIdx]
	// The only handlers allowed here are a catch already entered (with no
	// finally) and synthetic finally-body guards. A tail return overrides any
	// pending completion for those guards, but leaves the caller's state alone.
	for len(vm.tryStack) > 0 && vm.tryStack[len(vm.tryStack)-1].frameIdx == frameIdx {
		vm.tryStack = vm.tryStack[:len(vm.tryStack)-1]
	}
	for len(vm.pending) > 0 && vm.pending[len(vm.pending)-1].frameIdx == frameIdx {
		vm.pending = vm.pending[:len(vm.pending)-1]
	}

	// Captures already live in heap BoxCells (there are no open stack
	// upvalues to close). Escaping closures keep their old boxes when the
	// local slots are reused. initFrameLocals roots the new call before its
	// first allocation and gives its captured locals fresh boxes.
	vm.stack = vm.stack[:f.baseSP]
	if f.baseLP >= 0 {
		vm.localsBuf = vm.localsBuf[:f.baseLP]
	}
	f.locals, f.baseLP = nil, -1
	frame, err := vm.initFrameLocals(proto, protoBaseID, closureOff, constsOff, recv, args, false, value.Undefined())
	if err != nil {
		return err
	}
	// Keep an ordinary function's [[Construct]] return handling, but do not
	// expose its new.target or replace the callee's (possibly lexical) this.
	f = &vm.frames[frameIdx]
	if f.isNew {
		frame.isNew = true
		frame.tailNewObj = f.tailNewObj
		if !frame.tailNewObj.IsObject() {
			frame.tailNewObj = f.newObj
		}
	}
	*f = frame
	return nil
}

// StartCall prepares a top-level call to callable fn with receiver thisVal and args,
// so the host can drive execution via Step() (including async functions, Promises,
// microtasks, and RegisterAsyncHostFunc).
func (vm *VM) StartCall(fn, thisVal value.Value, args ...value.Value) (retErr error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				vm.resetAfterPanic()
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	vm.promiseOOM = false
	vm.clearArrayBatch()
	vm.status = StatusReady
	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.localsBuf = vm.localsBuf[:0]
	vm.trimLocalsBuf(vm.localsLimit())
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.resetMicrotasks()
	vm.pendingHostCalls = vm.pendingHostCalls[:0]
	vm.pendingRejectCheck = vm.pendingRejectCheck[:0]
	vm.topPromiseID = -1
	vm.lastResult = value.Undefined()
	vm.exited = false
	vm.exitCode = 0

	var err error
	fn, thisVal, callArgs, err := vm.unwrapBoundCall(fn, thisVal, args)
	if err != nil {
		return err
	}

	uFn := vm.pinVal(&fn)
	defer uFn()
	uThis := vm.pinVal(&thisVal)
	defer uThis()
	if len(callArgs) > 0 {
		savedVals := len(vm.pinnedVals)
		for i := range callArgs {
			vm.pinnedVals = append(vm.pinnedVals, &callArgs[i])
		}
		defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()
	}

	if !fn.IsObject() {
		errObj, err := vm.newErrorObject("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(fn)))
		if err != nil {
			return err
		}
		return vm.makeRuntimeError(errObj)
	}

	off := fn.RefOffset()
	kind := vm.arena.CellKindOf(off)
	if kind == arena.KindClosure {
		tmplOff, _, _ := vm.arena.ClosureHandles(off)
		protoID := vm.arena.CellFlagsOf(tmplOff)
		proto := vm.protoByID(uint32(protoID))
		if proto.IsClassCtor {
			name := proto.Name
			if name == "" {
				name = "<anonymous>"
			}
			errObj, err := vm.newErrorObject("TypeError", fmt.Sprintf("Class constructor %s cannot be invoked without 'new'", name))
			if err != nil {
				return err
			}
			return vm.makeRuntimeError(errObj)
		}
		_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
		protoBaseID := uint32(protoID) - proto.ProtoID

		if proto.IsAsync && proto.IsGenerator {
			res, err := vm.startAsyncGeneratorCall(proto, protoID, protoBaseID, off, constsOff, thisVal, callArgs)
			if err != nil {
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					return vm.makeRuntimeError(sig.val)
				}
				return err
			}
			vm.lastResult = res
			return nil
		}
		if proto.IsAsync {
			pid, err := vm.startAsyncFrame(proto, protoID, protoBaseID, off, constsOff, thisVal, callArgs)
			if err != nil {
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					return vm.makeRuntimeError(sig.val)
				}
				return err
			}
			vm.topPromiseID = pid
			return nil
		}
		if proto.IsGenerator {
			res, err := vm.startGeneratorCall(proto, protoID, protoBaseID, off, constsOff, thisVal, callArgs)
			if err != nil {
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					return vm.makeRuntimeError(sig.val)
				}
				return err
			}
			vm.lastResult = res
			return nil
		}
		frame, err := vm.initFrame(proto, protoBaseID, off, constsOff, thisVal, callArgs, false, value.Undefined())
		if err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return vm.makeRuntimeError(sig.val)
			}
			return err
		}
		vm.frames = append(vm.frames, frame)
		return nil
	}

	if kind == arena.KindProxy || (kind == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0) {
		res, err := vm.callValue(fn, thisVal, callArgs)
		if err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return vm.makeRuntimeError(sig.val)
			}
			return err
		}
		vm.lastResult = res
		if pid, ok := vm.getPromiseID(res); ok {
			vm.topPromiseID = pid
		}
		return nil
	}

	errObj, err := vm.newErrorObject("TypeError", fmt.Sprintf("%s is not a function", vm.toStringNoAlloc(fn)))
	if err != nil {
		return err
	}
	return vm.makeRuntimeError(errObj)
}

// Call invokes callable fn with receiver thisVal and args synchronously to completion,
// draining microtasks. If the call returns a Promise that settles synchronously or via
// microtasks, Call unwraps and returns its fulfilled value or rejection RuntimeError.
// If the returned Promise remains pending, Call returns the Promise value itself.
func (vm *VM) Call(fn, thisVal value.Value, args ...value.Value) (retVal value.Value, retErr error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		savedFrames := len(vm.frames)
		saved := vm.executionBoundary(savedFrames)
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				if savedFrames != 0 {
					saved.restore(vm)
				} else {
					vm.resetAfterPanic()
				}
				retVal = value.Undefined()
				retErr = libcm.NewInternalPanicError(r)
			}
		}()
	}
	if len(vm.frames) > 0 {
		// Re-entrant call from inside a synchronous host function: preserve outer frames.
		uFn := vm.pinVal(&fn)
		defer uFn()
		uThis := vm.pinVal(&thisVal)
		defer uThis()
		var callArgs []value.Value
		if len(args) > 0 {
			callArgs = make([]value.Value, len(args))
			copy(callArgs, args)
			savedVals := len(vm.pinnedVals)
			for i := range callArgs {
				vm.pinnedVals = append(vm.pinnedVals, &callArgs[i])
			}
			defer func() { vm.pinnedVals = vm.pinnedVals[:savedVals] }()
		}
		saved := vm.executionBoundary(len(vm.frames))
		res, err := vm.callValue(fn, thisVal, callArgs)
		if err != nil {
			if len(vm.frames) > saved.frames || len(vm.stack) != saved.stack || len(vm.tryStack) != saved.tries {
				saved.restore(vm)
			}
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return value.Undefined(), vm.makeRuntimeError(sig.val)
			}
			return value.Undefined(), err
		}
		return res, nil
	}

	if err := vm.StartCall(fn, thisVal, args...); err != nil {
		return value.Undefined(), err
	}
	st, val, err := vm.Step()
	if err != nil {
		if errors.Is(err, libcm.ErrDeadlock) {
			if pr := vm.promiseAt(vm.topPromiseID); pr != nil && pr.objOff != arena.NullOffset {
				return value.ObjectRef(pr.objOff), nil
			}
		}
		return value.Undefined(), err
	}
	if st == StatusIdle {
		if pr := vm.promiseAt(vm.topPromiseID); pr != nil && pr.objOff != arena.NullOffset {
			return value.ObjectRef(pr.objOff), nil
		}
		return vm.lastResult, nil
	}
	if state, res, ok := vm.PromiseInfo(val); ok {
		switch state {
		case PromiseFulfilled:
			return res, nil
		case PromiseRejected:
			if pid, ok := vm.getPromiseID(val); ok {
				vm.promiseAt(pid).handled = true
			}
			return value.Undefined(), vm.makeRuntimeError(res)
		default:
			return val, nil
		}
	}
	return val, nil
}

func (vm *VM) canReclaimSuspendedFrames() bool {
	if len(vm.pendingHostCalls) != 0 || vm.hasPendingMicrotasks() {
		return false
	}
	for _, sf := range vm.suspended {
		if sf != nil && sf.State != SuspendCompleted {
			return false
		}
	}
	return true
}

func (vm *VM) canReclaimAsyncTables() bool {
	if !vm.canReclaimSuspendedFrames() {
		return false
	}
	for _, m := range vm.modules {
		if m != nil && m.topLevelPromiseID >= 0 {
			return false
		}
	}
	for _, pr := range vm.promises {
		if pr != nil && (pr.state == promisePending || pr.objOff != arena.NullOffset) {
			return false
		}
	}
	return true
}

func (vm *VM) startUnitCached(cu cachedUnit) (uint16, bool, error) {
	unit := cu.unit
	vm.promiseOOM = false
	vm.clearArrayBatch()
	vm.status = StatusReady
	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.localsBuf = vm.localsBuf[:0]
	vm.trimLocalsBuf(vm.localsLimit())
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.resetMicrotasks()
	vm.pendingHostCalls = vm.pendingHostCalls[:0]
	vm.pendingRejectCheck = vm.pendingRejectCheck[:0]
	vm.topPromiseID = -1
	vm.lastResult = value.Undefined()
	vm.exited = false
	vm.exitCode = 0

	// Reclaim completed promise and suspended-frame metadata when no pending
	// async operations or active generators remain, preventing unbounded growth
	// across repeated warm Eval() calls on a reused VM.
	if (len(vm.suspended) > 0 || cap(vm.suspended) > retainedSuspendedCap) && vm.canReclaimSuspendedFrames() {
		vm.resetSuspendedFrames()
	}
	if len(vm.promises) > 0 && vm.canReclaimAsyncTables() {
		vm.clearPromiseRecords()
	}

	if unit == nil || unit.Main == nil {
		vm.scriptProtoBase = uint32(vm.protoCount())
		return 0, false, nil
	}

	var protoID uint16
	if cu.registered && int(cu.protoID) < vm.protoCount() && vm.protoByID(uint32(cu.protoID)) == unit.Main && vm.getTemplateOff(cu.protoID) != arena.NullOffset {
		protoID = cu.protoID
		vm.scriptProtoBase = uint32(protoID)
	} else {
		vm.scriptProtoBase = uint32(vm.protoCount())
		var err error
		protoID, err = vm.registerProtoTree(unit.Main)
		if err != nil {
			return 0, false, err
		}
	}
	tmplOff := vm.getTemplateOff(protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	po := len(vm.pinOffs)
	hasConsts := constsOff != arena.NullOffset
	if hasConsts {
		vm.pinOffs = append(vm.pinOffs, constsOff)
		defer vm.popPinOffs(po)
	}
	protoBaseID := uint32(protoID) - unit.Main.ProtoID
	if unit.Filename != "" && unit.Main.ModuleID != unit.Filename {
		vm.setProtoBaseModuleID(protoBaseID, unit.Filename)
	}

	if unit.Module != nil {
		if hasConsts {
			constsOff = vm.pinOffs[po]
		}
		evalPID, err := vm.prepareEntryModule(unit, protoID, protoBaseID, constsOff)
		if err != nil {
			return protoID, true, err
		}
		vm.topPromiseID = evalPID
		return protoID, true, nil
	}

	if unit.Mode == compiler.ModeScript && len(unit.Main.GlobalLex) > 0 {
		if err := vm.checkGlobalLexDecls(unit.Main.GlobalLex); err != nil {
			var sig jsThrowSignal
			if errors.As(err, &sig) {
				return protoID, true, vm.makeRuntimeError(sig.val)
			}
			return protoID, true, err
		}
	}

	topThis := value.ObjectRef(vm.arena.GetRoot(arena.RootGlobalObject))
	if hasConsts {
		constsOff = vm.pinOffs[po]
	}

	if unit.Main.IsAsync {
		pid, err := vm.startAsyncFrame(unit.Main, protoID, protoBaseID, arena.NullOffset, constsOff, topThis, nil)
		if err != nil {
			return protoID, true, err
		}
		vm.topPromiseID = pid
		return protoID, true, nil
	}

	frame, err := vm.initFrame(unit.Main, protoBaseID, arena.NullOffset, constsOff, topThis, nil, false, value.Undefined())
	if err != nil {
		return protoID, true, err
	}
	vm.frames = append(vm.frames, frame)
	return protoID, true, nil
}

// Step advances VM execution through active frames and queued microtasks until:
//   - StatusDone: execution completed (or exited cleanly via exit(), or failed with err).
//     For ModeAsyncFunction, once the top-level Promise settles, Step returns StatusDone
//     even if detached background host calls remain; inspect HasPendingHostCalls() to check.
//   - StatusIdle: execution is paused waiting on >= 1 PendingHostCalls (safe for snapshots)
//   - StatusOutOfFuel / StatusOutOfMemory: execution hit a hard resource limit
func (vm *VM) Step() (st Status, val value.Value, err error) {
	if !vm.cfg.PanicRecoveryDisabledFast() {
		defer func() {
			if r := recover(); r != nil {
				if vm.cfg.PanicRecoveryDisabled() {
					panic(r)
				}
				vm.resetAfterPanic()
				st = StatusDone
				val = value.Undefined()
				err = libcm.NewInternalPanicError(r)
			}
			vm.status = st
		}()
	} else {
		defer func() { vm.status = st }()
	}
	vm.status = StatusRunning
	if vm.exited {
		return StatusDone, value.Undefined(), nil
	}
	if vm.interrupted.Load() {
		return StatusInterrupted, value.Undefined(), vm.interruptErr()
	}

	if len(vm.frames) > 0 {
		res, err := vm.runLoop(0)
		if err != nil {
			var es exitSignal
			if errors.As(err, &es) {
				vm.clearActiveExecution()
				return StatusDone, value.Undefined(), nil
			}
			if errors.Is(err, libcm.ErrInterrupted) {
				return StatusInterrupted, value.Undefined(), err
			}
			if errors.Is(err, libcm.ErrOutOfFuel) {
				return StatusOutOfFuel, value.Undefined(), libcm.ErrOutOfFuel
			}
			if errors.Is(err, libcm.ErrOutOfMemory) {
				vm.clearActiveExecution()
				vm.clearUnitCache()
				return StatusOutOfMemory, value.Undefined(), libcm.ErrOutOfMemory
			}
			var settled asyncSettledSignal
			if !errors.As(err, &settled) {
				var sig jsThrowSignal
				if errors.As(err, &sig) {
					return StatusDone, value.Undefined(), vm.makeRuntimeError(sig.val)
				}
				return StatusDone, value.Undefined(), err
			}
		} else if vm.topPromiseID < 0 {
			vm.lastResult = res
		}
	}

	if err := vm.drainMicrotasks(); err != nil {
		var es exitSignal
		if errors.As(err, &es) {
			vm.clearActiveExecution()
			return StatusDone, value.Undefined(), nil
		}
		if errors.Is(err, libcm.ErrInterrupted) {
			return StatusInterrupted, value.Undefined(), err
		}
		if errors.Is(err, libcm.ErrOutOfFuel) {
			return StatusOutOfFuel, value.Undefined(), libcm.ErrOutOfFuel
		}
		if errors.Is(err, libcm.ErrOutOfMemory) {
			vm.clearActiveExecution()
			vm.clearUnitCache()
			return StatusOutOfMemory, value.Undefined(), libcm.ErrOutOfMemory
		}
		return StatusDone, value.Undefined(), err
	}

	if vm.topPromiseID >= 0 {
		pr := vm.promiseAt(vm.topPromiseID)
		switch pr.state {
		case promiseFulfilled:
			return StatusDone, pr.result, nil
		case promiseRejected:
			pr.handled = true // the rejection is delivered to the caller
			return StatusDone, value.Undefined(), vm.makeRuntimeError(pr.result)
		default:
			if len(vm.pendingHostCalls) > 0 {
				if err := vm.assertIdleInvariant(); err != nil {
					return StatusDone, value.Undefined(), err
				}
				return StatusIdle, value.Undefined(), nil
			}
			return StatusDone, value.Undefined(), libcm.ErrDeadlock
		}
	}

	if len(vm.pendingHostCalls) > 0 {
		if err := vm.assertIdleInvariant(); err != nil {
			return StatusDone, value.Undefined(), err
		}
		return StatusIdle, value.Undefined(), nil
	}
	return StatusDone, vm.lastResult, nil
}

// RunAsync compiles src and executes one Step() turn (convenience for Start + Step).
func (vm *VM) RunAsync(src string, opts compiler.CompileOptions) (Status, value.Value, error) {
	if err := vm.Start(src, opts); err != nil {
		return StatusDone, value.Undefined(), err
	}
	return vm.Step()
}

func (vm *VM) clearActiveExecution() {
	vm.clearArrayBatch()
	clear(vm.frames)
	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.localsBuf = vm.localsBuf[:0]
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.resetMicrotasks()
	vm.pendingHostCalls = vm.pendingHostCalls[:0]
}

// assertIdleInvariant enforces the Phase 5 snapshot safety invariant at StatusIdle:
// no Go-side temporary GC pins and zero active runLoop nesting.
func (vm *VM) assertIdleInvariant() error {
	if len(vm.pinnedVals) != 0 || len(vm.pinnedOffs) != 0 || len(vm.pinVals) != 0 || len(vm.pinOffs) != 0 || vm.nestingDepth != 0 {
		return fmt.Errorf("libcm: idle-point invariant violated (pinnedVals=%d pinnedOffs=%d pinVals=%d pinOffs=%d nestingDepth=%d)",
			len(vm.pinnedVals), len(vm.pinnedOffs), len(vm.pinVals), len(vm.pinOffs), vm.nestingDepth)
	}
	return nil
}

// ---- Public Arena / Object Helpers for Package host ----

// SetGlobal sets property name on the global object.
func (vm *VM) SetGlobal(name string, val value.Value) error {
	return vm.objectSetName(vm.arena.GetRoot(arena.RootGlobalObject), name, val)
}

// GetGlobal retrieves property name from the global object.
func (vm *VM) GetGlobal(name string) (value.Value, bool) {
	return vm.objectGetName(vm.arena.GetRoot(arena.RootGlobalObject), name)
}

// NewObject allocates a plain JS object inheriting from Object.prototype.
func (vm *VM) NewObject() (value.Value, error) {
	off, err := vm.allocObject(vm.arena.GetRoot(arena.RootObjectProto))
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

// NewArray allocates a JS Array with initial capacity hint.
func (vm *VM) NewArray(capHint uint32) (value.Value, error) {
	off, err := vm.allocArray(capHint)
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

// NewString allocates a JS String in the arena.
func (vm *VM) NewString(s string) (value.Value, error) {
	off, err := vm.allocString(s)
	if err != nil {
		return value.Undefined(), err
	}
	return value.StringRef(off), nil
}

// ObjectSet sets own property key on a JS object.
func (vm *VM) ObjectSet(obj value.Value, key string, val value.Value) error {
	if !obj.IsObject() || vm.arena.CellKindOf(obj.RefOffset()) != arena.KindObject {
		return fmt.Errorf("libcm: ObjectSet target is not an object")
	}
	return vm.objectSetName(obj.RefOffset(), key, val)
}

// ObjectGet retrieves own property key from a JS object.
func (vm *VM) ObjectGet(obj value.Value, key string) (value.Value, bool) {
	if !obj.IsObject() || vm.arena.CellKindOf(obj.RefOffset()) != arena.KindObject {
		return value.Undefined(), false
	}
	return vm.objectGetName(obj.RefOffset(), key)
}

// ArrayPush appends val to a JS Array.
func (vm *VM) ArrayPush(arr value.Value, val value.Value) error {
	if !arr.IsObject() || vm.arena.CellKindOf(arr.RefOffset()) != arena.KindArray {
		return fmt.Errorf("libcm: ArrayPush target is not an array")
	}
	_, err := vm.arrayPush(arr.RefOffset(), val)
	return err
}

// ThrowError returns a guest-catchable JS Error signal.
func (vm *VM) ThrowError(msg string) error {
	return vm.throwNewError("Error", msg)
}

// ThrowTypeError returns a guest-catchable JS TypeError signal.
func (vm *VM) ThrowTypeError(msg string) error {
	return vm.throwNewError("TypeError", msg)
}

// ThrowRangeError returns a guest-catchable JS RangeError signal.
func (vm *VM) ThrowRangeError(msg string) error {
	return vm.throwNewError("RangeError", msg)
}

// ToString converts a Value to its JS string representation without allocating in the arena.
func (vm *VM) ToString(v value.Value) string {
	return vm.toStringNoAlloc(v)
}

// ToStringValue converts a Value to its JS string representation using ECMAScript
// ToString semantics (invoking Symbol.toPrimitive, toString, and valueOf when applicable).
func (vm *VM) ToStringValue(v value.Value) (string, error) {
	return vm.toStringVal(v)
}

// FormatDiagnostic converts a Value to a human-readable diagnostic string for host
// harnesses and error reporting without failing on Symbols or plain error-like objects.
func (vm *VM) FormatDiagnostic(v value.Value) string {
	if !v.IsObject() {
		return vm.toStringNoAlloc(v)
	}
	uV := vm.pinVal(&v)
	defer uV()
	if s, err := vm.toStringVal(v); err == nil && s != "" && s != "[object Object]" {
		return s
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject {
		name := ""
		if nv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.name); ok && !nv.IsUndefined() {
			name = vm.toStringNoAlloc(nv)
		}
		msg := ""
		if mv, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.message); ok && !mv.IsUndefined() {
			msg = vm.toStringNoAlloc(mv)
		}
		if name != "" || msg != "" {
			if name == "" {
				return msg
			}
			if msg == "" {
				return name
			}
			return name + ": " + msg
		}
		if ctor, _, ok := vm.lookupProtoChainEntry(off, vm.atoms.constructor); ok && ctor.IsObject() {
			if cn, _, ok := vm.lookupProtoChainEntry(ctor.RefOffset(), vm.atoms.name); ok && !cn.IsUndefined() {
				if ctorName := vm.toStringNoAlloc(cn); ctorName != "" && ctorName != "Object" {
					return ctorName
				}
			}
		}
	}
	return vm.toStringNoAlloc(v)
}

// PinVal temporarily pins a Go-held Value across allocations/GC.
func (vm *VM) PinVal(p *value.Value) func() {
	return vm.pinVal(p)
}

// PinOff temporarily pins a Go-held arena offset across allocations/GC.
func (vm *VM) PinOff(p *uint32) func() {
	return vm.pinOff(p)
}

// IsInternalKey reports whether a property key is an internal VM slot.
func IsInternalKey(k string) bool {
	return isInternalKey(k)
}

// IsCallable reports whether v is a JS closure or native function.
func (vm *VM) IsCallable(v value.Value) bool {
	return vm.isCallable(v)
}

// IsDate reports whether v is a Date object and returns its ISO string if so.
func (vm *VM) DateToISO(v value.Value) (string, bool, error) {
	if !v.IsObject() {
		return "", false, nil
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindObject && (vm.arena.CellFlagsOf(off)&objFlagDate) != 0 {
		s, err := vm.dateToISOString(off)
		return s, true, err
	}
	return "", false, nil
}

// RegExpParts reports whether v is a RegExp object and returns its pattern and flags.
func (vm *VM) RegExpParts(v value.Value) (pattern, flags string, ok bool) {
	if !v.IsObject() {
		return "", "", false
	}
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) != arena.KindObject || (vm.arena.CellFlagsOf(off)&objFlagRegExp) == 0 {
		return "", "", false
	}
	if srcVal, found := vm.arena.ObjectGet(off, vm.atoms.slotRegexSource); found && srcVal.IsString() {
		pattern = vm.arena.ReadString(srcVal.RefOffset())
	}
	if flVal, found := vm.arena.ObjectGet(off, vm.atoms.slotRegexFlags); found && flVal.IsString() {
		flags = vm.arena.ReadString(flVal.RefOffset())
	}
	return pattern, flags, true
}

// IsArray reports whether v is a JS Array object.
func (vm *VM) IsArray(v value.Value) bool {
	return v.IsObject() && vm.arena.CellKindOf(v.RefOffset()) == arena.KindArray
}

func (vm *VM) objectArrayKeysInternal(off uint32, enumerableOnly bool, limit int, hasLimit bool) ([]string, bool) {
	denseLen := vm.arena.ArrayDenseLen(off)
	if vm.arena.ArrayPropTable(off) == arena.NullOffset {
		initCap := int(denseLen)
		if !enumerableOnly {
			initCap++
		}
		if hasLimit && initCap > limit+1 {
			initCap = limit + 1
		}
		if initCap > 1024 {
			initCap = 1024
		}
		out := make([]string, 0, initCap)
		for i := uint32(0); i < denseLen; i++ {
			if _, has := vm.arena.ArrayHasDenseElem(off, i); !has {
				continue
			}
			_ = vm.chargeFuel(1)
			out = append(out, strconv.FormatUint(uint64(i), 10))
			if hasLimit && len(out) > limit {
				return out, true
			}
		}
		if !enumerableOnly {
			out = append(out, "length")
			if hasLimit && len(out) > limit {
				return out, true
			}
		}
		return out, false
	}

	var propKeys []uint32
	if enumerableOnly {
		propKeys = vm.arena.ObjectKeysEnumerable(off)
	} else {
		propKeys = vm.arena.ObjectKeys(off)
	}
	idxCap := min(int(denseLen)+len(propKeys), 1024)
	idxSet := make(map[uint32]struct{}, idxCap)
	indices := make([]uint32, 0, idxCap)
	for i := uint32(0); i < denseLen; i++ {
		if _, has := vm.arena.ArrayHasDenseElem(off, i); !has {
			continue
		}
		_ = vm.chargeFuel(1)
		idxSet[i] = struct{}{}
		indices = append(indices, i)
	}
	var nonIdx []string
	for _, k := range propKeys {
		ks := vm.arena.ReadString(k)
		if isInternalKey(ks) {
			continue
		}
		_ = vm.chargeFuel(1)
		idx, ok := parseArrayIndex(ks)
		if !ok {
			nonIdx = append(nonIdx, ks)
			continue
		}
		if _, seen := idxSet[idx]; !seen {
			idxSet[idx] = struct{}{}
			indices = append(indices, idx)
		}
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	initCap := len(indices) + len(nonIdx)
	if !enumerableOnly {
		initCap++
	}
	if hasLimit && initCap > limit+1 {
		initCap = limit + 1
	}
	if initCap > 1024 {
		initCap = 1024
	}
	out := make([]string, 0, initCap)
	for _, idx := range indices {
		out = append(out, strconv.FormatUint(uint64(idx), 10))
		if hasLimit && len(out) > limit {
			return out, true
		}
	}
	if !enumerableOnly {
		out = append(out, "length")
		if hasLimit && len(out) > limit {
			return out, true
		}
	}
	for _, ks := range nonIdx {
		out = append(out, ks)
		if hasLimit && len(out) > limit {
			return out, true
		}
	}
	return out, false
}

func (vm *VM) objectKeysInternal(v value.Value, enumerableOnly bool, limit int, hasLimit bool) ([]string, bool) {
	if !v.IsObject() {
		return nil, false
	}
	off := v.RefOffset()
	ck := vm.arena.CellKindOf(off)
	if ck == arena.KindArray {
		return vm.objectArrayKeysInternal(off, enumerableOnly, limit, hasLimit)
	}
	if ck != arena.KindObject && ck != arena.KindClosure {
		return nil, false
	}
	var atoms []uint32
	if hasLimit && limit >= 0 {
		if enumerableOnly {
			atoms = vm.arena.ObjectKeysEnumerableLimited(off, limit, true)
		} else {
			atoms = vm.arena.ObjectKeysLimited(off, limit, true)
		}
	} else {
		if enumerableOnly {
			atoms = vm.arena.ObjectKeysEnumerable(off)
		} else {
			atoms = vm.arena.ObjectKeys(off)
		}
	}
	initCap := len(atoms)
	if hasLimit && initCap > limit+1 {
		initCap = limit + 1
	}
	out := make([]string, 0, initCap)
	for _, k := range atoms {
		s := vm.arena.ReadString(k)
		if isInternalKey(s) {
			continue
		}
		out = append(out, s)
		if hasLimit && len(out) > limit {
			return out, true
		}
	}
	return out, false
}

// ObjectKeys returns the own enumerable non-internal string property keys of v
// in insertion order (matching Object.keys). Returns nil for non-objects.
func (vm *VM) ObjectKeys(v value.Value) []string {
	keys, _ := vm.objectKeysInternal(v, true, 0, false)
	return keys
}

// ObjectKeysLimited returns the own enumerable non-internal string property keys
// of v in insertion order, stopping enumeration as soon as len(keys) > limit and
// reporting exceeded=true. Returns nil, false for non-objects.
func (vm *VM) ObjectKeysLimited(v value.Value, limit int) (keys []string, exceeded bool) {
	if limit < 0 {
		limit = 0
	}
	return vm.objectKeysInternal(v, true, limit, true)
}

// ObjectOwnKeys returns all own non-internal string property keys of v
// (including non-enumerable properties, matching Object.getOwnPropertyNames).
// Returns nil for non-objects.
func (vm *VM) ObjectOwnKeys(v value.Value) []string {
	keys, _ := vm.objectKeysInternal(v, false, 0, false)
	return keys
}

// ObjectHasOwn reports whether v has an own property named key.
func (vm *VM) ObjectHasOwn(v value.Value, key string) bool {
	if !v.IsObject() {
		return false
	}
	off := v.RefOffset()
	ck := vm.arena.CellKindOf(off)
	if ck == arena.KindArray {
		if key == "length" {
			return true
		}
		idx, err := strconv.ParseUint(key, 10, 32)
		if err != nil || strconv.FormatUint(idx, 10) != key {
			return false
		}
		return uint32(idx) < vm.arena.ArrayLen(off) && !vm.arena.ArrayGet(off, uint32(idx)).IsHole()
	}
	if ck != arena.KindObject && ck != arena.KindClosure {
		return false
	}
	keyAtom, ok := vm.findKeyAtom(key)
	if !ok {
		return false
	}
	return vm.arena.ObjectHas(off, keyAtom)
}

// ObjectDefineProp defines or updates an own data property key on obj with explicit
// writable, enumerable, and configurable attributes.
func (vm *VM) ObjectDefineProp(obj value.Value, key string, val value.Value, writable, enumerable, configurable bool) error {
	if !obj.IsObject() {
		return fmt.Errorf("libcm: ObjectDefineProp target is not an object")
	}
	ck := vm.arena.CellKindOf(obj.RefOffset())
	if ck != arena.KindObject && ck != arena.KindClosure {
		return fmt.Errorf("libcm: ObjectDefineProp target is not an object")
	}
	uObj := vm.pinVal(&obj)
	defer uObj()
	uVal := vm.pinVal(&val)
	defer uVal()

	keyAtom, err := vm.internString(key)
	if err != nil {
		return err
	}
	flags := arena.PropFlagLive
	if writable {
		flags |= arena.PropFlagWritable
	}
	if enumerable {
		flags |= arena.PropFlagEnumerable
	}
	if configurable {
		flags |= arena.PropFlagConfigurable
	}
	return vm.objectDefineProp(obj.RefOffset(), keyAtom, val, flags)
}

// DeleteGlobal deletes an own property named name from the global object.
// Returns true if the property existed and was removed.
func (vm *VM) DeleteGlobal(name string) bool {
	globalOff := vm.arena.GetRoot(arena.RootGlobalObject)
	if globalOff == arena.NullOffset {
		return false
	}
	keyAtom, ok := vm.findKeyAtom(name)
	if !ok {
		return false
	}
	return vm.arena.ObjectDelete(globalOff, keyAtom)
}

func (vm *VM) freezeObject(v value.Value) error {
	if !v.IsObject() {
		return nil
	}
	uV := vm.pinVal(&v)
	off := v.RefOffset()
	if vm.arena.CellKindOf(off) == arena.KindClosure || (vm.arena.CellFlagsOf(off)&objFlagNativeFn) != 0 {
		var err error
		off, err = vm.ensureClosureMeta(off)
		if err != nil {
			uV()
			return err
		}
	}
	uV()
	vm.arena.SetCellFlags(off, vm.arena.CellFlagsOf(off)|objFlagFrozen)
	return nil
}

// FreezeObject freezes a JS object, array, or function using the exact semantics of Object.freeze.
func (vm *VM) FreezeObject(v value.Value) {
	if !v.IsObject() {
		return
	}
	uV := vm.pinVal(&v)
	err := vm.freezeObject(v)
	uV()
	if err != nil {
		vm.arena.SetCellFlags(v.RefOffset(), vm.arena.CellFlagsOf(v.RefOffset())|objFlagFrozen)
	}
}

// PromiseState represents the settlement state of a JS Promise.
type PromiseState uint8

const (
	PromisePending   PromiseState = PromiseState(promisePending)
	PromiseFulfilled PromiseState = PromiseState(promiseFulfilled)
	PromiseRejected  PromiseState = PromiseState(promiseRejected)
)

// PromiseInfo reports whether v is a JS Promise and returns its state and settled value/reason.
// When state is PromisePending, result is value.Undefined().
func (vm *VM) PromiseInfo(v value.Value) (state PromiseState, result value.Value, ok bool) {
	pid, isP := vm.getPromiseID(v)
	if !isP {
		return 0, value.Undefined(), false
	}
	pr := vm.promiseAt(pid)
	if pr == nil {
		return 0, value.Undefined(), false
	}
	if pr.state == promisePending {
		return PromisePending, value.Undefined(), true
	}
	return PromiseState(pr.state), pr.result, true
}
