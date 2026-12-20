// Package compiler implements a single-pass lexer, inline TypeScript type eraser,
// strict-mode JavaScript recursive-descent parser, stack bytecode emitter, and
// deferred variable/upvalue resolver for libcm.
package compiler

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
)

// CompilerABIVersion identifies the compiler codegen & bytecode ISA layout
// included in snapshot ABI fingerprints. Bump whenever codegen semantics or
// bytecode instruction layouts change incompatibly.
const CompilerABIVersion = "libcm-isa-v4"

// CompileMode selects how the top-level source text is compiled.
type CompileMode uint8

const (
	// ModeScript compiles top-level statements and returns the completion value
	// of the last executed expression statement (or undefined if none).
	ModeScript CompileMode = iota

	// ModeAsyncFunction compiles the source as an async function body
	// (supporting top-level await and return, as used by agent codemode scripts).
	ModeAsyncFunction

	// ModeModule compiles the source as an ECMAScript static ES Module
	// (strict mode, top-level `this === undefined`, isolated module scope).
	ModeModule
)

// CompileOptions configures compilation behavior.
type CompileOptions struct {
	// Mode selects script vs async-function body compilation.
	Mode CompileMode

	// Filename is an optional logical source name included in diagnostics.
	Filename string

	// MaxSourceBytes caps the maximum source length in bytes.
	// Zero defaults to libcm.DefaultMaxSourceBytes (4 MiB).
	MaxSourceBytes int
}

// Opcode identifies a single stack-VM bytecode instruction.
type Opcode uint8

const (
	// Constants & literals
	OpPushUndef  Opcode = iota // () -> undef
	OpPushNull                 // () -> null
	OpPushTrue                 // () -> true
	OpPushFalse                // () -> false
	OpPushInt32                // [i32] -> int32
	OpPushConst                // [u16 constIdx] -> const
	OpPushHole                 // () -> hole
	OpNewObject                // () -> {}
	OpNewArray                 // [u16 count] (v0..vN-1) -> array
	OpNewRegExp                // [u16 patIdx, u16 flagsIdx] -> regexp
	OpNewClosure               // [u16 childFuncIdx] -> closure

	// Stack operations
	OpPop  // (a) -> ()
	OpDup  // (a) -> (a, a)
	OpDup2 // (a, b) -> (a, b, a, b)
	OpSwap // (a, b) -> (b, a)
	OpRot3 // (a, b, c) -> (c, a, b)
	OpRot4 // (a, b, c, d) -> (d, a, b, c)

	// Variables & upvalues
	OpGetLocal      // [u16 slot] -> val
	OpSetLocal      // [u16 slot] (val) -> val
	OpInitLocal     // [u16 slot] (val) -> ()
	OpCheckTDZ      // [u16 slot] -> ()
	OpReboxLocal    // [u16 slot] -> () (per-iteration fresh BoxCell for captured for-let)
	OpResetLocal    // [u16 slot] -> () (reset block-scoped lexical local to TDZ / fresh TDZ box)
	OpGetUpvalue    // [u16 idx] -> val
	OpSetUpvalue    // [u16 idx] (val) -> val
	OpInitUpvalue   // [u16 idx] (val) -> ()
	OpGetGlobal     // [u16 nameIdx] -> val
	OpGetGlobalSoft // [u16 nameIdx] -> val (or undefined if undeclared; for typeof)
	OpSetGlobal     // [u16 nameIdx] (val) -> val
	OpDeclareGlobal // [u16 nameIdx] (val) -> ()

	// Phase-1 unresolved name placeholders (rewritten by resolve.go)
	OpGetName     // [u16 refIdx]
	OpGetNameSoft // [u16 refIdx] (rewritten to OpGetLocal/OpGetUpvalue/OpGetGlobalSoft)
	OpSetName     // [u16 refIdx]
	OpInitName    // [u16 refIdx]

	// Properties & elements
	OpGetProp      // [u16 nameIdx] (obj) -> val
	OpSetProp      // [u16 nameIdx] (obj, val) -> val
	OpGetElem      // (obj, key) -> val
	OpSetElem      // (obj, key, val) -> val
	OpDeleteProp   // [u16 nameIdx] (obj) -> bool
	OpDeleteElem   // (obj, key) -> bool
	OpGetPropOpt   // [u16 nameIdx] (obj) -> val
	OpGetElemOpt   // (obj, key) -> val
	OpArrayPush    // (arr, val) -> arr
	OpArraySpread  // (arr, iter) -> arr
	OpObjectSpread // (obj, src) -> obj
	OpDefineMethod // [u16 nameIdx] (obj, fn) -> obj

	// Arithmetic, bitwise, comparison, logical
	OpAdd
	OpSub
	OpMul
	OpDiv
	OpMod
	OpExp
	OpNeg
	OpPos
	OpNot
	OpBitNot
	OpBitAnd
	OpBitOr
	OpBitXor
	OpShl
	OpShr
	OpUShr
	OpEq
	OpNeq
	OpStrictEq
	OpStrictNeq
	OpLt
	OpLte
	OpGt
	OpGte
	OpTypeof
	OpInstanceof
	OpIn
	OpVoid

	// Control flow & exceptions
	OpJump             // [i32 relOffset]
	OpJumpIfFalse      // [i32 relOffset] (cond) -> ()
	OpJumpIfTrue       // [i32 relOffset] (cond) -> ()
	OpJumpIfNullish    // [i32 relOffset] (val) -> ()
	OpJumpIfNotNullish // [i32 relOffset] (val) -> ()
	OpPushTry          // [i32 catchRelOffset, i32 finallyRelOffset] (0 = absent)
	OpPopTry           // () -> ()
	OpThrow            // (err) -> !
	OpEndFinally       // [i32 finallyRelOffset] () -> ()
	OpUnwindJump       // [u16 tryCount, u16 stackPops, i32 relOffset] -> !
	OpPopPending       // [i32 finallyRelOffset] () -> ()
	OpReturn           // (val) -> !
	OpReturnUndef      // () -> !

	// Calls & iterators
	OpCall       // [u16 argc] (callee, arg0..argN-1) -> res
	OpCallMethod // [u16 nameIdx, u16 argc] (obj, arg0..argN-1) -> res
	OpCallSpread // (callee, thisVal, argsArr) -> res
	OpNew        // [u16 argc] (ctor, arg0..argN-1) -> obj
	OpGetIter    // (iterable) -> iter
	OpIterNext   // (iter) -> (val, done)
	OpForInInit  // (obj) -> iter
	OpForInNext  // (iter) -> (key, done)

	// Coroutines & async
	OpAwait     // (promise) -> val
	OpYield     // (val) -> sent
	OpYieldStar // (iterable) -> res

	// Phase A1: Descriptors, Accessors, Classes, Super & Private Members
	OpDefineProp         // [u16 flags] (obj, key, val) -> obj
	OpDefineAccessor     // [u16 flags] (obj, key, fn) -> obj (bit0=isSetter, bit1=enumerable)
	OpSetupClass         // [u16 flags] (ctor, [super]) -> (ctor, proto) (bit0=hasSuper)
	OpCallWithThis       // [u16 argc] (callee, thisVal, arg0..argN-1) -> res
	OpSuperCall          // [u16 argc] (arg0..argN-1) -> newThis
	OpSuperCallSpread    // (argsArr) -> newThis
	OpSuperGetProp       // [u16 nameIdx] (homeObj, receiver) -> val
	OpSuperGetElem       // (homeObj, receiver, key) -> val
	OpSuperSetProp       // [u16 nameIdx] (homeObj, receiver, val) -> val
	OpSuperSetElem       // (homeObj, receiver, key, val) -> val
	OpNewPrivateSym      // [u16 nameIdx] () -> privSym
	OpDefinePrivateField // [u16 flags] (obj, privSym, val) -> () (bit0=writable)
	OpGetPrivate         // (obj, privSym) -> val
	OpSetPrivate         // (obj, privSym, val) -> val
	OpHasPrivate         // (privSym, obj) -> bool

	// Phase A2: Async iterators (for await..of)
	OpGetAsyncIter  // (iterable) -> asyncIter
	OpAsyncIterNext // (asyncIter) -> nextPromise
	OpIterResult    // (resultObj) -> (val, done)

	// Phase A3.2: Well-known Symbol conversions & Dynamic ES import()
	OpToString      // (val) -> string (invokes ToPrimitive("string"), throws on Symbol)
	OpImportDynamic // (specifier, options) -> promise
	OpImportMeta    // () -> import.meta object for current module

	// Wave 3C: Generator synchronous param-init boundary & destructuring helpers
	OpGenStart        // () -> () (marks end of generator/async-generator parameter initialization)
	OpIterClose       // (iter) -> () (ES262 IteratorClose normal completion)
	OpIterCloseAbrupt // (iter) -> () (ES262 IteratorClose abrupt completion; suppresses return() throws)
	OpSetFuncName     // [u16 nameConstIdx] (val) -> val (SetFunctionName for anonymous function/class defs)
	OpObjectRest      // (srcObj, exclKeysArr) -> restObj (ES262 CopyDataProperties excluding keys)
	OpRequireObj      // (val) -> val (ES262 RequireObjectCoercible: throws TypeError on null/undefined)

	// Wave 3D: Tagged templates & destructuring property key
	OpBuildTemplate // [u16 constSlotIdx, u16 segCount] (cooked0, raw0, ...) -> tplObj
	OpToPropertyKey // (val) -> string/symbol key via ToPropertyKey

	// Wave 4D: Spread new, new.target, delete super, ToPropertyKey-once elem, numeric update
	OpNewSpread       // (ctor, argsArr) -> obj
	OpNewTarget       // () -> newTarget
	OpThrowRefErr     // () -> throws ReferenceError (unsupported reference to super)
	OpGetElemKeep     // (obj, rawKey) -> (obj, propKey, val)
	OpToNumeric       // (val) -> number/bigint (via ToNumeric)
	OpUnitInc         // (numeric) -> numeric + 1
	OpUnitDec         // (numeric) -> numeric - 1
	OpCopyParamVars   // () -> () (copies shadowed param slots into body var scope)
	OpSetFuncNameKey  // (key, val) -> (key, val) (SetFunctionName from runtime property key)
	OpSetProto        // (obj, val) -> obj (sets [[Prototype]] if val is Object or Null)
	OpSetConstLocal   // [u16 slot] (val) -> throws ReferenceError if TDZ else TypeError
	OpSetConstUpvalue // [u16 idx] (val) -> throws ReferenceError if TDZ else TypeError

	// Perf Wave 2C: Fuel-exact uncaptured-local & numeric loop superinstructions
	OpIncLocalInt32         // [u16 slot] fuses GetLocal+ToNumeric+Dup+UnitInc+SetLocal+Pop+Pop (7 fuel)
	OpLtLocalInt32JumpFalse // [u16 slot, i32 imm, rel32] fuses GetLocal+PushInt32+Lt+JumpIfFalse (4 fuel)
	OpLtLocalLocalJumpFalse // [u16 slotA, u16 slotB, rel32] fuses GetLocal+GetLocal+Lt+JumpIfFalse (4 fuel)
	OpAddLocalInt32         // [u16 slot, i32 imm] fuses GetLocal+PushInt32+Add (3 fuel)
	OpSubLocalInt32         // [u16 slot, i32 imm] fuses GetLocal+PushInt32+Sub (3 fuel)
	OpMulLocalInt32         // [u16 slot, i32 imm] fuses GetLocal+PushInt32+Mul (3 fuel)
	OpBitAndLocalInt32      // [u16 slot, i32 imm] fuses GetLocal+PushInt32+BitAnd (3 fuel)
	OpUShrLocalInt32        // [u16 slot, i32 imm] fuses GetLocal+PushInt32+UShr (3 fuel)
	OpShrLocalInt32         // [u16 slot, i32 imm] fuses GetLocal+PushInt32+Shr (3 fuel)
	OpSetLocalPop           // [u16 slot] fuses SetLocal+Pop (2 fuel)
	OpGetElemMethod         // (obj, key) -> (fn, obj) fuses Dup2+GetElem+Rot3+Pop (4 fuel)
	OpIncLocalInt32Jump     // [u16 slot, rel32] fuses IncLocalInt32+Jump (8 fuel)

	// Wave 3 (Onda 3): import.defer()
	OpImportDefer // (specifier, options) -> promise

	// Phase 2A: import.source()
	OpImportSource // (specifier, options) -> promise

	// Wave 4: Pre-resolved global assignment check & Function.prototype.toString SourceText
	OpNop               // [u16 unused] () -> () (3-byte no-op placeholder)
	OpPreResolveSetName // [u16 refIdx] (rewritten to OpCheckGlobalExists or OpNop)
	OpCheckGlobalExists // [u16 nameIdx] () -> (bool) (records whether global property exists pre-RHS)
	OpSetNameChecked    // [u16 refIdx] (rewritten to OpSetGlobalChecked or OpSetLocal/OpSetUpvalue)
	OpSetGlobalChecked  // [u16 nameIdx] (resolvedBool, val) -> (val) (throws ReferenceError if !resolvedBool)

	// Explicit resource management. Relative operands identify the scope's
	// finally handler, as in OpEndFinally (not an execution jump).
	OpAddDisposableResource // [u16 hint] (resource, capability) -> (resource, capability)
	OpDisposeResources      // [rel32 finally] (capability) -> ()
	OpBeginDisposeAsync     // [rel32 finally] (capability) -> (list, flags, completion)
	OpDisposeNext           // [rel32 finally] (list, flags, completion) -> (state..., awaited, true) or (false)
	OpDisposeRejected       // (list, flags, completion, awaited, reason) -> (list, flags, completion)

	OpEndFinallyOverride // [rel32 supersededFinally] resume this guard's completion instead

	// Tail calls have the same operands as their non-tail counterparts.
	OpTailCall
	OpTailCallMethod
	OpTailCallSpread
	OpTailCallWithThis

	OpDecoratorMetadata        // (super) -> metadata
	OpPublishDecoratorMetadata // (class, metadata) -> ()
	OpApplyDecorators          // [u16 kind/flags] (metadata, key, value, list, factory) -> result
	OpDecoratorAddInitializer  // (state, callback) -> ()
	OpRunDecoratorInitializers // (result, receiver) -> ()
	OpTransformDecoratedValue  // (value, result, receiver) -> value

	opMax
)

// Decorator kinds and flags encoded by OpApplyDecorators.
const (
	DecoratorClass uint16 = iota
	DecoratorMethod
	DecoratorGetter
	DecoratorSetter
	DecoratorField
	DecoratorAutoAccessor

	DecoratorKindMask uint16 = 7
	DecoratorStatic   uint16 = 1 << 3
	DecoratorPrivate  uint16 = 1 << 4
)

// OperandFormat describes the encoded operand layout of an Opcode.
type OperandFormat uint8

const (
	FmtNone        OperandFormat = iota // 0 bytes
	FmtU16                              // 2 bytes: uint16
	FmtI32                              // 4 bytes: int32
	FmtU16U16                           // 4 bytes: uint16, uint16
	FmtRel32                            // 4 bytes: int32 relative jump offset
	FmtRel32x2                          // 8 bytes: int32 catchRel, int32 finallyRel
	FmtU16U16Rel32                      // 8 bytes: uint16 tryCount, uint16 stackPops, int32 relOffset
	FmtU16I32                           // 6 bytes: uint16 slot, int32 imm
	FmtU16Rel32                         // 6 bytes: uint16 slot, int32 relOffset
	FmtU16I32Rel32                      // 10 bytes: uint16 slot, int32 imm, int32 relOffset
)

// OpcodeInfo holds static metadata for an Opcode.
type OpcodeInfo struct {
	Name   string
	Format OperandFormat
}

var opcodeTable = [opMax]OpcodeInfo{
	OpPushUndef:             {"PUSH_UNDEF", FmtNone},
	OpPushNull:              {"PUSH_NULL", FmtNone},
	OpPushTrue:              {"PUSH_TRUE", FmtNone},
	OpPushFalse:             {"PUSH_FALSE", FmtNone},
	OpPushInt32:             {"PUSH_INT32", FmtI32},
	OpPushConst:             {"PUSH_CONST", FmtU16},
	OpPushHole:              {"PUSH_HOLE", FmtNone},
	OpNewObject:             {"NEW_OBJECT", FmtNone},
	OpNewArray:              {"NEW_ARRAY", FmtU16},
	OpNewRegExp:             {"NEW_REGEXP", FmtU16U16},
	OpNewClosure:            {"NEW_CLOSURE", FmtU16},
	OpPop:                   {"POP", FmtNone},
	OpDup:                   {"DUP", FmtNone},
	OpDup2:                  {"DUP2", FmtNone},
	OpSwap:                  {"SWAP", FmtNone},
	OpRot3:                  {"ROT3", FmtNone},
	OpRot4:                  {"ROT4", FmtNone},
	OpGetLocal:              {"GET_LOCAL", FmtU16},
	OpSetLocal:              {"SET_LOCAL", FmtU16},
	OpInitLocal:             {"INIT_LOCAL", FmtU16},
	OpCheckTDZ:              {"CHECK_TDZ", FmtU16},
	OpReboxLocal:            {"REBOX_LOCAL", FmtU16},
	OpResetLocal:            {"RESET_LOCAL", FmtU16},
	OpGetUpvalue:            {"GET_UPVALUE", FmtU16},
	OpSetUpvalue:            {"SET_UPVALUE", FmtU16},
	OpInitUpvalue:           {"INIT_UPVALUE", FmtU16},
	OpGetGlobal:             {"GET_GLOBAL", FmtU16},
	OpGetGlobalSoft:         {"GET_GLOBAL_SOFT", FmtU16},
	OpSetGlobal:             {"SET_GLOBAL", FmtU16},
	OpDeclareGlobal:         {"DECLARE_GLOBAL", FmtU16},
	OpGetName:               {"GET_NAME", FmtU16},
	OpGetNameSoft:           {"GET_NAME_SOFT", FmtU16},
	OpSetName:               {"SET_NAME", FmtU16},
	OpInitName:              {"INIT_NAME", FmtU16},
	OpGetProp:               {"GET_PROP", FmtU16},
	OpSetProp:               {"SET_PROP", FmtU16},
	OpGetElem:               {"GET_ELEM", FmtNone},
	OpSetElem:               {"SET_ELEM", FmtNone},
	OpDeleteProp:            {"DELETE_PROP", FmtU16},
	OpDeleteElem:            {"DELETE_ELEM", FmtNone},
	OpGetPropOpt:            {"GET_PROP_OPT", FmtU16},
	OpGetElemOpt:            {"GET_ELEM_OPT", FmtNone},
	OpArrayPush:             {"ARRAY_PUSH", FmtNone},
	OpArraySpread:           {"ARRAY_SPREAD", FmtNone},
	OpObjectSpread:          {"OBJECT_SPREAD", FmtNone},
	OpDefineMethod:          {"DEFINE_METHOD", FmtU16},
	OpAdd:                   {"ADD", FmtNone},
	OpSub:                   {"SUB", FmtNone},
	OpMul:                   {"MUL", FmtNone},
	OpDiv:                   {"DIV", FmtNone},
	OpMod:                   {"MOD", FmtNone},
	OpExp:                   {"EXP", FmtNone},
	OpNeg:                   {"NEG", FmtNone},
	OpPos:                   {"POS", FmtNone},
	OpNot:                   {"NOT", FmtNone},
	OpBitNot:                {"BIT_NOT", FmtNone},
	OpBitAnd:                {"BIT_AND", FmtNone},
	OpBitOr:                 {"BIT_OR", FmtNone},
	OpBitXor:                {"BIT_XOR", FmtNone},
	OpShl:                   {"SHL", FmtNone},
	OpShr:                   {"SHR", FmtNone},
	OpUShr:                  {"USHR", FmtNone},
	OpEq:                    {"EQ", FmtNone},
	OpNeq:                   {"NEQ", FmtNone},
	OpStrictEq:              {"STRICT_EQ", FmtNone},
	OpStrictNeq:             {"STRICT_NEQ", FmtNone},
	OpLt:                    {"LT", FmtNone},
	OpLte:                   {"LTE", FmtNone},
	OpGt:                    {"GT", FmtNone},
	OpGte:                   {"GTE", FmtNone},
	OpTypeof:                {"TYPEOF", FmtNone},
	OpInstanceof:            {"INSTANCEOF", FmtNone},
	OpIn:                    {"IN", FmtNone},
	OpVoid:                  {"VOID", FmtNone},
	OpJump:                  {"JUMP", FmtRel32},
	OpJumpIfFalse:           {"JUMP_IF_FALSE", FmtRel32},
	OpJumpIfTrue:            {"JUMP_IF_TRUE", FmtRel32},
	OpJumpIfNullish:         {"JUMP_IF_NULLISH", FmtRel32},
	OpJumpIfNotNullish:      {"JUMP_IF_NOT_NULLISH", FmtRel32},
	OpPushTry:               {"PUSH_TRY", FmtRel32x2},
	OpPopTry:                {"POP_TRY", FmtNone},
	OpThrow:                 {"THROW", FmtNone},
	OpEndFinally:            {"END_FINALLY", FmtRel32},
	OpUnwindJump:            {"UNWIND_JUMP", FmtU16U16Rel32},
	OpPopPending:            {"POP_PENDING", FmtRel32},
	OpReturn:                {"RETURN", FmtNone},
	OpReturnUndef:           {"RETURN_UNDEF", FmtNone},
	OpCall:                  {"CALL", FmtU16},
	OpCallMethod:            {"CALL_METHOD", FmtU16U16},
	OpCallSpread:            {"CALL_SPREAD", FmtNone},
	OpNew:                   {"NEW", FmtU16},
	OpGetIter:               {"GET_ITER", FmtNone},
	OpIterNext:              {"ITER_NEXT", FmtNone},
	OpForInInit:             {"FOR_IN_INIT", FmtNone},
	OpForInNext:             {"FOR_IN_NEXT", FmtNone},
	OpAwait:                 {"AWAIT", FmtNone},
	OpYield:                 {"YIELD", FmtNone},
	OpYieldStar:             {"YIELD_STAR", FmtNone},
	OpDefineProp:            {"DEFINE_PROP", FmtU16},
	OpDefineAccessor:        {"DEFINE_ACCESSOR", FmtU16},
	OpSetupClass:            {"SETUP_CLASS", FmtU16},
	OpCallWithThis:          {"CALL_WITH_THIS", FmtU16},
	OpSuperCall:             {"SUPER_CALL", FmtU16},
	OpSuperCallSpread:       {"SUPER_CALL_SPREAD", FmtNone},
	OpSuperGetProp:          {"SUPER_GET_PROP", FmtU16},
	OpSuperGetElem:          {"SUPER_GET_ELEM", FmtNone},
	OpSuperSetProp:          {"SUPER_SET_PROP", FmtU16},
	OpSuperSetElem:          {"SUPER_SET_ELEM", FmtNone},
	OpNewPrivateSym:         {"NEW_PRIVATE_SYM", FmtU16},
	OpDefinePrivateField:    {"DEFINE_PRIVATE_FIELD", FmtU16},
	OpGetPrivate:            {"GET_PRIVATE", FmtNone},
	OpSetPrivate:            {"SET_PRIVATE", FmtNone},
	OpHasPrivate:            {"HAS_PRIVATE", FmtNone},
	OpGetAsyncIter:          {"GET_ASYNC_ITER", FmtNone},
	OpAsyncIterNext:         {"ASYNC_ITER_NEXT", FmtNone},
	OpIterResult:            {"ITER_RESULT", FmtNone},
	OpToString:              {"TO_STRING", FmtNone},
	OpImportDynamic:         {"IMPORT_DYNAMIC", FmtNone},
	OpImportMeta:            {"IMPORT_META", FmtNone},
	OpGenStart:              {"GEN_START", FmtNone},
	OpIterClose:             {"ITER_CLOSE", FmtNone},
	OpIterCloseAbrupt:       {"ITER_CLOSE_ABRUPT", FmtNone},
	OpSetFuncName:           {"SET_FUNC_NAME", FmtU16},
	OpObjectRest:            {"OBJECT_REST", FmtNone},
	OpRequireObj:            {"REQUIRE_OBJ", FmtNone},
	OpBuildTemplate:         {"BUILD_TEMPLATE", FmtU16U16},
	OpToPropertyKey:         {"TO_PROPERTY_KEY", FmtNone},
	OpNewSpread:             {"NEW_SPREAD", FmtNone},
	OpNewTarget:             {"NEW_TARGET", FmtNone},
	OpThrowRefErr:           {"THROW_REF_ERR", FmtNone},
	OpGetElemKeep:           {"GET_ELEM_KEEP", FmtNone},
	OpToNumeric:             {"TO_NUMERIC", FmtNone},
	OpUnitInc:               {"UNIT_INC", FmtNone},
	OpUnitDec:               {"UNIT_DEC", FmtNone},
	OpCopyParamVars:         {"COPY_PARAM_VARS", FmtNone},
	OpSetFuncNameKey:        {"SET_FUNC_NAME_KEY", FmtNone},
	OpSetProto:              {"SET_PROTO", FmtNone},
	OpSetConstLocal:         {"SET_CONST_LOCAL", FmtU16},
	OpSetConstUpvalue:       {"SET_CONST_UPVALUE", FmtU16},
	OpIncLocalInt32:         {"INC_LOCAL_I32", FmtU16},
	OpLtLocalInt32JumpFalse: {"LT_LOCAL_I32_JF", FmtU16I32Rel32},
	OpLtLocalLocalJumpFalse: {"LT_LOCAL_LOCAL_JF", FmtU16U16Rel32},
	OpAddLocalInt32:         {"ADD_LOCAL_I32", FmtU16I32},
	OpSubLocalInt32:         {"SUB_LOCAL_I32", FmtU16I32},
	OpMulLocalInt32:         {"MUL_LOCAL_I32", FmtU16I32},
	OpBitAndLocalInt32:      {"BIT_AND_LOCAL_I32", FmtU16I32},
	OpUShrLocalInt32:        {"USHR_LOCAL_I32", FmtU16I32},
	OpShrLocalInt32:         {"SHR_LOCAL_I32", FmtU16I32},
	OpSetLocalPop:           {"SET_LOCAL_POP", FmtU16},
	OpGetElemMethod:         {"GET_ELEM_METHOD", FmtNone},
	OpIncLocalInt32Jump:     {"INC_LOCAL_I32_JMP", FmtU16Rel32},
	OpImportDefer:           {"IMPORT_DEFER", FmtNone},
	OpImportSource:          {"IMPORT_SOURCE", FmtNone},
	OpNop:                   {"NOP", FmtU16},
	OpPreResolveSetName:     {"PRE_RESOLVE_SET_NAME", FmtU16},
	OpCheckGlobalExists:     {"CHECK_GLOBAL_EXISTS", FmtU16},
	OpSetNameChecked:        {"SET_NAME_CHECKED", FmtU16},
	OpSetGlobalChecked:      {"SET_GLOBAL_CHECKED", FmtU16},
	OpAddDisposableResource: {"ADD_DISPOSABLE_RESOURCE", FmtU16},
	OpDisposeResources:      {"DISPOSE_RESOURCES", FmtRel32},
	OpBeginDisposeAsync:     {"BEGIN_DISPOSE_ASYNC", FmtRel32},
	OpDisposeNext:           {"DISPOSE_NEXT", FmtRel32},
	OpDisposeRejected:       {"DISPOSE_REJECTED", FmtNone},
	OpEndFinallyOverride:    {"END_FINALLY_OVERRIDE", FmtRel32},
	OpTailCall:              {"TAIL_CALL", FmtU16},
	OpTailCallMethod:        {"TAIL_CALL_METHOD", FmtU16U16},
	OpTailCallSpread:        {"TAIL_CALL_SPREAD", FmtNone},
	OpTailCallWithThis:      {"TAIL_CALL_WITH_THIS", FmtU16},

	OpDecoratorMetadata:        {"DECORATOR_METADATA", FmtNone},
	OpPublishDecoratorMetadata: {"PUBLISH_DECORATOR_METADATA", FmtNone},
	OpApplyDecorators:          {"APPLY_DECORATORS", FmtU16},
	OpDecoratorAddInitializer:  {"DECORATOR_ADD_INITIALIZER", FmtNone},
	OpRunDecoratorInitializers: {"RUN_DECORATOR_INITIALIZERS", FmtNone},
	OpTransformDecoratedValue:  {"TRANSFORM_DECORATED_VALUE", FmtNone},
}

var opSizeTable [256]uint8

func init() {
	for i := Opcode(0); i < opMax; i++ {
		var sz uint8 = 1
		switch opcodeTable[i].Format {
		case FmtNone:
			sz = 1
		case FmtU16:
			sz = 3
		case FmtI32, FmtU16U16, FmtRel32:
			sz = 5
		case FmtU16I32, FmtU16Rel32:
			sz = 7
		case FmtRel32x2, FmtU16U16Rel32:
			sz = 9
		case FmtU16I32Rel32:
			sz = 11
		}
		opSizeTable[i] = sz
	}
	for i := int(opMax); i < 256; i++ {
		opSizeTable[i] = 1
	}
}

// Info returns the static metadata for op.
func (op Opcode) Info() OpcodeInfo {
	if op >= opMax {
		return OpcodeInfo{Name: fmt.Sprintf("UNKNOWN(0x%02x)", uint8(op)), Format: FmtNone}
	}
	return opcodeTable[op]
}

// String returns the human-readable mnemonic for op.
func (op Opcode) String() string {
	return op.Info().Name
}

// InstSize returns the total byte size (opcode + operands) of an instruction.
func (op Opcode) InstSize() int {
	return int(opSizeTable[op])
}

// ConstKind discriminates constant pool entries.
type ConstKind uint8

const (
	ConstString ConstKind = iota
	ConstFloat64
	ConstBigInt
	ConstTemplate
)

// ConstValue holds a compile-time constant in a FuncProto's constant pool.
type ConstValue struct {
	Kind    ConstKind
	Str     string
	Float64 float64
}

// String formats the constant for deterministic disassembly output.
func (c ConstValue) String() string {
	switch c.Kind {
	case ConstString:
		return fmt.Sprintf("%q", c.Str)
	case ConstFloat64:
		if math.IsNaN(c.Float64) {
			return "NaN"
		}
		if math.IsInf(c.Float64, 1) {
			return "Infinity"
		}
		if math.IsInf(c.Float64, -1) {
			return "-Infinity"
		}
		if c.Float64 == 0 && math.Signbit(c.Float64) {
			return "-0"
		}
		return fmt.Sprintf("%g", c.Float64)
	case ConstBigInt:
		return c.Str + "n"
	case ConstTemplate:
		return "<template>"
	default:
		return "<invalid>"
	}
}

// UpvalueDesc describes how a closure captures a variable from its enclosing function.
type UpvalueDesc struct {
	Name    string
	IsLocal bool   // true: captures parent's local slot; false: captures parent's upvalue index
	Index   uint16 // local slot or parent upvalue index
}

// LineEntry maps a bytecode offset to a 1-based source line number.
type LineEntry struct {
	PC   uint32
	Line uint32
}

// ParamVarCopy maps a parameter slot to a body var slot with the same name
// when formal parameters have expressions (separate parameter/body var scopes).
type ParamVarCopy struct {
	ParamSlot uint16
	BodySlot  uint16
}

// DisposalLocal describes a compiler-owned lexical disposal capability slot.
type DisposalLocal struct {
	Slot  uint16
	Async bool
}

// FuncProto is the compiled bytecode prototype for a script, function, arrow, or generator.
type FuncProto struct {
	ProtoID           uint32 // deterministic pre-order ID assigned at compile time
	Name              string
	ParamCount        uint16
	ExpectedArgs      uint16 // ES262 ExpectedArgumentCount (non-rest params before first default)
	LocalCount        uint16
	HasRestParam      bool
	IsAsync           bool
	IsGenerator       bool
	IsArrow           bool
	NeedsArrowEnv     bool
	IsMethod          bool
	IsClassCtor       bool
	IsDerivedCtor     bool
	HasParamInit      bool
	HasCapturedLocal  bool
	FastInvoke        bool   // derived dispatch flag (not serialized/hashed); computed via ComputeFastInvoke
	ArgumentsSlot     int32  // local slot for `arguments` object, or -1 if unused
	ModuleID          string // logical referrer ID for modules (used by dynamic import())
	Code              []byte
	Consts            []ConstValue
	Upvalues          []UpvalueDesc
	CapturedLocals    []bool // true for each local slot captured by a child closure
	LocalTDZ          []bool // true for each lexical (let/const) local slot starting in TDZ
	LineTable         []LineEntry
	ChildFuncs        []*FuncProto
	ParamToBodyCopies []ParamVarCopy
	GlobalLex         []string // top-level ModeScript lexical declaration names (let/const/class)
	SourceText        string   // ECMAScript [[SourceText]] for Function.prototype.toString()

	// Derived from source when recompiling for snapshot restore; not serialized.
	DisposalLocals []DisposalLocal
	// LiteralDataCounts is optional compiler-only optimization metadata. It is
	// not serialized; older/restored bytecode uses the normal literal path.
	LiteralDataCounts map[uint32]uint8

	DisposalAwaitPCs []int // resume PCs for compiler-generated disposal awaits

	// Unexported Phase-1 metadata used by resolve.go and cleared after resolution.
	constStrMap      map[string]uint16
	constFloatMap    map[uint64]uint16
	constBigIntMap   map[string]uint16
	scopes           []*lexScope
	nameRefs         []nameRef
	varCrossedMax    map[string]int
	hoistedFuncs     []hoistedFunc
	reboxSites       []reboxSite
	parent           *FuncProto
	parentScopeID    int
	rootScope        lexScope
	inlineScopes     [8]*lexScope
	inlineCode       [96]byte
	inlineLines      [16]LineEntry
	inlineConsts     [4]ConstValue
	inlineCaptured   [8]bool
	inlineTDZ        [8]bool
	inlineReboxes    [2]reboxSite
	inlineChildFuncs [4]*FuncProto
}

// ComputeFastInvoke computes the derived FastInvoke dispatch flag from finalized FuncProto metadata.
// It is never serialized or hashed, and must be recomputed on compile finish and restore.
func (p *FuncProto) ComputeFastInvoke() {
	p.FastInvoke = !p.IsClassCtor && !p.IsAsync && !p.IsGenerator &&
		p.LocalCount == 0 && !p.HasRestParam && p.ArgumentsSlot < 0 && !p.HasCapturedLocal
}

// ImportPhase identifies the evaluation phase requested for an ES module import.
type ImportPhase uint8

const (
	ImportPhaseEval   ImportPhase = iota // default evaluation phase
	ImportPhaseDefer                     // `import defer * as ns from ...` / `import.defer(...)`
	ImportPhaseSource                    // `import source x from ...` / `import.source(...)`
)

// ImportAttribute records a single key/value pair from an ES import `with { ... }` clause.
type ImportAttribute struct {
	Key   string
	Value string
}

// ImportKind classifies a static ES import binding.
type ImportKind uint8

const (
	ImportNamed      ImportKind = iota // import { imported as local } from "spec" (or default)
	ImportNamespace                    // import * as local from "spec"
	ImportSideEffect                   // import "spec"
	ImportSource                       // import source local from "spec"
)

// ImportEntry describes a single static ES import binding or side-effect dependency.
type ImportEntry struct {
	Specifier  string     // module specifier string
	Kind       ImportKind // named, namespace, side-effect, or source
	ImportName string     // exported name in target ("default" for default import; "" for namespace/side-effect/source)
	LocalName  string     // local binding name in this module ("" for side-effect)
	LocalSlot  uint16     // resolved local slot in Main FuncProto (populated by resolve.go)
	IsDeferred bool       // true for `import defer * as local from "spec"`
	ReqIdx     int        // index into ModuleMeta.Requests
}

// ModuleRequest records a static import or re-export dependency request in source order.
type ModuleRequest struct {
	Specifier  string
	IsDeferred bool
	Phase      ImportPhase
	Attributes []ImportAttribute // canonical sorted by Key
}

// ExportKind classifies a static ES export entry.
type ExportKind uint8

const (
	ExportLocal    ExportKind = iota // export const/let/var/function/class/default/{ local as export }
	ExportReexport                   // export { importName as exportName } from "spec"
	ExportStar                       // export * from "spec"
	ExportStarAs                     // export * as exportName from "spec"
)

// ExportEntry describes a single static ES export or re-export entry.
type ExportEntry struct {
	Kind       ExportKind
	ExportName string // exported name ("default" for default export; "" for ExportStar)
	LocalName  string // local binding name in this module (for ExportLocal)
	LocalSlot  uint16 // resolved local slot in Main FuncProto (populated by resolve.go)
	Specifier  string // target module specifier (for re-exports)
	ImportName string // exported name in target module (for ExportReexport)
	ReqIdx     int    // index into ModuleMeta.Requests (-1 for ExportLocal)
}

// HoistedFuncExport records a top-level function declaration in a module so the
// VM can pre-instantiate its closure during module instantiation (supporting cyclic calls).
type HoistedFuncExport struct {
	LocalName string
	LocalSlot uint16
	ChildIdx  uint16
}

// ModuleMeta holds static ES module dependency and binding metadata for a CompiledUnit.
type ModuleMeta struct {
	Dependencies []string            // unique static module specifiers in source order
	Requests     []ModuleRequest     // static module requests in source order (with deferred flag)
	Imports      []ImportEntry       // static import bindings
	Exports      []ExportEntry       // static export & re-export entries
	HoistedFuncs []HoistedFuncExport // top-level function declarations for instantiation-time hoisting
	HasTLA       bool                // true when module top-level body uses `await` or `for await`
}

// CompiledUnit is the top-level output of Compile.
type CompiledUnit struct {
	Mode     CompileMode
	Filename string
	Main     *FuncProto
	Module   *ModuleMeta // non-nil when top-level source uses static import/export
}

// newFuncProto creates an initialized FuncProto.
func newFuncProto(name string, parent *FuncProto) *FuncProto {
	fn := &FuncProto{
		Name:          name,
		ArgumentsSlot: -1,
		parent:        parent,
		rootScope: lexScope{
			id:          0,
			parentID:    -1,
			isFuncScope: true,
		},
	}
	fn.Code = fn.inlineCode[:0]
	fn.LineTable = fn.inlineLines[:0]
	fn.Consts = fn.inlineConsts[:0]
	fn.ChildFuncs = fn.inlineChildFuncs[:0]
	fn.rootScope.declOrder = fn.rootScope.inlineDeclOrder[:0]
	fn.inlineScopes[0] = &fn.rootScope
	fn.scopes = fn.inlineScopes[:1]
	return fn
}

func (fn *FuncProto) addStringConst(s string) (uint16, error) {
	if fn.constStrMap != nil {
		if idx, ok := fn.constStrMap[s]; ok {
			return idx, nil
		}
	} else {
		for i := range fn.Consts {
			if fn.Consts[i].Kind == ConstString && fn.Consts[i].Str == s {
				return uint16(i), nil
			}
		}
	}
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstString, Str: s})
	if fn.constStrMap == nil && len(fn.Consts) >= 8 {
		fn.constStrMap = make(map[string]uint16, len(fn.Consts)+4)
		for i := range fn.Consts {
			if fn.Consts[i].Kind == ConstString {
				fn.constStrMap[fn.Consts[i].Str] = uint16(i)
			}
		}
	} else if fn.constStrMap != nil {
		fn.constStrMap[s] = idx
	}
	return idx, nil
}

func (fn *FuncProto) addFloatConst(f float64) (uint16, error) {
	bits := math.Float64bits(f)
	if fn.constFloatMap != nil {
		if idx, ok := fn.constFloatMap[bits]; ok {
			return idx, nil
		}
	} else {
		for i := range fn.Consts {
			if fn.Consts[i].Kind == ConstFloat64 && math.Float64bits(fn.Consts[i].Float64) == bits {
				return uint16(i), nil
			}
		}
	}
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstFloat64, Float64: f})
	if fn.constFloatMap == nil && len(fn.Consts) >= 8 {
		fn.constFloatMap = make(map[uint64]uint16, len(fn.Consts)+4)
		for i := range fn.Consts {
			if fn.Consts[i].Kind == ConstFloat64 {
				fn.constFloatMap[math.Float64bits(fn.Consts[i].Float64)] = uint16(i)
			}
		}
	} else if fn.constFloatMap != nil {
		fn.constFloatMap[bits] = idx
	}
	return idx, nil
}

func (fn *FuncProto) addBigIntConst(decStr string) (uint16, error) {
	if idx, ok := fn.constBigIntMap[decStr]; ok {
		return idx, nil
	}
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstBigInt, Str: decStr})
	if fn.constBigIntMap == nil {
		fn.constBigIntMap = make(map[string]uint16)
	}
	fn.constBigIntMap[decStr] = idx
	return idx, nil
}

func (fn *FuncProto) addTemplateSlot() (uint16, error) {
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstTemplate})
	return idx, nil
}

func (fn *FuncProto) recordLine(line uint32) {
	pc := uint32(len(fn.Code))
	if n := len(fn.LineTable); n > 0 {
		if fn.LineTable[n-1].Line == line {
			return
		}
		if fn.LineTable[n-1].PC == pc {
			fn.LineTable[n-1].Line = line
			return
		}
	}
	fn.LineTable = append(fn.LineTable, LineEntry{PC: pc, Line: line})
}

func (fn *FuncProto) emitOp(op Opcode, line uint32) {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(op))
}

func (fn *FuncProto) emitU16(op Opcode, v uint16, line uint32) {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(op), byte(v), byte(v>>8))
}

func (fn *FuncProto) emitI32(op Opcode, v int32, line uint32) {
	fn.recordLine(line)
	u := uint32(v)
	fn.Code = append(fn.Code, byte(op), byte(u), byte(u>>8), byte(u>>16), byte(u>>24))
}

func (fn *FuncProto) emitU16U16(op Opcode, a, b uint16, line uint32) {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(op), byte(a), byte(a>>8), byte(b), byte(b>>8))
}

// emitJump emits a jump instruction with a placeholder 0 offset and returns
// the bytecode offset of the 4-byte operand to patch later.
func (fn *FuncProto) emitJump(op Opcode, line uint32) int {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(op))
	patchPos := len(fn.Code)
	fn.Code = append(fn.Code, 0, 0, 0, 0)
	return patchPos
}

// emitPushTry emits OpPushTry with placeholder catch/finally offsets and returns
// the bytecode offset of the catch operand (finally operand is at +4).
func (fn *FuncProto) emitPushTry(line uint32) int {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(OpPushTry))
	patchPos := len(fn.Code)
	fn.Code = append(fn.Code, 0, 0, 0, 0, 0, 0, 0, 0)
	return patchPos
}

// emitUnwindJump emits OpUnwindJump with tryCount, stackPops, and a placeholder
// 4-byte relative jump offset, returning the patchPos of the 4-byte relOffset.
func (fn *FuncProto) emitUnwindJump(tryCount, stackPops uint16, line uint32) int {
	fn.recordLine(line)
	fn.Code = append(fn.Code, byte(OpUnwindJump), byte(tryCount), byte(tryCount>>8), byte(stackPops), byte(stackPops>>8))
	patchPos := len(fn.Code)
	fn.Code = append(fn.Code, 0, 0, 0, 0)
	return patchPos
}

// patchJump patches a 4-byte relative jump operand at patchPos to target the current PC.
func (fn *FuncProto) patchJump(patchPos int) {
	fn.patchJumpTo(patchPos, len(fn.Code))
}

// patchJumpTo patches a 4-byte relative jump operand at patchPos to target targetPC.
// Relative offset is computed from the end of the containing instruction (patchPos + 4).
func (fn *FuncProto) patchJumpTo(patchPos, targetPC int) {
	rel := int32(targetPC - (patchPos + 4))
	binary.LittleEndian.PutUint32(fn.Code[patchPos:patchPos+4], uint32(rel))
}

// patchTryOffsets patches the catch and finally relative offsets of an OpPushTry
// whose first operand starts at patchPos. A target < 0 means absent (encoded as 0).
func (fn *FuncProto) patchTryOffsets(patchPos, catchPC, finallyPC int) {
	instEnd := patchPos + 8
	var catchRel, finallyRel int32
	if catchPC >= 0 {
		catchRel = int32(catchPC - instEnd)
	}
	if finallyPC >= 0 {
		finallyRel = int32(finallyPC - instEnd)
	}
	binary.LittleEndian.PutUint32(fn.Code[patchPos:patchPos+4], uint32(catchRel))
	binary.LittleEndian.PutUint32(fn.Code[patchPos+4:patchPos+8], uint32(finallyRel))
}

func readU16(code []byte, off int) uint16 {
	return binary.LittleEndian.Uint16(code[off : off+2])
}

func readI32(code []byte, off int) int32 {
	return int32(binary.LittleEndian.Uint32(code[off : off+4]))
}

// BytecodeABIDigest computes a deterministic SHA-256 digest covering the compiler
// ABI version tag, compile modes, and the complete bytecode opcode table (opcode
// numbers, names, and operand formats).
func BytecodeABIDigest() [32]byte {
	h := sha256.New()
	var buf [8]byte
	h.Write([]byte(CompilerABIVersion))
	h.Write([]byte{0, byte(ModeScript), byte(ModeAsyncFunction), byte(ModeModule), byte(opMax)})
	for op := Opcode(0); op < opMax; op++ {
		info := op.Info()
		buf[0] = byte(op)
		buf[1] = byte(info.Format)
		binary.LittleEndian.PutUint16(buf[2:4], uint16(len(info.Name)))
		h.Write(buf[:4])
		h.Write([]byte(info.Name))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// HashFuncProto writes a deterministic digest of fn's executable bytecode layout
// (header flags, bytecode bytes, constants, upvalue descriptors, local metadata,
// and child count) into h.
func HashFuncProto(h hash.Hash, fn *FuncProto) {
	if fn == nil {
		h.Write([]byte{0})
		return
	}
	var buf [16]byte
	h.Write([]byte{1})
	binary.LittleEndian.PutUint32(buf[0:4], fn.ProtoID)
	binary.LittleEndian.PutUint16(buf[4:6], fn.ParamCount)
	binary.LittleEndian.PutUint16(buf[6:8], fn.LocalCount)
	var flags byte
	if fn.HasRestParam {
		flags |= 1 << 0
	}
	if fn.IsAsync {
		flags |= 1 << 1
	}
	if fn.IsGenerator {
		flags |= 1 << 2
	}
	if fn.IsArrow {
		flags |= 1 << 3
	}
	if fn.IsClassCtor {
		flags |= 1 << 4
	}
	if fn.IsDerivedCtor {
		flags |= 1 << 5
	}
	if fn.IsMethod {
		flags |= 1 << 6
	}
	if fn.HasParamInit {
		flags |= 1 << 7
	}
	buf[8] = flags
	binary.LittleEndian.PutUint32(buf[9:13], uint32(fn.ArgumentsSlot))
	binary.LittleEndian.PutUint16(buf[13:15], fn.ExpectedArgs)
	h.Write(buf[:15])

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.Name)))
	h.Write(buf[:4])
	h.Write([]byte(fn.Name))

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.SourceText)))
	h.Write(buf[:4])
	h.Write([]byte(fn.SourceText))

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.Code)))
	h.Write(buf[:4])
	h.Write(fn.Code)

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.Consts)))
	h.Write(buf[:4])
	for _, c := range fn.Consts {
		buf[0] = byte(c.Kind)
		h.Write(buf[:1])
		switch c.Kind {
		case ConstString, ConstBigInt:
			binary.LittleEndian.PutUint32(buf[0:4], uint32(len(c.Str)))
			h.Write(buf[:4])
			h.Write([]byte(c.Str))
		case ConstFloat64:
			binary.LittleEndian.PutUint64(buf[0:8], math.Float64bits(c.Float64))
			h.Write(buf[:8])
		}
	}

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.Upvalues)))
	h.Write(buf[:4])
	for _, uv := range fn.Upvalues {
		if uv.IsLocal {
			buf[0] = 1
		} else {
			buf[0] = 0
		}
		binary.LittleEndian.PutUint16(buf[1:3], uv.Index)
		h.Write(buf[:3])
	}

	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(fn.ChildFuncs)))
	h.Write(buf[:4])
}
