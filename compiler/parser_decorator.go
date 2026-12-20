package compiler

import (
	"fmt"
	"math"
)

// A decorator list is evaluated where it occurs; only its application is
// deferred. The synthetic binding is invisible to JS name lookup.
type classDecorators struct {
	list  string
	start int
}

func (p *parser) parseClassStatement() error {
	decs, err := p.parseClassDecorators()
	if err != nil {
		return err
	}
	if p.cur.Kind == TokExport {
		return p.parseExportDecl(decs)
	}
	if p.cur.Kind != TokClass {
		return p.syntaxErr("expected class after decorators")
	}
	return p.parseClassDeclDecorated(decs)
}

func (p *parser) parseExportClassDecorators(before classDecorators) (classDecorators, error) {
	if p.cur.Kind == TokAt && before.list != "" {
		return classDecorators{}, p.syntaxErr("decorators cannot appear on both sides of export")
	}
	if before.list != "" {
		if p.cur.Kind != TokClass {
			return classDecorators{}, p.syntaxErr("expected class after decorated export")
		}
		return before, nil
	}
	decs, err := p.parseClassDecorators()
	if err == nil && decs.list != "" && p.cur.Kind != TokClass {
		err = p.syntaxErr("expected class after decorators")
	}
	return decs, err
}

func (p *parser) parseClassDecorators() (classDecorators, error) {
	start, line := p.cur.Pos, p.cur.Line
	count, err := p.parseDecoratorList(false)
	if count == 0 || err != nil {
		return classDecorators{}, err
	}
	p.fn.emitU16(OpNewArray, count, line)
	list, err := p.saveClassValue(line)
	return classDecorators{list: list, start: start}, err
}

// In the private-name pre-scan, consume the same list but do not emit code
// or resolve references (the class's private environment is not set up yet).
func (p *parser) parseDecoratorList(scan bool) (uint16, error) {
	var count uint16
	for p.cur.Kind == TokAt {
		if count == math.MaxUint16 {
			return 0, p.syntaxErr("too many decorators")
		}
		count++
		line := p.cur.Line
		if err := p.advance(); err != nil {
			return 0, err
		}
		if p.cur.Kind == TokLParen {
			if scan {
				if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
					return 0, err
				}
			} else {
				if err := p.advance(); err != nil {
					return 0, err
				}
				if err := p.parseExpr(); err != nil {
					return 0, err
				}
				if err := p.expect(TokRParen); err != nil {
					return 0, err
				}
			}
			continue
		}
		if !p.isValidIdent() {
			return 0, p.syntaxErr("expected decorator identifier or parenthesized expression")
		}
		name := p.cur.Lit
		if err := p.advance(); err != nil {
			return 0, err
		}
		lhs := lhsInfo{kind: lhsIdent, name: name, line: line}
		if !scan {
			if err := p.emitGetName(name, p.curScopeID, line); err != nil {
				return 0, err
			}
		}
		for p.cur.Kind == TokDot {
			if scan {
				if err := p.advance(); err != nil {
					return 0, err
				}
				if !p.isIdentOrKeyword() && p.cur.Kind != TokPrivateIdent {
					return 0, p.syntaxErr("expected property name after '.'")
				}
				if err := p.advance(); err != nil {
					return 0, err
				}
			} else {
				var err error
				lhs, err = p.parseDotProperty(line, false)
				if err != nil {
					return 0, err
				}
			}
		}
		if p.cur.Kind == TokLParen {
			if scan {
				if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
					return 0, err
				}
			} else {
				// The class still has to be built and decorated after the factory
				// returns, even when the class expression itself is in tail position.
				if err := p.parseCallArgs(lhs, line, nil); err != nil {
					return 0, err
				}
			}
		}
	}
	return count, nil
}

func (p *parser) parseAccessorModifier() (bool, error) {
	if !p.isContextual("accessor") {
		return false, nil
	}
	cp := p.checkpoint()
	if err := p.advance(); err != nil {
		return false, err
	}
	if !p.cur.LineTerminatorBefore && (p.isIdentOrKeyword() || p.cur.Kind == TokPrivateIdent ||
		p.cur.Kind == TokString || p.cur.Kind == TokNumber || p.cur.Kind == TokBigInt || p.cur.Kind == TokLBracket) {
		return true, nil
	}
	p.restore(cp)
	return false, nil
}

func (p *parser) saveClassValue(line uint32) (string, error) {
	name := "\x00" + p.newTempName()
	d, err := p.declareVar(name, varConst, p.curScopeID)
	if err != nil {
		return "", err
	}
	return name, p.emitInitName(name, p.curScopeID, d, line)
}

func (p *parser) emitClassString(s string, line uint32) error {
	return p.emitClassStringConstOp(OpPushConst, s, line)
}

func (p *parser) emitClassStringConstOp(op Opcode, s string, line uint32) error {
	idx, err := p.fn.addStringConst(s)
	if err == nil {
		p.fn.emitU16(op, idx, line)
	}
	return err
}

// syntheticClassFunction creates a non-constructible strict helper. It uses
// ordinary upvalues so escaped decorator callbacks survive GC and snapshots.
func (p *parser) syntheticClassFunction(name string, params []string, body func() error) (uint16, error) {
	parent, scope := p.fn, p.curScopeID
	if len(parent.ChildFuncs) >= math.MaxUint16 {
		return 0, p.syntaxErr("too many nested functions")
	}
	fn := p.newFuncProto(name, parent)
	fn.IsMethod = true
	fn.parentScopeID = scope
	fn.ParamCount, fn.ExpectedArgs = uint16(len(params)), uint16(len(params))
	idx := uint16(len(parent.ChildFuncs))
	parent.ChildFuncs = append(parent.ChildFuncs, fn)
	p.fn, p.curScopeID = fn, 0
	defer func() { p.fn, p.curScopeID = parent, scope }()
	for _, name := range params {
		if _, err := p.declareVar(name, varParam, 0); err != nil {
			return 0, err
		}
	}
	return idx, body()
}

func (p *parser) emitClassIndex(idx int32, line uint32) {
	p.fn.emitI32(OpPushInt32, idx, line)
	p.fn.emitOp(OpGetElem, line)
}

func (p *parser) decoratorCallbackFactory(flags uint16, line uint32) (uint16, error) {
	kind := flags & DecoratorKindMask
	return p.syntheticClassFunction("", []string{"key", "state"}, func() error {
		add, err := p.syntheticClassFunction("addInitializer", []string{"initializer"}, func() error {
			if err := p.emitGetName("state", 0, line); err != nil {
				return err
			}
			if err := p.emitGetName("initializer", 0, line); err != nil {
				return err
			}
			p.fn.emitOp(OpDecoratorAddInitializer, line)
			p.fn.emitOp(OpReturnUndef, line)
			return nil
		})
		if err != nil {
			return err
		}
		p.fn.emitU16(OpNewClosure, add, line)
		count := uint16(1)
		if kind != DecoratorClass {
			for _, name := range []string{"has", "get", "set"} {
				if (name == "get" && kind == DecoratorSetter) ||
					(name == "set" && (kind == DecoratorGetter || kind == DecoratorMethod)) {
					p.fn.emitOp(OpPushUndef, line)
					count++
					continue
				}
				params := []string{"obj"}
				if name == "set" {
					params = append(params, "val")
				}
				idx, err := p.syntheticClassFunction(name, params, func() error {
					get := func(s string) error { return p.emitGetName(s, 0, line) }
					private := flags&DecoratorPrivate != 0
					if name == "has" {
						if err := get("key"); err != nil {
							return err
						}
						if err := get("obj"); err != nil {
							return err
						}
						op := OpIn
						if private {
							op = OpHasPrivate
						}
						p.fn.emitOp(op, line)
					} else {
						if err := get("obj"); err != nil {
							return err
						}
						if err := get("key"); err != nil {
							return err
						}
						if name == "get" {
							op := OpGetElem
							if private {
								op = OpGetPrivate
							}
							p.fn.emitOp(op, line)
						} else {
							if err := get("val"); err != nil {
								return err
							}
							op := OpSetElem
							if private {
								op = OpSetPrivate
							}
							p.fn.emitOp(op, line)
							p.fn.emitOp(OpPop, line)
							p.fn.emitOp(OpReturnUndef, line)
							return nil
						}
					}
					p.fn.emitOp(OpReturn, line)
					return nil
				})
				if err != nil {
					return err
				}
				p.fn.emitU16(OpNewClosure, idx, line)
				count++
			}
		}
		p.fn.emitU16(OpNewArray, count, line)
		p.fn.emitOp(OpReturn, line)
		return nil
	})
}

func (p *parser) autoAccessorClosures(backing, name string, line uint32) (getter, setter uint16, err error) {
	makeFn := func(set bool) (uint16, error) {
		prefix := "get "
		var params []string
		if set {
			prefix, params = "set ", []string{"val"}
		}
		fnName := ""
		if name != "" {
			fnName = prefix + name
		}
		return p.syntheticClassFunction(fnName, params, func() error {
			if err := p.emitGetName("this", 0, line); err != nil {
				return err
			}
			if err := p.emitGetName(backing, 0, line); err != nil {
				return err
			}
			if set {
				if err := p.emitGetName("val", 0, line); err != nil {
					return err
				}
				p.fn.emitOp(OpSetPrivate, line)
				p.fn.emitOp(OpPop, line)
				p.fn.emitOp(OpReturnUndef, line)
			} else {
				p.fn.emitOp(OpGetPrivate, line)
				p.fn.emitOp(OpReturn, line)
			}
			return nil
		})
	}
	getter, err = makeFn(false)
	if err != nil {
		return
	}
	setter, err = makeFn(true)
	return
}

type decoratedElement struct {
	flags                   uint16
	name, key, list, result string
	decl                    *varDecl
	getter, setter          uint16 // original closure(s); field decorators receive undefined
	line                    uint32
}

func (p *parser) newDecoratedElement(list, name, key string, flags uint16, line uint32) (decoratedElement, error) {
	result := "\x00" + p.newTempName()
	d, err := p.declareVar(result, varConst, p.curScopeID)
	return decoratedElement{flags: flags, name: name, key: key, list: list, result: result, decl: d, line: line}, err
}

func (p *parser) emitApplyDecorators(elem decoratedElement, metadata, cls string) error {
	line, scope := elem.line, p.curScopeID
	get := func(s string) error { return p.emitGetName(s, scope, line) }
	if err := get(metadata); err != nil {
		return err
	}
	if elem.key != "" {
		if err := get(elem.key); err != nil {
			return err
		}
	} else if err := p.emitClassString(elem.name, line); err != nil {
		return err
	}
	kind := elem.flags & DecoratorKindMask
	switch kind {
	case DecoratorClass:
		if err := get(cls); err != nil {
			return err
		}
	case DecoratorField:
		p.fn.emitOp(OpPushUndef, line)
	case DecoratorAutoAccessor:
		p.fn.emitU16(OpNewClosure, elem.getter, line)
		p.fn.emitU16(OpNewClosure, elem.setter, line)
		p.fn.emitU16(OpNewArray, 2, line)
	default:
		p.fn.emitU16(OpNewClosure, elem.getter, line)
	}
	if err := get(elem.list); err != nil {
		return err
	}
	factory, err := p.decoratorCallbackFactory(elem.flags, line)
	if err != nil {
		return err
	}
	p.fn.emitU16(OpNewClosure, factory, line)
	p.fn.emitU16(OpApplyDecorators, elem.flags, line)
	return p.emitInitName(elem.result, scope, elem.decl, line)
}

func (p *parser) emitDecoratorInitializers(result, receiver string, transform bool, line uint32) error {
	if err := p.emitGetName(result, p.curScopeID, line); err != nil {
		return err
	}
	if err := p.emitGetName(receiver, p.curScopeID, line); err != nil {
		return err
	}
	if transform {
		p.fn.emitOp(OpTransformDecoratedValue, line)
	} else {
		p.fn.emitOp(OpRunDecoratorInitializers, line)
	}
	return nil
}

func (p *parser) emitDecoratedValue(result string, auto, isSet bool, line uint32) error {
	if err := p.emitGetName(result, p.curScopeID, line); err != nil {
		return err
	}
	p.emitClassIndex(0, line)
	if auto {
		idx := int32(0)
		if isSet {
			idx = 1
		}
		p.emitClassIndex(idx, line)
	}
	return nil
}

func (p *parser) rejectDecoratedElement(decs classDecorators, what string) error {
	if decs.list != "" {
		return p.syntaxErr(fmt.Sprintf("decorators are not allowed on %s", what))
	}
	return nil
}
