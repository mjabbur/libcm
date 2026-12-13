package vm

import (
	"crypto/sha256"
	"errors"
	"fmt"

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
	StatusIdle        // paused waiting on >= 1 pending async host calls
	StatusOutOfFuel
	StatusOutOfMemory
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
	default:
		return fmt.Sprintf("Status(%d)", uint8(s))
	}
}

// HostFunc is a synchronous @leaf Go host function exposed to guest JS/TS code.
type HostFunc func(vm *VM, args []value.Value) (value.Value, error)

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

// Status returns the current lifecycle status of the VM.
func (vm *VM) Status() Status { return vm.status }

// Exited reports whether the last execution terminated via exit().
func (vm *VM) Exited() bool { return vm.exited }

// ExitCode returns the exit code passed to exit() (default 0).
func (vm *VM) ExitCode() int { return vm.exitCode }

// CollectGC forces a safepoint mark-compact garbage collection cycle.
func (vm *VM) CollectGC() { vm.collectGC() }

// SuspendedFrames returns the current slice of suspended frames (for inspection/snapshots).
func (vm *VM) SuspendedFrames() []*SuspendedFrame { return vm.suspended }

// PendingMicrotaskCount returns the number of queued microtasks.
func (vm *VM) PendingMicrotaskCount() int { return len(vm.microtasks) }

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
		vm.nextHostCallID++
		vm.pendingHostCalls = append(vm.pendingHostCalls, PendingHostCall{
			ID:        vm.nextHostCallID,
			Name:      name,
			Args:      argsCopy,
			PromiseID: pid,
		})
		return pVal, nil
	})
	if err != nil {
		return value.Undefined(), err
	}
	return value.ObjectRef(off), nil
}

// RegisterAsyncHostFunc registers an asynchronous host function as a global variable.
func (vm *VM) RegisterAsyncHostFunc(name string) error {
	v, err := vm.NewAsyncHostFunc(name)
	if err != nil {
		return err
	}
	return vm.SetGlobal(name, v)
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
	return nil
}

// RejectHostCallError rejects the Promise associated with callID with a JS Error
// constructed from err.Error().
func (vm *VM) RejectHostCallError(callID uint32, err error) error {
	msg := "host call failed"
	if err != nil {
		msg = err.Error()
	}
	errObj, allocErr := vm.newErrorObject("Error", msg)
	if allocErr != nil {
		return allocErr
	}
	return vm.RejectHostCall(callID, errObj)
}

// ---- Step-Based Execution & Deadlock Detection ----

// Start compiles src under opts and prepares the initial execution frame.
// Call Step() to advance execution until StatusDone, StatusIdle, StatusOutOfFuel, or StatusOutOfMemory.
func (vm *VM) Start(src string, opts compiler.CompileOptions) error {
	cacheKey := fmt.Sprintf("%d:%s:%s", opts.Mode, opts.Filename, src)
	cu, ok := vm.unitCache[cacheKey]
	if !ok {
		unit, err := compiler.Compile(src, opts)
		if err != nil {
			return err
		}
		cu = cachedUnit{unit: unit}
		vm.unitCache[cacheKey] = cu
	}
	vm.scriptHash = sha256.Sum256([]byte(src))
	vm.scriptMode = opts.Mode
	vm.hasScript = true
	protoID, registered, err := vm.startUnitCached(cu)
	if err != nil {
		return err
	}
	if registered && !cu.registered {
		cu.protoID = protoID
		cu.registered = true
		vm.unitCache[cacheKey] = cu
	}
	return nil
}

func (vm *VM) startUnit(unit *compiler.CompiledUnit) error {
	_, _, err := vm.startUnitCached(cachedUnit{unit: unit})
	return err
}

func (vm *VM) canReclaimAsyncTables() bool {
	if len(vm.pendingHostCalls) != 0 || len(vm.microtasks) != 0 {
		return false
	}
	for _, pr := range vm.promises {
		if pr != nil && pr.state == promisePending {
			return false
		}
	}
	for _, sf := range vm.suspended {
		if sf != nil && sf.State != SuspendCompleted {
			return false
		}
	}
	return true
}

func (vm *VM) startUnitCached(cu cachedUnit) (uint16, bool, error) {
	unit := cu.unit
	vm.status = StatusReady
	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.microtasks = vm.microtasks[:0]
	vm.pendingHostCalls = vm.pendingHostCalls[:0]
	vm.pendingRejectCheck = vm.pendingRejectCheck[:0]
	vm.topPromiseID = -1
	vm.lastResult = value.Undefined()
	vm.exited = false
	vm.exitCode = 0

	// Reclaim completed promise and suspended-frame metadata when no pending
	// async operations or active generators remain, preventing unbounded growth
	// across repeated warm Eval() calls on a reused VM.
	if (len(vm.promises) > 0 || len(vm.suspended) > 0) && vm.canReclaimAsyncTables() {
		clear(vm.promises)
		vm.promises = vm.promises[:0]
		clear(vm.suspended)
		vm.suspended = vm.suspended[:0]
	}

	if unit == nil || unit.Main == nil {
		vm.scriptProtoBase = uint32(len(vm.protos))
		return 0, false, nil
	}
	if unit.Filename != "" && unit.Main.ModuleID == "" {
		setModuleIDTree(unit.Main, unit.Filename)
	}

	var protoID uint16
	if cu.registered && int(cu.protoID) < len(vm.protos) && vm.protos[cu.protoID] == unit.Main && vm.getTemplateOff(cu.protoID) != arena.NullOffset {
		protoID = cu.protoID
		vm.scriptProtoBase = uint32(protoID)
	} else {
		vm.scriptProtoBase = uint32(len(vm.protos))
		var err error
		protoID, err = vm.registerProtoTree(unit.Main)
		if err != nil {
			return 0, false, err
		}
	}
	tmplOff := vm.getTemplateOff(protoID)
	_, _, constsOff, _ := vm.arena.FuncTemplateHandles(tmplOff)
	protoBaseID := uint32(protoID) - unit.Main.ProtoID

	var entryLocals []value.Value
	if unit.Module != nil {
		var err error
		entryLocals, err = vm.prepareEntryModule(unit, protoBaseID, constsOff)
		if err != nil {
			return protoID, true, err
		}
		// Refresh constsOff after module dependency loading/evaluation in case GC ran.
		tmplOff = vm.getTemplateOff(protoID)
		_, _, constsOff, _ = vm.arena.FuncTemplateHandles(tmplOff)
	}

	topThis := value.ObjectRef(vm.arena.GetRoot(arena.RootGlobalObject))
	if unit.Module != nil {
		topThis = value.Undefined()
	}

	if unit.Main.IsAsync {
		savedVals := len(vm.pinnedVals)
		for i := range entryLocals {
			vm.pinnedVals = append(vm.pinnedVals, &entryLocals[i])
		}
		pid, err := vm.startAsyncFrame(unit.Main, protoID, protoBaseID, arena.NullOffset, constsOff, topThis, nil)
		vm.pinnedVals = vm.pinnedVals[:savedVals]
		if err != nil {
			return protoID, true, err
		}
		if entryLocals != nil && len(vm.frames) > 0 {
			vm.frames[len(vm.frames)-1].locals = entryLocals
		}
		vm.topPromiseID = pid
		return protoID, true, nil
	}

	if entryLocals != nil {
		vm.frames = append(vm.frames, callFrame{
			proto:       unit.Main,
			protoBaseID: protoBaseID,
			closureOff:  arena.NullOffset,
			constsOff:   constsOff,
			pc:          0,
			baseSP:      len(vm.stack),
			thisVal:     value.Undefined(),
			locals:      entryLocals,
			suspendID:   -1,
		})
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
	defer func() { vm.status = st }()
	vm.status = StatusRunning
	if vm.exited {
		return StatusDone, value.Undefined(), nil
	}

	if len(vm.frames) > 0 {
		res, err := vm.runLoop(0)
		if err != nil {
			var es exitSignal
			if errors.As(err, &es) {
				vm.clearActiveExecution()
				return StatusDone, value.Undefined(), nil
			}
			if errors.Is(err, libcm.ErrOutOfFuel) {
				return StatusOutOfFuel, value.Undefined(), libcm.ErrOutOfFuel
			}
			if errors.Is(err, libcm.ErrOutOfMemory) {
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
		if errors.Is(err, libcm.ErrOutOfFuel) {
			return StatusOutOfFuel, value.Undefined(), libcm.ErrOutOfFuel
		}
		if errors.Is(err, libcm.ErrOutOfMemory) {
			return StatusOutOfMemory, value.Undefined(), libcm.ErrOutOfMemory
		}
		return StatusDone, value.Undefined(), err
	}

	if vm.topPromiseID >= 0 {
		pr := vm.promises[vm.topPromiseID]
		switch pr.state {
		case promiseFulfilled:
			return StatusDone, pr.result, nil
		case promiseRejected:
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
	vm.frames = vm.frames[:0]
	vm.stack = vm.stack[:0]
	vm.tryStack = vm.tryStack[:0]
	vm.pending = vm.pending[:0]
	vm.microtasks = vm.microtasks[:0]
	vm.pendingHostCalls = vm.pendingHostCalls[:0]
}

// assertIdleInvariant enforces the Phase 5 snapshot safety invariant at StatusIdle:
// no Go-side temporary GC pins and zero active runLoop nesting.
func (vm *VM) assertIdleInvariant() error {
	if len(vm.pinnedVals) != 0 || len(vm.pinnedOffs) != 0 || vm.nestingDepth != 0 {
		return fmt.Errorf("libcm: idle-point invariant violated (pinnedVals=%d pinnedOffs=%d nestingDepth=%d)",
			len(vm.pinnedVals), len(vm.pinnedOffs), vm.nestingDepth)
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
