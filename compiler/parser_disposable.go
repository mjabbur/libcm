package compiler

// resourceHint distinguishes declarations without making "using" a lexer keyword.
type resourceHint uint16

const (
	noResource resourceHint = iota
	syncResource
	asyncResource
)

// consumeUsing consumes the contextual prefix, leaving the binding token current.
// On no match it leaves expression parsing untouched, including element access
// such as using[x] and the assignment target in for (using of iterable).
func (p *parser) consumeUsing(inFor bool) (resourceHint, error) {
	if p.cur.Kind != TokAwait && !p.isContextual("using") {
		return noResource, nil
	}
	start := p.checkpoint()
	hint := syncResource
	if p.cur.Kind == TokAwait {
		if err := p.advance(); err != nil {
			return noResource, err
		}
		if !p.isContextual("using") || p.cur.LineTerminatorBefore {
			p.restore(start)
			return noResource, nil
		}
		hint = asyncResource
	}
	if err := p.advance(); err != nil {
		return noResource, err
	}
	if p.cur.LineTerminatorBefore || (p.cur.Kind != TokIdent && p.cur.Kind != TokAwait && p.cur.Kind != TokLet) {
		p.restore(start)
		return noResource, nil
	}
	if inFor && hint == syncResource && p.isContextual("of") {
		binding := p.checkpoint()
		if err := p.advance(); err != nil {
			return noResource, err
		}
		if p.cur.Kind != TokAssign {
			p.restore(start)
			return noResource, nil
		}
		p.restore(binding)
	}
	return hint, nil
}

func (p *parser) checkUsingContext(hint resourceHint) error {
	if hint != asyncResource {
		return nil
	}
	// Arrows retain inFieldInit for lexical restrictions (such as arguments),
	// but an async arrow body has its own await context.
	if !(p.fn.IsAsync || p.inTopLevelModule()) {
		return p.syntaxErr("'await using' is only valid in async functions and modules")
	}
	if p.inTopLevelModule() {
		p.ensureModule().HasTLA = true
	}
	return nil
}

const disposeCapabilityName = "\x00disposeCapability"

type disposalScope struct {
	tryPatch int
	async    bool
}

// Straight-line statement lists can install the guard at their first using
// declaration: earlier exits cannot have acquired resources, and the grammar
// does not allow direct declarations in switch case or default clauses.
func (p *parser) beginDisposalScope(line uint32) error {
	sc := p.fn.scopes[p.curScopeID]
	if sc.disposal != nil {
		return nil
	}
	decl, err := p.declareVar(disposeCapabilityName, varLet, p.curScopeID)
	if err != nil {
		return err
	}
	p.fn.emitOp(OpPushUndef, line)
	if err := p.emitInitName(disposeCapabilityName, p.curScopeID, decl, line); err != nil {
		return err
	}
	sc.disposal = &disposalScope{tryPatch: p.fn.emitPushTry(line)}
	p.pushCF(p.allocCF(cfEntry{kind: cfTry}))
	return nil
}

// emitAddDisposableResource leaves the initializer value on the stack so the
// binding is initialized only after its disposer was successfully looked up.
func (p *parser) emitAddDisposableResource(hint resourceHint, line uint32) error {
	var async uint16
	if hint == asyncResource {
		p.fn.scopes[p.curScopeID].disposal.async = true
		async = 1
	}
	if err := p.emitGetName(disposeCapabilityName, p.curScopeID, line); err != nil {
		return err
	}
	p.fn.emitU16(OpAddDisposableResource, async, line)
	if err := p.emitSetName(disposeCapabilityName, p.curScopeID, line); err != nil {
		return err
	}
	p.fn.emitOp(OpPop, line)
	return nil
}

func (p *parser) endDisposalScope(line uint32) error {
	scope := p.fn.scopes[p.curScopeID].disposal
	if scope == nil {
		return nil
	}
	p.popCF()
	p.fn.emitOp(OpPopTry, line)
	finallyPC := len(p.fn.Code)
	p.fn.patchTryOffsets(scope.tryPatch, -1, finallyPC)
	if err := p.emitGetName(disposeCapabilityName, p.curScopeID, line); err != nil {
		return err
	}
	if !scope.async {
		j := p.fn.emitJump(OpDisposeResources, line)
		p.fn.patchJumpTo(j, finallyPC)
	} else {
		p.emitAsyncDisposal(finallyPC, line)
	}
	j := p.fn.emitJump(OpEndFinally, line)
	p.fn.patchJumpTo(j, finallyPC)
	return nil
}

// Await each disposal step in the current frame, not a promise representing
// the whole scope. The latter would insert an extra microtask after disposal
// (and would suspend even if no await-using declaration was evaluated).
func (p *parser) emitAsyncDisposal(finallyPC int, line uint32) {
	j := p.fn.emitJump(OpBeginDisposeAsync, line)
	p.fn.patchJumpTo(j, finallyPC)
	nextPC := len(p.fn.Code)
	j = p.fn.emitJump(OpDisposeNext, line)
	p.fn.patchJumpTo(j, finallyPC)
	done := p.fn.emitJump(OpJumpIfFalse, line)
	awaitTry := p.fn.emitPushTry(line)
	// Keep the original awaited operand in the catch handler's stack prefix.
	p.fn.emitOp(OpDup, line)
	p.fn.emitOp(OpAwait, line)
	p.fn.DisposalAwaitPCs = append(p.fn.DisposalAwaitPCs, len(p.fn.Code))
	p.fn.emitOp(OpPopTry, line)
	p.fn.emitOp(OpPop, line) // fulfilled value
	p.fn.emitOp(OpPop, line) // awaited operand
	j = p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(j, nextPC)
	p.fn.patchTryOffsets(awaitTry, len(p.fn.Code), -1)
	p.fn.emitOp(OpPopTry, line)
	p.fn.emitOp(OpDisposeRejected, line)
	j = p.fn.emitJump(OpJump, line)
	p.fn.patchJumpTo(j, nextPC)
	p.fn.patchJump(done)
}

func (p *parser) parseUsingFor(labels []string, hint resourceHint, isForAwait bool, line uint32) error {
	if err := p.checkUsingContext(hint); err != nil {
		return err
	}
	if err := p.requireValidIdent(); err != nil {
		return err
	}
	binding := p.checkpoint()
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokIn {
		return p.syntaxErr("using declarations are not allowed in for-in loops")
	}
	if p.isContextual("of") {
		if err := p.advance(); err != nil {
			return err
		}
		return p.parseForEachLoop(labels, binding, varConst, true, false, isForAwait, line, hint)
	}
	if isForAwait {
		return p.syntaxErr("expected 'of' in 'for await' loop")
	}
	p.restore(binding)
	if err := p.beginDisposalScope(line); err != nil {
		return err
	}
	if err := p.parseDeclarationList(varConst, false, hint); err != nil {
		return err
	}
	if err := p.expect(TokSemi); err != nil {
		return err
	}
	if err := p.parseClassicForTail(labels, line, false, false); err != nil {
		return err
	}
	return p.endDisposalScope(line)
}
