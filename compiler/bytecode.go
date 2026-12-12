// Package compiler implements a single-pass lexer, inline TypeScript type eraser,
// strict-mode JavaScript recursive-descent parser, stack bytecode emitter, and
// deferred variable/upvalue resolver for libcm.
package compiler

import (
	"encoding/binary"
	"fmt"
	"math"
)

// CompileMode selects how the top-level source text is compiled.
type CompileMode uint8

const (
	// ModeScript compiles top-level statements and returns the completion value
	// of the last executed expression statement (or undefined if none).
	ModeScript CompileMode = iota

	// ModeAsyncFunction compiles the source as an async function body
	// (supporting top-level await and return, as used by agent codemode scripts).
	ModeAsyncFunction
)

// CompileOptions configures compilation behavior.
type CompileOptions struct {
	// Mode selects script vs async-function body compilation.
	Mode CompileMode

	// Filename is an optional logical source name included in diagnostics.
	Filename string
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
	OpSetGlobal     // [u16 nameIdx] (val) -> val
	OpDeclareGlobal // [u16 nameIdx] (val) -> ()

	// Phase-1 unresolved name placeholders (rewritten by resolve.go)
	OpGetName  // [u16 refIdx]
	OpSetName  // [u16 refIdx]
	OpInitName // [u16 refIdx]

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

	opMax
)

// OperandFormat describes the encoded operand layout of an Opcode.
type OperandFormat uint8

const (
	FmtNone     OperandFormat = iota // 0 bytes
	FmtU16                           // 2 bytes: uint16
	FmtI32                           // 4 bytes: int32
	FmtU16U16                        // 4 bytes: uint16, uint16
	FmtRel32                         // 4 bytes: int32 relative jump offset
	FmtRel32x2                       // 8 bytes: int32 catchRel, int32 finallyRel
	FmtU16U16Rel32                   // 8 bytes: uint16 tryCount, uint16 stackPops, int32 relOffset
)

// OpcodeInfo holds static metadata for an Opcode.
type OpcodeInfo struct {
	Name   string
	Format OperandFormat
}

var opcodeTable = [opMax]OpcodeInfo{
	OpPushUndef:        {"PUSH_UNDEF", FmtNone},
	OpPushNull:         {"PUSH_NULL", FmtNone},
	OpPushTrue:         {"PUSH_TRUE", FmtNone},
	OpPushFalse:        {"PUSH_FALSE", FmtNone},
	OpPushInt32:        {"PUSH_INT32", FmtI32},
	OpPushConst:        {"PUSH_CONST", FmtU16},
	OpPushHole:         {"PUSH_HOLE", FmtNone},
	OpNewObject:        {"NEW_OBJECT", FmtNone},
	OpNewArray:         {"NEW_ARRAY", FmtU16},
	OpNewRegExp:        {"NEW_REGEXP", FmtU16U16},
	OpNewClosure:       {"NEW_CLOSURE", FmtU16},
	OpPop:              {"POP", FmtNone},
	OpDup:              {"DUP", FmtNone},
	OpDup2:             {"DUP2", FmtNone},
	OpSwap:             {"SWAP", FmtNone},
	OpRot3:             {"ROT3", FmtNone},
	OpRot4:             {"ROT4", FmtNone},
	OpGetLocal:         {"GET_LOCAL", FmtU16},
	OpSetLocal:         {"SET_LOCAL", FmtU16},
	OpInitLocal:        {"INIT_LOCAL", FmtU16},
	OpCheckTDZ:         {"CHECK_TDZ", FmtU16},
	OpReboxLocal:       {"REBOX_LOCAL", FmtU16},
	OpResetLocal:       {"RESET_LOCAL", FmtU16},
	OpGetUpvalue:       {"GET_UPVALUE", FmtU16},
	OpSetUpvalue:       {"SET_UPVALUE", FmtU16},
	OpInitUpvalue:      {"INIT_UPVALUE", FmtU16},
	OpGetGlobal:        {"GET_GLOBAL", FmtU16},
	OpSetGlobal:        {"SET_GLOBAL", FmtU16},
	OpDeclareGlobal:    {"DECLARE_GLOBAL", FmtU16},
	OpGetName:          {"GET_NAME", FmtU16},
	OpSetName:          {"SET_NAME", FmtU16},
	OpInitName:         {"INIT_NAME", FmtU16},
	OpGetProp:          {"GET_PROP", FmtU16},
	OpSetProp:          {"SET_PROP", FmtU16},
	OpGetElem:          {"GET_ELEM", FmtNone},
	OpSetElem:          {"SET_ELEM", FmtNone},
	OpDeleteProp:       {"DELETE_PROP", FmtU16},
	OpDeleteElem:       {"DELETE_ELEM", FmtNone},
	OpGetPropOpt:       {"GET_PROP_OPT", FmtU16},
	OpGetElemOpt:       {"GET_ELEM_OPT", FmtNone},
	OpArrayPush:        {"ARRAY_PUSH", FmtNone},
	OpArraySpread:      {"ARRAY_SPREAD", FmtNone},
	OpObjectSpread:     {"OBJECT_SPREAD", FmtNone},
	OpDefineMethod:     {"DEFINE_METHOD", FmtU16},
	OpAdd:              {"ADD", FmtNone},
	OpSub:              {"SUB", FmtNone},
	OpMul:              {"MUL", FmtNone},
	OpDiv:              {"DIV", FmtNone},
	OpMod:              {"MOD", FmtNone},
	OpExp:              {"EXP", FmtNone},
	OpNeg:              {"NEG", FmtNone},
	OpPos:              {"POS", FmtNone},
	OpNot:              {"NOT", FmtNone},
	OpBitNot:           {"BIT_NOT", FmtNone},
	OpBitAnd:           {"BIT_AND", FmtNone},
	OpBitOr:            {"BIT_OR", FmtNone},
	OpBitXor:           {"BIT_XOR", FmtNone},
	OpShl:              {"SHL", FmtNone},
	OpShr:              {"SHR", FmtNone},
	OpUShr:             {"USHR", FmtNone},
	OpEq:               {"EQ", FmtNone},
	OpNeq:              {"NEQ", FmtNone},
	OpStrictEq:         {"STRICT_EQ", FmtNone},
	OpStrictNeq:        {"STRICT_NEQ", FmtNone},
	OpLt:               {"LT", FmtNone},
	OpLte:              {"LTE", FmtNone},
	OpGt:               {"GT", FmtNone},
	OpGte:              {"GTE", FmtNone},
	OpTypeof:           {"TYPEOF", FmtNone},
	OpInstanceof:       {"INSTANCEOF", FmtNone},
	OpIn:               {"IN", FmtNone},
	OpVoid:             {"VOID", FmtNone},
	OpJump:             {"JUMP", FmtRel32},
	OpJumpIfFalse:      {"JUMP_IF_FALSE", FmtRel32},
	OpJumpIfTrue:       {"JUMP_IF_TRUE", FmtRel32},
	OpJumpIfNullish:    {"JUMP_IF_NULLISH", FmtRel32},
	OpJumpIfNotNullish: {"JUMP_IF_NOT_NULLISH", FmtRel32},
	OpPushTry:          {"PUSH_TRY", FmtRel32x2},
	OpPopTry:           {"POP_TRY", FmtNone},
	OpThrow:            {"THROW", FmtNone},
	OpEndFinally:       {"END_FINALLY", FmtRel32},
	OpUnwindJump:       {"UNWIND_JUMP", FmtU16U16Rel32},
	OpPopPending:       {"POP_PENDING", FmtRel32},
	OpReturn:           {"RETURN", FmtNone},
	OpReturnUndef:      {"RETURN_UNDEF", FmtNone},
	OpCall:             {"CALL", FmtU16},
	OpCallMethod:       {"CALL_METHOD", FmtU16U16},
	OpCallSpread:       {"CALL_SPREAD", FmtNone},
	OpNew:              {"NEW", FmtU16},
	OpGetIter:          {"GET_ITER", FmtNone},
	OpIterNext:         {"ITER_NEXT", FmtNone},
	OpForInInit:        {"FOR_IN_INIT", FmtNone},
	OpForInNext:        {"FOR_IN_NEXT", FmtNone},
	OpAwait:            {"AWAIT", FmtNone},
	OpYield:            {"YIELD", FmtNone},
	OpYieldStar:        {"YIELD_STAR", FmtNone},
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
	switch op.Info().Format {
	case FmtNone:
		return 1
	case FmtU16:
		return 3
	case FmtI32, FmtU16U16, FmtRel32:
		return 5
	case FmtRel32x2, FmtU16U16Rel32:
		return 9
	default:
		return 1
	}
}

// ConstKind discriminates constant pool entries.
type ConstKind uint8

const (
	ConstString ConstKind = iota
	ConstFloat64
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

// FuncProto is the compiled bytecode prototype for a script, function, arrow, or generator.
type FuncProto struct {
	ProtoID        uint32 // deterministic pre-order ID assigned at compile time
	Name           string
	ParamCount     uint16
	LocalCount     uint16
	HasRestParam   bool
	IsAsync        bool
	IsGenerator    bool
	IsArrow        bool
	Code           []byte
	Consts         []ConstValue
	Upvalues       []UpvalueDesc
	CapturedLocals []bool // true for each local slot captured by a child closure
	LocalTDZ       []bool // true for each lexical (let/const) local slot starting in TDZ
	LineTable      []LineEntry
	ChildFuncs     []*FuncProto

	// Unexported Phase-1 metadata used by resolve.go and cleared after resolution.
	constStrMap   map[string]uint16
	constFloatMap map[uint64]uint16
	scopes        []*lexScope
	nameRefs      []nameRef
	hoistedFuncs  []hoistedFunc
	reboxSites    []reboxSite
	parent        *FuncProto
	parentScopeID int
}

// CompiledUnit is the top-level output of Compile.
type CompiledUnit struct {
	Mode     CompileMode
	Filename string
	Main     *FuncProto
}

// newFuncProto creates an initialized FuncProto.
func newFuncProto(name string, parent *FuncProto) *FuncProto {
	fn := &FuncProto{
		Name:          name,
		parent:        parent,
		constStrMap:   make(map[string]uint16),
		constFloatMap: make(map[uint64]uint16),
	}
	// Scope 0 is always the function's root scope.
	fn.scopes = append(fn.scopes, &lexScope{
		id:          0,
		parentID:    -1,
		isFuncScope: true,
		decls:       make(map[string]*varDecl),
	})
	return fn
}

func (fn *FuncProto) addStringConst(s string) (uint16, error) {
	if idx, ok := fn.constStrMap[s]; ok {
		return idx, nil
	}
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstString, Str: s})
	fn.constStrMap[s] = idx
	return idx, nil
}

func (fn *FuncProto) addFloatConst(f float64) (uint16, error) {
	bits := math.Float64bits(f)
	if idx, ok := fn.constFloatMap[bits]; ok {
		return idx, nil
	}
	if len(fn.Consts) >= math.MaxUint16 {
		return 0, fmt.Errorf("constant pool overflow (> %d constants)", math.MaxUint16)
	}
	idx := uint16(len(fn.Consts))
	fn.Consts = append(fn.Consts, ConstValue{Kind: ConstFloat64, Float64: f})
	fn.constFloatMap[bits] = idx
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
