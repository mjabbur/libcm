package compiler

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/mjabbur/libcm"
)

// Compile parses, erases TypeScript types, emits stack bytecode, and resolves
// all variables and closure upvalues for src in a single pass plus deferred resolution.
func Compile(src string, opts CompileOptions) (*CompiledUnit, error) {
	p := &parser{
		lex:  NewLexer(src),
		opts: opts,
	}
	if err := p.advance(); err != nil {
		return nil, err
	}

	mainName := "<script>"
	if opts.Mode == ModeAsyncFunction {
		mainName = "<async>"
	}
	mainFn := newFuncProto(mainName, nil)
	if opts.Mode == ModeAsyncFunction {
		mainFn.IsAsync = true
	}
	p.fn = mainFn
	p.curScopeID = 0

	// In ModeScript, track the completion value of top-level expression statements
	// in an internal local so scripts like `(() => { ... })()` return their result.
	if opts.Mode == ModeScript {
		decl, err := p.declareVar("$result", varLet, 0)
		if err != nil {
			return nil, err
		}
		p.fn.emitOp(OpPushUndef, 1)
		p.emitInitName("$result", 0, decl, 1)
	}
	mainFn.scopes[0].entryPC = len(mainFn.Code)

	for p.cur.Kind != TokEOF {
		if err := p.parseStmt(opts.Mode == ModeScript && p.curScopeID == 0); err != nil {
			return nil, err
		}
	}

	if opts.Mode == ModeScript {
		p.emitGetName("$result", 0, p.cur.Line)
		p.fn.emitOp(OpReturn, p.cur.Line)
	} else {
		p.fn.emitOp(OpReturnUndef, p.cur.Line)
	}

	unit := &CompiledUnit{
		Mode:     opts.Mode,
		Filename: opts.Filename,
		Main:     mainFn,
		Module:   p.module,
	}
	if err := resolveUnit(unit); err != nil {
		return nil, err
	}
	return unit, nil
}

type cfKind uint8

const (
	cfLoop cfKind = iota
	cfSwitch
	cfTry
	cfFinally
	cfLabel
)

type cfEntry struct {
	kind          cfKind
	labels        []string
	stackSlots    int   // 1 for switch (discriminant) and for..of/for..in (iterator); 0 otherwise
	continuePC    int   // >= 0 when continue jumps backward (e.g. while, for..of/in); -1 when patched forward
	breakJumps    []int // patch positions for OpJump to loop/switch/label end
	continueJumps []int // patch positions for OpJump to continue target
	hasFinally    bool  // true when try block has a finally clause
	finallyPC     int   // bytecode offset of finally block (-1 if absent)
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
	lex        *Lexer
	opts       CompileOptions
	cur        Token
	fn         *FuncProto
	curScopeID int
	cfStack    []*cfEntry
	tempSeq    int
	classStack []*classContext
	superStack []superContext
	module     *ModuleMeta
}

func (p *parser) pushCF(e *cfEntry) {
	p.cfStack = append(p.cfStack, e)
}

func (p *parser) popCF() {
	if len(p.cfStack) > 0 {
		p.cfStack = p.cfStack[:len(p.cfStack)-1]
	}
}

func (p *parser) emitUnwindTo(targetIdx int, line uint32) (tryCount uint16, outerStackPops uint16) {
	// First check whether any intervening control-flow entry is a try block.
	outermostTryIdx := -1
	for i := len(p.cfStack) - 1; i > targetIdx; i-- {
		if p.cfStack[i].kind == cfTry {
			tryCount++
			outermostTryIdx = i
		}
	}
	if tryCount == 0 {
		// Fast path: no intervening try/finally blocks; unwind stack slots and
		// discard any enclosing finally blocks we are exiting directly.
		for i := len(p.cfStack) - 1; i > targetIdx; i-- {
			entry := p.cfStack[i]
			for s := 0; s < entry.stackSlots; s++ {
				p.fn.emitOp(OpPop, line)
			}
			if entry.kind == cfFinally {
				j := p.fn.emitJump(OpPopPending, line)
				p.fn.patchJumpTo(j, entry.finallyPC)
			}
		}
		return 0, 0
	}
	// Slow path: at least one intervening try block.
	// Discard pending completions for any finally blocks we are exiting.
	for i := len(p.cfStack) - 1; i > targetIdx; i-- {
		entry := p.cfStack[i]
		if entry.kind == cfFinally {
			j := p.fn.emitJump(OpPopPending, line)
			p.fn.patchJumpTo(j, entry.finallyPC)
		}
	}
	// Stack slots strictly below the outermost intervening try handler must be
	// popped after all intervening try/finally handlers have unwound.
	for i := outermostTryIdx - 1; i > targetIdx; i-- {
		outerStackPops += uint16(p.cfStack[i].stackSlots)
	}
	return tryCount, outerStackPops
}

func (p *parser) advance() error {
	tok, err := p.lex.Next()
	if err != nil {
		return err
	}
	p.cur = tok
	return nil
}

func (p *parser) syntaxErr(msg string) error {
	return fmt.Errorf("%w: %s at line %d:%d", libcm.ErrSyntax, msg, p.cur.Line, p.cur.Col)
}

func (p *parser) unsupportedErr(msg string) error {
	return fmt.Errorf("%w: %s at line %d:%d", libcm.ErrUnsupportedSyntax, msg, p.cur.Line, p.cur.Col)
}

func (p *parser) expect(k TokenKind) error {
	if p.cur.Kind != k {
		return p.syntaxErr(fmt.Sprintf("unexpected token %q", p.cur.Lit))
	}
	return p.advance()
}

func (p *parser) isIdentOrKeyword() bool {
	return p.cur.Kind == TokIdent || p.cur.Kind.IsKeyword()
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
	p.fn.scopes = append(p.fn.scopes, &lexScope{
		id:          id,
		parentID:    p.curScopeID,
		isFuncScope: isFunc,
		entryPC:     len(p.fn.Code),
		decls:       make(map[string]*varDecl),
	})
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
	return fmt.Sprintf("$tmp%d", p.tempSeq)
}

func (p *parser) declareVar(name string, kind varKind, scopeID int) (*varDecl, error) {
	targetScopeID := scopeID
	if kind == varVar {
		targetScopeID = 0 // hoist var to enclosing function scope
	}
	sc := p.fn.scopes[targetScopeID]
	if existing, ok := sc.decls[name]; ok {
		if kind == varVar && existing.kind == varVar {
			return existing, nil
		}
		if kind == varFunc && (existing.kind == varFunc || existing.kind == varVar) {
			return existing, nil
		}
		return nil, p.syntaxErr(fmt.Sprintf("identifier %q has already been declared", name))
	}
	initPC := -1
	if kind == varParam || kind == varVar || kind == varFunc {
		initPC = 0
	}
	d := &varDecl{
		name:    name,
		kind:    kind,
		scopeID: targetScopeID,
		initPC:  initPC,
	}
	sc.decls[name] = d
	sc.declOrder = append(sc.declOrder, d)
	return d, nil
}

func (p *parser) addNameRef(name string, scopeID int, line uint32) uint16 {
	idx := uint16(len(p.fn.nameRefs))
	p.fn.nameRefs = append(p.fn.nameRefs, nameRef{
		name:    name,
		scopeID: scopeID,
		pc:      len(p.fn.Code),
		line:    line,
	})
	return idx
}

func (p *parser) emitGetName(name string, scopeID int, line uint32) {
	refIdx := p.addNameRef(name, scopeID, line)
	p.fn.emitU16(OpGetName, refIdx, line)
}

func (p *parser) emitSetName(name string, scopeID int, line uint32) {
	refIdx := p.addNameRef(name, scopeID, line)
	p.fn.emitU16(OpSetName, refIdx, line)
}

func (p *parser) emitInitName(name string, scopeID int, decl *varDecl, line uint32) {
	pc := len(p.fn.Code)
	refIdx := p.addNameRef(name, scopeID, line)
	p.fn.emitU16(OpInitName, refIdx, line)
	if decl != nil && decl.initPC < 0 {
		decl.initPC = pc
	}
}

// parseStmt parses a single statement. When captureResult is true (top-level
// ModeScript), expression statements store their result into `$result`.
func (p *parser) parseStmt(captureResult bool) error {
	switch p.cur.Kind {
	case TokSemi:
		return p.advance()
	case TokLBrace:
		return p.parseBlockStmt()
	case TokConst, TokLet, TokVar:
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
		return p.parseFuncDecl(false)
	case TokWith:
		return p.unsupportedErr("'with' statement is not supported")
	case TokImport:
		return p.parseImportDecl()
	case TokExport:
		return p.parseExportDecl()
	case TokEnum:
		return p.unsupportedErr("TypeScript 'enum' is not supported")
	case TokClass:
		return p.parseClassDecl()
	case TokDebugger:
		if err := p.advance(); err != nil {
			return err
		}
		return p.consumeOptionalSemi()
	case TokAwait:
		// Check for `await using x = ...` (Explicit Resource Management)
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokIdent && p.cur.Lit == "using" && !p.cur.LineTerminatorBefore {
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
				return p.unsupportedErr("'await using' declarations are not supported")
			}
		}
		p.restore(cp)
	case TokIdent:
		// Contextual keywords at statement start:
		// async function, interface, type, declare, namespace, using, or label:
		switch p.cur.Lit {
		case "async":
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
				return p.parseFuncDecl(true)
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
		case "using":
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
				return p.unsupportedErr("'using' declarations are not supported")
			}
			p.restore(cp)
		}
		// Check for labeled statement: `ident: stmt` (supports stacked labels `a: b: stmt`)
		cp := p.checkpoint()
		label := p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokColon {
			if err := p.advance(); err != nil {
				return err
			}
			labels := []string{label}
			for _, e := range p.cfStack {
				if e.hasLabel(label) {
					return p.syntaxErr(fmt.Sprintf("duplicate label %q", label))
				}
			}
			// Collect any immediately stacked labels (`a: b: for (...)` or `a: b: { ... }`)
			for p.cur.Kind == TokIdent {
				cp2 := p.checkpoint()
				nextLabel := p.cur.Lit
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokColon {
					if err := p.advance(); err != nil {
						return err
					}
					for _, prev := range labels {
						if prev == nextLabel {
							return p.syntaxErr(fmt.Sprintf("duplicate label %q", nextLabel))
						}
					}
					for _, e := range p.cfStack {
						if e.hasLabel(nextLabel) {
							return p.syntaxErr(fmt.Sprintf("duplicate label %q", nextLabel))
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
				return p.parseWhileStmt(labels)
			case TokDo:
				return p.parseDoWhileStmt(labels)
			case TokFor:
				return p.parseForStmt(labels)
			case TokSwitch:
				return p.parseSwitchStmt(labels)
			default:
				ctx := &cfEntry{kind: cfLabel, labels: labels, continuePC: -1, finallyPC: -1}
				p.pushCF(ctx)
				err := p.parseStmt(captureResult)
				p.popCF()
				if err != nil {
					return err
				}
				for _, j := range ctx.breakJumps {
					p.fn.patchJump(j)
				}
				return nil
			}
		}
		p.restore(cp)
	}

	// Expression statement
	line := p.cur.Line
	if err := p.parseExpr(); err != nil {
		return err
	}
	if captureResult {
		p.emitSetName("$result", 0, line)
		p.fn.emitOp(OpPop, line)
	} else {
		p.fn.emitOp(OpPop, line)
	}
	return p.requireSemi()
}

func (p *parser) parseBlockStmt() error {
	if err := p.expect(TokLBrace); err != nil {
		return err
	}
	p.pushScope(false)
	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		if err := p.parseStmt(false); err != nil {
			return err
		}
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
	for {
		line := p.cur.Line
		switch p.cur.Kind {
		case TokLBrace, TokLBracket:
			// Destructuring declaration: evaluate RHS first, then bind pattern.
			// We parse the pattern spec without emitting, then evaluate `= expr`,
			// then emit the bindings! To stay zero-AST, we save checkpoint at pattern,
			// skip the pattern + optional `: Type`, require `=`, emit RHS into a temp,
			// rewind to pattern to bind from the temp, and restore to after RHS!
			if err := p.parseDestructuringDecl(kind, allowIn); err != nil {
				return err
			}
		case TokIdent:
			name := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			// Optional TS definite assignment `!` (`let x!: number;`)
			if p.cur.Kind == TokBang && !p.cur.LineTerminatorBefore {
				if err := p.advance(); err != nil {
					return err
				}
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return err
			}
			decl, err := p.declareVar(name, kind, p.curScopeID)
			if err != nil {
				return err
			}
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.parseAssignExpr(allowIn); err != nil {
					return err
				}
				if kind == varVar {
					// var bindings are hoisted to undefined at frame entry; assign to the
					// existing slot/box rather than reinitializing so redeclarations preserve boxes.
					p.emitSetName(name, p.curScopeID, line)
					p.fn.emitOp(OpPop, line)
				} else {
					p.emitInitName(name, p.curScopeID, decl, line)
				}
			} else {
				if kind == varConst {
					return p.syntaxErr(fmt.Sprintf("missing initializer in const declaration %q", name))
				}
				if kind != varVar {
					// Bare `var x;` is a no-op at runtime: it is already hoisted to undefined
					// at frame entry, and redeclarations must preserve any existing value.
					p.fn.emitOp(OpPushUndef, line)
					p.emitInitName(name, p.curScopeID, decl, line)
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

// emitBindPattern consumes the value on top of the stack and binds it to the
// identifier or nested object/array destructuring pattern at p.cur.
// When isDecl is true, variables are declared with kind and initialized via OpInitName;
// when isDecl is false, variables are assigned via OpSetName.
func (p *parser) emitBindPattern(kind varKind, isDecl bool, line uint32) error {
	switch p.cur.Kind {
	case TokIdent:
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
			p.emitInitName(name, p.curScopeID, decl, tokLine)
		} else {
			p.emitSetName(name, p.curScopeID, tokLine)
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
		for p.cur.Kind != TokRBracket && p.cur.Kind != TokEOF {
			if p.cur.Kind == TokComma {
				// Elision: advance iterator and discard
				p.fn.emitOp(OpDup, p.cur.Line)
				p.fn.emitOp(OpIterNext, p.cur.Line) // [iter, val, done]
				p.fn.emitOp(OpPop, p.cur.Line)
				p.fn.emitOp(OpPop, p.cur.Line)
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
				// Collect remaining iterator items into a new array:
				// Stack: [iter] -> [iter, arr]
				p.fn.emitU16(OpNewArray, 0, restLine)
				loopPC := len(p.fn.Code)
				p.fn.emitOp(OpDup2, restLine)    // [iter, arr, iter, arr]
				p.fn.emitOp(OpPop, restLine)     // [iter, arr, iter]
				p.fn.emitOp(OpIterNext, restLine) // [iter, arr, val, done]
				doneJump := p.fn.emitJump(OpJumpIfTrue, restLine)
				p.fn.emitOp(OpArrayPush, restLine) // [iter, arr]
				backJump := p.fn.emitJump(OpJump, restLine)
				p.fn.patchJumpTo(backJump, loopPC)
				p.fn.patchJump(doneJump)
				p.fn.emitOp(OpPop, restLine) // pop undefined val from done iter -> [iter, arr]
				if err := p.emitBindPattern(kind, isDecl, restLine); err != nil {
					return err
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return err
					}
				}
				break
			}
			elemLine := p.cur.Line
			p.fn.emitOp(OpDup, elemLine)
			p.fn.emitOp(OpIterNext, elemLine) // [iter, val, done]
			p.fn.emitOp(OpPop, elemLine)      // [iter, val]
			if err := p.emitBindElementWithDefault(kind, isDecl, elemLine); err != nil {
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
		p.fn.emitOp(OpPop, line) // pop iter
		return p.expect(TokRBracket)

	case TokLBrace:
		// Object destructuring: { a, b: c = def, [expr]: d, ...rest }
		// Stack on entry: [obj]
		if err := p.advance(); err != nil {
			return err
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			propLine := p.cur.Line
			if p.cur.Kind == TokEllipsis {
				if err := p.advance(); err != nil {
					return err
				}
				// Shallow copy into rest object (VM handles ObjectSpread)
				p.fn.emitOp(OpNewObject, propLine)
				p.fn.emitOp(OpDup2, propLine)
				p.fn.emitOp(OpPop, propLine) // [obj, restObj, obj]
				p.fn.emitOp(OpObjectSpread, propLine)
				if err := p.emitBindPattern(kind, isDecl, propLine); err != nil {
					return err
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return err
					}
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
				p.fn.emitOp(OpGetElem, propLine) // [obj, val]
				if err := p.expect(TokColon); err != nil {
					return err
				}
				if err := p.emitBindElementWithDefault(kind, isDecl, propLine); err != nil {
					return err
				}
			} else {
				var propName string
				var isShorthandCandidate bool
				switch p.cur.Kind {
				case TokIdent:
					propName = p.cur.Lit
					isShorthandCandidate = true
				case TokString, TokNumber:
					propName = p.cur.Lit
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
				p.fn.emitU16(OpGetProp, cidx, propLine) // [obj, val]
				if p.cur.Kind == TokColon {
					if err := p.advance(); err != nil {
						return err
					}
					if err := p.emitBindElementWithDefault(kind, isDecl, propLine); err != nil {
						return err
					}
				} else {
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
						if err := p.parseAssignExpr(true); err != nil {
							return err
						}
						p.fn.patchJump(skipDef)
					}
					if isDecl {
						decl, err := p.declareVar(propName, kind, p.curScopeID)
						if err != nil {
							return err
						}
						p.emitInitName(propName, p.curScopeID, decl, propLine)
					} else {
						p.emitSetName(propName, p.curScopeID, propLine)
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
	switch p.cur.Kind {
	case TokIdent:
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
		if err := p.parseAssignExpr(true); err != nil {
			return err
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
	if err := p.parseStmt(false); err != nil {
		return err
	}
	if p.cur.Kind == TokElse {
		endJump := p.fn.emitJump(OpJump, p.cur.Line)
		p.fn.patchJump(elseJump)
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.parseStmt(false); err != nil {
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
	ctx := &cfEntry{kind: cfLoop, labels: labels, continuePC: loopPC, finallyPC: -1}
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
	if err := p.parseStmt(false); err != nil {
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
	ctx := &cfEntry{kind: cfLoop, labels: labels, continuePC: -1, finallyPC: -1}
	p.pushCF(ctx)
	defer p.popCF()

	if err := p.parseStmt(false); err != nil {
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
		if !p.fn.IsAsync {
			return p.syntaxErr("'for await' is only valid in async functions")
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
		case TokIdent:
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
		if (p.cur.Kind == TokIdent && p.cur.Lit == "of") || p.cur.Kind == TokIn {
			isForIn := p.cur.Kind == TokIn
			if isForAwait && isForIn {
				return p.syntaxErr("'for await' cannot be used with 'in'")
			}
			if err := p.advance(); err != nil {
				return err
			}
			return p.parseForEachLoop(labels, patCP, declKind, true, isForIn, isForAwait, line)
		}
		if isForAwait {
			return p.syntaxErr("expected 'of' in 'for await' loop")
		}
		// Classic `for (const/let/var ...; cond; post)`
		p.restore(headerCP)
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.parseVarDeclList(declKind, false); err != nil {
			return err
		}
		if isForAwait {
		return p.syntaxErr("expected 'of' in 'for await' loop")
	}
	if err := p.expect(TokSemi); err != nil {
			return err
		}
		return p.parseClassicForTail(labels, line, declKind == varLet)
	}

	// Non-declaration `for` init: check for `for (lhs of/in expr)` vs `for (expr; cond; post)`
	if p.cur.Kind != TokSemi {
		patCP := p.checkpoint()
		if p.cur.Kind == TokIdent || p.cur.Kind == TokLBrace || p.cur.Kind == TokLBracket {
			switch p.cur.Kind {
			case TokIdent:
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
			}
			if (p.cur.Kind == TokIdent && p.cur.Lit == "of") || p.cur.Kind == TokIn {
				isForIn := p.cur.Kind == TokIn
				if isForAwait && isForIn {
					return p.syntaxErr("'for await' cannot be used with 'in'")
				}
				if err := p.advance(); err != nil {
					return err
				}
				return p.parseForEachLoop(labels, patCP, varVar, false, isForIn, isForAwait, line)
			}
			if isForAwait {
				return p.syntaxErr("expected 'of' in 'for await' loop")
			}
			p.restore(patCP)
		}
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
	return p.parseClassicForTail(labels, line, false)
}

func (p *parser) parseForEachLoop(labels []string, patCP parserCheckpoint, declKind varKind, isDecl bool, isForIn bool, isForAwait bool, line uint32) error {
	if isForIn {
		if err := p.parseExpr(); err != nil {
			return err
		}
	} else {
		if err := p.parseAssignExpr(true); err != nil {
			return err
		}
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	bodyCP := p.checkpoint()

	if isForIn {
		p.fn.emitOp(OpForInInit, line)
	} else if isForAwait {
		p.fn.emitOp(OpGetAsyncIter, line)
	} else {
		p.fn.emitOp(OpGetIter, line)
	}

	loopPC := len(p.fn.Code)
	ctx := &cfEntry{kind: cfLoop, labels: labels, stackSlots: 1, continuePC: loopPC, finallyPC: -1}
	p.pushCF(ctx)
	defer p.popCF()

	p.fn.emitOp(OpDup, line)
	if isForIn {
		p.fn.emitOp(OpForInNext, line) // [iter, key, done]
	} else if isForAwait {
		p.fn.emitOp(OpAsyncIterNext, line) // [iter, nextPromise]
		p.fn.emitOp(OpAwait, line)         // [iter, resultObj]
		p.fn.emitOp(OpIterResult, line)    // [iter, val, done]
	} else {
		p.fn.emitOp(OpIterNext, line) // [iter, val, done]
	}
	exitJump := p.fn.emitJump(OpJumpIfTrue, line)

	// Bind iteration variable(s) in a fresh per-iteration block scope.
	p.pushScope(false)
	p.restore(patCP)
	if err := p.emitBindPattern(declKind, isDecl, line); err != nil {
		return err
	}
	p.restore(bodyCP)

	if err := p.parseStmt(false); err != nil {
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

func (p *parser) parseClassicForTail(labels []string, line uint32, reboxLet bool) error {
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

	ctx := &cfEntry{kind: cfLoop, labels: labels, continuePC: -1, finallyPC: -1}
	p.pushCF(ctx)
	defer p.popCF()

	if err := p.parseStmt(false); err != nil {
		return err
	}
	endBodyCP := p.checkpoint()

	for _, j := range ctx.continueJumps {
		p.fn.patchJump(j)
	}
	if reboxLet {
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
	defer p.popScope()

	ctx := &cfEntry{kind: cfSwitch, labels: labels, stackSlots: 1, continuePC: -1, finallyPC: -1}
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
	if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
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
	tryCount, outerPops := p.emitUnwindTo(targetIdx, line)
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
	if p.cur.Kind == TokIdent && !p.cur.LineTerminatorBefore {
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
	tryCount, outerPops := p.emitUnwindTo(targetIdx, line)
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
	if p.fn.parent == nil && p.opts.Mode == ModeScript {
		return p.syntaxErr("illegal 'return' statement outside of a function")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokSemi || p.cur.Kind == TokRBrace || p.cur.Kind == TokEOF || p.cur.LineTerminatorBefore {
		p.fn.emitOp(OpReturnUndef, line)
		return p.consumeOptionalSemi()
	}
	if err := p.parseExpr(); err != nil {
		return err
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
	tryEntry := &cfEntry{kind: cfTry, finallyPC: -1}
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
		if err := p.expect(TokLBrace); err != nil {
			p.popScope()
			p.popCF()
			return err
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if err := p.parseStmt(false); err != nil {
				p.popScope()
				p.popCF()
				return err
			}
		}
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
		finallyPC = len(p.fn.Code)
		tryEntry.hasFinally = true
		tryEntry.finallyPC = finallyPC
		finLine := p.cur.Line
		if err := p.advance(); err != nil {
			return err
		}
		p.fn.patchJump(tryDoneJump)
		if catchDoneJump >= 0 {
			p.fn.patchJump(catchDoneJump)
		}
		finEntry := &cfEntry{kind: cfFinally, finallyPC: finallyPC}
		p.pushCF(finEntry)
		if err := p.parseBlockStmt(); err != nil {
			p.popCF()
			return err
		}
		p.popCF()
		endFinPatch := p.fn.emitJump(OpEndFinally, finLine)
		p.fn.patchJumpTo(endFinPatch, finallyPC)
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

func (p *parser) parseFuncDecl(isAsync bool) error {
	line := p.cur.Line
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
	if p.cur.Kind != TokIdent {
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
	parentFn := p.fn
	parentScope := p.curScopeID
	parentCF := p.cfStack
	parentSuper := p.superStack

	child := newFuncProto(name, parentFn)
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
	if !keepSuper {
		p.superStack = nil
	}
	defer func() {
		p.fn = parentFn
		p.curScopeID = parentScope
		p.cfStack = parentCF
		p.superStack = parentSuper
	}()

	// Optional TS generic type parameters `<T, K extends keyof T>`
	p.trySkipTypeParams()

	// Parameter list
	if isArrow && p.cur.Kind == TokIdent {
		// Single unparenthesized arrow parameter: `x => ...`
		paramName := p.cur.Lit
		if err := p.advance(); err != nil {
			return 0, err
		}
		if _, err := p.declareVar(paramName, varParam, 0); err != nil {
			return 0, err
		}
		child.ParamCount = 1
	} else {
		if err := p.parseParamList(child); err != nil {
			return 0, err
		}
	}

	// Optional TS return type annotation `: ReturnType`
	if err := p.skipTypeAnnotation(); err != nil {
		return 0, err
	}
	child.scopes[0].entryPC = len(child.Code)

	if isArrow {
		if err := p.expect(TokArrow); err != nil {
			return 0, err
		}
		if p.cur.Kind == TokLBrace {
			if err := p.parseBlockStmt(); err != nil {
				return 0, err
			}
			child.emitOp(OpReturnUndef, p.cur.Line)
		} else {
			line := p.cur.Line
			if err := p.parseAssignExpr(true); err != nil {
				return 0, err
			}
			child.emitOp(OpReturn, line)
		}
	} else {
		if err := p.expect(TokLBrace); err != nil {
			return 0, err
		}
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			if err := p.parseStmt(false); err != nil {
				return 0, err
			}
		}
		if err := p.expect(TokRBrace); err != nil {
			return 0, err
		}
		child.emitOp(OpReturnUndef, p.cur.Line)
	}

	return childIdx, nil
}

func (p *parser) parseParamList(fn *FuncProto) error {
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	var paramCount uint16
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		line := p.cur.Line
		// TypeScript `this: Type` fake first parameter — erase completely!
		if p.cur.Kind == TokThis {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.skipTypeAnnotation(); err != nil {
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

		isRest := false
		if p.cur.Kind == TokEllipsis {
			isRest = true
			if err := p.advance(); err != nil {
				return err
			}
		}

		// Optional TS parameter accessibility/readonly modifiers (e.g. `constructor(public readonly x: number)`)
		for !isRest && p.cur.Kind == TokIdent && (p.cur.Lit == "public" || p.cur.Lit == "private" || p.cur.Lit == "protected" || p.cur.Lit == "readonly" || p.cur.Lit == "override") {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokIdent {
				continue
			}
			p.restore(cp)
			break
		}

		switch p.cur.Kind {
		case TokIdent:
			name := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokQuestion { // TS optional param `x?: T`
				if err := p.advance(); err != nil {
					return err
				}
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return err
			}
			decl, err := p.declareVar(name, varParam, 0)
			if err != nil {
				return err
			}
			if isRest {
				fn.HasRestParam = true
			} else {
				paramCount++
			}
			if p.cur.Kind == TokAssign {
				if isRest {
					return p.syntaxErr("rest parameter may not have a default initializer")
				}
				if err := p.advance(); err != nil {
					return err
				}
				// Default parameter: if param === undefined { param = defaultExpr }
				p.emitGetName(name, 0, line)
				p.fn.emitOp(OpPushUndef, line)
				p.fn.emitOp(OpStrictEq, line)
				skipDef := p.fn.emitJump(OpJumpIfFalse, line)
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				p.emitInitName(name, 0, decl, line)
				p.fn.patchJump(skipDef)
			}

		case TokLBrace, TokLBracket:
			// Destructuring parameter: bind from a hidden synthetic parameter slot!
			tmpName := p.newTempName()
			if _, err := p.declareVar(tmpName, varParam, 0); err != nil {
				return err
			}
			if isRest {
				fn.HasRestParam = true
			} else {
				paramCount++
			}
			patCP := p.checkpoint()
			if p.cur.Kind == TokLBrace {
				if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
					return err
				}
			} else {
				if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
					return err
				}
			}
			if p.cur.Kind == TokQuestion {
				if err := p.advance(); err != nil {
					return err
				}
			}
			if err := p.skipTypeAnnotation(); err != nil {
				return err
			}
			p.emitGetName(tmpName, 0, line)
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				p.fn.emitOp(OpDup, line)
				p.fn.emitOp(OpPushUndef, line)
				p.fn.emitOp(OpStrictEq, line)
				skipDef := p.fn.emitJump(OpJumpIfFalse, line)
				p.fn.emitOp(OpPop, line)
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				p.fn.patchJump(skipDef)
			}
			afterParamCP := p.checkpoint()
			p.restore(patCP)
			if err := p.emitBindPattern(varLet, true, line); err != nil {
				return err
			}
			p.restore(afterParamCP)

		default:
			return p.syntaxErr("expected parameter name or destructuring pattern")
		}

		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		break
	}
	fn.ParamCount = paramCount
	return p.expect(TokRParen)
}

// validateRegExp enforces fail-closed rejection of JS-only regex features
// unsupported by Go's linear-time RE2 engine (lookarounds and backreferences)
// and validates flags and syntax.
func validateRegExp(pattern, flags string, line, col uint32) error {
	var seen [128]bool
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch f {
		case 'g', 'i', 'm', 's', 'u', 'y', 'd', 'v':
			if seen[f] {
				return fmt.Errorf("%w: duplicate RegExp flag %q at line %d:%d", libcm.ErrSyntax, f, line, col)
			}
			seen[f] = true
		default:
			return fmt.Errorf("%w: invalid RegExp flag %q at line %d:%d", libcm.ErrSyntax, f, line, col)
		}
	}

	inClass := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == '\\' {
			if i+1 >= len(pattern) {
				return fmt.Errorf("%w: trailing backslash in RegExp at line %d:%d", libcm.ErrSyntax, line, col)
			}
			next := pattern[i+1]
			if !inClass {
				if next >= '1' && next <= '9' {
					return fmt.Errorf("%w: RegExp backreference '\\%c' is not supported at line %d:%d", libcm.ErrUnsupportedSyntax, next, line, col)
				}
				if next == 'k' && i+2 < len(pattern) && pattern[i+2] == '<' {
					return fmt.Errorf("%w: RegExp named backreference '\\k<...>' is not supported at line %d:%d", libcm.ErrUnsupportedSyntax, line, col)
				}
			}
			i++
			continue
		}
		if ch == '[' && !inClass {
			inClass = true
			continue
		}
		if ch == ']' && inClass {
			inClass = false
			continue
		}
		if !inClass && ch == '(' && i+1 < len(pattern) && pattern[i+1] == '?' {
			if i+2 < len(pattern) {
				c2 := pattern[i+2]
				if c2 == '=' || c2 == '!' {
					return fmt.Errorf("%w: RegExp lookahead assertion '(?%c...)' is not supported at line %d:%d", libcm.ErrUnsupportedSyntax, c2, line, col)
				}
				if c2 == '<' && i+3 < len(pattern) && (pattern[i+3] == '=' || pattern[i+3] == '!') {
					return fmt.Errorf("%w: RegExp lookbehind assertion '(?<%c...)' is not supported at line %d:%d", libcm.ErrUnsupportedSyntax, pattern[i+3], line, col)
				}
			}
		}
	}

	// Normalize JS-escaped forward slash `\/` -> `/` for RE2 syntax validation.
	re2Pattern := strings.ReplaceAll(pattern, `\/`, `/`)
	if _, err := regexp.Compile(re2Pattern); err != nil {
		return fmt.Errorf("%w: invalid RegExp /%s/%s: %v at line %d:%d", libcm.ErrSyntax, pattern, flags, err, line, col)
	}
	return nil
}

// parseNumberLiteral parses a JS numeric literal (decimal, hex, binary, octal,
// with optional `_` separators) into float64.
func parseNumberLiteral(raw string) (float64, error) {
	clean := strings.ReplaceAll(raw, "_", "")
	if len(clean) >= 2 && clean[0] == '0' {
		switch clean[1] {
		case 'x', 'X':
			u, err := strconv.ParseUint(clean[2:], 16, 64)
			if err != nil {
				return 0, err
			}
			return float64(u), nil
		case 'b', 'B':
			u, err := strconv.ParseUint(clean[2:], 2, 64)
			if err != nil {
				return 0, err
			}
			return float64(u), nil
		case 'o', 'O':
			u, err := strconv.ParseUint(clean[2:], 8, 64)
			if err != nil {
				return 0, err
			}
			return float64(u), nil
		}
	}
	return strconv.ParseFloat(clean, 64)
}
