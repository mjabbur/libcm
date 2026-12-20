package compiler

import (
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"strings"

	"github.com/mjabbur/libcm/arena"
)

type lhsKind uint8

const (
	lhsNone lhsKind = iota
	lhsIdent
	lhsProp
	lhsElem
	lhsPrivate
	lhsSuperProp
	lhsSuperElem
	lhsOptMember
)

type lhsInfo struct {
	kind            lhsKind
	codePos         int
	nameRefsLen     int
	name            string
	scopeID         int
	propIdx         uint16
	line            uint32
	inOptChain      bool
	deleteForbidden bool
	isUnaryPrefix   bool
	inParens        bool
	tail            tailCalls
}

func (p *parser) rewindLHS(lhs lhsInfo) {
	p.fn.Code = p.fn.Code[:lhs.codePos]
	if lhs.kind == lhsIdent && len(p.fn.nameRefs) > lhs.nameRefsLen {
		p.fn.nameRefs = p.fn.nameRefs[:lhs.nameRefsLen]
	}
}

func (p *parser) parseExpr() error {
	return p.parseCommaExpr(true)
}

func (p *parser) parseExprNoIn() error {
	return p.parseCommaExpr(false)
}

func (p *parser) parseCommaExpr(allowIn bool) error {
	_, err := p.parseCommaExprLHS(allowIn)
	return err
}

func (p *parser) parseCommaExprLHS(allowIn bool) (lhsInfo, error) {
	lhs, err := p.parseAssignExprLHS(allowIn)
	if err != nil {
		return lhsInfo{}, err
	}
	for p.cur.Kind == TokComma {
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpPop, line)
		rhs, err := p.parseAssignExprLHS(allowIn)
		if err != nil {
			return lhsInfo{}, err
		}
		lhs = lhsInfo{tail: rhs.tail}
	}
	return lhs, nil
}

func (p *parser) parseAssignExpr(allowIn bool) error {
	_, err := p.parseAssignExprLHS(allowIn)
	return err
}

func (p *parser) parseAssignExprLHS(allowIn bool) (lhsInfo, error) {
	if err := p.enterNesting(); err != nil {
		return lhsInfo{}, err
	}
	defer p.leaveNesting()
	// `yield` / `yield*` inside generator functions
	if p.cur.Kind == TokYield && p.fn.IsGenerator {
		if p.inParams {
			return lhsInfo{}, p.syntaxErr("'yield' expression is not allowed in formal parameters")
		}
		return lhsInfo{}, p.parseYieldExpr(allowIn)
	}

	// Arrow functions: `x => ...`, `(a, b) => ...`, `async (...) => ...`, `<T>(...) => ...`
	if isArrow, isAsync := p.tryDetectArrow(); isArrow {
		arrowStart := p.cur.Pos
		line := p.cur.Line
		if isAsync {
			if err := p.advance(); err != nil { // consume 'async'
				return lhsInfo{}, err
			}
		}
		childIdx, err := p.parseFuncBody("<arrow>", isAsync, false, true)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(arrowStart, p.prevEnd)
		p.fn.emitU16(OpNewClosure, childIdx, line)
		return lhsInfo{}, nil
	}

	// Destructuring assignment: `[a, b] = expr` or `({a, b} = expr)`
	if p.cur.Kind == TokLBracket || p.cur.Kind == TokLBrace {
		if handled, err := p.tryParseDestructuringAssign(allowIn); handled || err != nil {
			return lhsInfo{}, err
		}
	}

	lhs, err := p.parseConditionalExpr(allowIn)
	if err != nil {
		return lhsInfo{}, err
	}

	// Assignment operators
	if isAssignOp(p.cur.Kind) {
		if lhs.kind == lhsNone || lhs.inOptChain {
			return lhsInfo{}, p.syntaxErr("invalid left-hand side in assignment")
		}
		if lhs.kind == lhsIdent && isStrictBindingForbidden(lhs.name) {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("cannot assign to %q in strict mode", lhs.name))
		}
		opKind := p.cur.Kind
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{}, p.emitAssignment(lhs, opKind, allowIn, line)
	}

	return lhs, nil
}

func (p *parser) tryParseDestructuringAssign(allowIn bool) (bool, error) {
	patCP := p.checkpoint()
	line := p.cur.Line
	if p.cur.Kind == TokLBracket {
		if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
			p.restore(patCP)
			return false, nil
		}
	} else {
		if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
			p.restore(patCP)
			return false, nil
		}
	}
	if p.cur.Kind != TokAssign {
		p.restore(patCP)
		return false, nil
	}
	if err := p.advance(); err != nil { // consume '='
		return true, err
	}
	if err := p.parseAssignExpr(allowIn); err != nil {
		return true, err
	}
	afterRHSCP := p.checkpoint()
	// Duplicate RHS so assignment expression evaluates to the assigned value.
	p.fn.emitOp(OpDup, line)
	p.restore(patCP)
	if err := p.emitBindPattern(varVar, false, line); err != nil {
		return true, err
	}
	p.restore(afterRHSCP)
	return true, nil
}

func isAssignOp(k TokenKind) bool {
	switch k {
	case TokAssign, TokPlusAssign, TokMinusAssign, TokStarAssign, TokSlashAssign,
		TokPercentAssign, TokExpAssign, TokShlAssign, TokShrAssign, TokUShrAssign,
		TokAndAssign, TokOrAssign, TokXorAssign, TokLogAndAssign, TokLogOrAssign, TokNullishAssign:
		return true
	default:
		return false
	}
}

func (p *parser) emitAssignment(lhs lhsInfo, opKind TokenKind, allowIn bool, line uint32) error {
	p.rewindLHS(lhs)

	// Simple assignment `=`
	if opKind == TokAssign {
		if lhs.kind == lhsIdent {
			refIdx, err := p.addNameRef(lhs.name, lhs.scopeID, line)
			if err != nil {
				return err
			}
			p.fn.emitU16(OpPreResolveSetName, refIdx, line)
		}
		isAnon := lhs.kind == lhsIdent && !lhs.inParens && p.isAnonymousFunctionExpr()
		if lhs.kind == lhsIdent && !lhs.inParens && (p.cur.Kind == TokClass || p.cur.Kind == TokAt) {
			p.pendingClassName = lhs.name
		}
		err := p.parseAssignExpr(allowIn)
		p.pendingClassName = ""
		if err != nil {
			return err
		}
		if isAnon {
			if err := p.emitSetFuncName(lhs.name, line); err != nil {
				return err
			}
		}
		if lhs.kind == lhsIdent {
			refIdx, err := p.addNameRef(lhs.name, lhs.scopeID, line)
			if err != nil {
				return err
			}
			p.fn.emitU16(OpSetNameChecked, refIdx, line)
		} else {
			if err := p.emitLHSStore(lhs, line); err != nil {
				return err
			}
		}
		return nil
	}

	// Short-circuiting logical assignments: `&&=`, `||=`, `??=`
	if opKind == TokLogAndAssign || opKind == TokLogOrAssign || opKind == TokNullishAssign {
		return p.emitLogicalAssignment(lhs, opKind, allowIn, line)
	}

	// Compound arithmetic/bitwise assignment: `+=`, `-=`, etc.
	switch lhs.kind {
	case lhsIdent:
		if err := p.emitGetName(lhs.name, lhs.scopeID, line); err != nil {
			return err
		}
	case lhsProp:
		p.fn.emitOp(OpDup, line)
		p.fn.emitU16(OpGetProp, lhs.propIdx, line)
	case lhsElem:
		p.fn.emitOp(OpGetElemKeep, line)
	case lhsPrivate:
		p.fn.emitOp(OpDup2, line)
		p.fn.emitOp(OpGetPrivate, line)
	case lhsSuperProp:
		p.fn.emitOp(OpDup2, line)
		p.fn.emitU16(OpSuperGetProp, lhs.propIdx, line)
	case lhsSuperElem:
		// Stack: [home, this, key] -> keep them and evaluate super[key]
		tmpKey := p.newTempName()
		decl, err := p.declareVar(tmpKey, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		p.fn.emitOp(OpDup, line)
		if err := p.emitInitName(tmpKey, p.curScopeID, decl, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line) // [home, this]
		p.fn.emitOp(OpDup2, line)
		if err := p.emitGetName(tmpKey, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpSuperGetElem, line) // [home, this, oldVal]
		// Re-push key underneath oldVal? Simpler: save oldVal in tmp, push key, push oldVal.
		tmpOld := p.newTempName()
		oldDecl, err := p.declareVar(tmpOld, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		if err := p.emitInitName(tmpOld, p.curScopeID, oldDecl, line); err != nil { // [home, this]
			return err
		}
		if err := p.emitGetName(tmpKey, p.curScopeID, line); err != nil { // [home, this, key]
			return err
		}
		if err := p.emitGetName(tmpOld, p.curScopeID, line); err != nil { // [home, this, key, oldVal]
			return err
		}
	}
	if err := p.parseAssignExpr(allowIn); err != nil {
		return err
	}
	p.fn.emitOp(compoundAssignOp(opKind), line)
	if err := p.emitLHSStore(lhs, line); err != nil {
		return err
	}
	return nil
}

func (p *parser) emitLogicalAssignment(lhs lhsInfo, opKind TokenKind, allowIn bool, line uint32) error {
	var jumpOp Opcode
	switch opKind {
	case TokLogAndAssign:
		jumpOp = OpJumpIfFalse
	case TokLogOrAssign:
		jumpOp = OpJumpIfTrue
	case TokNullishAssign:
		jumpOp = OpJumpIfNotNullish
	}

	switch lhs.kind {
	case lhsIdent:
		if err := p.emitGetName(lhs.name, lhs.scopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpDup, line)
		skipJump := p.fn.emitJump(jumpOp, line)
		p.fn.emitOp(OpPop, line)
		isAnon := !lhs.inParens && p.isAnonymousFunctionExpr()
		if !lhs.inParens && (p.cur.Kind == TokClass || p.cur.Kind == TokAt) {
			p.pendingClassName = lhs.name
		}
		err := p.parseAssignExpr(allowIn)
		p.pendingClassName = ""
		if err != nil {
			return err
		}
		if isAnon {
			if err := p.emitSetFuncName(lhs.name, line); err != nil {
				return err
			}
		}
		if err := p.emitSetName(lhs.name, lhs.scopeID, line); err != nil {
			return err
		}
		p.fn.patchJump(skipJump)
		return nil

	case lhsProp:
		// Stack on entry: [obj]
		p.fn.emitOp(OpDup, line)                   // [obj, obj]
		p.fn.emitU16(OpGetProp, lhs.propIdx, line) // [obj, oldVal]
		p.fn.emitOp(OpDup, line)                   // [obj, oldVal, oldVal]
		skipJump := p.fn.emitJump(jumpOp, line)    // [obj, oldVal]
		p.fn.emitOp(OpPop, line)                   // [obj]
		if err := p.parseAssignExpr(allowIn); err != nil {
			return err
		}
		p.fn.emitU16(OpSetProp, lhs.propIdx, line) // [newVal]
		endJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(skipJump) // [obj, oldVal]
		p.fn.emitOp(OpSwap, line)
		p.fn.emitOp(OpPop, line) // [oldVal]
		p.fn.patchJump(endJump)
		return nil

	case lhsElem, lhsPrivate:
		// Stack on entry: [obj, key]
		setOp := OpSetElem
		if lhs.kind == lhsPrivate {
			setOp = OpSetPrivate
			p.fn.emitOp(OpDup2, line)       // [obj, key, obj, key]
			p.fn.emitOp(OpGetPrivate, line) // [obj, key, oldVal]
		} else {
			p.fn.emitOp(OpGetElemKeep, line) // [obj, propKey, oldVal]
		}
		p.fn.emitOp(OpDup, line)                // [obj, key, oldVal, oldVal]
		skipJump := p.fn.emitJump(jumpOp, line) // [obj, key, oldVal]
		p.fn.emitOp(OpPop, line)                // [obj, key]
		if err := p.parseAssignExpr(allowIn); err != nil {
			return err
		}
		p.fn.emitOp(setOp, line) // [newVal]
		endJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(skipJump) // [obj, key, oldVal]
		// Remove obj and key underneath oldVal using a temporary local.
		tmp := p.newTempName()
		decl, err := p.declareVar(tmp, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		if err := p.emitInitName(tmp, p.curScopeID, decl, line); err != nil { // [obj, key]
			return err
		}
		p.fn.emitOp(OpPop, line)                                       // [obj]
		p.fn.emitOp(OpPop, line)                                       // []
		if err := p.emitGetName(tmp, p.curScopeID, line); err != nil { // [oldVal]
			return err
		}
		p.fn.patchJump(endJump)
		return nil
	}
	return nil
}

func (p *parser) emitLHSStore(lhs lhsInfo, line uint32) error {
	switch lhs.kind {
	case lhsIdent:
		return p.emitSetName(lhs.name, lhs.scopeID, line)
	case lhsProp:
		p.fn.emitU16(OpSetProp, lhs.propIdx, line)
	case lhsElem:
		p.fn.emitOp(OpSetElem, line)
	case lhsPrivate:
		p.fn.emitOp(OpSetPrivate, line)
	case lhsSuperProp:
		p.fn.emitU16(OpSuperSetProp, lhs.propIdx, line)
	case lhsSuperElem:
		p.fn.emitOp(OpSuperSetElem, line)
	}
	return nil
}

func compoundAssignOp(k TokenKind) Opcode {
	switch k {
	case TokPlusAssign:
		return OpAdd
	case TokMinusAssign:
		return OpSub
	case TokStarAssign:
		return OpMul
	case TokSlashAssign:
		return OpDiv
	case TokPercentAssign:
		return OpMod
	case TokExpAssign:
		return OpExp
	case TokShlAssign:
		return OpShl
	case TokShrAssign:
		return OpShr
	case TokUShrAssign:
		return OpUShr
	case TokAndAssign:
		return OpBitAnd
	case TokOrAssign:
		return OpBitOr
	case TokXorAssign:
		return OpBitXor
	default:
		return OpAdd
	}
}

func (p *parser) parseYieldExpr(allowIn bool) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'yield'
		return err
	}
	if p.cur.Kind == TokStar && !p.cur.LineTerminatorBefore {
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.parseAssignExpr(allowIn); err != nil {
			return err
		}
		p.fn.emitOp(OpYieldStar, line)
		return nil
	}
	if p.cur.LineTerminatorBefore || p.cur.Kind == TokSemi || p.cur.Kind == TokRBrace ||
		p.cur.Kind == TokRParen || p.cur.Kind == TokRBracket || p.cur.Kind == TokComma ||
		p.cur.Kind == TokColon || p.cur.Kind == TokTemplateMiddle || p.cur.Kind == TokTemplateTail ||
		p.cur.Kind == TokEOF {
		p.fn.emitOp(OpPushUndef, line)
		p.fn.emitOp(OpYield, line)
		return nil
	}
	if err := p.parseAssignExpr(allowIn); err != nil {
		return err
	}
	p.fn.emitOp(OpYield, line)
	return nil
}

func (p *parser) tryDetectArrow() (isArrow bool, isAsync bool) {
	k := p.cur.Kind
	if k != TokIdent && k != TokLParen && k != TokLt && k != TokAwait {
		return false, false
	}
	if p.cur.Pos > p.lastArrow {
		return false, false
	}
	// Fast reject single identifier when next non-space byte cannot start '=>' or comment.
	if k == TokIdent && (p.cur.Escaped || p.cur.Lit != "async") {
		pos := p.lex.state.pos
		src := p.lex.src
		for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t') {
			pos++
		}
		if pos+1 >= len(src) || (src[pos] != '=' && src[pos] != '/') {
			return false, false
		}
		if src[pos] == '=' && src[pos+1] != '>' {
			return false, false
		}
	}
	cp := p.checkpoint()
	defer p.restore(cp)

	if p.isContextual("async") {
		if err := p.advance(); err != nil {
			return false, false
		}
		if p.cur.LineTerminatorBefore {
			return false, false
		}
		isAsync = true
	}

	hasTypeParams := false
	if p.cur.Kind == TokLt {
		if !p.trySkipTypeParams() {
			return false, false
		}
		hasTypeParams = true
	}

	if p.isValidIdent() && !hasTypeParams {
		if err := p.advance(); err != nil {
			return false, false
		}
		if p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore {
			return true, isAsync
		}
		return false, false
	}

	if p.cur.Kind == TokLParen {
		if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
			return false, false
		}
		if p.cur.Kind == TokColon {
			if err := p.skipTypeAnnotation(); err != nil {
				return false, false
			}
		}
		if p.cur.Kind == TokArrow && !p.cur.LineTerminatorBefore {
			return true, isAsync
		}
	}
	return false, false
}

func (p *parser) parseConditionalExpr(allowIn bool) (lhsInfo, error) {
	lhs, err := p.parseNullishOrLogicalExpr(allowIn)
	if err != nil {
		return lhsInfo{}, err
	}
	if p.cur.Kind == TokQuestion {
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		elseJump := p.fn.emitJump(OpJumpIfFalse, line)
		yes, err := p.parseAssignExprLHS(true)
		if err != nil {
			return lhsInfo{}, err
		}
		if err := p.expect(TokColon); err != nil {
			return lhsInfo{}, err
		}
		endJump := p.fn.emitJump(OpJump, line)
		p.fn.patchJump(elseJump)
		no, err := p.parseAssignExprLHS(allowIn)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.patchJump(endJump)
		yes.tail.join(no.tail)
		return lhsInfo{tail: yes.tail}, nil
	}
	return lhs, nil
}

func (p *parser) parseNullishOrLogicalExpr(allowIn bool) (lhsInfo, error) {
	lhs, err := p.parseBinaryExpr(allowIn, 1)
	if err != nil {
		return lhsInfo{}, err
	}
	sawNullish := false
	sawLogical := false
	for p.cur.Kind == TokNullish || p.cur.Kind == TokOr || p.cur.Kind == TokAnd {
		op := p.cur.Kind
		if op == TokNullish {
			if sawLogical {
				return lhsInfo{}, p.syntaxErr("cannot mix '??' with '&&' or '||' without parentheses")
			}
			sawNullish = true
		} else {
			if sawNullish {
				return lhsInfo{}, p.syntaxErr("cannot mix '??' with '&&' or '||' without parentheses")
			}
			sawLogical = true
		}
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpDup, line)
		var jumpOp Opcode
		switch op {
		case TokNullish:
			jumpOp = OpJumpIfNotNullish
		case TokOr:
			jumpOp = OpJumpIfTrue
		case TokAnd:
			jumpOp = OpJumpIfFalse
		}
		shortJump := p.fn.emitJump(jumpOp, line)
		p.fn.emitOp(OpPop, line)
		nextPrec := 1
		if op == TokAnd {
			nextPrec = 2
		}
		rhs, err := p.parseBinaryExpr(allowIn, nextPrec)
		if err != nil {
			return lhsInfo{}, err
		}
		// Handle chained higher-precedence `&&` inside `||`
		if op == TokOr {
			for p.cur.Kind == TokAnd {
				andLine := p.cur.Line
				if err := p.advance(); err != nil {
					return lhsInfo{}, err
				}
				p.fn.emitOp(OpDup, andLine)
				andJump := p.fn.emitJump(OpJumpIfFalse, andLine)
				p.fn.emitOp(OpPop, andLine)
				rhs, err = p.parseBinaryExpr(allowIn, 2)
				if err != nil {
					return lhsInfo{}, err
				}
				p.fn.patchJump(andJump)
			}
		}
		p.fn.patchJump(shortJump)
		lhs = lhsInfo{tail: rhs.tail}
	}
	return lhs, nil
}

func binaryPrec(k TokenKind, allowIn bool) (prec int, op Opcode, rightAssoc bool) {
	switch k {
	case TokBitOr:
		return 3, OpBitOr, false
	case TokBitXor:
		return 4, OpBitXor, false
	case TokBitAnd:
		return 5, OpBitAnd, false
	case TokEq:
		return 6, OpEq, false
	case TokNeq:
		return 6, OpNeq, false
	case TokStrictEq:
		return 6, OpStrictEq, false
	case TokStrictNeq:
		return 6, OpStrictNeq, false
	case TokLt:
		return 7, OpLt, false
	case TokLte:
		return 7, OpLte, false
	case TokGt:
		return 7, OpGt, false
	case TokGte:
		return 7, OpGte, false
	case TokInstanceof:
		return 7, OpInstanceof, false
	case TokIn:
		if allowIn {
			return 7, OpIn, false
		}
		return 0, 0, false
	case TokShl:
		return 8, OpShl, false
	case TokShr:
		return 8, OpShr, false
	case TokUShr:
		return 8, OpUShr, false
	case TokPlus:
		return 9, OpAdd, false
	case TokMinus:
		return 9, OpSub, false
	case TokStar:
		return 10, OpMul, false
	case TokSlash:
		return 10, OpDiv, false
	case TokPercent:
		return 10, OpMod, false
	case TokExp:
		return 11, OpExp, true
	default:
		return 0, 0, false
	}
}

func (p *parser) parseBinaryExpr(allowIn bool, minPrec int) (lhsInfo, error) {
	// Ergonomic brand check: `#field in obj` (valid only at relational precedence <= 7 when allowIn is true).
	if allowIn && minPrec <= 7 && p.cur.Kind == TokPrivateIdent {
		privName := p.cur.Lit
		line := p.cur.Line
		privVar, ok := p.resolvePrivateVar(privName)
		if !ok {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("private identifier %q must be declared in an enclosing class", privName))
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if p.cur.Kind != TokIn {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("unexpected private identifier %q", privName))
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName(privVar, p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseBinaryExpr(allowIn, 8); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpHasPrivate, line)
		// Continue parsing any lower-precedence binary operators after `#x in obj`.
		return p.parseBinaryTail(lhsInfo{kind: lhsNone}, allowIn, minPrec)
	}

	lhs, err := p.parseUnaryExpr()
	if err != nil {
		return lhsInfo{}, err
	}
	return p.parseBinaryTail(lhs, allowIn, minPrec)
}

func (p *parser) parseBinaryTail(lhs lhsInfo, allowIn bool, minPrec int) (lhsInfo, error) {

	for {
		// Inline TypeScript `expr as Type` and `expr satisfies Type` at relational precedence (7)
		if minPrec <= 7 && p.cur.Kind == TokIdent && !p.cur.Escaped && !p.cur.LineTerminatorBefore &&
			(p.cur.Lit == "as" || p.cur.Lit == "satisfies") {
			if err := p.advance(); err != nil {
				return lhsInfo{}, err
			}
			if err := p.skipType(); err != nil {
				return lhsInfo{}, err
			}
			lhs = lhsInfo{kind: lhsNone}
			continue
		}

		prec, op, rightAssoc := binaryPrec(p.cur.Kind, allowIn)
		if prec < minPrec {
			break
		}
		if prec == 11 && lhs.isUnaryPrefix {
			return lhsInfo{}, p.syntaxErr("unary operator used immediately before exponentiation expression")
		}
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		nextMin := prec + 1
		if rightAssoc {
			nextMin = prec
			if err := p.enterNesting(); err != nil {
				return lhsInfo{}, err
			}
			_, err := p.parseBinaryExpr(allowIn, nextMin)
			p.leaveNesting()
			if err != nil {
				return lhsInfo{}, err
			}
		} else if _, err := p.parseBinaryExpr(allowIn, nextMin); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(op, line)
		lhs = lhsInfo{kind: lhsNone}
	}
	return lhs, nil
}

func (p *parser) parseUnaryExpr() (lhsInfo, error) {
	line := p.cur.Line
	switch p.cur.Kind {
	case TokAwait:
		if !p.awaitIsKeyword() {
			return p.parsePostfixExpr()
		}
		if err := p.enterNesting(); err != nil {
			return lhsInfo{}, err
		}
		defer p.leaveNesting()
	case TokPlus, TokMinus, TokBang, TokBitNot, TokTypeof, TokVoid, TokDelete, TokPlusPlus, TokMinusMinus:
		if err := p.enterNesting(); err != nil {
			return lhsInfo{}, err
		}
		defer p.leaveNesting()
	default:
		return p.parsePostfixExpr()
	}
	switch p.cur.Kind {
	case TokAwait:
		if !p.awaitIsKeyword() {
			return p.parsePostfixExpr()
		}
		if p.inStaticBlock {
			return lhsInfo{}, p.syntaxErr("'await' is not allowed in class static initialization blocks")
		}
		if p.inFieldInit {
			return lhsInfo{}, p.syntaxErr("'await' is not allowed in class field initializers")
		}
		if p.inParams {
			return lhsInfo{}, p.syntaxErr("'await' expression is not allowed in formal parameters")
		}
		if !(p.fn != nil && (p.fn.IsAsync || p.inTopLevelModule())) {
			return lhsInfo{}, p.syntaxErr("'await' is only valid in async functions and the top level bodies of modules")
		}
		if p.inTopLevelModule() {
			p.ensureModule().HasTLA = true
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpAwait, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokPlus:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpPos, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokMinus:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpNeg, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokBang:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpNot, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokBitNot:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpBitNot, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokTypeof:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		target, err := p.parseUnaryExpr()
		if err != nil {
			return lhsInfo{}, err
		}
		if target.kind == lhsIdent {
			p.rewindLHS(target)
			refIdx, err := p.addNameRef(target.name, target.scopeID, line)
			if err != nil {
				return lhsInfo{}, err
			}
			p.fn.emitU16(OpGetNameSoft, refIdx, line)
		}
		p.fn.emitOp(OpTypeof, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokVoid:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if _, err := p.parseUnaryExpr(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpVoid, line)
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokDelete:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		target, err := p.parseUnaryExpr()
		if err != nil {
			return lhsInfo{}, err
		}
		switch target.kind {
		case lhsProp:
			p.rewindLHS(target)
			p.fn.emitU16(OpDeleteProp, target.propIdx, line)
		case lhsElem:
			p.rewindLHS(target)
			p.fn.emitOp(OpDeleteElem, line)
		case lhsSuperProp:
			p.rewindLHS(target)
			p.fn.emitOp(OpThrowRefErr, line)
		case lhsSuperElem:
			p.rewindLHS(target)
			p.fn.emitOp(OpPop, line)
			p.fn.emitOp(OpPop, line)
			p.fn.emitOp(OpPop, line)
			p.fn.emitOp(OpThrowRefErr, line)
		case lhsIdent:
			return lhsInfo{}, p.syntaxErr("cannot delete unqualified identifier in strict mode")
		case lhsPrivate:
			return lhsInfo{}, p.syntaxErr("private fields cannot be deleted")
		default:
			if target.deleteForbidden {
				return lhsInfo{}, p.syntaxErr("cannot delete unqualified identifier or private field")
			}
			p.fn.emitOp(OpPop, line)
			p.fn.emitOp(OpPushTrue, line)
		}
		return lhsInfo{kind: lhsNone, isUnaryPrefix: true}, nil

	case TokPlusPlus, TokMinusMinus:
		isInc := p.cur.Kind == TokPlusPlus
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		target, err := p.parseUnaryExpr()
		if err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitUpdateExpr(target, isInc, false, line); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{kind: lhsNone}, nil
	}

	return p.parsePostfixExpr()
}

func (p *parser) emitUpdateExpr(target lhsInfo, isInc bool, isPostfix bool, line uint32) error {
	if target.kind == lhsNone || target.inOptChain {
		return p.syntaxErr("invalid left-hand side expression in update operation")
	}
	if target.kind == lhsIdent && isStrictBindingForbidden(target.name) {
		return p.syntaxErr(fmt.Sprintf("cannot update %q in strict mode", target.name))
	}
	p.rewindLHS(target)
	unitOp := OpUnitInc
	if !isInc {
		unitOp = OpUnitDec
	}
	switch target.kind {
	case lhsIdent:
		if err := p.emitGetName(target.name, target.scopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpToNumeric, line)
		if isPostfix {
			p.fn.emitOp(OpDup, line)
			p.fn.emitOp(unitOp, line)
			if err := p.emitSetName(target.name, target.scopeID, line); err != nil {
				return err
			}
			p.fn.emitOp(OpPop, line)
		} else {
			p.fn.emitOp(unitOp, line)
			if err := p.emitSetName(target.name, target.scopeID, line); err != nil {
				return err
			}
		}
	case lhsProp:
		p.fn.emitOp(OpDup, line)
		p.fn.emitU16(OpGetProp, target.propIdx, line)
		p.fn.emitOp(OpToNumeric, line)
		if isPostfix {
			// [obj, oldNum] -> [oldNum, obj, oldNum] -> [oldNum, obj, newNum] -> [oldNum]
			p.fn.emitOp(OpDup, line)
			p.fn.emitOp(OpRot3, line)
			p.fn.emitOp(unitOp, line)
			p.fn.emitU16(OpSetProp, target.propIdx, line)
			p.fn.emitOp(OpPop, line)
		} else {
			p.fn.emitOp(unitOp, line)
			p.fn.emitU16(OpSetProp, target.propIdx, line)
		}
	case lhsElem, lhsPrivate:
		setOp := OpSetElem
		if target.kind == lhsPrivate {
			setOp = OpSetPrivate
			p.fn.emitOp(OpDup2, line)
			p.fn.emitOp(OpGetPrivate, line)
		} else {
			p.fn.emitOp(OpGetElemKeep, line)
		}
		p.fn.emitOp(OpToNumeric, line)
		if isPostfix {
			// [obj, key, oldNum] -> [oldNum, obj, key, oldNum] -> [oldNum, obj, key, newNum] -> [oldNum]
			p.fn.emitOp(OpDup, line)
			p.fn.emitOp(OpRot4, line)
			p.fn.emitOp(unitOp, line)
			p.fn.emitOp(setOp, line)
			p.fn.emitOp(OpPop, line)
		} else {
			p.fn.emitOp(unitOp, line)
			p.fn.emitOp(setOp, line)
		}
	case lhsSuperProp:
		p.fn.emitOp(OpDup2, line)
		p.fn.emitU16(OpSuperGetProp, target.propIdx, line)
		p.fn.emitOp(OpToNumeric, line)
		if isPostfix {
			tmpOld := p.newTempName()
			oldDecl, err := p.declareVar(tmpOld, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			p.fn.emitOp(OpDup, line)
			if err := p.emitInitName(tmpOld, p.curScopeID, oldDecl, line); err != nil {
				return err
			}
			p.fn.emitOp(unitOp, line)
			p.fn.emitU16(OpSuperSetProp, target.propIdx, line)
			p.fn.emitOp(OpPop, line)
			if err := p.emitGetName(tmpOld, p.curScopeID, line); err != nil {
				return err
			}
		} else {
			p.fn.emitOp(unitOp, line)
			p.fn.emitU16(OpSuperSetProp, target.propIdx, line)
		}
	case lhsSuperElem:
		tmpKey := p.newTempName()
		keyDecl, err := p.declareVar(tmpKey, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		p.fn.emitOp(OpDup, line)
		if err := p.emitInitName(tmpKey, p.curScopeID, keyDecl, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line) // [home, this]
		p.fn.emitOp(OpDup2, line)
		if err := p.emitGetName(tmpKey, p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpSuperGetElem, line) // [home, this, oldVal]
		p.fn.emitOp(OpToNumeric, line)    // [home, this, oldNum]
		if isPostfix {
			tmpOld := p.newTempName()
			oldDecl, err := p.declareVar(tmpOld, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			if err := p.emitInitName(tmpOld, p.curScopeID, oldDecl, line); err != nil { // [home, this]
				return err
			}
			if err := p.emitGetName(tmpKey, p.curScopeID, line); err != nil { // [home, this, key]
				return err
			}
			if err := p.emitGetName(tmpOld, p.curScopeID, line); err != nil { // [home, this, key, oldNum]
				return err
			}
			p.fn.emitOp(unitOp, line)                                         // [home, this, key, newNum]
			p.fn.emitOp(OpSuperSetElem, line)                                 // [newNum]
			p.fn.emitOp(OpPop, line)                                          // []
			if err := p.emitGetName(tmpOld, p.curScopeID, line); err != nil { // [oldNum]
				return err
			}
		} else {
			p.fn.emitOp(unitOp, line) // [home, this, newNum]
			tmpNew := p.newTempName()
			newDecl, err := p.declareVar(tmpNew, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			if err := p.emitInitName(tmpNew, p.curScopeID, newDecl, line); err != nil { // [home, this]
				return err
			}
			if err := p.emitGetName(tmpKey, p.curScopeID, line); err != nil { // [home, this, key]
				return err
			}
			if err := p.emitGetName(tmpNew, p.curScopeID, line); err != nil { // [home, this, key, newNum]
				return err
			}
			p.fn.emitOp(OpSuperSetElem, line) // [newNum]
		}
	}
	return nil
}

func (p *parser) parsePostfixExpr() (lhsInfo, error) {
	lhs, err := p.parseMemberAndCallExpr(true)
	if err != nil {
		return lhsInfo{}, err
	}
	if !p.cur.LineTerminatorBefore && (p.cur.Kind == TokPlusPlus || p.cur.Kind == TokMinusMinus) {
		isInc := p.cur.Kind == TokPlusPlus
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitUpdateExpr(lhs, isInc, true, line); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{kind: lhsNone}, nil
	}
	return lhs, nil
}

func (p *parser) parseDotProperty(line uint32, inOptChain bool) (lhsInfo, error) {
	if err := p.advance(); err != nil {
		return lhsInfo{}, err
	}
	if p.cur.Kind == TokPrivateIdent {
		privName := p.cur.Lit
		privVar, ok := p.resolvePrivateVar(privName)
		if !ok {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("private identifier %q must be declared in an enclosing class", privName))
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName(privVar, p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		codePos := len(p.fn.Code)
		p.fn.emitOp(OpGetPrivate, line)
		return lhsInfo{kind: lhsPrivate, codePos: codePos, name: privName, line: line, inOptChain: inOptChain}, nil
	}
	if !p.isIdentOrKeyword() {
		return lhsInfo{}, p.syntaxErr("expected property name after '.'")
	}
	propName := p.cur.Lit
	if err := p.advance(); err != nil {
		return lhsInfo{}, err
	}
	cidx, err := p.fn.addStringConst(propName)
	if err != nil {
		return lhsInfo{}, err
	}
	codePos := len(p.fn.Code)
	p.fn.emitU16(OpGetProp, cidx, line)
	return lhsInfo{kind: lhsProp, codePos: codePos, propIdx: cidx, name: propName, line: line, inOptChain: inOptChain}, nil
}

func (p *parser) parseMemberAndCallExpr(allowCall bool) (lhsInfo, error) {
	lhs, err := p.parsePrimaryExpr()
	if err != nil {
		return lhsInfo{}, err
	}

	var optShortJumps []int
	inOptChain := false

	finishOptChain := func(line uint32) {
		if len(optShortJumps) == 0 {
			return
		}
		endJump := p.fn.emitJump(OpJump, line)
		for _, j := range optShortJumps {
			p.fn.patchJump(j)
		}
		p.fn.emitOp(OpPop, line)
		p.fn.emitOp(OpPushUndef, line)
		p.fn.patchJump(endJump)
	}

	for {
		line := p.cur.Line

		// TypeScript non-null assertion `expr!` (only when not preceded by newline)
		if p.cur.Kind == TokBang && !p.cur.LineTerminatorBefore {
			if err := p.advance(); err != nil {
				return lhsInfo{}, err
			}
			continue
		}

		// TypeScript generic call type arguments `fn<T, U>(args)`
		if allowCall && p.cur.Kind == TokLt {
			if p.trySkipTypeArgs() {
				continue
			}
		}

		switch p.cur.Kind {
		case TokDot:
			lhs, err = p.parseDotProperty(line, inOptChain)
			if err != nil {
				return lhsInfo{}, err
			}

		case TokLBracket:
			if err := p.advance(); err != nil {
				return lhsInfo{}, err
			}
			if err := p.parseExpr(); err != nil {
				return lhsInfo{}, err
			}
			if err := p.expect(TokRBracket); err != nil {
				return lhsInfo{}, err
			}
			codePos := len(p.fn.Code)
			p.fn.emitOp(OpGetElem, line)
			lhs = lhsInfo{kind: lhsElem, codePos: codePos, line: line, inOptChain: inOptChain}

		case TokOptChain:
			inOptChain = true
			if err := p.advance(); err != nil {
				return lhsInfo{}, err
			}

			switch p.cur.Kind {
			case TokLBracket:
				p.fn.emitOp(OpDup, line)
				optShortJumps = append(optShortJumps, p.fn.emitJump(OpJumpIfNullish, line))
				if err := p.advance(); err != nil {
					return lhsInfo{}, err
				}
				if err := p.parseExpr(); err != nil {
					return lhsInfo{}, err
				}
				if err := p.expect(TokRBracket); err != nil {
					return lhsInfo{}, err
				}
				codePos := len(p.fn.Code)
				p.fn.emitOp(OpGetElemOpt, line)
				lhs = lhsInfo{kind: lhsElem, codePos: codePos, line: line, inOptChain: true}
			case TokLParen:
				if !allowCall {
					return lhsInfo{}, p.syntaxErr("optional call not allowed in 'new' expression")
				}
				var tail tailCalls
				if lhs.kind == lhsProp || lhs.kind == lhsElem || lhs.kind == lhsSuperProp || lhs.kind == lhsSuperElem || lhs.kind == lhsOptMember {
					if err := p.emitOptionalMethodCall(lhs, &optShortJumps, line, &tail); err != nil {
						return lhsInfo{}, err
					}
				} else {
					p.fn.emitOp(OpDup, line)
					optShortJumps = append(optShortJumps, p.fn.emitJump(OpJumpIfNullish, line))
					if err := p.parseCallArgs(lhsInfo{kind: lhsNone}, line, &tail); err != nil {
						return lhsInfo{}, err
					}
				}
				lhs = lhsInfo{kind: lhsNone, inOptChain: true, tail: tail}
			default:
				p.fn.emitOp(OpDup, line)
				optShortJumps = append(optShortJumps, p.fn.emitJump(OpJumpIfNullish, line))
				if p.cur.Kind == TokPrivateIdent {
					privName := p.cur.Lit
					privVar, ok := p.resolvePrivateVar(privName)
					if !ok {
						return lhsInfo{}, p.syntaxErr(fmt.Sprintf("private identifier %q must be declared in an enclosing class", privName))
					}
					if err := p.advance(); err != nil {
						return lhsInfo{}, err
					}
					if err := p.emitGetName(privVar, p.curScopeID, line); err != nil {
						return lhsInfo{}, err
					}
					codePos := len(p.fn.Code)
					p.fn.emitOp(OpGetPrivate, line)
					lhs = lhsInfo{kind: lhsPrivate, codePos: codePos, name: privName, line: line, inOptChain: true}
					break
				}
				if !p.isIdentOrKeyword() {
					return lhsInfo{}, p.syntaxErr("expected property name, '[' or '(' after '?.'")
				}
				propName := p.cur.Lit
				if err := p.advance(); err != nil {
					return lhsInfo{}, err
				}
				cidx, err := p.fn.addStringConst(propName)
				if err != nil {
					return lhsInfo{}, err
				}
				codePos := len(p.fn.Code)
				p.fn.emitU16(OpGetPropOpt, cidx, line)
				lhs = lhsInfo{kind: lhsProp, codePos: codePos, propIdx: cidx, name: propName, line: line, inOptChain: true}
			}

		case TokLParen:
			if !allowCall {
				finishOptChain(line)
				if inOptChain {
					return lhsInfo{kind: lhsNone}, nil
				}
				return lhs, nil
			}
			var tail tailCalls
			if err := p.parseCallArgs(lhs, line, &tail); err != nil {
				return lhsInfo{}, err
			}
			lhs = lhsInfo{inOptChain: inOptChain, tail: tail}

		case TokNoSubTemplate, TokTemplateHead:
			if inOptChain {
				return lhsInfo{}, p.syntaxErr("tagged template cannot be used with optional chain")
			}
			var tail tailCalls
			if err := p.parseTaggedTemplate(lhs, line, &tail); err != nil {
				return lhsInfo{}, err
			}
			lhs = lhsInfo{tail: tail}

		default:
			if inOptChain && p.cur.Kind == TokRParen && (lhs.kind == lhsProp || lhs.kind == lhsElem || lhs.kind == lhsPrivate || lhs.kind == lhsSuperProp || lhs.kind == lhsSuperElem) {
				tmpThis := p.newTempName()
				tmpDecl, err := p.declareVar(tmpThis, varLet, p.curScopeID)
				if err != nil {
					return lhsInfo{}, err
				}
				switch lhs.kind {
				case lhsProp:
					origOp := Opcode(p.fn.Code[lhs.codePos])
					p.rewindLHS(lhs)
					p.fn.emitOp(OpDup, line)
					if err := p.emitInitName(tmpThis, p.curScopeID, tmpDecl, line); err != nil {
						return lhsInfo{}, err
					}
					p.fn.emitU16(origOp, lhs.propIdx, line)
				case lhsElem:
					p.rewindLHS(lhs)
					p.fn.emitOp(OpGetElemMethod, line)
					if err := p.emitInitName(tmpThis, p.curScopeID, tmpDecl, line); err != nil {
						return lhsInfo{}, err
					}
				case lhsPrivate:
					p.rewindLHS(lhs)
					tmpSym := p.newTempName()
					symDecl, err := p.declareVar(tmpSym, varLet, p.curScopeID)
					if err != nil {
						return lhsInfo{}, err
					}
					if err := p.emitInitName(tmpSym, p.curScopeID, symDecl, line); err != nil {
						return lhsInfo{}, err
					}
					p.fn.emitOp(OpDup, line)
					if err := p.emitInitName(tmpThis, p.curScopeID, tmpDecl, line); err != nil {
						return lhsInfo{}, err
					}
					if err := p.emitGetName(tmpSym, p.curScopeID, line); err != nil {
						return lhsInfo{}, err
					}
					p.fn.emitOp(OpGetPrivate, line)
				case lhsSuperProp, lhsSuperElem:
					if err := p.emitGetName("this", p.curScopeID, line); err != nil {
						return lhsInfo{}, err
					}
					if err := p.emitInitName(tmpThis, p.curScopeID, tmpDecl, line); err != nil {
						return lhsInfo{}, err
					}
				}
				if len(optShortJumps) > 0 {
					endJump := p.fn.emitJump(OpJump, line)
					for _, j := range optShortJumps {
						p.fn.patchJump(j)
					}
					p.fn.emitOp(OpPop, line)
					p.fn.emitOp(OpPushUndef, line)
					p.fn.emitOp(OpDup, line)
					if err := p.emitInitName(tmpThis, p.curScopeID, tmpDecl, line); err != nil {
						return lhsInfo{}, err
					}
					p.fn.patchJump(endJump)
				}
				return lhsInfo{kind: lhsOptMember, name: tmpThis, scopeID: p.curScopeID, line: line, inOptChain: true}, nil
			}
			finishOptChain(line)
			if inOptChain {
				return lhsInfo{tail: lhs.tail}, nil
			}
			return lhs, nil
		}
	}
}

// prepareElemMethodCall rewinds OpGetElem/OpGetElemOpt (leaving [obj, key] on stack),
// fetches fn once via OpGetElem, and arranges the stack as [fn, obj] when fnFirst
// is true, or [obj, fn] otherwise.
func (p *parser) prepareElemMethodCall(calleeLHS lhsInfo, fnFirst bool, line uint32) error {
	p.rewindLHS(calleeLHS)
	p.fn.emitOp(OpGetElemMethod, line)
	if !fnFirst {
		p.fn.emitOp(OpSwap, line)
	}
	return nil
}

// emitOptionalMethodCall compiles `obj.prop?.(...)` or `obj[key]?.(...)`,
// short-circuiting to undefined if the resolved method is nullish while
// preserving obj as `this`.
func (p *parser) emitOptionalMethodCall(lhs lhsInfo, optShortJumps *[]int, line uint32, tail *tailCalls) error {
	switch lhs.kind {
	case lhsProp:
		p.rewindLHS(lhs)
		p.fn.emitOp(OpDup, line)
		p.fn.emitU16(OpGetProp, lhs.propIdx, line)
	case lhsElem:
		if err := p.prepareElemMethodCall(lhs, false, line); err != nil {
			return err
		}
	case lhsSuperProp, lhsSuperElem:
		// Stack already has [fn]; push `this` and swap to [this, fn].
		if err := p.emitGetName("this", p.curScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpSwap, line)
	case lhsOptMember:
		// Stack already has [fn]; push saved receiver and swap to [obj, fn].
		if err := p.emitGetName(lhs.name, lhs.scopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpSwap, line)
	}
	// Stack is [obj, fn]; check fn != null && fn != undefined.
	p.fn.emitOp(OpDup, line)
	callJump := p.fn.emitJump(OpJumpIfNotNullish, line)
	p.fn.emitOp(OpPop, line) // pop nullish fn, leaving [obj] for finishOptChain
	*optShortJumps = append(*optShortJumps, p.fn.emitJump(OpJump, line))
	p.fn.patchJump(callJump)
	p.fn.emitOp(OpSwap, line) // [fn, obj]
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	return p.emitSpreadCallArgs(line, tail)
}

func (p *parser) emitSpreadArgsArray(line uint32) error {
	p.fn.emitU16(OpNewArray, 0, line)
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		argLine := p.cur.Line
		if p.cur.Kind == TokEllipsis {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpArraySpread, argLine)
		} else {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpArrayPush, argLine)
		}
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		break
	}
	return p.expect(TokRParen)
}

func (p *parser) emitSpreadCallArgs(line uint32, tail *tailCalls) error {
	if err := p.emitSpreadArgsArray(line); err != nil {
		return err
	}
	p.recordTailCall(tail)
	p.fn.emitOp(OpCallSpread, line)
	return nil
}

func (p *parser) parseCallArgs(calleeLHS lhsInfo, line uint32, tail *tailCalls) error {
	if err := p.expect(TokLParen); err != nil {
		return err
	}

	// Quick lookahead to see if any argument uses spread `...`
	hasSpread := p.callArgsHaveSpread()

	if !hasSpread && calleeLHS.kind == lhsProp && p.callArgsSafeForMethodOpt() {
		// Method call optimization: rewind OpGetProp so receiver stays on stack,
		// push arguments, and emit OpCallMethod(propIdx, argc).
		p.rewindLHS(calleeLHS)
		argc := 0
		for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			argc++
			if argc > math.MaxUint16 {
				return p.syntaxErr("too many arguments")
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		if err := p.expect(TokRParen); err != nil {
			return err
		}
		p.recordTailCall(tail)
		p.fn.emitU16U16(OpCallMethod, calleeLHS.propIdx, uint16(argc), line)
		return nil
	}

	if hasSpread || calleeLHS.kind == lhsProp || calleeLHS.kind == lhsElem || calleeLHS.kind == lhsPrivate || calleeLHS.kind == lhsSuperProp || calleeLHS.kind == lhsSuperElem || calleeLHS.kind == lhsOptMember {
		// Stack layout for OpCallSpread: [callee, thisVal, argsArr]
		switch calleeLHS.kind {
		case lhsProp:
			p.rewindLHS(calleeLHS)
			p.fn.emitOp(OpDup, line)
			p.fn.emitU16(OpGetProp, calleeLHS.propIdx, line)
			p.fn.emitOp(OpSwap, line)
		case lhsElem:
			if err := p.prepareElemMethodCall(calleeLHS, true, line); err != nil {
				return err
			}
		case lhsPrivate:
			// Stack before rewind: [obj, privSym] -> produce [callee, obj]
			p.rewindLHS(calleeLHS)
			tmpSym := p.newTempName()
			symDecl, err := p.declareVar(tmpSym, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			if err := p.emitInitName(tmpSym, p.curScopeID, symDecl, line); err != nil { // [obj]
				return err
			}
			p.fn.emitOp(OpDup, line)                                          // [obj, obj]
			if err := p.emitGetName(tmpSym, p.curScopeID, line); err != nil { // [obj, obj, privSym]
				return err
			}
			p.fn.emitOp(OpGetPrivate, line) // [obj, callee]
			p.fn.emitOp(OpSwap, line)       // [callee, obj]
		case lhsSuperProp, lhsSuperElem:
			// Stack already has [callee]; push `this` as receiver!
			if err := p.emitGetName("this", p.curScopeID, line); err != nil {
				return err
			}
		case lhsOptMember:
			// Stack already has [callee]; push saved receiver!
			if err := p.emitGetName(calleeLHS.name, calleeLHS.scopeID, line); err != nil {
				return err
			}
		default:
			p.fn.emitOp(OpPushUndef, line) // thisVal
		}
		if !hasSpread {
			// Fast path with OpCallWithThis(argc) (no args array allocation)
			argc := 0
			for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				argc++
				if argc > math.MaxUint16 {
					return p.syntaxErr("too many arguments")
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return err
					}
					continue
				}
				break
			}
			if err := p.expect(TokRParen); err != nil {
				return err
			}
			p.recordTailCall(tail)
			p.fn.emitU16(OpCallWithThis, uint16(argc), line)
			return nil
		}
		return p.emitSpreadCallArgs(line, tail)
	}

	// Standard call: [callee, arg0..argN-1] -> OpCall(argc)
	argc := 0
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		if err := p.parseAssignExpr(true); err != nil {
			return err
		}
		argc++
		if argc > math.MaxUint16 {
			return p.syntaxErr("too many arguments")
		}
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		break
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	p.recordTailCall(tail)
	p.fn.emitU16(OpCall, uint16(argc), line)
	return nil
}

func (p *parser) callArgsSafeForMethodOpt() bool {
	if p.cur.Kind == TokRParen {
		return true
	}
	cp := p.checkpoint()
	defer p.restore(cp)
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		if isArrow, _ := p.tryDetectArrow(); isArrow {
			depth := 0
			for p.cur.Kind != TokEOF {
				switch p.cur.Kind {
				case TokLParen, TokLBracket, TokLBrace:
					depth++
				case TokRParen:
					if depth == 0 {
						goto nextArg
					}
					depth--
				case TokRBracket, TokRBrace:
					if depth > 0 {
						depth--
					}
				case TokComma:
					if depth == 0 {
						goto nextArg
					}
				}
				if err := p.advance(); err != nil {
					return false
				}
			}
			return false
		}
		switch p.cur.Kind {
		case TokNumber, TokString, TokTrue, TokFalse, TokNull:
			if err := p.advance(); err != nil {
				return false
			}
		case TokIdent:
			name := p.cur.Lit
			var decl *varDecl
			for sid := p.curScopeID; sid >= 0; {
				sc := p.fn.scopes[sid]
				if d, ok := sc.lookupDecl(name); ok {
					decl = d
					break
				}
				if sid == 0 {
					break
				}
				sid = sc.parentID
			}
			if decl == nil || decl.isGlobalVar || decl.initPC < 0 {
				return false
			}
			if err := p.advance(); err != nil {
				return false
			}
		default:
			return false
		}
	nextArg:
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return false
			}
			continue
		}
		return p.cur.Kind == TokRParen
	}
	return p.cur.Kind == TokRParen
}

func (p *parser) callArgsHaveSpread() bool {
	if p.cur.Kind == TokRParen {
		return false
	}
	if p.cur.Kind == TokEllipsis {
		return true
	}
	if p.cur.Pos > p.lastSpread {
		return false
	}
	cp := p.checkpoint()
	defer p.restore(cp)
	depth := 0
	for p.cur.Kind != TokEOF {
		switch p.cur.Kind {
		case TokLParen, TokLBracket, TokLBrace:
			depth++
		case TokRParen:
			if depth == 0 {
				return false
			}
			depth--
		case TokRBracket, TokRBrace:
			if depth > 0 {
				depth--
			}
		case TokEllipsis:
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

func (p *parser) parsePrimaryExpr() (lhsInfo, error) {
	line := p.cur.Line
	switch p.cur.Kind {
	case TokNull:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpPushNull, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokTrue:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpPushTrue, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokFalse:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitOp(OpPushFalse, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokThis:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		p.fn.NeedsArrowEnv = true
		if err := p.emitGetName("this", p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{kind: lhsNone}, nil

	case TokSuper:
		return p.parseSuperPrimary(line)

	case TokNumber:
		raw := p.cur.Lit
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		f, err := parseNumberLiteral(raw)
		if err != nil {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("invalid numeric literal %q", raw))
		}
		// Fit exact non-negative-zero int32 inline with OpPushInt32.
		if !math.IsNaN(f) && !math.IsInf(f, 0) && !(f == 0 && math.Signbit(f)) {
			if n := int32(f); float64(n) == f {
				p.fn.emitI32(OpPushInt32, n, line)
				return lhsInfo{kind: lhsNone}, nil
			}
		}
		cidx, err := p.fn.addFloatConst(f)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitU16(OpPushConst, cidx, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokBigInt:
		raw := p.cur.Lit
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		bi, ok := p.parseBigIntLiteral(raw)
		if !ok {
			return lhsInfo{}, p.syntaxErr(fmt.Sprintf("invalid BigInt literal %qn", raw))
		}
		cidx, err := p.fn.addBigIntConst(bi.String())
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitU16(OpPushConst, cidx, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokString:
		s := p.cur.Lit
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		cidx, err := p.fn.addStringConst(s)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitU16(OpPushConst, cidx, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokNoSubTemplate:
		if p.cur.EscapeErr != nil {
			return lhsInfo{}, p.cur.EscapeErr
		}
		s := p.cur.Lit
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		cidx, err := p.fn.addStringConst(s)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitU16(OpPushConst, cidx, line)
		return lhsInfo{kind: lhsNone}, nil

	case TokTemplateHead:
		if p.cur.EscapeErr != nil {
			return lhsInfo{}, p.cur.EscapeErr
		}
		return lhsInfo{kind: lhsNone}, p.parseTemplateLiteral()

	case TokSlash, TokSlashAssign:
		// RegExp literal in expression-start position!
		reTok, err := p.lex.ScanRegExp(p.cur)
		if err != nil {
			return lhsInfo{}, err
		}
		if err := p.validateRegExp(reTok.Lit, reTok.Flags, reTok.Line, reTok.Col); err != nil {
			return lhsInfo{}, err
		}
		patIdx, err := p.fn.addStringConst(reTok.Lit)
		if err != nil {
			return lhsInfo{}, err
		}
		flagIdx, err := p.fn.addStringConst(reTok.Flags)
		if err != nil {
			return lhsInfo{}, err
		}
		p.fn.emitU16U16(OpNewRegExp, patIdx, flagIdx, reTok.Line)
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{kind: lhsNone}, nil

	case TokIdent, TokAwait:
		// `async function (...) { ... }` expression
		if p.cur.Kind == TokIdent && p.isContextual("async") {
			asyncStart := p.cur.Pos
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return lhsInfo{}, err
			}
			if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
				return lhsInfo{kind: lhsNone}, p.parseFuncExpr(true, asyncStart)
			}
			p.restore(cp)
		}
		if err := p.requireValidIdent(); err != nil {
			return lhsInfo{}, err
		}
		name := p.cur.Lit
		if (p.inFieldInit || p.inStaticBlock) && name == "arguments" {
			return lhsInfo{}, p.syntaxErr("'arguments' is not allowed in class field initializer or static block")
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		codePos := len(p.fn.Code)
		refsLen := len(p.fn.nameRefs)
		if err := p.emitGetName(name, p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		return lhsInfo{
			kind:        lhsIdent,
			codePos:     codePos,
			nameRefsLen: refsLen,
			name:        name,
			scopeID:     p.curScopeID,
			line:        line,
		}, nil

	case TokLParen:
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		inner, err := p.parseCommaExprLHS(true)
		if err != nil {
			return lhsInfo{}, err
		}
		if err := p.expect(TokRParen); err != nil {
			return lhsInfo{}, err
		}
		if inner.kind != lhsNone {
			inner.inParens = true
			return inner, nil
		}
		return lhsInfo{tail: inner.tail}, nil

	case TokLBracket:
		return lhsInfo{kind: lhsNone}, p.parseArrayLiteral()

	case TokLBrace:
		return lhsInfo{kind: lhsNone}, p.parseObjectLiteral()

	case TokFunction:
		return lhsInfo{kind: lhsNone}, p.parseFuncExpr(false, p.cur.Pos)

	case TokNew:
		return lhsInfo{kind: lhsNone}, p.parseNewExpr()

	case TokImport:
		return lhsInfo{kind: lhsNone}, p.parseDynamicImportExpr()

	case TokClass, TokAt:
		return lhsInfo{kind: lhsNone}, p.parseClassExpr()

	default:
		return lhsInfo{}, p.syntaxErr(fmt.Sprintf("unexpected token %q in expression", p.cur.Lit))
	}
}

func (p *parser) parseTemplateLiteral() error {
	line := p.cur.Line
	cidx, err := p.fn.addStringConst(p.cur.Lit)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpPushConst, cidx, line)
	if err := p.advance(); err != nil {
		return err
	}
	for {
		exprLine := p.cur.Line
		if err := p.parseExpr(); err != nil {
			return err
		}
		p.fn.emitOp(OpToString, exprLine)
		p.fn.emitOp(OpAdd, exprLine)
		switch p.cur.Kind {
		case TokTemplateMiddle:
			if p.cur.EscapeErr != nil {
				return p.cur.EscapeErr
			}
			segLine := p.cur.Line
			if p.cur.Lit != "" {
				sidx, err := p.fn.addStringConst(p.cur.Lit)
				if err != nil {
					return err
				}
				p.fn.emitU16(OpPushConst, sidx, segLine)
				p.fn.emitOp(OpAdd, segLine)
			}
			if err := p.advance(); err != nil {
				return err
			}
		case TokTemplateTail:
			if p.cur.EscapeErr != nil {
				return p.cur.EscapeErr
			}
			segLine := p.cur.Line
			if p.cur.Lit != "" {
				sidx, err := p.fn.addStringConst(p.cur.Lit)
				if err != nil {
					return err
				}
				p.fn.emitU16(OpPushConst, sidx, segLine)
				p.fn.emitOp(OpAdd, segLine)
			}
			return p.advance()
		default:
			return p.syntaxErr("unterminated template literal")
		}
	}
}

func (p *parser) parseTaggedTemplate(calleeLHS lhsInfo, line uint32, tail *tailCalls) error {
	useCallWithThis := calleeLHS.kind == lhsElem || calleeLHS.kind == lhsPrivate ||
		calleeLHS.kind == lhsSuperProp || calleeLHS.kind == lhsSuperElem || calleeLHS.kind == lhsOptMember
	if calleeLHS.kind == lhsProp {
		p.rewindLHS(calleeLHS)
	} else if useCallWithThis {
		switch calleeLHS.kind {
		case lhsElem:
			if err := p.prepareElemMethodCall(calleeLHS, true, line); err != nil {
				return err
			}
		case lhsPrivate:
			p.rewindLHS(calleeLHS)
			tmpSym := p.newTempName()
			symDecl, err := p.declareVar(tmpSym, varLet, p.curScopeID)
			if err != nil {
				return err
			}
			if err := p.emitInitName(tmpSym, p.curScopeID, symDecl, line); err != nil {
				return err
			}
			p.fn.emitOp(OpDup, line)
			if err := p.emitGetName(tmpSym, p.curScopeID, line); err != nil {
				return err
			}
			p.fn.emitOp(OpGetPrivate, line)
			p.fn.emitOp(OpSwap, line)
		case lhsSuperProp, lhsSuperElem:
			if err := p.emitGetName("this", p.curScopeID, line); err != nil {
				return err
			}
		case lhsOptMember:
			if err := p.emitGetName(calleeLHS.name, calleeLHS.scopeID, line); err != nil {
				return err
			}
		}
	}

	siteSlot, err := p.fn.addTemplateSlot()
	if err != nil {
		return err
	}
	p.fn.emitU16(OpPushConst, siteSlot, line)
	p.fn.emitOp(OpDup, line)
	hitJump := p.fn.emitJump(OpJumpIfNotNullish, line)
	p.fn.emitOp(OpPop, line)
	buildJump := p.fn.emitJump(OpJump, line)

	afterBuildPC := len(p.fn.Code)
	p.fn.patchJumpTo(hitJump, afterBuildPC)

	type tplSeg struct {
		cooked      string
		raw         string
		cookedValid bool
	}
	var segs []tplSeg
	segs = append(segs, tplSeg{
		cooked:      p.cur.Lit,
		raw:         p.cur.RawLit,
		cookedValid: p.cur.EscapeErr == nil,
	})
	subCount := 0
	if p.cur.Kind == TokNoSubTemplate {
		if err := p.advance(); err != nil {
			return err
		}
	} else {
		if err := p.advance(); err != nil { // consume TokTemplateHead
			return err
		}
		for {
			if err := p.parseExpr(); err != nil {
				return err
			}
			subCount++
			if subCount >= math.MaxUint16 {
				return p.syntaxErr("too many template literal substitutions")
			}
			if p.cur.Kind == TokTemplateMiddle {
				segs = append(segs, tplSeg{
					cooked:      p.cur.Lit,
					raw:         p.cur.RawLit,
					cookedValid: p.cur.EscapeErr == nil,
				})
				if len(segs) > math.MaxUint16 {
					return p.syntaxErr("too many template literal segments")
				}
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			if p.cur.Kind == TokTemplateTail {
				segs = append(segs, tplSeg{
					cooked:      p.cur.Lit,
					raw:         p.cur.RawLit,
					cookedValid: p.cur.EscapeErr == nil,
				})
				if len(segs) > math.MaxUint16 {
					return p.syntaxErr("too many template literal segments")
				}
				if err := p.advance(); err != nil {
					return err
				}
				break
			}
			return p.syntaxErr("unterminated template literal")
		}
	}

	totalArgs := 1 + subCount
	if totalArgs > math.MaxUint16 || len(segs) > math.MaxUint16 {
		return p.syntaxErr("too many template literal substitutions")
	}
	switch {
	case calleeLHS.kind == lhsProp:
		p.recordTailCall(tail)
		p.fn.emitU16U16(OpCallMethod, calleeLHS.propIdx, uint16(totalArgs), line)
	case useCallWithThis:
		p.recordTailCall(tail)
		p.fn.emitU16(OpCallWithThis, uint16(totalArgs), line)
	default:
		p.recordTailCall(tail)
		p.fn.emitU16(OpCall, uint16(totalArgs), line)
	}
	afterCallJump := p.fn.emitJump(OpJump, line)

	p.fn.patchJump(buildJump)
	for _, seg := range segs {
		if seg.cookedValid {
			cidx, err := p.fn.addStringConst(seg.cooked)
			if err != nil {
				return err
			}
			p.fn.emitU16(OpPushConst, cidx, line)
		} else {
			p.fn.emitOp(OpPushUndef, line)
		}
		ridx, err := p.fn.addStringConst(seg.raw)
		if err != nil {
			return err
		}
		p.fn.emitU16(OpPushConst, ridx, line)
	}
	p.fn.emitU16U16(OpBuildTemplate, siteSlot, uint16(len(segs)), line)
	doneBuildJump := p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(doneBuildJump, afterBuildPC)
	p.fn.patchJump(afterCallJump)
	return nil
}

func (p *parser) parseArrayLiteral() error {
	line := p.cur.Line
	if err := p.expect(TokLBracket); err != nil {
		return err
	}
	p.fn.emitU16(OpNewArray, 0, line)
	for p.cur.Kind != TokRBracket && p.cur.Kind != TokEOF {
		elemLine := p.cur.Line
		if p.cur.Kind == TokComma {
			p.fn.emitOp(OpPushHole, elemLine)
			p.fn.emitOp(OpArrayPush, elemLine)
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		if p.cur.Kind == TokEllipsis {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpArraySpread, elemLine)
		} else {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpArrayPush, elemLine)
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
}

func (p *parser) parseObjectLiteral() error {
	line := p.cur.Line
	if err := p.expect(TokLBrace); err != nil {
		return err
	}
	p.pushScope(false)
	defer p.popScope()
	literalPC := uint32(len(p.fn.Code))
	p.fn.emitOp(OpNewObject, line)
	// Small, static, all-data literals can learn their slot layout at runtime.
	// Keep this metadata out of the instruction stream and snapshot format.
	var dataKeys [8]uint16
	dataCount := 0
	dataOnly := true
	hasProtoColonProp := false
	var homeVar string
	ensureHomeVar := func(hLine uint32) error {
		if homeVar != "" {
			return nil
		}
		homeVar = p.newTempName()
		decl, err := p.declareVar(homeVar, varLet, p.curScopeID)
		if err != nil {
			return err
		}
		p.fn.emitOp(OpDup, hLine)
		if err := p.emitInitName(homeVar, p.curScopeID, decl, hLine); err != nil {
			return err
		}
		return nil
	}
	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		propLine := p.cur.Line
		if p.cur.Kind == TokEllipsis {
			dataOnly = false
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpObjectSpread, propLine)
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}

		// Check for `get prop() {}` / `set prop(v) {}` / `async method() {}` / `*genMethod() {}`
		propStart := p.cur.Pos
		isAsyncMethod := false
		isGenMethod := false
		isGetter := false
		isSetter := false
		if p.isContextual("async") {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if !p.cur.LineTerminatorBefore && p.cur.Kind != TokColon && p.cur.Kind != TokComma && p.cur.Kind != TokRBrace && p.cur.Kind != TokLParen {
				isAsyncMethod = true
			} else {
				p.restore(cp)
			}
		}
		if p.cur.Kind == TokStar {
			isGenMethod = true
			if err := p.advance(); err != nil {
				return err
			}
		}
		if !isAsyncMethod && !isGenMethod && (p.isContextual("get") || p.isContextual("set")) {
			lit := p.cur.Lit
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind != TokColon && p.cur.Kind != TokComma && p.cur.Kind != TokRBrace && p.cur.Kind != TokLParen && p.cur.Kind != TokLt && p.cur.Kind != TokEOF {
				if lit == "get" {
					isGetter = true
				} else {
					isSetter = true
				}
			} else {
				p.restore(cp)
			}
		}

		// Computed property name `[expr]: val` or `[expr]() {}` or `get [expr]() {}`
		if p.cur.Kind == TokLBracket {
			dataOnly = false
			if err := p.advance(); err != nil {
				return err
			}
			if err := ensureHomeVar(propLine); err != nil {
				return err
			}
			if isGetter || isSetter {
				// Stack: [obj] -> [obj, key, fn] -> OpDefineAccessor -> [obj]
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				if err := p.expect(TokRBracket); err != nil {
					return err
				}
				p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
				childIdx, err := p.parseFuncBodyEx("<accessor>", false, false, false, true)
				p.popSuperCtx()
				if err != nil {
					return err
				}
				p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(propStart, p.prevEnd)
				if err := p.validateAccessorParams(p.fn.ChildFuncs[childIdx], isGetter, isSetter); err != nil {
					return err
				}
				p.fn.ChildFuncs[childIdx].IsMethod = true
				p.fn.emitU16(OpNewClosure, childIdx, propLine)
				var accFlags uint16 = 2 // enumerable=1 in object literal
				if isSetter {
					accFlags |= 1
				}
				p.fn.emitU16(OpDefineAccessor, accFlags, propLine)
			} else {
				if err := p.parseAssignExpr(true); err != nil {
					return err
				}
				if err := p.expect(TokRBracket); err != nil {
					return err
				}
				if p.cur.Kind == TokLParen || p.cur.Kind == TokLt {
					p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
					childIdx, err := p.parseFuncBodyEx("<method>", isAsyncMethod, isGenMethod, false, true)
					p.popSuperCtx()
					if err != nil {
						return err
					}
					p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(propStart, p.prevEnd)
					p.fn.ChildFuncs[childIdx].IsMethod = true
					p.fn.emitOp(OpToPropertyKey, propLine)
					p.fn.emitU16(OpNewClosure, childIdx, propLine)
					p.fn.emitOp(OpSetFuncNameKey, propLine)
				} else {
					if err := p.expect(TokColon); err != nil {
						return err
					}
					p.fn.emitOp(OpToPropertyKey, propLine)
					isAnon := p.isAnonymousFunctionExpr()
					if err := p.parseAssignExpr(true); err != nil {
						return err
					}
					if isAnon {
						p.fn.emitOp(OpSetFuncNameKey, propLine)
					}
				}
				p.fn.emitU16(OpDefineProp, 7, propLine)
			}
		} else {
			var propName string
			isIdent := false
			switch p.cur.Kind {
			case TokIdent, TokAwait:
				propName = p.cur.Lit
				isIdent = p.isValidIdent()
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
					return p.syntaxErr("expected property name in object literal")
				}
			}
			if err := p.advance(); err != nil {
				return err
			}
			cidx, err := p.fn.addStringConst(propName)
			if err != nil {
				return err
			}

			if isGetter || isSetter || isAsyncMethod || isGenMethod || p.cur.Kind == TokLParen || p.cur.Kind == TokLt || propName == "__proto__" || dataCount == len(dataKeys) {
				dataOnly = false
			}
			if dataOnly {
				for _, prev := range dataKeys[:dataCount] {
					if prev == cidx {
						dataOnly = false
						break
					}
				}
				dataKeys[dataCount] = cidx
				dataCount++
			}

			if isGetter || isSetter {
				fnName := "get " + propName
				if isSetter {
					fnName = "set " + propName
				}
				if err := ensureHomeVar(propLine); err != nil {
					return err
				}
				p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
				childIdx, err := p.parseFuncBodyEx(fnName, false, false, false, true)
				p.popSuperCtx()
				if err != nil {
					return err
				}
				p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(propStart, p.prevEnd)
				if err := p.validateAccessorParams(p.fn.ChildFuncs[childIdx], isGetter, isSetter); err != nil {
					return err
				}
				p.fn.ChildFuncs[childIdx].IsMethod = true
				p.fn.emitU16(OpPushConst, cidx, propLine)
				p.fn.emitU16(OpNewClosure, childIdx, propLine)
				var accFlags uint16 = 2 // enumerable=1 in object literal
				if isSetter {
					accFlags |= 1
				}
				p.fn.emitU16(OpDefineAccessor, accFlags, propLine)
			} else if isAsyncMethod || isGenMethod || p.cur.Kind == TokLParen || p.cur.Kind == TokLt {
				// Method shorthand: `foo<T>(a: number) { ... }`
				if err := ensureHomeVar(propLine); err != nil {
					return err
				}
				p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
				childIdx, err := p.parseFuncBodyEx(propName, isAsyncMethod, isGenMethod, false, true)
				p.popSuperCtx()
				if err != nil {
					return err
				}
				p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(propStart, p.prevEnd)
				p.fn.ChildFuncs[childIdx].IsMethod = true
				p.fn.emitU16(OpNewClosure, childIdx, propLine)
				p.fn.emitU16(OpDefineMethod, cidx, propLine)
			} else if p.cur.Kind == TokColon {
				if err := p.advance(); err != nil {
					return err
				}
				if propName == "__proto__" {
					if hasProtoColonProp {
						return p.syntaxErr("Duplicate __proto__ fields are not allowed in object literals")
					}
					hasProtoColonProp = true
					if err := p.parseAssignExpr(true); err != nil {
						return err
					}
					p.fn.emitOp(OpSetProto, propLine)
				} else {
					p.fn.emitU16(OpPushConst, cidx, propLine)
					isAnon := p.isAnonymousFunctionExpr()
					if p.cur.Kind == TokClass || p.cur.Kind == TokAt {
						p.pendingClassName = propName
					}
					err := p.parseAssignExpr(true)
					p.pendingClassName = ""
					if err != nil {
						return err
					}
					if isAnon {
						if err := p.emitSetFuncName(propName, propLine); err != nil {
							return err
						}
					}
					p.fn.emitU16(OpDefineProp, 7, propLine)
				}
			} else {
				// Shorthand property `{ env }`
				if !isIdent {
					return p.syntaxErr("expected ':' after non-identifier property name")
				}
				if (p.inFieldInit || p.inStaticBlock) && propName == "arguments" {
					return p.syntaxErr("'arguments' is not allowed in class field initializer or static block")
				}
				p.fn.emitU16(OpPushConst, cidx, propLine)
				if err := p.emitGetName(propName, p.curScopeID, propLine); err != nil {
					return err
				}
				p.fn.emitU16(OpDefineProp, 7, propLine)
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
	if err := p.expect(TokRBrace); err != nil {
		return err
	}
	if dataOnly && dataCount != 0 {
		if p.fn.LiteralDataCounts == nil {
			p.fn.LiteralDataCounts = make(map[uint32]uint8)
		}
		p.fn.LiteralDataCounts[literalPC] = uint8(dataCount)
	}
	return nil
}

func (p *parser) parseFuncExpr(isAsync bool, startPos int) error {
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
	name := ""
	if p.cur.Kind == TokIdent || (p.cur.Kind == TokAwait && !isAsync && p.opts.Mode != ModeModule) {
		if p.cur.Kind == TokIdent {
			if p.cur.Escaped && p.cur.Lit == "await" && (isAsync || p.opts.Mode == ModeModule) {
				return p.syntaxErr("unexpected reserved word \"await\"")
			}
			if !p.cur.Escaped || p.cur.Lit != "await" {
				if err := p.requireValidIdent(); err != nil {
					return err
				}
			}
		}
		if isStrictBindingForbidden(p.cur.Lit) {
			return p.syntaxErr(fmt.Sprintf("unexpected %q in strict mode", p.cur.Lit))
		}
		name = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	}
	if name != "" {
		p.pushScope(false)
		decl, err := p.declareVar(name, varConst, p.curScopeID)
		if err != nil {
			p.popScope()
			return err
		}
		childIdx, err := p.parseFuncBody(name, isAsync, isGen, false)
		if err != nil {
			p.popScope()
			return err
		}
		p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(startPos, p.prevEnd)
		p.fn.emitU16(OpNewClosure, childIdx, line)
		p.fn.emitOp(OpDup, line)
		if err := p.emitInitName(name, p.curScopeID, decl, line); err != nil {
			return err
		}
		p.popScope()
		return nil
	}
	childIdx, err := p.parseFuncBody(name, isAsync, isGen, false)
	if err != nil {
		return err
	}
	p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(startPos, p.prevEnd)
	p.fn.emitU16(OpNewClosure, childIdx, line)
	return nil
}

func (p *parser) parseNewExpr() error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'new'
		return err
	}
	if p.cur.Kind == TokDot {
		if err := p.advance(); err != nil {
			return err
		}
		if !p.isContextual("target") {
			return p.syntaxErr("expected 'target' after 'new.'")
		}
		if err := p.advance(); err != nil {
			return err
		}
		fn := p.fn
		for fn != nil && fn.IsArrow {
			fn = fn.parent
		}
		if fn == nil || (fn.parent == nil && p.opts.Mode != ModeAsyncFunction) {
			return p.syntaxErr("'new.target' expression is not allowed outside of a function")
		}
		p.fn.NeedsArrowEnv = true
		p.fn.emitOp(OpNewTarget, line)
		return nil
	}
	if p.cur.Kind == TokImport {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		isMeta := false
		if p.cur.Kind == TokDot {
			if err := p.advance(); err != nil {
				return err
			}
			isMeta = p.cur.Kind == TokIdent && !p.cur.Escaped && p.cur.Lit == "meta"
		}
		p.restore(cp)
		if !isMeta {
			return p.syntaxErr("cannot use 'new' with import(), import.defer(), or import.source()")
		}
	}
	_, err := p.parseMemberAndCallExpr(false)
	if err != nil {
		return err
	}
	// Optional TypeScript generic type arguments `new Map<string, number>()`
	if p.cur.Kind == TokLt {
		p.trySkipTypeArgs()
	}
	if p.cur.Kind == TokLParen {
		if err := p.advance(); err != nil {
			return err
		}
		if p.callArgsHaveSpread() {
			if err := p.emitSpreadArgsArray(line); err != nil {
				return err
			}
			p.fn.emitOp(OpNewSpread, line)
			return nil
		}
		argc := 0
		for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			argc++
			if argc > math.MaxUint16 {
				return p.syntaxErr("too many arguments")
			}
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
				continue
			}
			break
		}
		if err := p.expect(TokRParen); err != nil {
			return err
		}
		p.fn.emitU16(OpNew, uint16(argc), line)
		return nil
	}
	p.fn.emitU16(OpNew, 0, line)
	return nil
}

func (p *parser) parseBigIntLiteral(raw string) (*big.Int, bool) {
	clean := strings.ReplaceAll(raw, "_", "")
	if clean == "" {
		return nil, false
	}
	base := 10
	digits := clean
	if len(clean) >= 2 && clean[0] == '0' {
		switch clean[1] {
		case 'x', 'X':
			base = 16
			digits = clean[2:]
		case 'b', 'B':
			base = 2
			digits = clean[2:]
		case 'o', 'O':
			base = 8
			digits = clean[2:]
		}
	}
	if digits == "" {
		return nil, false
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return new(big.Int), true
	}
	maxBits := int(arena.MaxBigIntBytes) * 8
	// Conservative digit bounds, followed by an exact magnitude check.
	maxDigits := maxBits
	switch base {
	case 8:
		maxDigits = (maxBits + 2) / 3
	case 16:
		maxDigits = (maxBits + 3) / 4
	case 10:
		maxDigits = 1 + int(int64(maxBits)*30103/100000)
	}
	// All bases are eventually converted to a decimal constant in the
	// bytecode. Bound that conversion as well as the magnitude.
	if len(digits) > maxDigits {
		return nil, false
	}
	limbs := (int64(len(digits))*int64(bits.Len(uint(base-1))) + 63) / 64
	work := limbs + limbs*limbs/4
	if work > 1<<27 || work > p.bigIntWorkLeft {
		return nil, false
	}
	p.bigIntWorkLeft -= work
	bi, ok := new(big.Int).SetString(digits, base)
	return bi, ok && bi.BitLen() <= maxBits
}
