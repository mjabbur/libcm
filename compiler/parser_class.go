package compiler

import (
	"fmt"
	"math"
)

type classContext struct {
	privNames   map[string]string // "#name" -> synthetic lexical const name in class scope
	hasSuper    bool
	protoVar    string
	clsVar      string
	instInitVar string
	hasInstInit bool
}

type superContext struct {
	allowSuperCall bool
	allowSuperProp bool
	homeVar        string // protoVar (instance) or clsVar (static)
	instInitVar    string // non-empty in derived constructors that have instance fields
}

func (p *parser) resolvePrivateVar(privName string) (string, bool) {
	for i := len(p.classStack) - 1; i >= 0; i-- {
		if v, ok := p.classStack[i].privNames[privName]; ok {
			return v, true
		}
	}
	return "", false
}

func (p *parser) currentSuperCtx() (superContext, bool) {
	if len(p.superStack) == 0 {
		return superContext{}, false
	}
	return p.superStack[len(p.superStack)-1], true
}

func (p *parser) pushSuperCtx(ctx superContext) {
	p.superStack = append(p.superStack, ctx)
}

func (p *parser) popSuperCtx() {
	p.superStack = p.superStack[:len(p.superStack)-1]
}

// parseClassDecl parses `class Name [<T>] [extends Base] [implements ...] { ... }`.
func (p *parser) parseClassDecl() error { return p.parseClassDeclDecorated(classDecorators{}) }

func (p *parser) parseClassDeclDecorated(decs classDecorators) error {
	classStart := p.cur.Pos
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'class'
		return err
	}
	if !p.isValidIdent() {
		return p.syntaxErr("expected class name in class declaration")
	}
	name := p.cur.Lit
	if err := p.advance(); err != nil {
		return err
	}
	decl, err := p.declareVar(name, varLet, p.curScopeID)
	if err != nil {
		return err
	}
	if err := p.parseClassTail(name, "", classStart, line, decs); err != nil {
		return err
	}
	if err := p.emitInitName(name, p.curScopeID, decl, line); err != nil {
		return err
	}
	return nil
}

// parseClassExpr parses `class [Name] [<T>] [extends Base] [implements ...] { ... }`.
func (p *parser) parseClassExpr() error {
	inferredName := p.pendingClassName
	p.pendingClassName = ""
	decs, err := p.parseClassDecorators()
	if err != nil {
		return err
	}
	return p.parseClassExprDecorated(decs, inferredName)
}

func (p *parser) parseClassExprDecorated(decs classDecorators, inferredName string) error {
	if p.cur.Kind != TokClass {
		return p.syntaxErr("expected class after decorators")
	}
	classStart := p.cur.Pos
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'class'
		return err
	}
	name := ""
	if p.isIdentToken() {
		if err := p.requireValidIdent(); err != nil {
			return err
		}
		if isStrictBindingForbidden(p.cur.Lit) {
			return p.syntaxErr(fmt.Sprintf("unexpected %q in strict mode", p.cur.Lit))
		}
		name = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	}
	return p.parseClassTail(name, inferredName, classStart, line, decs)
}

func isTSClassModifier(lit string) bool {
	switch lit {
	case "public", "private", "protected", "readonly", "override", "abstract", "declare":
		return true
	}
	return false
}

// preScanClassBody scans top-level class elements between '{' and '}' to discover
// all declared `#private` names (allowing forward references) and whether any
// instance fields / private instance members exist.
func (p *parser) preScanClassBody() (privList []string, hasInstInit bool, err error) {
	cp := p.checkpoint()
	defer p.restore(cp)

	if err := p.expect(TokLBrace); err != nil {
		return nil, false, err
	}
	seenPriv := make(map[string]uint8) // bit 0: field/method, bit 1: getter, bit 2: setter, bit 3: static, bit 4: instance
	addPriv := func(name string, kindBit uint8, isStatic bool) error {
		scopeBit := uint8(16)
		if isStatic {
			scopeBit = 8
		}
		prev := seenPriv[name]
		if prev == 0 {
			privList = append(privList, name)
		} else {
			// Cannot mix static and instance private members of the same name.
			if (prev & 24) != scopeBit {
				return p.syntaxErr(fmt.Sprintf("duplicate private member %q", name))
			}
			// Only getter + setter pair is allowed to share a private name.
			if kindBit == 1 || prev&1 != 0 || prev&kindBit != 0 {
				return p.syntaxErr(fmt.Sprintf("duplicate private member %q", name))
			}
		}
		seenPriv[name] = prev | kindBit | scopeBit
		return nil
	}

	skipClassElemTail := func(isMethod bool) error {
		if !isMethod {
			if p.cur.Kind == TokColon {
				if err := p.skipTypeAnnotation(); err != nil {
					return err
				}
			}
			if p.cur.Kind == TokAssign {
				if err := p.advance(); err != nil {
					return err
				}
				// Scan initializer expression until ';' or top-level '}' or line terminator before next member.
				depth := 0
				prevKind, prevLit := TokAssign, ""
				var braces lookaheadBraces
				for p.cur.Kind != TokEOF {
					p.scanLookaheadRegExp(prevKind, prevLit)
					if depth == 0 && (p.cur.Kind == TokSemi || p.cur.Kind == TokRBrace) {
						if p.cur.Kind == TokSemi {
							return p.advance()
						}
						return nil
					}
					if depth == 0 && p.cur.LineTerminatorBefore {
						switch p.cur.Kind {
						case TokDot, TokOptChain, TokLBracket, TokLParen, TokQuestion, TokColon,
							TokPlus, TokMinus, TokStar, TokSlash, TokPercent, TokExp,
							TokAnd, TokOr, TokNullish, TokEq, TokNeq, TokStrictEq, TokStrictNeq,
							TokLt, TokLte, TokGt, TokGte, TokBitAnd, TokBitOr, TokBitXor,
							TokShl, TokShr, TokUShr, TokComma:
							// continues expression
						default:
							return nil
						}
					}
					switch p.cur.Kind {
					case TokLParen, TokLBracket, TokLBrace:
						depth++
					case TokRParen, TokRBracket, TokRBrace:
						depth--
					}
					prevKind, prevLit = braces.token(p.cur, prevKind), p.cur.Lit
					if err := p.advance(); err != nil {
						return err
					}
				}
				return nil
			}
			return p.requireSemi()
		}
		// Method tail: skip until matching ';' or '{...}' / newline.
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			switch p.cur.Kind {
			case TokSemi:
				return p.advance()
			case TokLBrace:
				return p.skipBalanced(TokLBrace, TokRBrace)
			case TokLParen:
				if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
					return err
				}
				if p.cur.Kind == TokColon {
					if err := p.skipTypeAnnotation(); err != nil {
						return err
					}
				}
				if p.cur.Kind == TokLBrace {
					return p.skipBalanced(TokLBrace, TokRBrace)
				}
				if p.cur.Kind == TokSemi {
					return p.advance()
				}
				return nil
			case TokLBracket:
				if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
					return err
				}
			default:
				if err := p.advance(); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		if p.cur.Kind == TokSemi {
			if err := p.advance(); err != nil {
				return nil, false, err
			}
			continue
		}
		decs, err := p.parseDecoratorList(true)
		if err != nil {
			return nil, false, err
		}
		isStatic := false
		isDeclare := false
		isAbstract := false
		isAsync := false
		isGen := false
		isGet := false
		isSet := false

		// Skip TS modifiers & static
		for p.cur.Kind == TokIdent && !p.cur.Escaped {
			lit := p.cur.Lit
			if lit == "static" || isTSClassModifier(lit) {
				cp2 := p.checkpoint()
				if err := p.advance(); err != nil {
					return nil, false, err
				}
				if p.cur.Kind == TokLParen || p.cur.Kind == TokAssign || p.cur.Kind == TokSemi ||
					p.cur.Kind == TokRBrace || p.cur.Kind == TokColon || p.cur.Kind == TokQuestion ||
					p.cur.Kind == TokBang || p.cur.Kind == TokLt {
					p.restore(cp2)
					break
				}
				if lit == "static" {
					isStatic = true
				} else if lit == "declare" {
					isDeclare = true
				} else if lit == "abstract" {
					isAbstract = true
				}
				continue
			}
			break
		}

		if isStatic && !isDeclare && !isAbstract && p.cur.Kind == TokLBrace {
			if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
				return nil, false, err
			}
			continue
		}

		isAuto, err := p.parseAccessorModifier()
		if err != nil {
			return nil, false, err
		}

		// async / * / get / set
		if !isAuto && p.isContextual("async") {
			cp2 := p.checkpoint()
			if err := p.advance(); err != nil {
				return nil, false, err
			}
			if !p.cur.LineTerminatorBefore && p.cur.Kind != TokLParen && p.cur.Kind != TokAssign &&
				p.cur.Kind != TokSemi && p.cur.Kind != TokRBrace && p.cur.Kind != TokColon &&
				p.cur.Kind != TokQuestion && p.cur.Kind != TokBang {
				isAsync = true
			} else {
				p.restore(cp2)
			}
		}
		if p.cur.Kind == TokStar {
			isGen = true
			if err := p.advance(); err != nil {
				return nil, false, err
			}
		}
		if !isAuto && !isAsync && !isGen && (p.isContextual("get") || p.isContextual("set")) {
			lit := p.cur.Lit
			cp2 := p.checkpoint()
			if err := p.advance(); err != nil {
				return nil, false, err
			}
			if p.cur.Kind != TokLParen && p.cur.Kind != TokAssign && p.cur.Kind != TokSemi &&
				p.cur.Kind != TokRBrace && p.cur.Kind != TokColon && p.cur.Kind != TokQuestion &&
				p.cur.Kind != TokBang && p.cur.Kind != TokLt && p.cur.Kind != TokStar {
				if lit == "get" {
					isGet = true
				} else {
					isSet = true
				}
			} else {
				p.restore(cp2)
			}
		}

		isPrivate := false
		privName := ""
		if p.cur.Kind == TokPrivateIdent {
			isPrivate = true
			privName = p.cur.Lit
			kindBit := uint8(1)
			if isGet {
				kindBit = 2
			} else if isSet {
				kindBit = 4
			}
			if err := addPriv(privName, kindBit, isStatic); err != nil {
				return nil, false, err
			}
			if err := p.advance(); err != nil {
				return nil, false, err
			}
		} else if p.cur.Kind == TokLBracket {
			if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
				return nil, false, err
			}
		} else if p.cur.Kind == TokIdent || p.cur.Kind == TokString || p.cur.Kind == TokNumber || p.cur.Kind == TokBigInt || p.cur.Kind.IsKeyword() {
			if err := p.advance(); err != nil {
				return nil, false, err
			}
		} else {
			return nil, false, p.syntaxErr("unexpected token in class body")
		}

		// Optional TS ? / !
		if p.cur.Kind == TokQuestion || p.cur.Kind == TokBang {
			if err := p.advance(); err != nil {
				return nil, false, err
			}
		}

		isMethod := isGet || isSet || isAsync || isGen || p.cur.Kind == TokLParen || p.cur.Kind == TokLt
		if !isStatic && !isDeclare && !isAbstract {
			if !isMethod || isAuto || isPrivate || decs != 0 {
				hasInstInit = true
			}
		}
		if err := skipClassElemTail(isMethod); err != nil {
			return nil, false, err
		}
	}
	return privList, hasInstInit, nil
}

type classMemberRec struct {
	isStatic   bool
	isAccessor bool
	isSetter   bool
	isComputed bool
	keyConst   uint16
	keyVar     string
	childIdx   uint16
	decorated  string // optional result record
	isAuto     bool
	line       uint32
}

func (p *parser) parseClassTail(name, inferredName string, classStart int, line uint32, classDecs classDecorators) error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	// Optional TS generic type parameters `class Box<T>`
	p.trySkipTypeParams()

	// Push lexical scope for the class body (holds $super, $proto, $cls, $initFields, $priv_*, and class name).
	classScopeID := p.pushScope(false)

	var exprNameDecl *varDecl
	if name != "" {
		var err error
		exprNameDecl, err = p.declareVar(name, varConst, classScopeID)
		if err != nil {
			return err
		}
	}

	// Optional `extends BaseExpr [<T>]`
	hasSuper := false
	superVar := p.newTempName()
	if p.cur.Kind == TokExtends {
		hasSuper = true
		if err := p.advance(); err != nil {
			return err
		}
		if _, err := p.parseMemberAndCallExpr(true); err != nil {
			return err
		}
		// Optional TS type args on base class: `extends Base<T>`
		if p.cur.Kind == TokLt {
			if err := p.skipTypeArgList(); err != nil {
				return err
			}
		}
		superDecl, err := p.declareVar(superVar, varConst, classScopeID)
		if err != nil {
			return err
		}
		if err := p.emitInitName(superVar, classScopeID, superDecl, line); err != nil {
			return err
		}
	}

	// Optional TS `implements I1, I2<T>`
	if p.cur.Kind == TokIdent && p.cur.Lit == "implements" {
		if err := p.advance(); err != nil {
			return err
		}
		for {
			if err := p.skipType(); err != nil {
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
	}

	// Pre-scan class body for private names and instance field presence.
	privList, hasInstInit, err := p.preScanClassBody()
	if err != nil {
		return err
	}

	protoVar := p.newTempName()
	clsVar := p.newTempName()
	instInitVar := p.newTempName()

	protoDecl, err := p.declareVar(protoVar, varConst, classScopeID)
	if err != nil {
		return err
	}
	clsDecl, err := p.declareVar(clsVar, varConst, classScopeID)
	if err != nil {
		return err
	}
	var instInitDecl *varDecl
	if hasInstInit {
		instInitDecl, err = p.declareVar(instInitVar, varConst, classScopeID)
		if err != nil {
			return err
		}
	}

	ctx := &classContext{
		privNames:   make(map[string]string, len(privList)),
		hasSuper:    hasSuper,
		protoVar:    protoVar,
		clsVar:      clsVar,
		instInitVar: instInitVar,
		hasInstInit: hasInstInit,
	}
	// Allocate unique private symbol for each declared #private member.
	for _, pn := range privList {
		vName := p.newTempName()
		pDecl, err := p.declareVar(vName, varConst, classScopeID)
		if err != nil {
			return err
		}
		cidx, err := p.fn.addStringConst(pn)
		if err != nil {
			return err
		}
		p.fn.emitU16(OpNewPrivateSym, cidx, line)
		if err := p.emitInitName(vName, classScopeID, pDecl, line); err != nil {
			return err
		}
		ctx.privNames[pn] = vName
	}

	p.classStack = append(p.classStack, ctx)
	defer func() {
		p.classStack = p.classStack[:len(p.classStack)-1]
	}()

	type privMethodInitRec struct {
		privVar   string
		pmVar     string
		decorated string
		isAuto    bool
		isGet     bool
		isSet     bool
		line      uint32
	}
	var instPrivMethods []privMethodInitRec
	var staticPrivMethods []privMethodInitRec
	var decorated []decoratedElement
	addPrivateMethod := func(rec privMethodInitRec, static bool) {
		if static {
			staticPrivMethods = append(staticPrivMethods, rec)
		} else {
			instPrivMethods = append(instPrivMethods, rec)
		}
	}
	emitPrivateMethod := func(pm privMethodInitRec, recv string) error {
		if err := p.emitGetName(recv, p.curScopeID, pm.line); err != nil {
			return err
		}
		if err := p.emitGetName(pm.privVar, p.curScopeID, pm.line); err != nil {
			return err
		}
		if pm.decorated != "" {
			if err := p.emitDecoratedValue(pm.decorated, pm.isAuto, pm.isSet, pm.line); err != nil {
				return err
			}
		} else if err := p.emitGetName(pm.pmVar, p.curScopeID, pm.line); err != nil {
			return err
		}
		if pm.isGet || pm.isSet {
			fl := uint16(0)
			if pm.isSet {
				fl |= 1
			}
			if pm.decorated != "" {
				fl |= 4
			} // preserve the replacement's name
			p.fn.emitU16(OpDefineAccessor, fl, pm.line)
			p.fn.emitOp(OpPop, pm.line)
		} else {
			p.fn.emitU16(OpDefinePrivateField, 0, pm.line)
		}
		return nil
	}

	// Prepare optional instance & static field initializer FuncProtos.
	var instInitFn *FuncProto
	var instInitIdx uint16
	if hasInstInit {
		if len(p.fn.ChildFuncs) >= math.MaxUint16 {
			return p.syntaxErr("too many nested functions")
		}
		instInitFn = p.newFuncProto("<initFields>", p.fn)
		instInitFn.parentScopeID = classScopeID
		instInitIdx = uint16(len(p.fn.ChildFuncs))
		p.fn.ChildFuncs = append(p.fn.ChildFuncs, instInitFn)
	}
	var staticInitFn *FuncProto
	var staticInitIdx uint16
	ensureStaticInit := func() error {
		if staticInitFn != nil {
			return nil
		}
		if len(p.fn.ChildFuncs) >= math.MaxUint16 {
			return p.syntaxErr("too many nested functions")
		}
		staticInitFn = p.newFuncProto("<initStatic>", p.fn)
		staticInitFn.parentScopeID = classScopeID
		staticInitIdx = uint16(len(p.fn.ChildFuncs))
		p.fn.ChildFuncs = append(p.fn.ChildFuncs, staticInitFn)
		return nil
	}

	if err := p.expect(TokLBrace); err != nil {
		return err
	}

	hasCtor := false
	var ctorIdx uint16
	var members []classMemberRec

	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		if p.cur.Kind == TokSemi {
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		decs, err := p.parseClassDecorators()
		if err != nil {
			return err
		}
		mLine := p.cur.Line
		isStatic := false
		isDeclare := false
		isAbstract := false
		isAsync := false
		isGen := false
		isGet := false
		isSet := false

		// Parse TS modifiers & `static`
		for p.cur.Kind == TokIdent && !p.cur.Escaped {
			lit := p.cur.Lit
			if lit == "static" || isTSClassModifier(lit) {
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind == TokLParen || p.cur.Kind == TokAssign || p.cur.Kind == TokSemi ||
					p.cur.Kind == TokRBrace || p.cur.Kind == TokColon || p.cur.Kind == TokQuestion ||
					p.cur.Kind == TokBang || p.cur.Kind == TokLt {
					p.restore(cp)
					break
				}
				switch lit {
				case "static":
					isStatic = true
				case "declare":
					isDeclare = true
				case "abstract":
					isAbstract = true
				}
				continue
			}
			break
		}

		if isStatic && !isDeclare && !isAbstract && p.cur.Kind == TokLBrace {
			if err := p.rejectDecoratedElement(decs, "static blocks"); err != nil {
				return err
			}
			if err := ensureStaticInit(); err != nil {
				return err
			}
			if len(staticInitFn.ChildFuncs) >= math.MaxUint16 {
				return p.syntaxErr("too many nested functions")
			}
			blockFn := p.newFuncProto("<staticBlock>", staticInitFn)
			blockFn.parentScopeID = 0
			blockIdx := uint16(len(staticInitFn.ChildFuncs))
			staticInitFn.ChildFuncs = append(staticInitFn.ChildFuncs, blockFn)

			savedFn := p.fn
			savedScope := p.curScopeID
			savedCF := p.cfStack
			savedStaticBlock := p.inStaticBlock
			savedFieldInit := p.inFieldInit

			p.fn = blockFn
			p.curScopeID = 0
			p.cfStack = nil
			p.inStaticBlock = true
			p.inFieldInit = false
			p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: clsVar})

			err := func() error {
				if err := p.expect(TokLBrace); err != nil {
					return err
				}
				for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
					if err := p.parseStmt(false); err != nil {
						return err
					}
				}
				if err := p.endDisposalScope(p.cur.Line); err != nil {
					return err
				}
				return p.expect(TokRBrace)
			}()

			blockFn.emitOp(OpReturnUndef, mLine)
			p.popSuperCtx()

			p.fn = staticInitFn
			p.curScopeID = 0
			p.fn.emitU16(OpNewClosure, blockIdx, mLine)
			if err := p.emitGetName("this", 0, mLine); err != nil {
				return err
			}
			p.fn.emitU16(OpCallWithThis, 0, mLine)
			p.fn.emitOp(OpPop, mLine)

			p.fn = savedFn
			p.curScopeID = savedScope
			p.cfStack = savedCF
			p.inStaticBlock = savedStaticBlock
			p.inFieldInit = savedFieldInit
			if err != nil {
				return err
			}
			continue
		}

		isAuto, err := p.parseAccessorModifier()
		if err != nil {
			return err
		}

		// Parse `async` / `*` / `get` / `set`
		methodStart := p.cur.Pos
		if !isAuto && p.isContextual("async") {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if !p.cur.LineTerminatorBefore && p.cur.Kind != TokLParen && p.cur.Kind != TokAssign &&
				p.cur.Kind != TokSemi && p.cur.Kind != TokRBrace && p.cur.Kind != TokColon &&
				p.cur.Kind != TokQuestion && p.cur.Kind != TokBang {
				isAsync = true
			} else {
				p.restore(cp)
			}
		}
		if p.cur.Kind == TokStar {
			isGen = true
			if err := p.advance(); err != nil {
				return err
			}
		}
		if !isAuto && !isAsync && !isGen && (p.isContextual("get") || p.isContextual("set")) {
			lit := p.cur.Lit
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind != TokLParen && p.cur.Kind != TokAssign && p.cur.Kind != TokSemi &&
				p.cur.Kind != TokRBrace && p.cur.Kind != TokColon && p.cur.Kind != TokQuestion &&
				p.cur.Kind != TokBang && p.cur.Kind != TokLt && p.cur.Kind != TokStar {
				if lit == "get" {
					isGet = true
				} else {
					isSet = true
				}
			} else {
				p.restore(cp)
			}
		}

		// Parse member key: `#private`, `[computed]`, or identifier/keyword/string/number.
		isPrivate := false
		isComputed := false
		propName := ""
		compKeyVar := ""

		switch {
		case p.cur.Kind == TokPrivateIdent:
			isPrivate = true
			propName = p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
		case p.cur.Kind == TokLBracket:
			isComputed = true
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			if err := p.expect(TokRBracket); err != nil {
				return err
			}
			p.fn.emitOp(OpToPropertyKey, mLine)
			compKeyVar = p.newTempName()
			ckDecl, err := p.declareVar(compKeyVar, varConst, classScopeID)
			if err != nil {
				return err
			}
			if err := p.emitInitName(compKeyVar, classScopeID, ckDecl, mLine); err != nil {
				return err
			}
		case p.cur.Kind == TokNumber:
			var err error
			propName, err = propNameFromNumber(p.cur.Lit)
			if err != nil {
				return p.syntaxErr(err.Error())
			}
			if err := p.advance(); err != nil {
				return err
			}
		case p.cur.Kind == TokBigInt:
			var ok bool
			propName, ok = p.propNameFromBigInt(p.cur.Lit)
			if !ok {
				return p.syntaxErr(fmt.Sprintf("invalid BigInt literal %qn", p.cur.Lit))
			}
			if err := p.advance(); err != nil {
				return err
			}
		case p.cur.Kind == TokIdent || p.cur.Kind == TokString || p.cur.Kind.IsKeyword():
			propName = p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
		default:
			return p.syntaxErr("expected class member name")
		}

		// Optional TS `?` or `!` after field/method name
		if p.cur.Kind == TokQuestion || p.cur.Kind == TokBang {
			if err := p.advance(); err != nil {
				return err
			}
		}

		isMethod := isGet || isSet || isAsync || isGen || p.cur.Kind == TokLParen || p.cur.Kind == TokLt

		if isAuto && isMethod {
			return p.syntaxErr("auto-accessors cannot be methods")
		}

		// TS `declare` or `abstract` member: erase completely!
		if isDeclare || isAbstract {
			if err := p.rejectDecoratedElement(decs, "erased class elements"); err != nil {
				return err
			}
			if isMethod {
				p.trySkipTypeParams()
				if p.cur.Kind == TokLParen {
					if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
						return err
					}
				}
				if err := p.skipTypeAnnotation(); err != nil {
					return err
				}
				if p.cur.Kind == TokLBrace {
					if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
						return err
					}
				} else if err := p.consumeOptionalSemi(); err != nil {
					return err
				}
			} else {
				if err := p.skipTypeAnnotation(); err != nil {
					return err
				}
				if err := p.consumeOptionalSemi(); err != nil {
					return err
				}
			}
			continue
		}

		homeVar := protoVar
		if isStatic {
			homeVar = clsVar
		}

		// Class member early errors (ECMAScript 15.7.1)
		if isPrivate && propName == "#constructor" {
			return p.syntaxErr("classes may not have a private element named '#constructor'")
		}
		if isStatic && !isComputed && !isPrivate && propName == "prototype" {
			return p.syntaxErr("classes may not have a static property named 'prototype'")
		}
		if isStatic && !isComputed && !isPrivate && !isMethod && propName == "constructor" {
			return p.syntaxErr("classes may not have a static field named 'constructor'")
		}
		if !isStatic && !isComputed && !isPrivate && propName == "constructor" {
			if !isMethod {
				return p.syntaxErr("classes may not have a field named 'constructor'")
			}
			if isGet || isSet || isAsync || isGen {
				return p.syntaxErr("class constructor may not be an accessor, async, or generator")
			}
		}

		// ---- Constructor ----
		if !isStatic && !isComputed && !isPrivate && !isGet && !isSet && !isAsync && !isGen && propName == "constructor" && isMethod {
			if err := p.rejectDecoratedElement(decs, "class constructors"); err != nil {
				return err
			}
			if hasCtor {
				return p.syntaxErr("a class may only have one constructor")
			}
			hasCtor = true
			sCtx := superContext{
				allowSuperCall: hasSuper,
				allowSuperProp: true,
				homeVar:        protoVar,
			}
			if hasSuper && hasInstInit {
				sCtx.instInitVar = instInitVar
			}
			p.pushSuperCtx(sCtx)
			cIdx, err := p.parseClassConstructorBody(name, hasSuper, hasInstInit, instInitVar, mLine)
			p.popSuperCtx()
			if err != nil {
				return err
			}
			ctorIdx = cIdx
			continue
		}

		keyVar := compKeyVar
		if isPrivate {
			keyVar = ctx.privNames[propName]
		}
		var element decoratedElement
		if decs.list != "" {
			kind := DecoratorField
			switch {
			case isAuto:
				kind = DecoratorAutoAccessor
			case isGet:
				kind = DecoratorGetter
			case isSet:
				kind = DecoratorSetter
			case isMethod:
				kind = DecoratorMethod
			}
			if isPrivate {
				kind |= DecoratorPrivate
			}
			if isStatic {
				kind |= DecoratorStatic
			}
			element, err = p.newDecoratedElement(decs.list, propName, keyVar, kind, mLine)
			if err != nil {
				return err
			}
		}

		addMethod := func(idx uint16, get, set bool) error {
			if isPrivate {
				rec := privMethodInitRec{privVar: keyVar, isGet: get, isSet: set, decorated: element.result, isAuto: isAuto, line: mLine}
				if element.result == "" {
					p.fn.emitU16(OpNewClosure, idx, mLine)
					var err error
					rec.pmVar, err = p.saveClassValue(mLine)
					if err != nil {
						return err
					}
				}
				addPrivateMethod(rec, isStatic)
			} else {
				rec := classMemberRec{isStatic: isStatic, isAccessor: get || set, isSetter: set, isComputed: isComputed,
					keyVar: compKeyVar, childIdx: idx, decorated: element.result, isAuto: isAuto, line: mLine}
				if !isComputed {
					var err error
					rec.keyConst, err = p.fn.addStringConst(propName)
					if err != nil {
						return err
					}
				}
				members = append(members, rec)
			}
			return nil
		}

		// ---- Method / Getter / Setter ----
		if isMethod {
			methodName := propName
			if isComputed {
				methodName = "" // named from the property key at evaluation time
			} else if isGet {
				methodName = "get " + propName
			} else if isSet {
				methodName = "set " + propName
			}
			p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
			idx, err := p.parseFuncBodyEx(methodName, isAsync, isGen, false, true)
			p.popSuperCtx()
			if err != nil {
				return err
			}
			fn := p.fn.ChildFuncs[idx]
			fn.SourceText = p.sourceSlice(methodStart, p.prevEnd)
			if err := p.validateAccessorParams(fn, isGet, isSet); err != nil {
				return err
			}
			fn.IsMethod = true
			if err := addMethod(idx, isGet, isSet); err != nil {
				return err
			}
			if element.result != "" {
				element.getter = idx
				decorated = append(decorated, element)
			}
			continue
		}

		// Auto-accessors add a getter/setter pair and initialize a separate,
		// per-evaluation private backing slot at the element's field position.
		if isAuto {
			if err := p.emitClassStringConstOp(OpNewPrivateSym, "", mLine); err != nil {
				return err
			}
			backing, err := p.saveClassValue(mLine)
			if err != nil {
				return err
			}
			getter, setter, err := p.autoAccessorClosures(backing, propName, mLine)
			if err != nil {
				return err
			}
			if err := addMethod(getter, true, false); err != nil {
				return err
			}
			if err := addMethod(setter, false, true); err != nil {
				return err
			}
			element.getter, element.setter = getter, setter
			keyVar = backing
		}
		if element.result != "" {
			decorated = append(decorated, element)
		}

		// ---- Class Field (instance or static, public or private) ----
		if err := p.skipTypeAnnotation(); err != nil {
			return err
		}
		targetFn := instInitFn
		if isStatic {
			if err := ensureStaticInit(); err != nil {
				return err
			}
			targetFn = staticInitFn
		}
		savedFn := p.fn
		savedScope := p.curScopeID
		savedCF := p.cfStack
		p.fn = targetFn
		p.curScopeID = 0
		p.cfStack = nil

		p.pushSuperCtx(superContext{allowSuperProp: true, homeVar: homeVar})
		if err := p.emitGetName("this", 0, mLine); err != nil {
			return err
		}
		if keyVar != "" {
			if err := p.emitGetName(keyVar, 0, mLine); err != nil {
				return err
			}
		} else {
			cidx, err := p.fn.addStringConst(propName)
			if err != nil {
				p.popSuperCtx()
				p.fn = savedFn
				p.curScopeID = savedScope
				p.cfStack = savedCF
				return err
			}
			p.fn.emitU16(OpPushConst, cidx, mLine)
		}

		if p.cur.Kind == TokAssign {
			if err := p.advance(); err != nil {
				p.popSuperCtx()
				p.fn = savedFn
				p.curScopeID = savedScope
				p.cfStack = savedCF
				return err
			}
			prevInFieldInit := p.inFieldInit
			p.inFieldInit = true
			isAnon := !isComputed && p.isAnonymousFunctionExpr()
			if !isComputed && (p.cur.Kind == TokClass || p.cur.Kind == TokAt) {
				p.pendingClassName = propName
			}
			err := p.parseAssignExpr(true)
			p.pendingClassName = ""
			p.inFieldInit = prevInFieldInit
			if err != nil {
				p.popSuperCtx()
				p.fn = savedFn
				p.curScopeID = savedScope
				p.cfStack = savedCF
				return err
			}
			if isAnon {
				if err := p.emitSetFuncName(propName, mLine); err != nil {
					p.popSuperCtx()
					p.fn = savedFn
					p.curScopeID = savedScope
					p.cfStack = savedCF
					return err
				}
			}
		} else {
			p.fn.emitOp(OpPushUndef, mLine)
		}
		p.popSuperCtx()

		if element.result != "" {
			if err := p.emitDecoratorInitializers(element.result, "this", true, mLine); err != nil {
				return err
			}
		}
		if isPrivate || isAuto {
			p.fn.emitU16(OpDefinePrivateField, 1, mLine) // writable=1
		} else {
			// Public field: enumerable | writable | configurable (bits 0,1,2 = 7)
			p.fn.emitU16(OpDefineProp, 7, mLine)
			p.fn.emitOp(OpPop, mLine)
		}

		if element.result != "" {
			if err := p.emitDecoratorInitializers(element.result, "this", false, mLine); err != nil {
				return err
			}
		}
		p.fn = savedFn
		p.curScopeID = savedScope
		p.cfStack = savedCF

		if err := p.requireSemi(); err != nil {
			return err
		}
	}

	if err := p.expect(TokRBrace); err != nil {
		return err
	}
	classEnd := p.prevEnd
	if classDecs.list != "" {
		classStart = classDecs.start
	}

	// Apply element decorators in the four groups specified by
	// ApplyDecorators, preserving source order within each group.
	var staticExtra, instanceExtra []decoratedElement
	var ordered []decoratedElement
	for _, group := range []struct{ static, field bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		for _, elem := range decorated {
			kind := elem.flags & DecoratorKindMask
			if (elem.flags&DecoratorStatic != 0) != group.static || (kind == DecoratorField) != group.field {
				continue
			}
			ordered = append(ordered, elem)
			if !group.field && kind != DecoratorAutoAccessor {
				if group.static {
					staticExtra = append(staticExtra, elem)
				} else {
					instanceExtra = append(instanceExtra, elem)
				}
			}
		}
	}

	// Finish instance field initializer closure if present.
	// Private methods/accessors must be defined on the instance before any field initializer runs.
	if hasInstInit {
		instInitFn.emitOp(OpReturnUndef, line)
		if len(instPrivMethods) > 0 || len(instanceExtra) > 0 {
			if len(p.fn.ChildFuncs) >= math.MaxUint16 {
				return p.syntaxErr("too many nested functions")
			}
			instFieldVar := p.newTempName()
			instFieldDecl, err := p.declareVar(instFieldVar, varConst, classScopeID)
			if err != nil {
				return err
			}
			p.fn.emitU16(OpNewClosure, instInitIdx, line)
			if err := p.emitInitName(instFieldVar, classScopeID, instFieldDecl, line); err != nil {
				return err
			}

			wrapFn := p.newFuncProto("<initInstance>", p.fn)
			wrapFn.parentScopeID = classScopeID
			wrapIdx := uint16(len(p.fn.ChildFuncs))
			p.fn.ChildFuncs = append(p.fn.ChildFuncs, wrapFn)

			savedFn := p.fn
			savedScope := p.curScopeID
			p.fn = wrapFn
			p.curScopeID = 0
			for _, pm := range instPrivMethods {
				if err := emitPrivateMethod(pm, "this"); err != nil {
					return err
				}
			}
			for _, elem := range instanceExtra {
				if err := p.emitDecoratorInitializers(elem.result, "this", false, elem.line); err != nil {
					return err
				}
			}
			if err := p.emitGetName(instFieldVar, 0, line); err != nil {
				return err
			}
			if err := p.emitGetName("this", 0, line); err != nil {
				return err
			}
			p.fn.emitU16(OpCallWithThis, 0, line)
			p.fn.emitOp(OpPop, line)
			p.fn.emitOp(OpReturnUndef, line)
			p.fn = savedFn
			p.curScopeID = savedScope

			p.fn.emitU16(OpNewClosure, wrapIdx, line)
			if err := p.emitInitName(instInitVar, classScopeID, instInitDecl, line); err != nil {
				return err
			}
		} else {
			p.fn.emitU16(OpNewClosure, instInitIdx, line)
			if err := p.emitInitName(instInitVar, classScopeID, instInitDecl, line); err != nil {
				return err
			}
		}
	}

	// Synthesize default constructor if none was provided.
	if !hasCtor {
		cIdx, err := p.synthesizeDefaultCtor(name, hasSuper, hasInstInit, instInitVar, classScopeID, line)
		if err != nil {
			return err
		}
		ctorIdx = cIdx
	}

	// Setup class constructor & prototype chain.
	p.fn.ChildFuncs[ctorIdx].SourceText = p.sourceSlice(classStart, classEnd)
	p.fn.emitU16(OpNewClosure, ctorIdx, line)
	var setupFlags uint16
	if hasSuper {
		setupFlags = 1
		if err := p.emitGetName(superVar, classScopeID, line); err != nil {
			return err
		}
	}
	p.fn.emitU16(OpSetupClass, setupFlags, line) // stack: [ctor, protoObj]

	// Bind $proto and $cls (and inner class name binding).
	p.fn.emitOp(OpDup, line)
	if err := p.emitInitName(protoVar, classScopeID, protoDecl, line); err != nil {
		return err
	}
	p.fn.emitOp(OpSwap, line) // stack: [protoObj, ctor]
	p.fn.emitOp(OpDup, line)
	if err := p.emitInitName(clsVar, classScopeID, clsDecl, line); err != nil {
		return err
	}

	// Apply inferred names before invoking any class decorator.
	if name == "" && inferredName != "" {
		if err := p.emitGetName(clsVar, classScopeID, line); err != nil {
			return err
		}
		if err := p.emitSetFuncName(inferredName, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line)
	}

	metadata := ""
	if len(ordered) != 0 || classDecs.list != "" {
		if hasSuper {
			if err := p.emitGetName(superVar, classScopeID, line); err != nil {
				return err
			}
		} else {
			p.fn.emitOp(OpPushUndef, line)
		}
		p.fn.emitOp(OpDecoratorMetadata, line)
		metadata, err = p.saveClassValue(line)
		if err != nil {
			return err
		}
		for _, elem := range ordered {
			if err := p.emitApplyDecorators(elem, metadata, clsVar); err != nil {
				return err
			}
		}
	}

	// Install non-private methods & accessors on protoObj / ctor (non-enumerable per ES2023).
	for _, m := range members {
		if m.isStatic {
			if err := p.emitGetName(clsVar, classScopeID, m.line); err != nil {
				return err
			}
		} else {
			if err := p.emitGetName(protoVar, classScopeID, m.line); err != nil {
				return err
			}
		}
		if m.isComputed {
			if err := p.emitGetName(m.keyVar, classScopeID, m.line); err != nil {
				return err
			}
		} else {
			p.fn.emitU16(OpPushConst, m.keyConst, m.line)
		}
		if m.decorated != "" {
			if err := p.emitDecoratedValue(m.decorated, m.isAuto, m.isSetter, m.line); err != nil {
				return err
			}
		} else {
			p.fn.emitU16(OpNewClosure, m.childIdx, m.line)
			if m.isComputed && !m.isAccessor {
				p.fn.emitOp(OpSetFuncNameKey, m.line)
			}
		}
		if m.isAccessor {
			var fl uint16 // enumerable=0 for class accessors
			if m.isSetter {
				fl |= 1
			}
			if m.decorated != "" {
				fl |= 4
			} // preserve the replacement's name
			p.fn.emitU16(OpDefineAccessor, fl, m.line)
		} else {
			// Class methods: writable=1, configurable=1, enumerable=0 => flags = 2|4 = 6
			p.fn.emitU16(OpDefineProp, 6, m.line)
		}
		p.fn.emitOp(OpPop, m.line)
	}

	// Install static private methods/accessors on the original class.
	for _, pm := range staticPrivMethods {
		if err := emitPrivateMethod(pm, clsVar); err != nil {
			return err
		}
	}

	finalClass := clsVar
	classResult := ""
	if classDecs.list != "" {
		className := name
		if className == "" {
			className = inferredName
		}
		elem, err := p.newDecoratedElement(classDecs.list, className, "", DecoratorClass, line)
		if err != nil {
			return err
		}
		if err := p.emitApplyDecorators(elem, metadata, clsVar); err != nil {
			return err
		}
		classResult = elem.result
		if err := p.emitDecoratedValue(classResult, false, false, line); err != nil {
			return err
		}
		finalClass, err = p.saveClassValue(line)
		if err != nil {
			return err
		}
	}
	if name != "" {
		if err := p.emitGetName(finalClass, classScopeID, line); err != nil {
			return err
		}
		if err := p.emitInitName(name, classScopeID, exprNameDecl, line); err != nil {
			return err
		}
	}
	if metadata != "" {
		if err := p.emitGetName(finalClass, classScopeID, line); err != nil {
			return err
		}
		if err := p.emitGetName(metadata, classScopeID, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPublishDecoratorMetadata, line)
	}
	for _, elem := range staticExtra {
		if err := p.emitDecoratorInitializers(elem.result, clsVar, false, elem.line); err != nil {
			return err
		}
	}

	// Run static field initializers with `this = ctor`.
	if staticInitFn != nil {
		staticInitFn.emitOp(OpReturnUndef, line)
		p.fn.emitU16(OpNewClosure, staticInitIdx, line)
		if err := p.emitGetName(clsVar, classScopeID, line); err != nil {
			return err
		}
		p.fn.emitU16(OpCallWithThis, 0, line)
		p.fn.emitOp(OpPop, line)
	}

	if classResult != "" {
		if err := p.emitDecoratorInitializers(classResult, finalClass, false, line); err != nil {
			return err
		}
		p.fn.emitOp(OpPop, line) // drop original constructor
		if err := p.emitGetName(finalClass, classScopeID, line); err != nil {
			return err
		}
	}
	p.fn.emitOp(OpSwap, line)
	p.fn.emitOp(OpPop, line) // drop original prototype

	p.popScope()
	return nil
}

func (p *parser) parseClassConstructorBody(className string, hasSuper, hasInstInit bool, instInitVar string, line uint32) (uint16, error) {
	parentFn := p.fn
	parentScope := p.curScopeID
	parentCF := p.cfStack

	child := p.newFuncProto(className, parentFn)
	child.IsClassCtor = true
	child.IsDerivedCtor = hasSuper
	child.parentScopeID = parentScope

	if len(parentFn.ChildFuncs) >= math.MaxUint16 {
		return 0, p.syntaxErr("too many nested functions")
	}
	childIdx := uint16(len(parentFn.ChildFuncs))
	parentFn.ChildFuncs = append(parentFn.ChildFuncs, child)

	p.fn = child
	p.curScopeID = 0
	p.cfStack = nil
	parentInParams := p.inParams
	parentInFieldInit := p.inFieldInit
	parentInStaticBlock := p.inStaticBlock
	parentArrowAwaitParams := p.inArrowAwaitParams
	p.inParams = false
	p.inFieldInit = false
	p.inStaticBlock = false
	p.inArrowAwaitParams = false
	defer func() {
		p.fn = parentFn
		p.curScopeID = parentScope
		p.cfStack = parentCF
		p.inParams = parentInParams
		p.inFieldInit = parentInFieldInit
		p.inStaticBlock = parentInStaticBlock
		p.inArrowAwaitParams = parentArrowAwaitParams
	}()

	p.trySkipTypeParams()
	hasNonSimpleParam, err := p.parseParamList(child)
	if err != nil {
		return 0, err
	}
	if err := p.skipTypeAnnotation(); err != nil {
		return 0, err
	}
	if child.IsGenerator && len(child.Code) > 0 {
		child.emitOp(OpGenStart, p.cur.Line)
		child.HasParamInit = true
	}
	child.scopes[0].entryPC = len(child.Code)

	// For base classes with instance fields, initialize fields before constructor body runs.
	if !hasSuper && hasInstInit {
		if err := p.emitGetName(instInitVar, 0, line); err != nil {
			return 0, err
		}
		if err := p.emitGetName("this", 0, line); err != nil {
			return 0, err
		}
		child.emitU16(OpCallWithThis, 0, line)
		child.emitOp(OpPop, line)
	}

	if err := p.expect(TokLBrace); err != nil {
		return 0, err
	}
	if err := p.checkDirectivePrologue(hasNonSimpleParam); err != nil {
		return 0, err
	}
	if hasNonSimpleParam {
		child.emitOp(OpCopyParamVars, line)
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
	return childIdx, nil
}

func (p *parser) synthesizeDefaultCtor(className string, hasSuper, hasInstInit bool, instInitVar string, classScopeID int, line uint32) (uint16, error) {
	parentFn := p.fn
	parentScope := p.curScopeID
	parentCF := p.cfStack

	child := p.newFuncProto(className, parentFn)
	child.IsClassCtor = true
	child.IsDerivedCtor = hasSuper
	child.parentScopeID = classScopeID

	if len(parentFn.ChildFuncs) >= math.MaxUint16 {
		return 0, p.syntaxErr("too many nested functions")
	}
	childIdx := uint16(len(parentFn.ChildFuncs))
	parentFn.ChildFuncs = append(parentFn.ChildFuncs, child)

	p.fn = child
	p.curScopeID = 0
	p.cfStack = nil
	parentInParams := p.inParams
	parentInFieldInit := p.inFieldInit
	parentInStaticBlock := p.inStaticBlock
	parentArrowAwaitParams := p.inArrowAwaitParams
	p.inParams = false
	p.inFieldInit = false
	p.inStaticBlock = false
	p.inArrowAwaitParams = false
	defer func() {
		p.fn = parentFn
		p.curScopeID = parentScope
		p.cfStack = parentCF
		p.inParams = parentInParams
		p.inFieldInit = parentInFieldInit
		p.inStaticBlock = parentInStaticBlock
		p.inArrowAwaitParams = parentArrowAwaitParams
	}()

	if hasSuper {
		child.HasRestParam = true
		if _, err := p.declareVar("\x00args", varParam, 0); err != nil {
			return 0, err
		}
		if err := p.emitGetName("\x00args", 0, line); err != nil {
			return 0, err
		}
		child.emitOp(OpSuperCallSpread, line)
		child.emitOp(OpPop, line)
	}
	if hasInstInit {
		if err := p.emitGetName(instInitVar, 0, line); err != nil {
			return 0, err
		}
		if err := p.emitGetName("this", 0, line); err != nil {
			return 0, err
		}
		child.emitU16(OpCallWithThis, 0, line)
		child.emitOp(OpPop, line)
	}
	child.emitOp(OpReturnUndef, line)
	return childIdx, nil
}

func (p *parser) parseSuperPrimary(line uint32) (lhsInfo, error) {
	p.fn.NeedsArrowEnv = true
	if err := p.advance(); err != nil { // consume 'super'
		return lhsInfo{}, err
	}
	sCtx, hasCtx := p.currentSuperCtx()
	switch p.cur.Kind {
	case TokLParen:
		if !hasCtx || !sCtx.allowSuperCall {
			return lhsInfo{}, p.syntaxErr("'super()' is only valid inside a derived class constructor")
		}
		if err := p.advance(); err != nil { // consume '('
			return lhsInfo{}, err
		}
		hasSpread := p.callArgsHaveSpread()
		if hasSpread {
			p.fn.emitU16(OpNewArray, 0, line)
			for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
				if p.cur.Kind == TokEllipsis {
					if err := p.advance(); err != nil {
						return lhsInfo{}, err
					}
					if err := p.parseAssignExpr(true); err != nil {
						return lhsInfo{}, err
					}
					p.fn.emitOp(OpArraySpread, line)
				} else {
					if err := p.parseAssignExpr(true); err != nil {
						return lhsInfo{}, err
					}
					p.fn.emitOp(OpArrayPush, line)
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return lhsInfo{}, err
					}
					continue
				}
				break
			}
			if err := p.expect(TokRParen); err != nil {
				return lhsInfo{}, err
			}
			p.fn.emitOp(OpSuperCallSpread, line)
		} else {
			argc := 0
			for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
				if err := p.parseAssignExpr(true); err != nil {
					return lhsInfo{}, err
				}
				argc++
				if argc > math.MaxUint16 {
					return lhsInfo{}, p.syntaxErr("too many arguments")
				}
				if p.cur.Kind == TokComma {
					if err := p.advance(); err != nil {
						return lhsInfo{}, err
					}
					continue
				}
				break
			}
			if err := p.expect(TokRParen); err != nil {
				return lhsInfo{}, err
			}
			p.fn.emitU16(OpSuperCall, uint16(argc), line)
		}
		// Run derived class instance field initializers immediately after super() initializes `this`.
		if sCtx.instInitVar != "" {
			p.fn.emitOp(OpDup, line) // [newThis, newThis]
			if err := p.emitGetName(sCtx.instInitVar, p.curScopeID, line); err != nil {
				return lhsInfo{}, err
			}
			p.fn.emitOp(OpSwap, line) // [newThis, initFn, newThis]
			p.fn.emitU16(OpCallWithThis, 0, line)
			p.fn.emitOp(OpPop, line) // [newThis]
		}
		return lhsInfo{kind: lhsNone}, nil

	case TokDot:
		if !hasCtx || !sCtx.allowSuperProp {
			return lhsInfo{}, p.syntaxErr("'super' property access is only valid inside a class method or constructor")
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if !p.isIdentOrKeyword() {
			return lhsInfo{}, p.syntaxErr("expected property name after 'super.'")
		}
		propName := p.cur.Lit
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		cidx, err := p.fn.addStringConst(propName)
		if err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName(sCtx.homeVar, p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName("this", p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		codePos := len(p.fn.Code)
		p.fn.emitU16(OpSuperGetProp, cidx, line)
		return lhsInfo{kind: lhsSuperProp, codePos: codePos, propIdx: cidx, name: propName, line: line}, nil

	case TokLBracket:
		if !hasCtx || !sCtx.allowSuperProp {
			return lhsInfo{}, p.syntaxErr("'super' property access is only valid inside a class method or constructor")
		}
		if err := p.advance(); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName(sCtx.homeVar, p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		if err := p.emitGetName("this", p.curScopeID, line); err != nil {
			return lhsInfo{}, err
		}
		if err := p.parseExpr(); err != nil {
			return lhsInfo{}, err
		}
		if err := p.expect(TokRBracket); err != nil {
			return lhsInfo{}, err
		}
		codePos := len(p.fn.Code)
		p.fn.emitOp(OpSuperGetElem, line)
		return lhsInfo{kind: lhsSuperElem, codePos: codePos, line: line}, nil

	default:
		return lhsInfo{}, p.syntaxErr("'super' keyword unexpected here")
	}
}
