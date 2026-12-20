package compiler

// tailCalls records the call sites that would be in tail position if the
// enclosing expression were. Keep the common single-site case allocation-free.
type tailCalls struct {
	first int // opcode PC plus one; zero means no candidate
	extra []int
}

func (t *tailCalls) join(other tailCalls) {
	if t.first == 0 {
		*t = other
	} else if other.first != 0 {
		t.extra = append(t.extra, other.first)
		t.extra = append(t.extra, other.extra...)
	}
}

func (p *parser) recordTailCall(t *tailCalls) {
	if t != nil && p.tailExprFn == p.fn {
		t.first = len(p.fn.Code) + 1
	}
}

// parseReturnExpr is the entry point for ES HasCallInTailPosition. The compiler
// only accepts strict-mode code. Statement lists propagate this context unless
// an enclosing region must handle a throw or do work on return. IteratorClose
// (for-of / for-await-of) and active disposal scopes also install cfTry entries.
func (p *parser) parseReturnExpr(commaAllowed bool) error {
	eligible := p.fn.parent != nil && !p.fn.IsAsync && !p.fn.IsGenerator && !p.fn.IsClassCtor
	for _, entry := range p.cfStack {
		if entry.kind == cfTry && !entry.tailThrough {
			eligible = false
			break
		}
	}
	if !eligible {
		if commaAllowed {
			return p.parseExpr()
		}
		return p.parseAssignExpr(true)
	}

	outer := p.tailExprFn
	p.tailExprFn = p.fn
	var expr lhsInfo
	var err error
	if commaAllowed {
		expr, err = p.parseCommaExprLHS(true)
	} else {
		expr, err = p.parseAssignExprLHS(true)
	}
	p.tailExprFn = outer
	if err != nil || expr.tail.first == 0 {
		return err
	}
	p.fn.markTailCall(expr.tail.first - 1)
	for _, pc := range expr.tail.extra {
		p.fn.markTailCall(pc - 1)
	}
	return nil
}

func (fn *FuncProto) markTailCall(pc int) {
	switch Opcode(fn.Code[pc]) {
	case OpCall:
		fn.Code[pc] = byte(OpTailCall)
	case OpCallMethod:
		fn.Code[pc] = byte(OpTailCallMethod)
	case OpCallSpread:
		fn.Code[pc] = byte(OpTailCallSpread)
	case OpCallWithThis:
		fn.Code[pc] = byte(OpTailCallWithThis)
	}
}

// Used for a catch body when the following finally clause has been seen.
// Only this function's bytecode is affected, not functions nested in the catch.
func (fn *FuncProto) clearTailCalls(from int) {
	for pc := from; pc < len(fn.Code); {
		op := Opcode(fn.Code[pc])
		switch op {
		case OpTailCall:
			fn.Code[pc] = byte(OpCall)
		case OpTailCallMethod:
			fn.Code[pc] = byte(OpCallMethod)
		case OpTailCallSpread:
			fn.Code[pc] = byte(OpCallSpread)
		case OpTailCallWithThis:
			fn.Code[pc] = byte(OpCallWithThis)
		}
		pc += op.InstSize()
	}
}
