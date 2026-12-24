package compiler

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/internal/jsregexp"
	"github.com/mjabbur/libcm/value"
)

type compileScratch struct {
	scopeSlab    []lexScope
	scopeSlabPos int
	nameRefSlab  []nameRef
	nameRefPos   int
	cfSlab       []cfEntry
	cfSlabPos    int
	cfStack      []*cfEntry
	resolve      resolveScratch
}

var compileScratchPool = sync.Pool{
	New: func() any {
		return &compileScratch{
			scopeSlab:   make([]lexScope, 32),
			nameRefSlab: make([]nameRef, 256),
			cfSlab:      make([]cfEntry, 16),
			cfStack:     make([]*cfEntry, 0, 8),
		}
	},
}

func (cs *compileScratch) reset() {
	for i := 0; i < cs.scopeSlabPos && i < len(cs.scopeSlab); i++ {
		cs.scopeSlab[i] = lexScope{}
	}
	cs.scopeSlabPos = 0
	if cs.nameRefPos > 0 {
		n := cs.nameRefPos
		if n > len(cs.nameRefSlab) {
			n = len(cs.nameRefSlab)
		}
		clear(cs.nameRefSlab[:n])
		cs.nameRefPos = 0
	}
	if cs.cfSlabPos > 0 {
		n := cs.cfSlabPos
		if n > len(cs.cfSlab) {
			n = len(cs.cfSlab)
		}
		clear(cs.cfSlab[:n])
		cs.cfSlabPos = 0
	}
	// Release popped control-flow entries retained in the pooled stack's
	// backing array (heap entries allocated once the slab is exhausted).
	if cap(cs.cfStack) > 0 {
		clear(cs.cfStack[:cap(cs.cfStack)])
	}
}

var tempNames = [16]string{
	"\x00tmp0", "\x00tmp1", "\x00tmp2", "\x00tmp3",
	"\x00tmp4", "\x00tmp5", "\x00tmp6", "\x00tmp7",
	"\x00tmp8", "\x00tmp9", "\x00tmp10", "\x00tmp11",
	"\x00tmp12", "\x00tmp13", "\x00tmp14", "\x00tmp15",
}

const maxNestingDepth = 512

// Compile parses, erases TypeScript types, emits stack bytecode, and resolves
// all variables and closure upvalues for src in a single pass plus deferred resolution.
func Compile(src string, opts CompileOptions) (*CompiledUnit, error) {
	maxSrc := opts.MaxSourceBytes
	if maxSrc <= 0 {
		maxSrc = libcm.DefaultMaxSourceBytes
	}
	if len(src) > maxSrc {
		return nil, fmt.Errorf("%w: source size %d exceeds maximum %d bytes", libcm.ErrSyntax, len(src), maxSrc)
	}
	cs := compileScratchPool.Get().(*compileScratch)
	defer func() {
		cs.reset()
		compileScratchPool.Put(cs)
	}()
	var p parser
	p.cs = cs
	p.cfStack = cs.cfStack[:0]
	p.lex = Lexer{
		src: src,
		state: LexerState{
			pos:  0,
			line: 1,
			col:  1,
		},
	}
	p.opts = opts
	// Raw offsets are conservative: occurrences in comments/strings can only
	// trigger extra lookahead, never hide a real token.
	p.lastArrow = strings.LastIndex(src, "=>")
	p.lastSpread = strings.LastIndex(src, "...")
	p.workLeft = 4096 + 24*int64(len(src))
	p.regexWorkLeft = 1<<20 + 32*int64(len(src))
	p.bigIntWorkLeft = 1<<20 + 32*int64(len(src))
	if err := p.advance(); err != nil {
		return nil, err
	}

	mainName := "<script>"
	if opts.Mode == ModeAsyncFunction {
		mainName = "<async>"
	} else if opts.Mode == ModeModule {
		mainName = "<module>"
		p.ensureModule()
	}
	mainFn := p.newFuncProto(mainName, nil)
	if opts.Mode == ModeAsyncFunction {
		mainFn.IsAsync = true
	}
	p.fn = mainFn
	p.curScopeID = 0

	// In ModeScript, track the completion value of top-level expression statements
	// in an internal local so scripts like `(() => { ... })()` return their result.
	if opts.Mode == ModeScript {
		decl, err := p.declareVar("\x00result", varLet, 0)
		if err != nil {
			return nil, err
		}
		p.fn.emitOp(OpPushUndef, 1)
		if err := p.emitInitName("\x00result", 0, decl, 1); err != nil {
			return nil, err
		}
	}
	mainFn.scopes[0].entryPC = len(mainFn.Code)

	for p.cur.Kind != TokEOF {
		if err := p.parseStmt(opts.Mode == ModeScript && p.curScopeID == 0); err != nil {
			return nil, err
		}
	}

	if p.workLeft < 0 {
		return nil, errParserWork
	}
	if err := p.endDisposalScope(p.cur.Line); err != nil {
		return nil, err
	}
	if opts.Mode == ModeScript {
		if err := p.emitGetName("\x00result", 0, p.cur.Line); err != nil {
			return nil, err
		}
		p.fn.emitOp(OpReturn, p.cur.Line)
	} else {
		p.fn.emitOp(OpReturnUndef, p.cur.Line)
	}

	if opts.Mode == ModeModule && p.module != nil && p.module.HasTLA {
		mainFn.IsAsync = true
	}

	unit := &CompiledUnit{
		Mode:     opts.Mode,
		Filename: opts.Filename,
		Main:     mainFn,
		Module:   p.module,
	}
	if err := resolveUnitWithScratch(unit, &cs.resolve); err != nil {
		return nil, err
	}
	SetModuleIDTree(unit.Main, opts.Filename)
	return unit, nil
}

// SetModuleIDTree assigns id to fn and all nested child functions when id is non-empty.
func SetModuleIDTree(fn *FuncProto, id string) {
	setModuleIDTreeDepth(fn, id, 0)
}

func setModuleIDTreeDepth(fn *FuncProto, id string, depth int) {
	if fn == nil || id == "" || depth > maxNestingDepth {
		return
	}
	fn.ModuleID = id
	for _, child := range fn.ChildFuncs {
		setModuleIDTreeDepth(child, id, depth+1)
	}
}

type cfKind uint8

const (
	cfLoop cfKind = iota
	cfSwitch
	cfTry
	cfLabel
)

type cfEntry struct {
	kind          cfKind
	tailThrough   bool // catch and finally can be transparent to tail position
	labels        []string
	stackSlots    int   // 1 for switch (discriminant) and for..of/for..in (iterator); 0 otherwise
	continuePC    int   // >= 0 when continue jumps backward (e.g. while, for..of/in); -1 when patched forward
	breakJumps    []int // patch positions for OpJump to loop/switch/label end
	continueJumps []int // patch positions for OpJump to continue target
}

func (e *cfEntry) hasLabel(name string) bool {
	for _, l := range e.labels {
		if l == name {
			return true
		}
	}
	return false
}

type parser struct {
	tailExprFn              *FuncProto // only collect call sites while parsing this function's return expression
	lex                     Lexer
	opts                    CompileOptions
	cur                     Token
	fn                      *FuncProto
	curScopeID              int
	cfStack                 []*cfEntry
	tempSeq                 int
	classStack              []*classContext
	superStack              []superContext
	module                  *ModuleMeta
	inParams                bool
	inFieldInit             bool
	inStaticBlock           bool
	inArrowAwaitParams      bool
	pendingClassName        string
	stmtDepth               int
	nestDepth               int
	speculative             int
	prevEnd                 int
	lastArrow, lastSpread   int
	workLeft, regexWorkLeft int64
	bigIntWorkLeft          int64
	cs                      *compileScratch
}

func (p *parser) newFuncProto(name string, parent *FuncProto) *FuncProto {
	fn := newFuncProto(name, parent)
	cs := p.cs
	if cs != nil {
		if cs.nameRefPos+32 <= len(cs.nameRefSlab) {
			fn.nameRefs = cs.nameRefSlab[cs.nameRefPos : cs.nameRefPos : cs.nameRefPos+32]
			cs.nameRefPos += 32
			return fn
		}
		if len(cs.nameRefSlab) < 256 {
			cs.nameRefSlab = make([]nameRef, 256)
		}
	}
	return fn
}

func (p *parser) allocCF(e cfEntry) *cfEntry {
	if cs := p.cs; cs != nil && cs.cfSlabPos < len(cs.cfSlab) {
		slot := &cs.cfSlab[cs.cfSlabPos]
		cs.cfSlabPos++
		*slot = e
		return slot
	}
	return &e
}

func (p *parser) pushCF(e *cfEntry) {
	p.cfStack = append(p.cfStack, e)
}

func (p *parser) popCF() {
	if len(p.cfStack) > 0 {
		p.cfStack = p.cfStack[:len(p.cfStack)-1]
	}
}

func (p *parser) enterNesting() error {
	if p.nestDepth >= maxNestingDepth {
		return p.syntaxErr("maximum nesting depth exceeded")
	}
	p.nestDepth++
	return nil
}

func (p *parser) leaveNesting() {
	p.nestDepth--
}

func (p *parser) emitUnwindTo(targetIdx int, line uint32) (uint16, uint16, error) {
	// First check whether any intervening control-flow entry is a try block.
	outermostTryIdx := -1
	tryCount := 0
	for i := len(p.cfStack) - 1; i > targetIdx; i-- {
		if p.cfStack[i].kind == cfTry {
			tryCount++
			if tryCount > math.MaxUint16 {
				return 0, 0, p.syntaxErr("too many nested try blocks")
			}
			outermostTryIdx = i
		}
	}
	if tryCount == 0 {
		// Fast path: no intervening try/finally blocks; unwind stack slots.
		for i := len(p.cfStack) - 1; i > targetIdx; i-- {
			entry := p.cfStack[i]
			for s := 0; s < entry.stackSlots; s++ {
				p.fn.emitOp(OpPop, line)
			}
		}
		return 0, 0, nil
	}
	// Stack slots strictly below the outermost intervening try handler must be
	// popped after all intervening try/finally handlers have unwound.
	outerStackPops := 0
	for i := outermostTryIdx - 1; i > targetIdx; i-- {
		outerStackPops += p.cfStack[i].stackSlots
		if outerStackPops > math.MaxUint16 {
			return 0, 0, p.syntaxErr("too many stacked control-flow entries")
		}
	}
	return uint16(tryCount), uint16(outerStackPops), nil
}

var errParserWork = fmt.Errorf("%w: parser work limit exceeded", libcm.ErrSyntax)

func (p *parser) advance() error {
	// Work is intentionally not restored with a speculative checkpoint.
	if p.workLeft < 0 {
		return errParserWork
	}
	p.prevEnd = p.lex.state.pos
	tok, err := p.lex.Next()
	p.workLeft -= 1 + int64(p.lex.state.pos-p.prevEnd)
	if p.workLeft < 0 {
		return errParserWork
	}
	if err != nil {
		return err
	}
	p.cur = tok
	return nil
}

func (p *parser) sourceSlice(start, end int) string {
	if start < 0 || end < start || end > len(p.lex.src) {
		return ""
	}
	return p.lex.src[start:end]
}

func (p *parser) syntaxErr(msg string) error {
	if p.speculative > 0 {
		return libcm.ErrSyntax
	}
	return fmt.Errorf("%w: %s at line %d:%d", libcm.ErrSyntax, msg, p.cur.Line, p.cur.Col)
}

func (p *parser) unsupportedErr(msg string) error {
	return fmt.Errorf("%w: %s at line %d:%d", libcm.ErrUnsupportedSyntax, msg, p.cur.Line, p.cur.Col)
}

func (p *parser) expect(k TokenKind) error {
	if p.cur.Kind != k {
		if p.speculative > 0 {
			return libcm.ErrSyntax
		}
		return p.syntaxErr(fmt.Sprintf("unexpected token %q", p.cur.Lit))
	}
	return p.advance()
}

func (p *parser) isIdentOrKeyword() bool {
	return p.cur.Kind == TokIdent || p.cur.Kind.IsKeyword()
}

// isContextual reports whether p.cur is an unescaped identifier matching kw.
func (p *parser) isContextual(kw string) bool {
	return p.cur.Kind == TokIdent && !p.cur.Escaped && p.cur.Lit == kw
}

var strictReservedWords = map[string]struct{}{
	"implements": {},
	"interface":  {},
	"package":    {},
	"private":    {},
	"protected":  {},
	"public":     {},
	"static":     {},
}

func isStrictBindingForbidden(name string) bool {
	return name == "eval" || name == "arguments"
}

func (p *parser) inTopLevelModule() bool {
	return p.opts.Mode == ModeModule && p.fn != nil && p.fn.parent == nil && !p.inFieldInit && !p.inStaticBlock
}

func (p *parser) awaitIsKeyword() bool {
	if p.opts.Mode == ModeModule {
		return true
	}
	if p.inFieldInit {
		return false
	}
	if p.inStaticBlock || p.inArrowAwaitParams {
		return true
	}
	if p.fn != nil && p.fn.IsAsync {
		return true
	}
	return false
}

func (p *parser) isIdentToken() bool {
	return p.cur.Kind == TokIdent || (p.cur.Kind == TokAwait && !p.awaitIsKeyword())
}

func propNameFromNumber(raw string) (string, error) {
	f, err := parseNumberLiteral(raw)
	if err != nil {
		return "", err
	}
	return value.FormatNumber(f), nil
}

func (p *parser) propNameFromBigInt(raw string) (string, bool) {
	bi, ok := p.parseBigIntLiteral(raw)
	if !ok {
		return "", false
	}
	return bi.String(), true
}

// isValidIdent reports whether p.cur is a valid ECMAScript Identifier
// (i.e. TokIdent whose decoded name is not a ReservedWord or strict-mode FutureReservedWord).
func (p *parser) isValidIdent() bool {
	if p.cur.Kind == TokAwait {
		return !p.awaitIsKeyword()
	}
	if p.cur.Kind != TokIdent {
		return false
	}
	if p.cur.Escaped {
		if _, isKW := keywords[p.cur.Lit]; isKW {
			if p.cur.Lit == "await" && !p.awaitIsKeyword() {
				return true
			}
			return false
		}
	}
	if _, isStrictRW := strictReservedWords[p.cur.Lit]; isStrictRW {
		return false
	}
	return true
}

func (p *parser) requireValidIdent() error {
	if !p.isValidIdent() {
		return p.syntaxErr(fmt.Sprintf("unexpected reserved word %q", p.cur.Lit))
	}
	return nil
}

func (p *parser) consumeOptionalSemi() error {
	if p.cur.Kind == TokSemi {
		return p.advance()
	}
	return nil
}

func (p *parser) requireSemi() error {
	if p.cur.Kind == TokSemi {
		return p.advance()
	}
	if p.cur.Kind == TokEOF || p.cur.Kind == TokRBrace || p.cur.LineTerminatorBefore {
		return nil
	}
	return p.syntaxErr(fmt.Sprintf("expected ';' before %q", p.cur.Lit))
}

func (p *parser) pushScope(isFunc bool) int {
	id := len(p.fn.scopes)
	var sc *lexScope
	if cs := p.cs; cs != nil && cs.scopeSlabPos < len(cs.scopeSlab) {
		sc = &cs.scopeSlab[cs.scopeSlabPos]
		cs.scopeSlabPos++
	} else {
		sc = &lexScope{}
	}
	sc.id = id
	sc.parentID = p.curScopeID
	sc.isFuncScope = isFunc
	sc.entryPC = len(p.fn.Code)
	sc.declOrder = sc.inlineDeclOrder[:0]
	p.fn.scopes = append(p.fn.scopes, sc)
	p.curScopeID = id
	return id
}

func (p *parser) popScope() {
	if p.curScopeID > 0 {
		p.curScopeID = p.fn.scopes[p.curScopeID].parentID
	}
}

func (p *parser) newTempName() string {
	p.tempSeq++
	if p.tempSeq < len(tempNames) {
		return tempNames[p.tempSeq]
	}
	return "\x00tmp" + strconv.Itoa(p.tempSeq)
}

func (p *parser) declareVar(name string, kind varKind, scopeID int) (*varDecl, error) {
	if isStrictBindingForbidden(name) {
		return nil, p.syntaxErr(fmt.Sprintf("unexpected %q in strict mode", name))
	}
	targetScopeID := scopeID
	if kind == varVar {
		// Check enclosing lexical scopes within the same function (stopping at any
		// body var-scope boundary) for conflicting let/const/class/block-function
		// declarations, and record varCrossed so subsequent lexical declarations
		// in those blocks are also caught.
		targetScopeID = 0
		for sid := scopeID; sid > 0; sid = p.fn.scopes[sid].parentID {
			s := p.fn.scopes[sid]
			if s.isFuncScope {
				targetScopeID = sid
				break
			}
			if existing, ok := s.lookupDecl(name); ok {
				if existing.kind == varLet || existing.kind == varConst || existing.kind == varFunc {
					return nil, p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", name))
				}
			}
		}
		if scopeID > targetScopeID {
			if p.fn.varCrossedMax == nil {
				p.fn.varCrossedMax = make(map[string]int)
			}
			if scopeID > p.fn.varCrossedMax[name] {
				p.fn.varCrossedMax[name] = scopeID
			}
		}
	}
	sc := p.fn.scopes[targetScopeID]
	if targetScopeID > 0 && sc.isFuncScope && (kind == varLet || kind == varConst) {
		if _, isParam := p.fn.scopes[0].lookupDecl(name); isParam {
			return nil, p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", name))
		}
	}
	if targetScopeID > 0 && !sc.isFuncScope && (kind == varLet || kind == varConst || kind == varFunc) {
		if maxSID, ok := p.fn.varCrossedMax[name]; ok && maxSID >= targetScopeID {
			return nil, p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", name))
		}
	}
	if existing, ok := sc.lookupDecl(name); ok {
		isModuleTopLevel := p.opts.Mode == ModeModule && p.fn.parent == nil && targetScopeID == 0
		if kind == varVar && (existing.kind == varVar || existing.kind == varParam || (!isModuleTopLevel && (targetScopeID == 0 || sc.isFuncScope) && existing.kind == varFunc)) {
			return existing, nil
		}
		if !isModuleTopLevel && kind == varFunc && (targetScopeID == 0 || sc.isFuncScope) && (existing.kind == varFunc || existing.kind == varVar || existing.kind == varParam) {
			return existing, nil
		}
		return nil, p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", name))
	}
	initPC := -1
	if kind == varParam || kind == varVar || kind == varFunc {
		initPC = 0
	}
	d := sc.allocDecl(name, kind, targetScopeID, initPC)
	if p.opts.Mode == ModeScript && p.fn.parent == nil && targetScopeID == 0 {
		if kind == varVar || kind == varFunc {
			d.isGlobalVar = true
		} else if (kind == varLet || kind == varConst) && !strings.HasPrefix(name, "\x00") {
			d.isGlobalLex = true
		}
	}
	sc.insertDecl(d)
	return d, nil
}

func (p *parser) addNameRef(name string, scopeID int, line uint32) (uint16, error) {
	if len(p.fn.nameRefs) >= math.MaxUint16 {
		return 0, p.syntaxErr("too many identifier references in function")
	}
	idx := uint16(len(p.fn.nameRefs))
	p.fn.nameRefs = append(p.fn.nameRefs, nameRef{
		name:    name,
		scopeID: int32(scopeID),
		line:    line,
	})
	return idx, nil
}

func (p *parser) emitGetName(name string, scopeID int, line uint32) error {
	refIdx, err := p.addNameRef(name, scopeID, line)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpGetName, refIdx, line)
	return nil
}

func (p *parser) emitSetName(name string, scopeID int, line uint32) error {
	refIdx, err := p.addNameRef(name, scopeID, line)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpSetName, refIdx, line)
	return nil
}

func (p *parser) emitInitName(name string, scopeID int, decl *varDecl, line uint32) error {
	pc := len(p.fn.Code)
	refIdx, err := p.addNameRef(name, scopeID, line)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpInitName, refIdx, line)
	if decl != nil && decl.initPC < 0 {
		decl.initPC = pc
	}
	return nil
}

// parseStmt parses a single statement or declaration (StatementListItem).
// When captureResult is true (top-level ModeScript), expression statements
// store their result into the internal "\x00result" local, whose name is
// unrepresentable in user source so user bindings cannot collide with it.
func (p *parser) parseStmt(captureResult bool) error {
	return p.parseStmtEx(captureResult, true)
}

// parseStmtEx parses a statement. When allowDecl is false (single-statement
// positions such as if/else/while/do/for/label), lexical, class, and function
// declarations are rejected as ECMAScript compile-time Early Errors.
func (p *parser) parseStmtEx(captureResult bool, allowDecl bool) error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	p.stmtDepth++
	defer func() { p.stmtDepth-- }()
	line := p.cur.Line
	hint, err := p.consumeUsing(false)
	if err != nil {
		return err
	}
	if hint != noResource {
		if !allowDecl || p.fn.scopes[p.curScopeID].isCaseBlock ||
			(p.opts.Mode == ModeScript && p.fn.parent == nil && p.curScopeID == 0) {
			return p.syntaxErr("using declaration not allowed in this statement context")
		}
		if err := p.checkUsingContext(hint); err != nil {
			return err
		}
		if err := p.beginDisposalScope(line); err != nil {
			return err
		}
		if err := p.parseDeclarationList(varConst, true, hint); err != nil {
			return err
		}
		return p.requireSemi()
	}
	switch p.cur.Kind {
	case TokSemi:
		return p.advance()
	case TokLBrace:
		return p.parseBlockStmt()
	case TokConst, TokLet:
		if !allowDecl {
			return p.syntaxErr("lexical declaration cannot appear in a single-statement context")
		}
		return p.parseVarDeclStmt()
	case TokVar:
		return p.parseVarDeclStmt()
	case TokIf:
		return p.parseIfStmt()
	case TokWhile:
		return p.parseWhileStmt(nil)
	case TokDo:
		return p.parseDoWhileStmt(nil)
	case TokFor:
		return p.parseForStmt(nil)
	case TokSwitch:
		return p.parseSwitchStmt(nil)
	case TokBreak:
		return p.parseBreakStmt()
	case TokContinue:
		return p.parseContinueStmt()
	case TokReturn:
		return p.parseReturnStmt()
	case TokThrow:
		return p.parseThrowStmt()
	case TokTry:
		return p.parseTryStmt()
	case TokFunction:
		if !allowDecl {
			return p.syntaxErr("function declaration cannot appear in a single-statement context")
		}
		return p.parseFuncDecl(false, p.cur.Pos)
	case TokWith:
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		isWithStmt := p.cur.Kind == TokLParen
		p.restore(cp)
		if isWithStmt {
			return p.unsupportedErr("'with' statement is not supported")
		}
		return p.syntaxErr("unexpected token 'with'")
	case TokImport:
		// `import(...)` and `import.meta` are ExpressionStatements, not ImportDeclarations.
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		isExpr := p.cur.Kind == TokLParen || p.cur.Kind == TokDot
		p.restore(cp)
		if !isExpr {
			return p.parseImportDecl()
		}
	case TokExport:
		return p.parseExportDecl(classDecorators{})
	case TokEnum:
		return p.unsupportedErr("TypeScript 'enum' is not supported")
	case TokClass, TokAt:
		if !allowDecl {
			return p.syntaxErr("class declaration cannot appear in a single-statement context")
		}
		return p.parseClassStatement()
	case TokDebugger:
		if err := p.advance(); err != nil {
			return err
		}
		return p.consumeOptionalSemi()
	case TokAwait:
		if !p.awaitIsKeyword() {
			if handled, err := p.tryParseLabeledStmt(captureResult); handled || err != nil {
				return err
			}
		}
	case TokIdent:
		// Contextual keywords at statement start (unescaped only):
		// async function, interface, type, declare, namespace, using, or label:
		if !p.cur.Escaped {
			switch p.cur.Lit {
			case "async":
				asyncStart := p.cur.Pos
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
					if !allowDecl {
						return p.syntaxErr("async function declaration cannot appear in a single-statement context")
					}
					return p.parseFuncDecl(true, asyncStart)
				}
				p.restore(cp)
			case "interface":
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
					p.restore(cp)
					return p.skipInterfaceDecl()
				}
				p.restore(cp)
			case "type":
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind == TokAssign || p.cur.Kind == TokLt {
						p.restore(cp)
						return p.skipTypeAliasDecl()
					}
				}
				p.restore(cp)
			case "declare":
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if !p.cur.LineTerminatorBefore && (p.cur.Kind == TokConst || p.cur.Kind == TokLet ||
					p.cur.Kind == TokVar || p.cur.Kind == TokFunction || p.cur.Kind == TokClass ||
					p.cur.Kind == TokEnum || p.cur.Kind == TokIdent) {
					p.restore(cp)
					return p.skipDeclareDecl()
				}
				p.restore(cp)
			case "namespace":
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
					return p.unsupportedErr("TypeScript 'namespace' is not supported")
				}
				p.restore(cp)
			case "abstract":
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokClass && !p.cur.LineTerminatorBefore {
					return p.parseClassDecl()
				}
				p.restore(cp)
			}
		}
		// Check for labeled statement: `ident: stmt` (supports stacked labels `a: b: stmt`)
		if handled, err := p.tryParseLabeledStmt(captureResult); handled || err != nil {
			return err
		}
	}

	// Expression statement
	if err := p.parseExpr(); err != nil {
		return err
	}
	if captureResult {
		if err := p.emitSetName("\x00result", 0, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
	} else {
		p.fn.emitOp(OpPop, line)
	}
	return p.requireSemi()
}

func (p *parser) tryParseLabeledStmt(captureResult bool) (bool, error) {
	if !p.isValidIdent() {
		return false, p.syntaxErr(fmt.Sprintf("unexpected reserved word %q", p.cur.Lit))
	}
	if p.lex.state.pos <= len(p.lex.src) && strings.IndexByte(p.lex.src[p.lex.state.pos:], ':') < 0 {
		return false, nil
	}
	cp := p.checkpoint()
	label := p.cur.Lit
	if err := p.advance(); err != nil {
		return false, err
	}
	if p.cur.Kind != TokColon {
		p.restore(cp)
		return false, nil
	}
	if err := p.advance(); err != nil {
		return false, err
	}
	labels := []string{label}
	for _, e := range p.cfStack {
		if e.hasLabel(label) {
			return false, p.syntaxErr(fmt.Sprintf("duplicate label %q", label))
		}
	}
	// Collect any immediately stacked labels (`a: b: for (...)` or `a: b: { ... }`)
	for p.isValidIdent() {
		cp2 := p.checkpoint()
		nextLabel := p.cur.Lit
		if err := p.advance(); err != nil {
			return false, err
		}
		if p.cur.Kind == TokColon {
			if err := p.advance(); err != nil {
				return false, err
			}
			for _, prev := range labels {
				if prev == nextLabel {
					return false, p.syntaxErr(fmt.Sprintf("duplicate label %q", nextLabel))
				}
			}
			for _, e := range p.cfStack {
				if e.hasLabel(nextLabel) {
					return false, p.syntaxErr(fmt.Sprintf("duplicate label %q", nextLabel))
				}
			}
			labels = append(labels, nextLabel)
			continue
		}
		p.restore(cp2)
		break
	}
	switch p.cur.Kind {
	case TokWhile:
		return true, p.parseWhileStmt(labels)
	case TokDo:
		return true, p.parseDoWhileStmt(labels)
	case TokFor:
		return true, p.parseForStmt(labels)
	case TokSwitch:
		return true, p.parseSwitchStmt(labels)
	default:
		ctx := p.allocCF(cfEntry{kind: cfLabel, labels: labels, continuePC: -1})
		p.pushCF(ctx)
		err := p.parseStmtEx(captureResult, false)
		p.popCF()
		if err != nil {
			return false, err
		}
		for _, j := range ctx.breakJumps {
			p.fn.patchJump(j)
		}
		return true, nil
	}
}

func (p *parser) parseBlockStmt() error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	if err := p.expect(TokLBrace); err != nil {
		return err
	}
	p.pushScope(false)
	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		if err := p.parseStmt(false); err != nil {
			return err
		}
	}
	if err := p.endDisposalScope(p.cur.Line); err != nil {
		return err
	}
	sc := p.fn.scopes[p.curScopeID]
	if sc.hasHoisted && len(p.fn.Code) == sc.entryPC {
		p.fn.emitOp(OpPushUndef, p.cur.Line)
		p.fn.emitOp(OpPop, p.cur.Line)
	}
	p.popScope()
	return p.expect(TokRBrace)
}

func (p *parser) parseVarDeclStmt() error {
	kind := varVar
	switch p.cur.Kind {
	case TokConst:
		kind = varConst
	case TokLet:
		kind = varLet
	case TokVar:
		kind = varVar
	}
	if err := p.advance(); err != nil {
		return err
	}
	if err := p.parseVarDeclList(kind, true); err != nil {
		return err
	}
	return p.requireSemi()
}

func (p *parser) parseVarDeclList(kind varKind, allowIn bool) error {
	return p.parseDeclarationList(kind, allowIn, noResource)
}

func (p *parser) parseDeclarationList(kind varKind, allowIn bool, hint resourceHint) error {
	for {
		line := p.cur.Line
		switch p.cur.Kind {
		case TokLBrace, TokLBracket:
			if hint != noResource {
				return p.syntaxErr("using declarations require a binding identifier")
			}
			// Destructuring declaration: evaluate RHS first, then bind pattern.
			// We parse the pattern spec without emitting, then evaluate `= expr`,
			// then emit the bindings! To stay zero-AST, we save checkpoint at pattern,
			// skip the pattern + optional `: Type`, require `=`, emit RHS into a temp,
			// rewind to pattern to bind from the temp, and restore to after RHS!
			if err := p.parseDestructuringDecl(kind, allowIn); err != nil {
				return err
			}
		case TokIdent, TokAwait:
			if err := p.requireValidIdent(); err != nil {
				return err
			}
			name := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			if hint == noResource {
				// Optional TS definite assignment `!` (`let x!: number;`)
				if p.cur.Kind == TokBang && !p.cur.LineTerminatorBefore {
					if err := p.advance(); err != nil {
						return err
					}
				}
				if err := p.skipTypeAnnotation(); err != nil {
					return err
				}
			}
			decl, err := p.declareVar(name, kind, p.curScopeID)
			if err != nil {
				return err
			}
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				isAnon := p.isAnonymousFunctionExpr()
				if p.cur.Kind == TokClass || p.cur.Kind == TokAt {
					p.pendingClassName = name
				}
				err := p.parseAssignExpr(allowIn)
				p.pendingClassName = ""
				if err != nil {
					return err
				}
				if isAnon {
					if err := p.emitSetFuncName(name, line); err != nil {
						return err
					}
				}
				if hint != noResource {
					if err := p.emitAddDisposableResource(hint, line); err != nil {
						return err
					}
				}
				if kind == varVar {
					// var bindings are hoisted to undefined at frame entry; assign to the
					// existing slot/box rather than reinitializing so redeclarations preserve boxes.
					if err := p.emitSetName(name, p.curScopeID, line); err != nil {
						return err
					}
					p.fn.emitOp(OpPop, line)
				} else {
					if err := p.emitInitName(name, p.curScopeID, decl, line); err != nil {
						return err
					}
				}
			} else {
				if kind == varConst {
					return p.syntaxErr(fmt.Sprintf("missing initializer in const declaration %q", name))
				}
				if kind != varVar {
					// Bare `var x;` is a no-op at runtime: it is already hoisted to undefined
					// at frame entry, and redeclarations must preserve any existing value.
					p.fn.emitOp(OpPushUndef, line)
					if err := p.emitInitName(name, p.curScopeID, decl, line); err != nil {
						return err
					}
				}
			}
		default:
			return p.syntaxErr("expected variable name or destructuring pattern")
		}

		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		break
	}
	return nil
}

// parseDestructuringDecl compiles `const/let/var <pattern>[: Type] = <init>`
// without building an AST by using two lexer checkpoints.
func (p *parser) parseDestructuringDecl(kind varKind, allowIn bool) error {
	patCP := p.checkpoint()
	line := p.cur.Line
	if p.cur.Kind == TokLBrace {
		if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
			return err
		}
	} else {
		if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
			return err
		}
	}
	if err := p.skipTypeAnnotation(); err != nil {
		return err
	}
	if p.cur.Kind != TokAssign {
		return p.syntaxErr("missing initializer in destructuring declaration")
	}
	if err := p.advance(); err != nil {
		return err
	}
	// Evaluate initializer onto stack.
	if err := p.parseAssignExpr(allowIn); err != nil {
		return err
	}
	afterInitCP := p.checkpoint()

	// Rewind to pattern and emit bindings consuming the value on stack.
	p.restore(patCP)
	if err := p.emitBindPattern(kind, true, line); err != nil {
		return err
	}
	// Restore cursor to immediately after the initializer expression.
	p.restore(afterInitCP)
	return nil
}

// isAnonymousFunctionExpr reports whether the AssignmentExpression starting at
// p.cur is an ES262 IsAnonymousFunctionDefinition (function/generator/async/
// arrow/class expression without a binding name, optionally wrapped in one or
// more parenthesized CoverParenthesizedExpression layers without a comma).
func (p *parser) isAnonymousFunctionExpr() bool {
	cp := p.checkpoint()
	defer p.restore(cp)

	// Unwrap balanced leading '(' layers that do not contain a top-level comma
	// (so `(function(){})` is anonymous, while `(0, function(){})` is not).
	for p.cur.Kind == TokLParen {
		// Check if this '(' actually starts an arrow function `(...) => ...`.
		if p.isArrowAfterParen() {
			return true
		}
		if err := p.advance(); err != nil {
			return false
		}
		// Verify no top-level comma inside this parenthesized group.
		innerCP := p.checkpoint()
		depth := 0
		hasComma := false
		prevKind, prevLit := TokLParen, ""
		var braces lookaheadBraces
		for p.cur.Kind != TokEOF {
			p.scanLookaheadRegExp(prevKind, prevLit)
			switch p.cur.Kind {
			case TokLParen, TokLBracket, TokLBrace:
				depth++
			case TokRParen:
				if depth == 0 {
					goto doneScan
				}
				depth--
			case TokRBracket, TokRBrace:
				if depth > 0 {
					depth--
				}
			case TokComma:
				if depth == 0 {
					hasComma = true
					goto doneScan
				}
			}
			prevKind, prevLit = braces.token(p.cur, prevKind), p.cur.Lit
			if err := p.advance(); err != nil {
				return false
			}
		}
	doneScan:
		if hasComma {
			return false
		}
		p.restore(innerCP)
	}

	switch p.cur.Kind {
	case TokFunction:
		if err := p.advance(); err != nil {
			return false
		}
		if p.cur.Kind == TokStar {
			if err := p.advance(); err != nil {
				return false
			}
		}
		return p.cur.Kind == TokLParen
	case TokClass:
		if err := p.advance(); err != nil {
			return false
		}
		return p.cur.Kind == TokLBrace || p.cur.Kind == TokExtends
	case TokAwait:
		if p.awaitIsKeyword() {
			return false
		}
		if err := p.advance(); err != nil {
			return false
		}
		return p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore
	case TokIdent:
		if p.cur.Lit == "async" && !p.cur.Escaped {
			if err := p.advance(); err != nil {
				return false
			}
			if !p.cur.LineTerminatorBefore {
				if p.cur.Kind == TokFunction {
					if err := p.advance(); err != nil {
						return false
					}
					if p.cur.Kind == TokStar {
						if err := p.advance(); err != nil {
							return false
						}
					}
					return p.cur.Kind == TokLParen
				}
				if p.cur.Kind == TokLParen {
					return p.isArrowAfterParen()
				}
				if p.cur.Kind == TokIdent {
					if err := p.advance(); err != nil {
						return false
					}
					return p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore
				}
			}
			return p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore
		}
		if err := p.advance(); err != nil {
			return false
		}
		return p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore
	}
	return false
}

// isArrowAfterParen assumes p.cur is TokLParen and reports whether the matching
// ')' is immediately followed by '=>' (with no line terminator before '=>').
func (p *parser) isArrowAfterParen() bool {
	cp := p.checkpoint()
	defer p.restore(cp)
	if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
		return false
	}
	return p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore
}

func (p *parser) emitSetFuncName(name string, line uint32) error {
	if name == "" {
		return nil
	}
	cidx, err := p.fn.addStringConst(name)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpSetFuncName, cidx, line)
	return nil
}

// objectPatternHasRest assumes p.cur is right after '{' in an object binding
// pattern and reports whether the pattern contains a top-level `...rest`.
func (p *parser) objectPatternHasRest() bool {
	cp := p.checkpoint()
	defer p.restore(cp)
	depth := 0
	prevKind, prevLit := TokLBrace, ""
	var braces lookaheadBraces
	for p.cur.Kind != TokEOF {
		p.scanLookaheadRegExp(prevKind, prevLit)
		switch p.cur.Kind {
		case TokLBrace, TokLBracket, TokLParen:
			depth++
		case TokRBrace:
			if depth == 0 {
				return false
			}
			depth--
		case TokRBracket, TokRParen:
			if depth > 0 {
				depth--
			}
		case TokEllipsis:
			if depth == 0 {
				return true
			}
		}
		prevKind, prevLit = braces.token(p.cur, prevKind), p.cur.Lit
		if err := p.advance(); err != nil {
			return false
		}
	}
	return false
}

// emitBindPattern consumes the value on top of the stack and binds it to the
// identifier or nested object/array destructuring pattern at p.cur.
// When isDecl is true, variables are declared with kind and initialized via OpInitName;
// when isDecl is false, variables are assigned via OpSetName.
func (p *parser) emitBindPattern(kind varKind, isDecl bool, line uint32) error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	switch p.cur.Kind {
	case TokIdent, TokAwait:
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		name := p.cur.Lit
		tokLine := p.cur.Line
		if err := p.advance(); err != nil {
			return err
		}
		if isDecl {
			decl, err := p.declareVar(name, kind, p.curScopeID)
			if err != nil {
				return err
			}
			if kind == varVar {
				if err := p.emitSetName(name, p.curScopeID, tokLine); err != nil {
					return err
				}
				p.fn.emitOp(OpPop, tokLine)
			} else {
				if err := p.emitInitName(name, p.curScopeID, decl, tokLine); err != nil {
					return err
				}
			}
		} else {
			if isStrictBindingForbidden(name) {
				return p.syntaxErr(fmt.Sprintf("cannot assign to %q in strict mode", name))
			}
			if err := p.emitSetName(name, p.curScopeID, tokLine); err != nil {
				return err
			}
			p.fn.emitOp(OpPop, tokLine)
		}
		return nil

	case TokLBracket:
		// Array destructuring: [a, , b = def, ...rest]
		// Stack on entry: [iterable]
		if err := p.advance(); err != nil {
			return err
		}
		p.fn.emitOp(OpGetIter, line) // [iter]
		iterTmp := p.newTempName()
		iterDecl, err := p.declareVar(iterTmp, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		if err := p.emitInitName(iterTmp, p.curScopeID, iterDecl, line); err != nil { // []
			return err
		}
		doneTmp := p.newTempName()
		doneDecl, err := p.declareVar(doneTmp, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		p.fn.emitOp(OpPushFalse, line)
		if err := p.emitInitName(doneTmp, p.curScopeID, doneDecl, line); err != nil { // []
			return err
		}
		isThrowTmp := p.newTempName()
		isThrowDecl, err := p.declareVar(isThrowTmp, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		p.fn.emitOp(OpPushFalse, line)
		if err := p.emitInitName(isThrowTmp, p.curScopeID, isThrowDecl, line); err != nil { // []
			return err
		}

		tryPatch := p.fn.emitPushTry(line)
		for p.cur.Kind != TokRBracket && p.cur.Kind != TokEOF {
			if p.cur.Kind == TokComma {
				elLine := p.cur.Line
				// Elision: advance iterator only if !done
				if err := p.emitGetName(doneTmp, p.curScopeID, elLine); err != nil {
					return err
				}
				skipEl := p.fn.emitJump(OpJumpIfTrue, elLine)
				p.fn.emitOp(OpPushTrue, elLine)
				if err := p.emitSetName(doneTmp, p.curScopeID, elLine); err != nil {
					return err
				}
				p.fn.emitOp(OpPop, elLine)
				if err := p.emitGetName(iterTmp, p.curScopeID, elLine); err != nil {
					return err
				}
				p.fn.emitOp(OpIterNext, elLine) // [val, done]
				if err := p.emitSetName(doneTmp, p.curScopeID, elLine); err != nil {
					return err
				}
				p.fn.emitOp(OpPop, elLine) // pop done
				p.fn.emitOp(OpPop, elLine) // pop val
				p.fn.patchJump(skipEl)
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			if p.cur.Kind == TokEllipsis {
				restLine := p.cur.Line
				if err := p.advance(); err != nil {
					return err
				}
				var hasDT bool
				var dt destrTarget
				if !isDecl && !p.isNestedDestrPattern() {
					var err error
					dt, err = p.parseDestrTargetRef(restLine)
					if err != nil {
						return err
					}
					hasDT = true
				}
				// Collect remaining iterator items into a new array:
				p.fn.emitU16(OpNewArray, 0, restLine) // [arr]
				loopPC := len(p.fn.Code)
				if err := p.emitGetName(doneTmp, p.curScopeID, restLine); err != nil {
					return err
				}
				alreadyDone := p.fn.emitJump(OpJumpIfTrue, restLine)
				p.fn.emitOp(OpPushTrue, restLine)
				if err := p.emitSetName(doneTmp, p.curScopeID, restLine); err != nil {
					return err
				}
				p.fn.emitOp(OpPop, restLine)
				if err := p.emitGetName(iterTmp, p.curScopeID, restLine); err != nil {
					return err
				}
				p.fn.emitOp(OpIterNext, restLine) // [arr, val, done]
				p.fn.emitOp(OpDup, restLine)
				if err := p.emitSetName(doneTmp, p.curScopeID, restLine); err != nil {
					return err
				}
				p.fn.emitOp(OpPop, restLine)
				doneJump := p.fn.emitJump(OpJumpIfTrue, restLine)
				p.fn.emitOp(OpArrayPush, restLine) // [arr]
				backJump := p.fn.emitJump(OpJump, restLine)
				p.fn.patchJumpTo(backJump, loopPC)
				p.fn.patchJump(doneJump)
				p.fn.emitOp(OpPop, restLine) // pop undefined val -> [arr]
				p.fn.patchJump(alreadyDone)
				if hasDT {
					if err := p.emitStoreDestrTarget(dt, restLine); err != nil {
						return err
					}
				} else if err := p.emitBindPattern(kind, isDecl, restLine); err != nil {
					return err
				}
				if p.cur.Kind == TokComma {
					return p.syntaxErr("rest element may not have a trailing comma")
				}
				break
			}
			elemLine := p.cur.Line
			var hasElemDT bool
			var elemDT destrTarget
			if !isDecl && !p.isNestedDestrPattern() {
				var err error
				elemDT, err = p.parseDestrTargetRef(elemLine)
				if err != nil {
					return err
				}
				hasElemDT = true
			}
			if err := p.emitGetName(doneTmp, p.curScopeID, elemLine); err != nil {
				return err
			}
			isDoneJmp := p.fn.emitJump(OpJumpIfTrue, elemLine)
			// Mark done=true before OpIterNext so a throw inside .next() does not trigger IteratorClose.
			p.fn.emitOp(OpPushTrue, elemLine)
			if err := p.emitSetName(doneTmp, p.curScopeID, elemLine); err != nil {
				return err
			}
			p.fn.emitOp(OpPop, elemLine)
			if err := p.emitGetName(iterTmp, p.curScopeID, elemLine); err != nil {
				return err
			}
			p.fn.emitOp(OpIterNext, elemLine) // [val, done]
			if err := p.emitSetName(doneTmp, p.curScopeID, elemLine); err != nil {
				return err
			}
			p.fn.emitOp(OpPop, elemLine) // [val]
			gotValJmp := p.fn.emitJump(OpJump, elemLine)
			p.fn.patchJump(isDoneJmp)
			p.fn.emitOp(OpPushUndef, elemLine) // [undefined]
			p.fn.patchJump(gotValJmp)
			if hasElemDT {
				identName := ""
				if elemDT.lhs.kind == lhsIdent {
					identName = elemDT.lhs.name
				}
				if err := p.emitDestrDefaultIfAssign(identName, elemLine); err != nil {
					return err
				}
				if err := p.emitStoreDestrTarget(elemDT, elemLine); err != nil {
					return err
				}
			} else if err := p.emitBindElementWithDefault(kind, isDecl, elemLine); err != nil {
				return err
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		// Normal completion: pop try, jump to finally.
		p.fn.emitOp(OpPopTry, line)
		normJump := p.fn.emitJump(OpJump, line)

		// Catch: mark isThrow=true and rethrow so finally runs IteratorCloseAbrupt.
		catchPC := len(p.fn.Code)
		p.fn.emitOp(OpPushTrue, line)
		if err := p.emitSetName(isThrowTmp, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
		p.fn.emitOp(OpThrow, line)

		// Finally: close iterator if !done (abrupt if isThrow, normal/return otherwise).
		finallyPC := len(p.fn.Code)
		p.fn.patchJump(normJump)
		if err := p.emitGetName(doneTmp, p.curScopeID, line); err != nil {
			return err
		}
		skipClose := p.fn.emitJump(OpJumpIfTrue, line)
		if err := p.emitGetName(iterTmp, p.curScopeID, line); err != nil {
			return err
		}
		if err := p.emitGetName(isThrowTmp, p.curScopeID, line); err != nil {
			return err
		}
		notThrowJump := p.fn.emitJump(OpJumpIfFalse, line)
		p.fn.emitOp(OpIterCloseAbrupt, line)
		afterCloseJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(notThrowJump)
		p.fn.emitOp(OpIterClose, line)
		p.fn.patchJump(afterCloseJump)
		p.fn.patchJump(skipClose)
		endFinPatch := p.fn.emitJump(OpEndFinally, line)
		p.fn.patchJumpTo(endFinPatch, finallyPC)

		p.fn.patchTryOffsets(tryPatch, catchPC, finallyPC)
		return p.expect(TokRBracket)

	case TokLBrace:
		// Object destructuring: { a, b: c = def, [expr]: d, ...rest }
		// Stack on entry: [obj]
		if err := p.advance(); err != nil {
			return err
		}
		p.fn.emitOp(OpRequireObj, line)
		hasRest := p.objectPatternHasRest()
		var exclTmp string
		if hasRest {
			exclTmp = p.newTempName()
			exclDecl, err := p.declareVar(exclTmp, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			p.fn.emitU16(OpNewArray, 0, line)
			if err := p.emitInitName(exclTmp, p.curScopeID, exclDecl, line); err != nil {
				return err
			}
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			propLine := p.cur.Line
			if p.cur.Kind == TokEllipsis {
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokLBracket || p.cur.Kind == TokLBrace {
					return p.syntaxErr("rest element in object destructuring must be an identifier")
				}
				if !isDecl {
					dt, err := p.parseDestrTargetRef(propLine)
					if err != nil {
						return err
					}
					p.fn.emitOp(OpDup, propLine) // [obj, obj]
					if err := p.emitGetName(exclTmp, p.curScopeID, propLine); err != nil {
						return err
					}
					p.fn.emitOp(OpObjectRest, propLine) // [obj, restObj]
					if err := p.emitStoreDestrTarget(dt, propLine); err != nil {
						return err
					}
				} else {
					p.fn.emitOp(OpDup, propLine) // [obj, obj]
					if err := p.emitGetName(exclTmp, p.curScopeID, propLine); err != nil {
						return err
					}
					p.fn.emitOp(OpObjectRest, propLine) // [obj, restObj]
					if err := p.emitBindPattern(kind, isDecl, propLine); err != nil {
						return err
					}
				}
				if p.cur.Kind == TokComma {
					return p.syntaxErr("rest element may not have a trailing comma")
				}
				break
			}
			p.fn.emitOp(OpDup, propLine) // [obj, obj]
			if p.cur.Kind == TokLBracket {
				// Computed property key: `[expr]: target`
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				if err := p.expect(TokRBracket); err != nil {
					return err
				}
				p.fn.emitOp(OpToPropertyKey, propLine) // [obj, obj, propKey]
				if hasRest {
					p.fn.emitOp(OpDup, propLine) // [obj, obj, propKey, propKey]
					if err := p.emitGetName(exclTmp, p.curScopeID, propLine); err != nil {
						return err
					}
					p.fn.emitOp(OpSwap, propLine)
					p.fn.emitOp(OpArrayPush, propLine)
					p.fn.emitOp(OpPop, propLine) // [obj, obj, propKey]
				}
				if err := p.expect(TokColon); err != nil {
					return err
				}
				if !isDecl && !p.isNestedDestrPattern() {
					keyTmp := p.newTempName()
					keyDecl, err := p.declareVar(keyTmp, varLet, p.curScopeID)
					if err != nil {
						return err
					}
					if err := p.emitInitName(keyTmp, p.curScopeID, keyDecl, propLine); err != nil { // [obj, obj]
						return err
					}
					dt, err := p.parseDestrTargetRef(propLine)
					if err != nil {
						return err
					}
					if err := p.emitGetName(keyTmp, p.curScopeID, propLine); err != nil { // [obj, obj, propKey]
						return err
					}
					p.fn.emitOp(OpGetElem, propLine) // [obj, val]
					identName := ""
					if dt.lhs.kind == lhsIdent {
						identName = dt.lhs.name
					}
					if err := p.emitDestrDefaultIfAssign(identName, propLine); err != nil {
						return err
					}
					if err := p.emitStoreDestrTarget(dt, propLine); err != nil {
						return err
					}
				} else {
					p.fn.emitOp(OpGetElem, propLine) // [obj, val]
					if err := p.emitBindElementWithDefault(kind, isDecl, propLine); err != nil {
						return err
					}
				}
			} else {
				var propName string
				var isShorthandCandidate bool
				switch p.cur.Kind {
				case TokIdent, TokAwait:
					propName = p.cur.Lit
					isShorthandCandidate = p.isValidIdent()
				case TokString:
					propName = p.cur.Lit
				case TokNumber:
					var err error
					propName, err = propNameFromNumber(p.cur.Lit)
					if err != nil {
						return p.syntaxErr(err.Error())
					}
				case TokBigInt:
					var ok bool
					propName, ok = p.propNameFromBigInt(p.cur.Lit)
					if !ok {
						return p.syntaxErr(fmt.Sprintf("invalid BigInt literal %qn", p.cur.Lit))
					}
				default:
					if p.cur.Kind.IsKeyword() {
						propName = p.cur.Lit
					} else {
						return p.syntaxErr("expected property name in object destructuring")
					}
				}
				if err := p.advance(); err != nil {
					return err
				}
				cidx, err := p.fn.addStringConst(propName)
				if err != nil {
					return err
				}
				if hasRest {
					if err := p.emitGetName(exclTmp, p.curScopeID, propLine); err != nil {
						return err
					}
					p.fn.emitU16(OpPushConst, cidx, propLine)
					p.fn.emitOp(OpArrayPush, propLine)
					p.fn.emitOp(OpPop, propLine)
				}
				if p.cur.Kind == TokColon {
					if err := p.advance(); err != nil {
						return err
					}
					if !isDecl && !p.isNestedDestrPattern() {
						dt, err := p.parseDestrTargetRef(propLine)
						if err != nil {
							return err
						}
						p.fn.emitU16(OpGetProp, cidx, propLine) // [obj, val]
						identName := ""
						if dt.lhs.kind == lhsIdent {
							identName = dt.lhs.name
						}
						if err := p.emitDestrDefaultIfAssign(identName, propLine); err != nil {
							return err
						}
						if err := p.emitStoreDestrTarget(dt, propLine); err != nil {
							return err
						}
					} else {
						p.fn.emitU16(OpGetProp, cidx, propLine) // [obj, val]
						if err := p.emitBindElementWithDefault(kind, isDecl, propLine); err != nil {
							return err
						}
					}
				} else {
					p.fn.emitU16(OpGetProp, cidx, propLine) // [obj, val]
					if !isShorthandCandidate {
						return p.syntaxErr("expected ':' after non-identifier property in destructuring")
					}
					// Optional default: `{ a = 1 }`
					if p.cur.Kind == TokAssign {
						if err := p.advance(); err != nil {
							return err
						}
						// If val !== undefined, skip default
						p.fn.emitOp(OpDup, propLine)
						p.fn.emitOp(OpPushUndef, propLine)
						p.fn.emitOp(OpStrictEq, propLine)
						skipDef := p.fn.emitJump(OpJumpIfFalse, propLine)
						p.fn.emitOp(OpPop, propLine)
						isAnon := p.isAnonymousFunctionExpr()
						if err := p.parseAssignExpr(true); err != nil {
							return err
						}
						if isAnon {
							if err := p.emitSetFuncName(propName, propLine); err != nil {
								return err
							}
						}
						p.fn.patchJump(skipDef)
					}
					if isDecl {
						decl, err := p.declareVar(propName, kind, p.curScopeID)
						if err != nil {
							return err
						}
						if err := p.emitInitName(propName, p.curScopeID, decl, propLine); err != nil {
							return err
						}
					} else {
						if isStrictBindingForbidden(propName) {
							return p.syntaxErr(fmt.Sprintf("cannot assign to %q in strict mode", propName))
						}
						if err := p.emitSetName(propName, p.curScopeID, propLine); err != nil {
							return err
						}
						p.fn.emitOp(OpPop, propLine)
					}
				}
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		p.fn.emitOp(OpPop, line) // pop obj
		return p.expect(TokRBrace)

	default:
		return p.syntaxErr("invalid destructuring target")
	}
}

func (p *parser) emitBindElementWithDefault(kind varKind, isDecl bool, line uint32) error {
	// Look ahead past the pattern to see if `= defaultExpr` follows.
	patCP := p.checkpoint()
	var singleIdentName string
	switch p.cur.Kind {
	case TokIdent, TokAwait:
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		singleIdentName = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	case TokLBrace:
		if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
			return err
		}
	case TokLBracket:
		if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
			return err
		}
	default:
		return p.syntaxErr("expected binding pattern")
	}
	if p.cur.Kind == TokAssign {
		if err := p.advance(); err != nil {
			return err
		}
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpPushUndef, line)
		p.fn.emitOp(OpStrictEq, line)
		skipDef := p.fn.emitJump(OpJumpIfFalse, line)
		p.fn.emitOp(OpPop, line)
		isAnon := singleIdentName != "" && p.isAnonymousFunctionExpr()
		if err := p.parseAssignExpr(true); err != nil {
			return err
		}
		if isAnon {
			if err := p.emitSetFuncName(singleIdentName, line); err != nil {
				return err
			}
		}
		p.fn.patchJump(skipDef)
		afterDefCP := p.checkpoint()
		p.restore(patCP)
		if err := p.emitBindPattern(kind, isDecl, line); err != nil {
			return err
		}
		p.restore(afterDefCP)
		return nil
	}
	p.restore(patCP)
	return p.emitBindPattern(kind, isDecl, line)
}

type destrTarget struct {
	lhs  lhsInfo
	tmps []string
}

func (p *parser) isNestedDestrPattern() bool {
	if p.cur.Kind != TokLBrace && p.cur.Kind != TokLBracket {
		return false
	}
	cp := p.checkpoint()
	defer p.restore(cp)
	if p.cur.Kind == TokLBrace {
		if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
			return false
		}
	} else {
		if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
			return false
		}
	}
	return p.cur.Kind != TokDot && p.cur.Kind != TokLBracket && p.cur.Kind != TokOptChain && p.cur.Kind != TokLParen
}

func (p *parser) parseDestrTargetRef(line uint32) (destrTarget, error) {
	lhs, err := p.parseMemberAndCallExpr(true)
	if err != nil {
		return destrTarget{}, err
	}
	if lhs.kind == lhsNone || lhs.inOptChain {
		return destrTarget{}, p.syntaxErr("invalid left-hand side in destructuring assignment")
	}
	if lhs.kind == lhsIdent && isStrictBindingForbidden(lhs.name) {
		return destrTarget{}, p.syntaxErr(fmt.Sprintf("cannot assign to %q in strict mode", lhs.name))
	}
	p.rewindLHS(lhs)
	slotCount := 0
	switch lhs.kind {
	case lhsProp:
		slotCount = 1
	case lhsElem, lhsPrivate, lhsSuperProp:
		slotCount = 2
	case lhsSuperElem:
		slotCount = 3
	}
	tmps := make([]string, slotCount)
	for i := slotCount - 1; i >= 0; i-- {
		tmp := p.newTempName()
		decl, err := p.declareVar(tmp, varLet, p.curScopeID)
		if err != nil {
			return destrTarget{}, err
		}
		if err := p.emitInitName(tmp, p.curScopeID, decl, line); err != nil {
			return destrTarget{}, err
		}
		tmps[i] = tmp
	}
	return destrTarget{lhs: lhs, tmps: tmps}, nil
}

func (p *parser) emitStoreDestrTarget(dt destrTarget, line uint32) error {
	if dt.lhs.kind == lhsIdent {
		if err := p.emitSetName(dt.lhs.name, dt.lhs.scopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
		return nil
	}
	valTmp := p.newTempName()
	valDecl, err := p.declareVar(valTmp, varLet, p.curScopeID)
	if err != nil {
		return err
	}
	if err := p.emitInitName(valTmp, p.curScopeID, valDecl, line); err != nil {
		return err
	}
	for _, tmp := range dt.tmps {
		if err := p.emitGetName(tmp, p.curScopeID, line); err != nil {
			return err
		}
	}
	if err := p.emitGetName(valTmp, p.curScopeID, line); err != nil {
		return err
	}
	if err := p.emitLHSStore(dt.lhs, line); err != nil {
		return err
	}
	p.fn.emitOp(OpPop, line)
	return nil
}

func (p *parser) emitDestrDefaultIfAssign(singleIdentName string, line uint32) error {
	if p.cur.Kind != TokAssign {
		return nil
	}
	if err := p.advance(); err != nil {
		return err
	}
	p.fn.emitOp(OpDup, line)
	p.fn.emitOp(OpPushUndef, line)
	p.fn.emitOp(OpStrictEq, line)
	skipDef := p.fn.emitJump(OpJumpIfFalse, line)
	p.fn.emitOp(OpPop, line)
	isAnon := singleIdentName != "" && p.isAnonymousFunctionExpr()
	if err := p.parseAssignExpr(true); err != nil {
		return err
	}
	if isAnon {
		if err := p.emitSetFuncName(singleIdentName, line); err != nil {
			return err
		}
	}
	p.fn.patchJump(skipDef)
	return nil
}

func (p *parser) parseIfStmt() error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'if'
		return err
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseExpr(); err != nil {
		return err
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	elseJump := p.fn.emitJump(OpJumpIfFalse, line)
	if err := p.parseStmtEx(false, false); err != nil {
		return err
	}
	if p.cur.Kind == TokElse {
		endJump := p.fn.emitJump(OpJump, p.cur.Line)
		p.fn.patchJump(elseJump)
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.parseStmtEx(false, false); err != nil {
			return err
		}
		p.fn.patchJump(endJump)
	} else {
		p.fn.patchJump(elseJump)
	}
	return nil
}

func (p *parser) parseWhileStmt(labels []string) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'while'
		return err
	}
	loopPC := len(p.fn.Code)
	ctx := p.allocCF(cfEntry{kind: cfLoop, labels: labels, continuePC: loopPC})
	p.pushCF(ctx)
	defer p.popCF()

	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseExpr(); err != nil {
		return err
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	exitJump := p.fn.emitJump(OpJumpIfFalse, line)
	if err := p.parseStmtEx(false, false); err != nil {
		return err
	}
	backJump := p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(backJump, loopPC)
	p.fn.patchJump(exitJump)
	for _, j := range ctx.breakJumps {
		p.fn.patchJump(j)
	}
	return nil
}

func (p *parser) parseDoWhileStmt(labels []string) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'do'
		return err
	}
	bodyPC := len(p.fn.Code)
	ctx := p.allocCF(cfEntry{kind: cfLoop, labels: labels, continuePC: -1})
	p.pushCF(ctx)
	defer p.popCF()

	if err := p.parseStmtEx(false, false); err != nil {
		return err
	}
	for _, j := range ctx.continueJumps {
		p.fn.patchJump(j)
	}
	if err := p.expect(TokWhile); err != nil {
		return err
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseExpr(); err != nil {
		return err
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	backJump := p.fn.emitJump(OpJumpIfTrue, line)
	p.fn.patchJumpTo(backJump, bodyPC)
	for _, j := range ctx.breakJumps {
		p.fn.patchJump(j)
	}
	return p.consumeOptionalSemi()
}

func (p *parser) parseForStmt(labels []string) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'for'
		return err
	}
	isForAwait := false
	if p.cur.Kind == TokAwait {
		if !(p.fn.IsAsync || p.inTopLevelModule()) {
			return p.syntaxErr("'for await' is only valid in async functions")
		}
		if p.inTopLevelModule() {
			p.ensureModule().HasTLA = true
		}
		isForAwait = true
		if err := p.advance(); err != nil {
			return err
		}
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}

	p.pushScope(false)
	defer p.popScope()

	hint, err := p.consumeUsing(true)
	if err != nil {
		return err
	}
	if hint != noResource {
		return p.parseUsingFor(labels, hint, isForAwait, line)
	}

	// Detect `for (const/let/var pattern of/in expr)` vs classic `for (init; cond; post)`.
	if p.cur.Kind == TokConst || p.cur.Kind == TokLet || p.cur.Kind == TokVar {
		declKind := varVar
		if p.cur.Kind == TokConst {
			declKind = varConst
		} else if p.cur.Kind == TokLet {
			declKind = varLet
		}
		headerCP := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		patCP := p.checkpoint()
		// Skip pattern
		switch p.cur.Kind {
		case TokIdent, TokAwait:
			if err := p.requireValidIdent(); err != nil {
				return err
			}
			if err := p.advance(); err != nil {
				return err
			}
		case TokLBrace:
			if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
				return err
			}
		case TokLBracket:
			if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
				return err
			}
		default:
			return p.syntaxErr("expected variable declaration in 'for' header")
		}
		if err := p.skipTypeAnnotation(); err != nil {
			return err
		}
		if p.isContextual("of") || p.cur.Kind == TokIn {
			isForIn := p.cur.Kind == TokIn
			if isForAwait && isForIn {
				return p.syntaxErr("'for await' cannot be used with 'in'")
			}
			if err := p.advance(); err != nil {
				return err
			}
			return p.parseForEachLoop(labels, patCP, declKind, true, isForIn, isForAwait, line, noResource)
		}
		if isForAwait {
			return p.syntaxErr("expected 'of' in 'for await' loop")
		}
		// Classic `for (const/let/var ...; cond; post)`
		p.restore(headerCP)
		if err := p.advance(); err != nil {
			return err
		}
		childFuncsBefore := len(p.fn.ChildFuncs)
		if err := p.parseVarDeclList(declKind, false); err != nil {
			return err
		}
		if isForAwait {
			return p.syntaxErr("expected 'of' in 'for await' loop")
		}
		if err := p.expect(TokSemi); err != nil {
			return err
		}
		reboxInit := declKind == varLet && len(p.fn.ChildFuncs) > childFuncsBefore
		return p.parseClassicForTail(labels, line, declKind == varLet, reboxInit)
	}

	// Non-declaration `for` init: check for `for (lhs of/in expr)` vs `for (expr; cond; post)`
	if p.cur.Kind != TokSemi {
		patCP := p.checkpoint()
		startsLHS := p.isIdentToken() || p.cur.Kind == TokLBrace || p.cur.Kind == TokLBracket ||
			p.cur.Kind == TokLParen || p.cur.Kind == TokThis || p.cur.Kind == TokSuper
		if startsLHS {
			isBareAsync := p.cur.Kind == TokIdent && p.cur.Lit == "async" && !p.cur.Escaped
			switch p.cur.Kind {
			case TokIdent, TokAwait, TokThis, TokSuper:
				if err := p.advance(); err != nil {
					return err
				}
			case TokLParen:
				isBareAsync = false
				if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
					return err
				}
			case TokLBrace:
				isBareAsync = false
				if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
					return err
				}
			case TokLBracket:
				isBareAsync = false
				if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
					return err
				}
			}
			for {
				if p.cur.Kind == TokDot {
					isBareAsync = false
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind != TokEOF {
						if err := p.advance(); err != nil {
							return err
						}
					}
					continue
				}
				if p.cur.Kind == TokLBracket {
					isBareAsync = false
					if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
						return err
					}
					continue
				}
				if p.cur.Kind == TokLParen {
					isBareAsync = false
					if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
						return err
					}
					continue
				}
				break
			}
			if p.isContextual("of") || p.cur.Kind == TokIn {
				isForIn := p.cur.Kind == TokIn
				if isForAwait && isForIn {
					return p.syntaxErr("'for await' cannot be used with 'in'")
				}
				if !isForIn && !isForAwait && isBareAsync {
					// `for (async of => ...; ...; ...)` is a classic for-loop whose
					// initializer is an async arrow function with parameter `of`.
					ofCP := p.checkpoint()
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore {
						p.restore(patCP)
						goto classicForInit
					}
					p.restore(ofCP)
					return p.syntaxErr("the left-hand side of a for-of loop may not be 'async'")
				}
				if err := p.advance(); err != nil {
					return err
				}
				return p.parseForEachLoop(labels, patCP, varVar, false, isForIn, isForAwait, line, noResource)
			}
			if isForAwait {
				return p.syntaxErr("expected 'of' in 'for await' loop")
			}
			p.restore(patCP)
		}
	classicForInit:
		if err := p.parseExprNoIn(); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
	}
	if isForAwait {
		return p.syntaxErr("expected 'of' in 'for await' loop")
	}
	if err := p.expect(TokSemi); err != nil {
		return err
	}
	return p.parseClassicForTail(labels, line, false, false)
}

func (p *parser) declarePatternTDZ(kind varKind) error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	switch p.cur.Kind {
	case TokIdent, TokAwait:
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		name := p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
		_, err := p.declareVar(name, kind, p.curScopeID)
		return err
	case TokLBracket:
		if err := p.advance(); err != nil {
			return err
		}
		for p.cur.Kind != TokRBracket && p.cur.Kind != TokEOF {
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			if p.cur.Kind == TokEllipsis {
				if err := p.advance(); err != nil {
					return err
				}
			}
			if err := p.declarePatternTDZ(kind); err != nil {
				return err
			}
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.skipAssignExprInPattern(); err != nil {
					return err
				}
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		return p.expect(TokRBracket)
	case TokLBrace:
		if err := p.advance(); err != nil {
			return err
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if p.cur.Kind == TokEllipsis {
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.declarePatternTDZ(kind); err != nil {
					return err
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return err
					}
					continue
				}
				break
			}
			if p.cur.Kind == TokLBracket {
				if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
					return err
				}
				if err := p.expect(TokColon); err != nil {
					return err
				}
				if err := p.declarePatternTDZ(kind); err != nil {
					return err
				}
			} else {
				propName := p.cur.Lit
				isSh := p.isValidIdent()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokColon {
					if err := p.advance(); err != nil {
						return err
					}
					if err := p.declarePatternTDZ(kind); err != nil {
						return err
					}
				} else if isSh {
					if _, err := p.declareVar(propName, kind, p.curScopeID); err != nil {
						return err
					}
				}
			}
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.skipAssignExprInPattern(); err != nil {
					return err
				}
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		return p.expect(TokRBrace)
	default:
		return nil
	}
}

func (p *parser) skipAssignExprInPattern() error {
	depth := 0
	for p.cur.Kind != TokEOF {
		switch p.cur.Kind {
		case TokLParen, TokLBracket, TokLBrace:
			depth++
		case TokRParen, TokRBracket, TokRBrace:
			if depth == 0 {
				return nil
			}
			depth--
		case TokComma:
			if depth == 0 {
				return nil
			}
		}
		if err := p.advance(); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) parseForEachLoop(labels []string, patCP parserCheckpoint, declKind varKind, isDecl bool, isForIn bool, isForAwait bool, line uint32, hint resourceHint) error {
	hasTDZ := isDecl && (declKind == varLet || declKind == varConst)
	if hasTDZ {
		p.pushScope(false)
		rhsCP := p.checkpoint()
		p.restore(patCP)
		if err := p.declarePatternTDZ(declKind); err != nil {
			p.popScope()
			return err
		}
		p.restore(rhsCP)
	}
	var rhsErr error
	if isForIn {
		rhsErr = p.parseExpr()
	} else {
		rhsErr = p.parseAssignExpr(true)
	}
	if hasTDZ {
		p.popScope()
	}
	if rhsErr != nil {
		return rhsErr
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	bodyCP := p.checkpoint()

	if isForIn {
		p.fn.emitOp(OpForInInit, line)

		loopPC := len(p.fn.Code)
		ctx := p.allocCF(cfEntry{kind: cfLoop, labels: labels, stackSlots: 1, continuePC: loopPC})
		p.pushCF(ctx)
		defer p.popCF()

		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpForInNext, line) // [iter, key, done]
		exitJump := p.fn.emitJump(OpJumpIfTrue, line)

		// Bind iteration variable(s) in a fresh per-iteration block scope.
		p.pushScope(false)
		p.restore(patCP)
		if !isDecl && !p.isNestedDestrPattern() {
			dt, err := p.parseDestrTargetRef(line)
			if err != nil {
				return err
			}
			if err := p.emitStoreDestrTarget(dt, line); err != nil {
				return err
			}
		} else if err := p.emitBindPattern(declKind, isDecl, line); err != nil {
			return err
		}
		p.restore(bodyCP)

		if err := p.parseStmtEx(false, false); err != nil {
			return err
		}
		p.popScope()

		backJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJumpTo(backJump, loopPC)
		p.fn.patchJump(exitJump)
		p.fn.emitOp(OpPop, line) // pop undefined val from done iter
		for _, j := range ctx.breakJumps {
			p.fn.patchJump(j)
		}
		p.fn.emitOp(OpPop, line) // pop iterator
		return nil
	}

	if isForAwait {
		p.fn.emitOp(OpGetAsyncIter, line)
	} else {
		p.fn.emitOp(OpGetIter, line)
	}
	p.pushScope(false)
	iterTmp := p.newTempName()
	iterDecl, err := p.declareVar(iterTmp, varLet, p.curScopeID)
	if err != nil {
		p.popScope()
		return err
	}
	if err := p.emitInitName(iterTmp, p.curScopeID, iterDecl, line); err != nil {
		return err
	}
	doneTmp := p.newTempName()
	doneDecl, err := p.declareVar(doneTmp, varLet, p.curScopeID)
	if err != nil {
		p.popScope()
		return err
	}
	p.fn.emitOp(OpPushFalse, line)
	if err := p.emitInitName(doneTmp, p.curScopeID, doneDecl, line); err != nil {
		return err
	}
	isThrowTmp := p.newTempName()
	isThrowDecl, err := p.declareVar(isThrowTmp, varLet, p.curScopeID)
	if err != nil {
		p.popScope()
		return err
	}
	p.fn.emitOp(OpPushFalse, line)
	if err := p.emitInitName(isThrowTmp, p.curScopeID, isThrowDecl, line); err != nil {
		return err
	}

	tryPatch := p.fn.emitPushTry(line)
	tryEntry := p.allocCF(cfEntry{kind: cfTry})
	p.pushCF(tryEntry)

	loopPC := len(p.fn.Code)
	ctx := p.allocCF(cfEntry{kind: cfLoop, labels: labels, stackSlots: 0, continuePC: loopPC})
	p.pushCF(ctx)

	// Mark done=true before OpIterNext / OpAsyncIterNext so a throw inside .next() (or await) does not trigger IteratorClose.
	p.fn.emitOp(OpPushTrue, line)
	if err := p.emitSetName(doneTmp, p.curScopeID, line); err != nil {
		return err
	}
	p.fn.emitOp(OpPop, line)
	if err := p.emitGetName(iterTmp, p.curScopeID, line); err != nil {
		return err
	}
	if isForAwait {
		p.fn.emitOp(OpAsyncIterNext, line) // [nextPromise]
		p.fn.emitOp(OpAwait, line)         // [resultObj]
		p.fn.emitOp(OpIterResult, line)    // [val, done]
	} else {
		p.fn.emitOp(OpIterNext, line) // [val, done]
	}
	p.fn.emitOp(OpDup, line) // [val, done, done]
	if err := p.emitSetName(doneTmp, p.curScopeID, line); err != nil {
		return err
	}
	p.fn.emitOp(OpPop, line) // [val, done]
	exitJump := p.fn.emitJump(OpJumpIfTrue, line)

	// Bind iteration variable(s) in a fresh per-iteration block scope.
	p.pushScope(false)
	if hint != noResource {
		// The try handler must save the stack height without the iteration
		// value, which will be consumed while initializing the binding.
		const iterationValue = "\x00iterationResource"
		decl, err := p.declareVar(iterationValue, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		if err := p.emitInitName(iterationValue, p.curScopeID, decl, line); err != nil {
			return err
		}
		if err := p.beginDisposalScope(line); err != nil {
			return err
		}
		if err := p.emitGetName(iterationValue, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPushUndef, line)
		if err := p.emitSetName(iterationValue, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
		if err := p.emitAddDisposableResource(hint, line); err != nil {
			return err
		}
	}
	p.restore(patCP)
	if !isDecl && !p.isNestedDestrPattern() {
		dt, err := p.parseDestrTargetRef(line)
		if err != nil {
			p.popScope()
			p.popCF()
			p.popCF()
			p.popScope()
			return err
		}
		if err := p.emitStoreDestrTarget(dt, line); err != nil {
			p.popScope()
			p.popCF()
			p.popCF()
			p.popScope()
			return err
		}
	} else if err := p.emitBindPattern(declKind, isDecl, line); err != nil {
		p.popScope()
		p.popCF()
		p.popCF()
		p.popScope()
		return err
	}
	p.restore(bodyCP)

	if err := p.parseStmtEx(false, false); err != nil {
		p.popScope()
		p.popCF()
		p.popCF()
		p.popScope()
		return err
	}
	if err := p.endDisposalScope(line); err != nil {
		return err
	}
	p.popScope()

	backJump := p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(backJump, loopPC)
	p.fn.patchJump(exitJump)
	p.fn.emitOp(OpPop, line) // pop undefined val from done iter
	for _, j := range ctx.breakJumps {
		p.fn.patchJump(j)
	}
	p.popCF() // ctx

	p.fn.emitOp(OpPopTry, line)
	normJump := p.fn.emitJump(OpJump, line)

	catchPC := len(p.fn.Code)
	p.fn.emitOp(OpPushTrue, line)
	if err := p.emitSetName(isThrowTmp, p.curScopeID, line); err != nil {
		return err
	}
	p.fn.emitOp(OpPop, line)
	p.fn.emitOp(OpThrow, line)

	p.popCF() // tryEntry

	finallyPC := len(p.fn.Code)
	p.fn.patchJump(normJump)
	closeGuard := p.fn.emitPushTry(line)
	if err := p.emitGetName(doneTmp, p.curScopeID, line); err != nil {
		return err
	}
	skipClose := p.fn.emitJump(OpJumpIfTrue, line)

	if isForAwait {
		retPropIdx, err := p.fn.addStringConst("return")
		if err != nil {
			p.popScope()
			return err
		}
		objStrIdx, err := p.fn.addStringConst("object")
		if err != nil {
			p.popScope()
			return err
		}
		fnStrIdx, err := p.fn.addStringConst("function")
		if err != nil {
			p.popScope()
			return err
		}
		errMsgIdx, err := p.fn.addStringConst("Iterator result is not an object")
		if err != nil {
			p.popScope()
			return err
		}

		innerTryPatch := p.fn.emitPushTry(line)
		if err := p.emitGetName(iterTmp, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitU16(OpGetProp, retPropIdx, line) // [retMethod]
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpPushNull, line)
		p.fn.emitOp(OpStrictEq, line)
		isNullJump := p.fn.emitJump(OpJumpIfTrue, line)
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpPushUndef, line)
		p.fn.emitOp(OpStrictEq, line)
		isUndefJump := p.fn.emitJump(OpJumpIfTrue, line)

		// retMethod is present and non-nullish: call retMethod.call(iterTmp) and await result.
		if err := p.emitGetName(iterTmp, p.curScopeID, line); err != nil { // [retMethod, iterTmp]
			return err
		}
		p.fn.emitU16(OpCallWithThis, 0, line) // [promiseOrVal]
		p.fn.emitOp(OpAwait, line)            // [closeRes]
		if err := p.emitGetName(isThrowTmp, p.curScopeID, line); err != nil {
			return err
		}
		abruptSkipObjCheck := p.fn.emitJump(OpJumpIfTrue, line)

		// Verify closeRes is an Object (non-null object or function).
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpPushNull, line)
		p.fn.emitOp(OpStrictEq, line)
		badNullJump := p.fn.emitJump(OpJumpIfTrue, line)
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpTypeof, line)
		p.fn.emitU16(OpPushConst, objStrIdx, line)
		p.fn.emitOp(OpStrictEq, line)
		isObjJump := p.fn.emitJump(OpJumpIfTrue, line)
		p.fn.emitOp(OpDup, line)
		p.fn.emitOp(OpTypeof, line)
		p.fn.emitU16(OpPushConst, fnStrIdx, line)
		p.fn.emitOp(OpStrictEq, line)
		isFnJump := p.fn.emitJump(OpJumpIfTrue, line)

		p.fn.patchJump(badNullJump)
		p.fn.emitOp(OpPop, line) // pop closeRes
		if err := p.emitGetName("TypeError", p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitU16(OpPushConst, errMsgIdx, line)
		p.fn.emitU16(OpNew, 1, line)
		p.fn.emitOp(OpThrow, line)

		p.fn.patchJump(isObjJump)
		p.fn.patchJump(isFnJump)
		p.fn.patchJump(abruptSkipObjCheck)
		p.fn.emitOp(OpPop, line) // pop closeRes
		afterAwaitJump := p.fn.emitJump(OpJump, line)

		p.fn.patchJump(isNullJump)
		p.fn.patchJump(isUndefJump)
		p.fn.emitOp(OpPop, line) // pop null/undefined retMethod

		p.fn.patchJump(afterAwaitJump)
		p.fn.emitOp(OpPopTry, line)
		innerNormJump := p.fn.emitJump(OpJump, line)

		innerCatchPC := len(p.fn.Code)
		p.fn.emitOp(OpPopTry, line)
		if err := p.emitGetName(isThrowTmp, p.curScopeID, line); err != nil {
			return err
		}
		rethrowJump := p.fn.emitJump(OpJumpIfFalse, line)
		p.fn.emitOp(OpPop, line) // suppress close error when outer completion is throw
		suppressJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(rethrowJump)
		p.fn.emitOp(OpThrow, line)

		p.fn.patchTryOffsets(innerTryPatch, innerCatchPC, -1)
		p.fn.patchJump(innerNormJump)
		p.fn.patchJump(suppressJump)
	} else {
		if err := p.emitGetName(iterTmp, p.curScopeID, line); err != nil {
			return err
		}
		if err := p.emitGetName(isThrowTmp, p.curScopeID, line); err != nil {
			return err
		}
		notThrowJump := p.fn.emitJump(OpJumpIfFalse, line)
		p.fn.emitOp(OpIterCloseAbrupt, line)
		afterCloseJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(notThrowJump)
		p.fn.emitOp(OpIterClose, line)
		p.fn.patchJump(afterCloseJump)
	}

	p.fn.patchJump(skipClose)
	p.emitGuardedFinallyEnd(closeGuard, finallyPC, line)

	p.fn.patchTryOffsets(tryPatch, catchPC, finallyPC)
	p.popScope()
	return nil
}

func (p *parser) parseClassicForTail(labels []string, line uint32, reboxLet, reboxInit bool) error {
	if reboxInit {
		if p.fn.reboxSites == nil {
			p.fn.reboxSites = p.fn.inlineReboxes[:0]
		}
		p.fn.reboxSites = append(p.fn.reboxSites, reboxSite{pc: len(p.fn.Code), scopeID: p.curScopeID})
	}
	condPC := len(p.fn.Code)
	exitJump := -1
	if p.cur.Kind != TokSemi {
		if err := p.parseExpr(); err != nil {
			return err
		}
		exitJump = p.fn.emitJump(OpJumpIfFalse, line)
	}
	if err := p.expect(TokSemi); err != nil {
		return err
	}

	// Capture post-expression position if present, skip it for now, compile body,
	// then rewind to compile post-expression after body so `continue` jumps to post!
	hasPost := p.cur.Kind != TokRParen
	var postCP, afterRParenCP parserCheckpoint
	if hasPost {
		postCP = p.checkpoint()
		depth := 0
		for p.cur.Kind != TokEOF {
			if p.cur.Kind == TokLParen {
				depth++
			} else if p.cur.Kind == TokRParen {
				if depth == 0 {
					break
				}
				depth--
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	afterRParenCP = p.checkpoint()

	ctx := p.allocCF(cfEntry{kind: cfLoop, labels: labels, continuePC: -1})
	p.pushCF(ctx)
	defer p.popCF()

	if err := p.parseStmtEx(false, false); err != nil {
		return err
	}
	endBodyCP := p.checkpoint()

	for _, j := range ctx.continueJumps {
		p.fn.patchJump(j)
	}
	if reboxLet {
		if p.fn.reboxSites == nil {
			p.fn.reboxSites = p.fn.inlineReboxes[:0]
		}
		p.fn.reboxSites = append(p.fn.reboxSites, reboxSite{pc: len(p.fn.Code), scopeID: p.curScopeID})
	}
	if hasPost {
		p.restore(postCP)
		if err := p.parseExpr(); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
		if p.cur.Kind != TokRParen {
			return p.syntaxErr("expected ')' after for-loop update expression")
		}
		_ = afterRParenCP
		p.restore(endBodyCP)
	}

	backJump := p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(backJump, condPC)
	if exitJump >= 0 {
		p.fn.patchJump(exitJump)
	}
	for _, j := range ctx.breakJumps {
		p.fn.patchJump(j)
	}
	return nil
}

func (p *parser) parseSwitchStmt(labels []string) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'switch'
		return err
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseExpr(); err != nil {
		return err
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	if err := p.expect(TokLBrace); err != nil {
		return err
	}

	p.pushScope(false)
	p.fn.scopes[p.curScopeID].isCaseBlock = true
	defer p.popScope()

	ctx := p.allocCF(cfEntry{kind: cfSwitch, labels: labels, stackSlots: 1, continuePC: -1})
	p.pushCF(ctx)
	defer p.popCF()

	var prevCaseFailJump = -1
	var prevFallthroughJump = -1
	seenDefault := false
	defaultBodyPC := -1

	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		caseLine := p.cur.Line
		if p.cur.Kind == TokCase {
			if err := p.advance(); err != nil {
				return err
			}
			if prevCaseFailJump >= 0 {
				p.fn.patchJump(prevCaseFailJump)
			}
			p.fn.emitOp(OpDup, caseLine)
			if err := p.parseExpr(); err != nil {
				return err
			}
			if err := p.expect(TokColon); err != nil {
				return err
			}
			p.fn.emitOp(OpStrictEq, caseLine)
			prevCaseFailJump = p.fn.emitJump(OpJumpIfFalse, caseLine)
			if prevFallthroughJump >= 0 {
				p.fn.patchJump(prevFallthroughJump)
				prevFallthroughJump = -1
			}
		} else if p.cur.Kind == TokDefault {
			if seenDefault {
				return p.syntaxErr("duplicate 'default' clause in switch")
			}
			seenDefault = true
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.expect(TokColon); err != nil {
				return err
			}
			// If default appears before any case clause, skip over defaultBodyPC
			// during initial dispatch so subsequent case clauses are tested first.
			if prevCaseFailJump < 0 {
				prevCaseFailJump = p.fn.emitJump(OpJump, caseLine)
			}
			defaultBodyPC = len(p.fn.Code)
			if prevFallthroughJump >= 0 {
				p.fn.patchJump(prevFallthroughJump)
				prevFallthroughJump = -1
			}
		} else {
			return p.syntaxErr("expected 'case' or 'default' in switch statement")
		}

		for p.cur.Kind != TokCase && p.cur.Kind != TokDefault && p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if err := p.parseStmt(false); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokCase || p.cur.Kind == TokDefault {
			prevFallthroughJump = p.fn.emitJump(OpJump, p.cur.Line)
		}
	}

	if prevCaseFailJump >= 0 {
		if seenDefault {
			p.fn.patchJumpTo(prevCaseFailJump, defaultBodyPC)
		} else {
			p.fn.patchJump(prevCaseFailJump)
		}
	}
	if prevFallthroughJump >= 0 {
		p.fn.patchJump(prevFallthroughJump)
	}
	for _, j := range ctx.breakJumps {
		p.fn.patchJump(j)
	}
	p.fn.emitOp(OpPop, line) // pop discriminant
	return p.expect(TokRBrace)
}

func (p *parser) parseBreakStmt() error {
	line := p.cur.Line
	if err := p.advance(); err != nil {
		return err
	}
	var label string
	if p.isIdentToken() && !p.cur.LineTerminatorBefore {
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		label = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	}
	targetIdx := -1
	for i := len(p.cfStack) - 1; i >= 0; i-- {
		entry := p.cfStack[i]
		if label == "" {
			if entry.kind != cfLoop && entry.kind != cfSwitch {
				continue
			}
			targetIdx = i
			break
		}
		if (entry.kind == cfLoop || entry.kind == cfSwitch || entry.kind == cfLabel) && entry.hasLabel(label) {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return p.syntaxErr("illegal 'break' statement")
	}
	tryCount, outerPops, err := p.emitUnwindTo(targetIdx, line)
	if err != nil {
		return err
	}
	target := p.cfStack[targetIdx]
	var j int
	if tryCount > 0 {
		j = p.fn.emitUnwindJump(tryCount, outerPops, line)
	} else {
		j = p.fn.emitJump(OpJump, line)
	}
	target.breakJumps = append(target.breakJumps, j)
	return p.requireSemi()
}

func (p *parser) parseContinueStmt() error {
	line := p.cur.Line
	if err := p.advance(); err != nil {
		return err
	}
	var label string
	if p.isIdentToken() && !p.cur.LineTerminatorBefore {
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		label = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	}
	targetIdx := -1
	for i := len(p.cfStack) - 1; i >= 0; i-- {
		entry := p.cfStack[i]
		if entry.kind != cfLoop {
			continue
		}
		if label == "" || entry.hasLabel(label) {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return p.syntaxErr("illegal 'continue' statement")
	}
	tryCount, outerPops, err := p.emitUnwindTo(targetIdx, line)
	if err != nil {
		return err
	}
	target := p.cfStack[targetIdx]
	var j int
	if tryCount > 0 {
		j = p.fn.emitUnwindJump(tryCount, outerPops, line)
	} else {
		j = p.fn.emitJump(OpJump, line)
	}
	if target.continuePC >= 0 {
		p.fn.patchJumpTo(j, target.continuePC)
	} else {
		target.continueJumps = append(target.continueJumps, j)
	}
	return p.requireSemi()
}

func (p *parser) parseReturnStmt() error {
	line := p.cur.Line
	if p.inStaticBlock {
		return p.syntaxErr("illegal 'return' statement in class static initialization block")
	}
	if p.fn.parent == nil && p.opts.Mode != ModeAsyncFunction {
		return p.syntaxErr("illegal 'return' statement outside of a function")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokSemi || p.cur.Kind == TokRBrace || p.cur.Kind == TokEOF || p.cur.LineTerminatorBefore {
		p.fn.emitOp(OpReturnUndef, line)
		return p.consumeOptionalSemi()
	}
	if err := p.parseReturnExpr(true); err != nil {
		return err
	}
	if p.fn.IsAsync && p.fn.IsGenerator {
		p.fn.emitOp(OpAwait, line)
	}
	p.fn.emitOp(OpReturn, line)
	return p.requireSemi()
}

func (p *parser) parseThrowStmt() error {
	line := p.cur.Line
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.LineTerminatorBefore {
		return p.syntaxErr("illegal newline after 'throw'")
	}
	if err := p.parseExpr(); err != nil {
		return err
	}
	p.fn.emitOp(OpThrow, line)
	return p.requireSemi()
}

func (p *parser) parseTryStmt() error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'try'
		return err
	}
	tryPatch := p.fn.emitPushTry(line)
	tryEntry := p.allocCF(cfEntry{kind: cfTry})
	p.pushCF(tryEntry)
	if err := p.parseBlockStmt(); err != nil {
		p.popCF()
		return err
	}
	p.fn.emitOp(OpPopTry, p.cur.Line)
	tryDoneJump := p.fn.emitJump(OpJump, p.cur.Line)

	catchPC := -1
	finallyPC := -1
	var catchDoneJump = -1

	if p.cur.Kind == TokCatch {
		catchPC = len(p.fn.Code)
		// A catch body is in tail position only without a finally clause.
		// Emit candidates now, and undo them once the following token is known.
		tryEntry.tailThrough = true
		catchLine := p.cur.Line
		if err := p.advance(); err != nil {
			p.popCF()
			return err
		}
		p.pushScope(false)
		if p.cur.Kind == TokLParen {
			if err := p.advance(); err != nil {
				p.popScope()
				p.popCF()
				return err
			}
			if err := p.emitBindPattern(varLet, true, catchLine); err != nil {
				p.popScope()
				p.popCF()
				return err
			}
			if err := p.skipTypeAnnotation(); err != nil {
				p.popScope()
				p.popCF()
				return err
			}
			if err := p.expect(TokRParen); err != nil {
				p.popScope()
				p.popCF()
				return err
			}
		} else {
			// ES2019 optional catch binding: discard thrown error on stack
			p.fn.emitOp(OpPop, catchLine)
		}
		paramScope := p.fn.scopes[p.curScopeID]
		if err := p.expect(TokLBrace); err != nil {
			p.popScope()
			p.popCF()
			return err
		}
		p.pushScope(false)
		blockScope := p.fn.scopes[p.curScopeID]
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if err := p.parseStmt(false); err != nil {
				p.popScope()
				p.popScope()
				p.popCF()
				return err
			}
		}
		if err := p.endDisposalScope(p.cur.Line); err != nil {
			return err
		}
		for _, d := range blockScope.declOrder {
			if d.kind == varLet || d.kind == varConst || d.kind == varFunc {
				if _, dup := paramScope.lookupDecl(d.name); dup {
					p.popScope()
					p.popScope()
					p.popCF()
					return p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", d.name))
				}
			}
		}
		p.popScope()
		if err := p.expect(TokRBrace); err != nil {
			p.popScope()
			p.popCF()
			return err
		}
		p.popScope()
		p.fn.emitOp(OpPopTry, p.cur.Line)
		catchDoneJump = p.fn.emitJump(OpJump, p.cur.Line)
	}
	p.popCF()

	if p.cur.Kind == TokFinally {
		if catchPC >= 0 {
			p.fn.clearTailCalls(catchPC)
		}
		finallyPC = len(p.fn.Code)
		finLine := p.cur.Line
		if err := p.advance(); err != nil {
			return err
		}
		p.fn.patchJump(tryDoneJump)
		if catchDoneJump >= 0 {
			p.fn.patchJump(catchDoneJump)
		}
		guard := p.fn.emitPushTry(finLine)
		p.pushCF(p.allocCF(cfEntry{kind: cfTry, tailThrough: true}))
		if err := p.parseBlockStmt(); err != nil {
			p.popCF()
			return err
		}
		p.popCF()
		p.emitGuardedFinallyEnd(guard, finallyPC, finLine)
	} else {
		if catchPC < 0 {
			return p.syntaxErr("missing 'catch' or 'finally' after 'try'")
		}
		p.fn.patchJump(tryDoneJump)
		if catchDoneJump >= 0 {
			p.fn.patchJump(catchDoneJump)
		}
	}

	p.fn.patchTryOffsets(tryPatch, catchPC, finallyPC)
	return nil
}

// emitGuardedFinallyEnd preserves the original completion if the finally body
// completes normally. An abrupt exit visits the guard's handler instead and
// replaces the original completion. In particular, do not drop a pending
// return when a break is attempted but disposal throws and is caught inside
// the finally body before the break can exit it.
func (p *parser) emitGuardedFinallyEnd(guard, finallyPC int, line uint32) {
	p.fn.emitOp(OpPopTry, line)
	normal := p.fn.emitJump(OpJump, line)
	p.fn.patchTryOffsets(guard, -1, len(p.fn.Code))
	j := p.fn.emitJump(OpEndFinallyOverride, line)
	p.fn.patchJumpTo(j, finallyPC)
	p.fn.patchJump(normal)
	j = p.fn.emitJump(OpEndFinally, line)
	p.fn.patchJumpTo(j, finallyPC)
}

func (p *parser) parseFuncDecl(isAsync bool, startPos int) error {
	line := p.cur.Line
	if startPos < 0 {
		startPos = p.cur.Pos
	}
	if err := p.advance(); err != nil { // consume 'function'
		return err
	}
	isGen := false
	if p.cur.Kind == TokStar {
		isGen = true
		if err := p.advance(); err != nil {
			return err
		}
	}
	if !p.isValidIdent() {
		return p.syntaxErr("expected function name")
	}
	name := p.cur.Lit
	if err := p.advance(); err != nil {
		return err
	}

	_, err := p.declareVar(name, varFunc, p.curScopeID)
	if err != nil {
		return err
	}
	childIdx, err := p.parseFuncBody(name, isAsync, isGen, false)
	if err != nil {
		return err
	}
	p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(startPos, p.prevEnd)
	sc := p.fn.scopes[p.curScopeID]
	sc.hasHoisted = true
	p.fn.hoistedFuncs = append(p.fn.hoistedFuncs, hoistedFunc{
		scopeID:  p.curScopeID,
		entryPC:  sc.entryPC,
		childIdx: childIdx,
		name:     name,
		line:     line,
	})
	return nil
}

// parseFuncBody compiles `[<T>](params)[: RetType] { body }` (or arrow `=> expr|{body}`)
// into a new child FuncProto and returns its index in p.fn.ChildFuncs.
func (p *parser) parseFuncBody(name string, isAsync, isGen, isArrow bool) (uint16, error) {
	return p.parseFuncBodyEx(name, isAsync, isGen, isArrow, isArrow)
}

func (p *parser) parseFuncBodyEx(name string, isAsync, isGen, isArrow, keepSuper bool) (uint16, error) {
	if err := p.enterNesting(); err != nil {
		return 0, err
	}
	defer p.leaveNesting()
	parentFn := p.fn
	parentScope := p.curScopeID
	parentCF := p.cfStack
	parentSuper := p.superStack
	parentInParams := p.inParams
	parentInFieldInit := p.inFieldInit
	parentInStaticBlock := p.inStaticBlock
	parentArrowAwaitParams := p.inArrowAwaitParams

	child := p.newFuncProto(name, parentFn)
	child.IsAsync = isAsync
	child.IsGenerator = isGen
	child.IsArrow = isArrow
	child.parentScopeID = parentScope

	if len(parentFn.ChildFuncs) >= math.MaxUint16 {
		return 0, p.syntaxErr("too many nested functions")
	}
	childIdx := uint16(len(parentFn.ChildFuncs))
	parentFn.ChildFuncs = append(parentFn.ChildFuncs, child)

	p.fn = child
	p.curScopeID = 0
	p.cfStack = nil
	p.inParams = false
	p.inStaticBlock = false
	p.inArrowAwaitParams = isArrow && (parentInStaticBlock || (parentFn != nil && parentFn.IsAsync) || parentArrowAwaitParams)
	if !isArrow {
		p.inFieldInit = false
	}
	if !keepSuper {
		p.superStack = nil
	}
	defer func() {
		p.fn = parentFn
		p.curScopeID = parentScope
		p.cfStack = parentCF
		p.superStack = parentSuper
		p.inParams = parentInParams
		p.inFieldInit = parentInFieldInit
		p.inStaticBlock = parentInStaticBlock
		p.inArrowAwaitParams = parentArrowAwaitParams
	}()

	// Optional TS generic type parameters `<T, K extends keyof T>`
	p.trySkipTypeParams()

	// Parameter list
	hasNonSimpleParam := false
	if isArrow && p.isIdentToken() {
		// Single unparenthesized arrow parameter: `x => ...`
		if err := p.requireValidIdent(); err != nil {
			return 0, err
		}
		paramName := p.cur.Lit
		if err := p.advance(); err != nil {
			return 0, err
		}
		if _, err := p.declareVar(paramName, varParam, 0); err != nil {
			return 0, err
		}
		child.ParamCount = 1
		child.ExpectedArgs = 1
	} else {
		var err error
		hasNonSimpleParam, err = p.parseParamList(child)
		if err != nil {
			return 0, err
		}
	}
	p.inArrowAwaitParams = false

	// Optional TS return type annotation `: ReturnType`
	if err := p.skipTypeAnnotation(); err != nil {
		return 0, err
	}
	if child.IsGenerator && len(child.Code) > 0 {
		child.emitOp(OpGenStart, p.cur.Line)
		child.HasParamInit = true
	}
	child.scopes[0].entryPC = len(child.Code)

	if isArrow {
		if err := p.expect(TokArrow); err != nil {
			return 0, err
		}
		if p.cur.Kind == TokLBrace {
			bodyLine := p.cur.Line
			if err := p.advance(); err != nil {
				return 0, err
			}
			if err := p.checkDirectivePrologue(hasNonSimpleParam); err != nil {
				return 0, err
			}
			if hasNonSimpleParam {
				child.emitOp(OpCopyParamVars, bodyLine)
				p.pushScope(true)
			}
			for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
				if err := p.parseStmt(false); err != nil {
					return 0, err
				}
			}
			if err := p.endDisposalScope(p.cur.Line); err != nil {
				return 0, err
			}
			if hasNonSimpleParam {
				p.popScope()
			}
			if err := p.expect(TokRBrace); err != nil {
				return 0, err
			}
			child.emitOp(OpReturnUndef, p.cur.Line)
		} else {
			line := p.cur.Line
			if err := p.parseReturnExpr(false); err != nil {
				return 0, err
			}
			child.emitOp(OpReturn, line)
		}
	} else {
		bodyLine := p.cur.Line
		if err := p.expect(TokLBrace); err != nil {
			return 0, err
		}
		if err := p.checkDirectivePrologue(hasNonSimpleParam); err != nil {
			return 0, err
		}
		if hasNonSimpleParam {
			child.emitOp(OpCopyParamVars, bodyLine)
			p.pushScope(true)
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if err := p.parseStmt(false); err != nil {
				return 0, err
			}
		}
		if err := p.endDisposalScope(p.cur.Line); err != nil {
			return 0, err
		}
		if hasNonSimpleParam {
			p.popScope()
		}
		if err := p.expect(TokRBrace); err != nil {
			return 0, err
		}
		child.emitOp(OpReturnUndef, p.cur.Line)
	}

	return childIdx, nil
}

// paramListHasDefaultOrDestr scans ahead inside the current parenthesized
// parameter list (positioned right after '(') to determine whether any
// parameter has a default initializer or destructuring pattern.
func (p *parser) paramListHasDefaultOrDestr() bool {
	cp := p.checkpoint()
	defer p.restore(cp)
	depth := 0
	for p.cur.Kind != TokEOF {
		switch p.cur.Kind {
		case TokRParen:
			if depth == 0 {
				return false
			}
			depth--
		case TokLParen:
			depth++
		case TokLBrace, TokLBracket:
			if depth == 0 {
				return true
			}
			depth++
		case TokRBrace, TokRBracket:
			if depth > 0 {
				depth--
			}
		case TokAssign:
			if depth == 0 {
				return true
			}
		}
		if err := p.advance(); err != nil {
			return false
		}
	}
	return false
}

func (p *parser) parseParamList(fn *FuncProto) (bool, error) {
	if err := p.expect(TokLParen); err != nil {
		return false, err
	}
	prevInParams := p.inParams
	p.inParams = true
	defer func() { p.inParams = prevInParams }()
	useParamTDZ := p.paramListHasDefaultOrDestr()
	var paramCount uint16
	var expectedArgs uint16
	seenDefault := false
	hasNonSimple := false
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		line := p.cur.Line
		// TypeScript `this: Type` fake first parameter — erase completely!
		if p.cur.Kind == TokThis {
			if err := p.advance(); err != nil {
				return false, err
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return false, err
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return false, err
				}
				continue
			}
			break
		}

		isRest := false
		if p.cur.Kind == TokEllipsis {
			isRest = true
			hasNonSimple = true
			if err := p.advance(); err != nil {
				return false, err
			}
		}

		// Optional TS parameter accessibility/readonly modifiers (e.g. `constructor(public readonly x: number)`)
		for !isRest && p.cur.Kind == TokIdent && !p.cur.Escaped && (p.cur.Lit == "public" || p.cur.Lit == "private" || p.cur.Lit == "protected" || p.cur.Lit == "readonly" || p.cur.Lit == "override") {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return false, err
			}
			if p.cur.Kind == TokIdent {
				continue
			}
			p.restore(cp)
			break
		}

		switch p.cur.Kind {
		case TokIdent, TokAwait:
			if err := p.requireValidIdent(); err != nil {
				return false, err
			}
			name := p.cur.Lit
			if err := p.advance(); err != nil {
				return false, err
			}
			if p.cur.Kind == TokQuestion { // TS optional param `x?: T`
				if err := p.advance(); err != nil {
					return false, err
				}
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return false, err
			}
			if useParamTDZ {
				// Store incoming argument in a hidden positional slot so the
				// user-visible parameter binding starts in TDZ until initialized.
				tmpName := p.newTempName()
				if _, err := p.declareVar(tmpName, varParam, 0); err != nil {
					return false, err
				}
				if isRest {
					fn.HasRestParam = true
				} else {
					paramCount++
				}
				if err := p.emitGetName(tmpName, 0, line); err != nil {
					return false, err
				}
				if p.cur.Kind == TokAssign {
					if isRest {
						return false, p.syntaxErr("rest parameter may not have a default initializer")
					}
					seenDefault = true
					hasNonSimple = true
					if err := p.advance(); err != nil {
						return false, err
					}
					p.fn.emitOp(OpDup, line)
					p.fn.emitOp(OpPushUndef, line)
					p.fn.emitOp(OpStrictEq, line)
					skipDef := p.fn.emitJump(OpJumpIfFalse, line)
					p.fn.emitOp(OpPop, line)
					isAnon := p.isAnonymousFunctionExpr()
					if err := p.parseAssignExpr(true); err != nil {
						return false, err
					}
					if isAnon {
						if err := p.emitSetFuncName(name, line); err != nil {
							return false, err
						}
					}
					p.fn.patchJump(skipDef)
				} else if !isRest && !seenDefault {
					expectedArgs++
				}
				decl, err := p.declareVar(name, varParam, 0)
				if err != nil {
					return false, err
				}
				decl.paramTDZ = true
				if err := p.emitInitName(name, 0, decl, line); err != nil {
					return false, err
				}
			} else {
				if _, err := p.declareVar(name, varParam, 0); err != nil {
					return false, err
				}
				if isRest {
					fn.HasRestParam = true
				} else {
					paramCount++
					if !seenDefault {
						expectedArgs++
					}
				}
			}

		case TokLBrace, TokLBracket:
			hasNonSimple = true
			// Destructuring parameter: bind from a hidden synthetic parameter slot!
			tmpName := p.newTempName()
			if _, err := p.declareVar(tmpName, varParam, 0); err != nil {
				return false, err
			}
			if isRest {
				fn.HasRestParam = true
			} else {
				paramCount++
			}
			patCP := p.checkpoint()
			if p.cur.Kind == TokLBrace {
				if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
					return false, err
				}
			} else {
				if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
					return false, err
				}
			}
			if p.cur.Kind == TokQuestion {
				if err := p.advance(); err != nil {
					return false, err
				}
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return false, err
			}
			if err := p.emitGetName(tmpName, 0, line); err != nil {
				return false, err
			}
			if p.cur.Kind == TokAssign {
				if isRest {
					return false, p.syntaxErr("rest parameter may not have a default initializer")
				}
				seenDefault = true
				if err := p.advance(); err != nil {
					return false, err
				}
				p.fn.emitOp(OpDup, line)
				p.fn.emitOp(OpPushUndef, line)
				p.fn.emitOp(OpStrictEq, line)
				skipDef := p.fn.emitJump(OpJumpIfFalse, line)
				p.fn.emitOp(OpPop, line)
				if err := p.parseAssignExpr(true); err != nil {
					return false, err
				}
				p.fn.patchJump(skipDef)
			} else if !isRest && !seenDefault {
				expectedArgs++
			}
			afterParamCP := p.checkpoint()
			p.restore(patCP)
			if err := p.emitBindPattern(varLet, true, line); err != nil {
				return false, err
			}
			p.restore(afterParamCP)

		default:
			return false, p.syntaxErr("expected parameter name or destructuring pattern")
		}

		if p.cur.Kind == TokComma {
			if isRest {
				return false, p.syntaxErr("rest parameter must be last formal parameter")
			}
			if err := p.advance(); err != nil {
				return false, err
			}
			continue
		}
		break
	}
	fn.ParamCount = paramCount
	fn.ExpectedArgs = expectedArgs
	if err := p.expect(TokRParen); err != nil {
		return false, err
	}
	return hasNonSimple, nil
}

// checkDirectivePrologue checks whether a function body's leading Directive
// Prologue contains a `"use strict"` directive when hasNonSimpleParam is true.
func (p *parser) checkDirectivePrologue(hasNonSimpleParam bool) error {
	if !hasNonSimpleParam {
		return nil
	}
	cp := p.checkpoint()
	defer p.restore(cp)
	for p.cur.Kind == TokString {
		lit := p.cur.Lit
		escaped := p.cur.Escaped
		if err := p.advance(); err != nil {
			return nil
		}
		if p.cur.Kind == TokSemi {
			if err := p.advance(); err != nil {
				return nil
			}
		} else if p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF && !p.cur.LineTerminatorBefore {
			break
		}
		if !escaped && lit == "use strict" {
			return p.syntaxErr("illegal 'use strict' directive in function with non-simple parameter list")
		}
	}
	return nil
}

func (p *parser) validateAccessorParams(fn *FuncProto, isGet, isSet bool) error {
	if isGet && (fn.ParamCount != 0 || fn.HasRestParam) {
		return p.syntaxErr("getter must not have any formal parameters")
	}
	if isSet && (fn.ParamCount != 1 || fn.HasRestParam) {
		return p.syntaxErr("setter must have exactly one formal parameter")
	}
	return nil
}

// TranslateRegExpPattern validates ECMAScript RegExp syntax and constraints
// (failing closed on lookbehinds and named capturing groups) via jsregexp.
func TranslateRegExpPattern(pattern, flags string) (string, error) {
	if err := jsregexp.Validate(pattern, flags); err != nil {
		return "", err
	}
	return pattern, nil
}

// validateRegExp validates ECMAScript RegExp flags and syntax at compile time.
func (p *parser) validateRegExp(pattern, flags string, line, col uint32) error {
	if _, err := jsregexp.CompileWithFuel(pattern, flags, func(work uint64) error {
		p.regexWorkLeft -= int64(work)
		if p.regexWorkLeft < 0 {
			return errParserWork
		}
		return nil
	}); err != nil {
		return fmt.Errorf("%w at line %d:%d", err, line, col)
	}
	return nil
}

// parseNumberLiteral parses a JS numeric literal (decimal, hex, binary, octal,
// with optional `_` separators) into float64.
func parseNumberLiteral(raw string) (float64, error) {
	clean := strings.ReplaceAll(raw, "_", "")
	if len(clean) >= 2 && clean[0] == '0' {
		base := 0
		switch clean[1] {
		case 'x', 'X':
			base = 16
		case 'b', 'B':
			base = 2
		case 'o', 'O':
			base = 8
		}
		if base != 0 {
			digits := strings.TrimLeft(clean[2:], "0")
			if digits == "" {
				return 0, nil
			}
			// Even the smallest integer with this many significant digits
			// is >= 2**1024. Keep math/big input bounded near float64 range.
			maxDigits := 1024
			if base == 16 {
				maxDigits = 256
			} else if base == 8 {
				maxDigits = 342
			}
			if len(digits) > maxDigits {
				return math.Inf(1), nil
			}
			u, err := strconv.ParseUint(digits, base, 64)
			if err == nil {
				return float64(u), nil
			}
			if errors.Is(err, strconv.ErrRange) {
				var bi big.Int
				if _, ok := bi.SetString(digits, base); ok {
					f, _ := new(big.Float).SetInt(&bi).Float64()
					return f, nil
				}
			}
			return 0, err
		}
	}
	f, err := strconv.ParseFloat(clean, 64)
	if errors.Is(err, strconv.ErrRange) && math.IsInf(f, 0) {
		return f, nil
	}
	return f, err
}
