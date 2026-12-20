package compiler

import (
	"fmt"

	"github.com/mjabbur/libcm"
)

// parserCheckpoint captures both the lexer state and the parser's current lookahead token.
type parserCheckpoint struct {
	lexState LexerState
	cur      Token
}

func (p *parser) checkpoint() parserCheckpoint {
	return parserCheckpoint{
		lexState: p.lex.Checkpoint(),
		cur:      p.cur,
	}
}

func (p *parser) restore(cp parserCheckpoint) {
	p.lex.Restore(cp.lexState)
	p.cur = cp.cur
}

// consumeRightAngle consumes a single '>' token in TypeScript generic contexts,
// splitting compound shift/comparison tokens ('>>', '>>>', '>=', '>>=', '>>>=')
// so nested generics like Record<string, Array<number>> parse cleanly.
func (p *parser) consumeRightAngle() (bool, error) {
	switch p.cur.Kind {
	case TokGt:
		return true, p.advance()
	case TokShr, TokUShr, TokGte, TokShrAssign, TokUShrAssign:
		p.lex.RewindTo(p.cur.Pos+1, p.cur.Line, p.cur.Col+1)
		return true, p.advance()
	default:
		return false, nil
	}
}

// skipTypeAnnotation skips `: Type` if present at the current token.
func (p *parser) skipTypeAnnotation() error {
	if p.cur.Kind != TokColon {
		return nil
	}
	if err := p.advance(); err != nil {
		return err
	}
	return p.skipType()
}

// trySkipTypeParams attempts to skip a TypeScript generic type parameter list
// `<T, U extends V = W>`. On failure, it rewinds to the saved checkpoint and
// returns false.
func (p *parser) trySkipTypeParams() bool {
	if p.cur.Kind != TokLt {
		return false
	}
	cp := p.checkpoint()
	p.speculative++
	err := p.skipTypeParamList()
	p.speculative--
	if err != nil {
		p.restore(cp)
		return false
	}
	return true
}

func (p *parser) skipTypeParamList() error {
	if p.cur.Kind != TokLt {
		return p.syntaxErr("expected '<' for type parameter list")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokGt {
		return p.syntaxErr("empty type parameter list")
	}
	for {
		// Optional variance/const modifiers: `const`, `in`, `out`
		for p.cur.Kind == TokConst || (p.cur.Kind == TokIdent && !p.cur.Escaped && (p.cur.Lit == "in" || p.cur.Lit == "out")) {
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind != TokIdent {
			return p.syntaxErr("expected type parameter name")
		}
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokExtends {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.skipType(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokAssign {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.skipType(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			// Allow trailing comma before '>'
			ok, err := p.consumeRightAngle()
			if err != nil {
				return err
			}
			if ok {
				return nil
			}
			continue
		}
		ok, err := p.consumeRightAngle()
		if err != nil {
			return err
		}
		if !ok {
			return p.syntaxErr("expected '>' to close type parameter list")
		}
		return nil
	}
}

// trySkipTypeArgs attempts to skip TypeScript call/new generic type arguments
// `<T, U>` in expression position. It only commits if the closing `>` is
// immediately followed by `(`, a template literal, or `?.` so relational
// expressions like `a < b && c > d` are never misparsed.
func (p *parser) trySkipTypeArgs() bool {
	if p.cur.Kind != TokLt {
		return false
	}
	cp := p.checkpoint()
	p.speculative++
	err := p.skipTypeArgList()
	p.speculative--
	if err != nil {
		p.restore(cp)
		return false
	}
	switch p.cur.Kind {
	case TokLParen, TokNoSubTemplate, TokTemplateHead, TokOptChain:
		return true
	default:
		p.restore(cp)
		return false
	}
}

func (p *parser) skipTypeArgList() error {
	if p.cur.Kind != TokLt {
		return p.syntaxErr("expected '<' for type argument list")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokGt {
		return p.syntaxErr("empty type argument list")
	}
	for {
		if err := p.skipType(); err != nil {
			return err
		}
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return err
			}
			ok, err := p.consumeRightAngle()
			if err != nil {
				return err
			}
			if ok {
				return nil
			}
			continue
		}
		ok, err := p.consumeRightAngle()
		if err != nil {
			return err
		}
		if !ok {
			return p.syntaxErr("expected '>' to close type argument list")
		}
		return nil
	}
}

// skipType skips a full TypeScript type expression without producing an AST.
func (p *parser) skipType() error {
	if err := p.enterNesting(); err != nil {
		return err
	}
	defer p.leaveNesting()
	return p.skipConditionalType()
}

func (p *parser) skipConditionalType() error {
	if err := p.skipUnionOrIntersectionType(); err != nil {
		return err
	}
	// Conditional type: CheckType extends ExtendsType ? TrueType : FalseType
	if p.cur.Kind == TokExtends {
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.skipUnionOrIntersectionType(); err != nil {
			return err
		}
		if p.cur.Kind != TokQuestion {
			return p.syntaxErr("expected '?' in conditional type")
		}
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.skipType(); err != nil {
			return err
		}
		if p.cur.Kind != TokColon {
			return p.syntaxErr("expected ':' in conditional type")
		}
		if err := p.advance(); err != nil {
			return err
		}
		return p.skipType()
	}
	return nil
}

func (p *parser) skipUnionOrIntersectionType() error {
	// Optional leading '|' or '&'
	if p.cur.Kind == TokBitOr || p.cur.Kind == TokBitAnd {
		if err := p.advance(); err != nil {
			return err
		}
	}
	if err := p.skipPrefixOrPrimaryType(); err != nil {
		return err
	}
	for p.cur.Kind == TokBitOr || p.cur.Kind == TokBitAnd {
		if err := p.advance(); err != nil {
			return err
		}
		if err := p.skipPrefixOrPrimaryType(); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) skipPrefixOrPrimaryType() error {
	for p.isContextual("readonly") || p.isContextual("keyof") || p.isContextual("unique") {
		if err := p.advance(); err != nil {
			return err
		}
	}
	// Constructor type: `new <T>(...) => R` or `abstract new (...) => R`
	if p.isContextual("abstract") {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokNew {
			return p.skipFuncOrCtorType(true)
		}
		p.restore(cp)
	}
	if p.cur.Kind == TokNew {
		return p.skipFuncOrCtorType(true)
	}

	// Generic function type: `<T>(...) => R`
	if p.cur.Kind == TokLt {
		return p.skipFuncOrCtorType(false)
	}

	// Prefix type operators: `readonly`, `keyof`, `unique`, `infer`, `asserts`
	if p.cur.Kind == TokIdent && !p.cur.Escaped {
		switch p.cur.Lit {
		case "infer":
			if err := p.enterNesting(); err != nil {
				return err
			}
			defer p.leaveNesting()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind != TokIdent {
				return p.syntaxErr("expected identifier after 'infer'")
			}
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokExtends {
				if err := p.advance(); err != nil {
					return err
				}
				return p.skipUnionOrIntersectionType()
			}
			return nil
		case "asserts":
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokIdent || p.cur.Kind == TokThis {
				if err := p.advance(); err != nil {
					return err
				}
				if p.isContextual("is") {
					if err := p.advance(); err != nil {
						return err
					}
					return p.skipType()
				}
				return nil
			}
			p.restore(cp)
		}
	}

	// `typeof a.b.c`
	if p.cur.Kind == TokTypeof {
		if err := p.advance(); err != nil {
			return err
		}
		if !p.isIdentOrKeyword() {
			return p.syntaxErr("expected identifier after 'typeof' in type")
		}
		if err := p.advance(); err != nil {
			return err
		}
		for p.cur.Kind == TokDot {
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isIdentOrKeyword() {
				return p.syntaxErr("expected property name in typeof type")
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokLt {
			if err := p.skipTypeArgList(); err != nil {
				return err
			}
		}
		return p.skipTypePostfixes()
	}

	// Primary type
	if err := p.skipPrimaryType(); err != nil {
		return err
	}
	return p.skipTypePostfixes()
}

func (p *parser) skipFuncOrCtorType(isCtor bool) error {
	if isCtor {
		if err := p.advance(); err != nil { // consume 'new'
			return err
		}
	}
	if p.cur.Kind == TokLt {
		if err := p.skipTypeParamList(); err != nil {
			return err
		}
	}
	if err := p.skipTypeParamParenList(); err != nil {
		return err
	}
	if p.cur.Kind != TokArrow {
		return p.syntaxErr("expected '=>' in function type")
	}
	if err := p.advance(); err != nil {
		return err
	}
	return p.skipType()
}

func (p *parser) skipTypeParamParenList() error {
	if p.cur.Kind != TokLParen {
		return p.syntaxErr("expected '(' in function type")
	}
	if err := p.advance(); err != nil {
		return err
	}
	for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
		if p.cur.Kind == TokEllipsis {
			if err := p.advance(); err != nil {
				return err
			}
		}
		// Destructuring or identifier param name
		switch p.cur.Kind {
		case TokLBrace:
			if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
				return err
			}
		case TokLBracket:
			if err := p.skipBalanced(TokLBracket, TokRBracket); err != nil {
				return err
			}
		default:
			if !p.isIdentOrKeyword() {
				return p.syntaxErr("expected parameter name in function type")
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokQuestion {
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokColon {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.skipType(); err != nil {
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
	if p.cur.Kind != TokRParen {
		return p.syntaxErr("expected ')' in function type")
	}
	return p.advance()
}

func (p *parser) skipPrimaryType() error {
	switch p.cur.Kind {
	case TokLParen:
		// Disambiguate `(params) => ReturnType` vs `(ParenthesizedType)` using checkpoint.
		cp := p.checkpoint()
		p.speculative++
		err := p.skipTypeParamParenList()
		p.speculative--
		if err == nil && p.cur.Kind == TokArrow {
			if err := p.advance(); err != nil {
				return err
			}
			return p.skipType()
		}
		p.restore(cp)
		if err := p.advance(); err != nil { // consume '('
			return err
		}
		if err := p.skipType(); err != nil {
			return err
		}
		if p.cur.Kind != TokRParen {
			return p.syntaxErr("expected ')' in parenthesized type")
		}
		return p.advance()

	case TokLBrace:
		return p.skipObjectType()

	case TokLBracket:
		return p.skipTupleType()

	case TokString, TokNumber, TokBigInt, TokTrue, TokFalse, TokNull, TokVoid, TokThis, TokConst, TokNoSubTemplate:
		return p.advance()

	case TokMinus, TokPlus:
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind != TokNumber && p.cur.Kind != TokBigInt {
			return p.syntaxErr("expected numeric literal in type")
		}
		return p.advance()

	case TokTemplateHead:
		// Template literal type: `prefix_${T}_suffix`
		for {
			if err := p.advance(); err != nil {
				return err
			}
			if err := p.skipType(); err != nil {
				return err
			}
			if p.cur.Kind == TokTemplateMiddle {
				continue
			}
			if p.cur.Kind == TokTemplateTail {
				return p.advance()
			}
			return p.syntaxErr("unterminated template literal type")
		}

	case TokIdent:
		// Type reference: Foo.Bar<T, U>
		if err := p.advance(); err != nil {
			return err
		}
		for p.cur.Kind == TokDot {
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isIdentOrKeyword() {
				return p.syntaxErr("expected identifier after '.' in type reference")
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokLt {
			if err := p.skipTypeArgList(); err != nil {
				return err
			}
		}
		return nil

	default:
		return p.syntaxErr(fmt.Sprintf("unexpected token %q in type expression", p.cur.Lit))
	}
}

func (p *parser) skipTypePostfixes() error {
	for {
		if p.cur.Kind == TokLBracket {
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind != TokRBracket {
				if err := p.skipType(); err != nil {
					return err
				}
			}
			if p.cur.Kind != TokRBracket {
				return p.syntaxErr("expected ']' in array/indexed-access type")
			}
			if err := p.advance(); err != nil {
				return err
			}
			continue
		}
		// Type predicate: `param is Type`
		if p.isContextual("is") && !p.cur.LineTerminatorBefore {
			if err := p.advance(); err != nil {
				return err
			}
			return p.skipType()
		}
		break
	}
	return nil
}

func (p *parser) skipObjectType() error {
	if p.cur.Kind != TokLBrace {
		return p.syntaxErr("expected '{' in object type")
	}
	return p.skipBalanced(TokLBrace, TokRBrace)
}

func (p *parser) skipTupleType() error {
	if p.cur.Kind != TokLBracket {
		return p.syntaxErr("expected '[' in tuple type")
	}
	if err := p.advance(); err != nil {
		return err
	}
	for p.cur.Kind != TokRBracket && p.cur.Kind != TokEOF {
		if p.cur.Kind == TokEllipsis {
			if err := p.advance(); err != nil {
				return err
			}
		}
		// Named tuple element: `name?: Type` or `name: Type`
		cp := p.checkpoint()
		if p.isIdentOrKeyword() {
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokQuestion {
				if err := p.advance(); err != nil {
					return err
				}
			}
			if p.cur.Kind == TokColon {
				if err := p.advance(); err != nil {
					return err
				}
				if err := p.skipType(); err != nil {
					return err
				}
			} else {
				p.restore(cp)
				if err := p.skipType(); err != nil {
					return err
				}
				if p.cur.Kind == TokQuestion {
					if err := p.advance(); err != nil {
						return err
					}
				}
			}
		} else {
			if err := p.skipType(); err != nil {
				return err
			}
			if p.cur.Kind == TokQuestion {
				if err := p.advance(); err != nil {
					return err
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
	if p.cur.Kind != TokRBracket {
		return p.syntaxErr("expected ']' in tuple type")
	}
	return p.advance()
}

// prevTokenAllowsRegExp reports whether a `/` or `/=` immediately following a
// token of kind prevKind (with literal prevLit) begins a RegExp literal rather
// than a division operator. Used by lookahead scanners like skipBalanced so
// delimiters such as `)` or `}` inside `/[)]/` do not prematurely terminate
// balanced delimiter scanning while template-tail divisions like “ `8` / 2 “
// remain division tokens.
func prevTokenAllowsRegExp(prevKind TokenKind, prevLit string) bool {
	switch prevKind {
	case TokIdent:
		return false
	case TokNumber, TokBigInt, TokString, TokNoSubTemplate, TokTemplateTail, TokRegExp,
		TokTrue, TokFalse, TokNull, TokThis, TokSuper, TokPrivateIdent,
		TokRParen, TokRBracket, TokRBrace, TokPlusPlus, TokMinusMinus:
		return false
	default:
		return true
	}
}

// lookaheadBraces tracks braces that unambiguously begin statement blocks.
// A closing block permits a following expression statement, unlike the closing
// brace of an object literal. Ambiguous braces retain the expression goal.
type lookaheadBraces struct {
	blocks []bool
	parens []bool
	fors   []bool
}

func (b *lookaheadBraces) token(tok Token, prev TokenKind) TokenKind {
	if (prev == TokDot || prev == TokOptChain) && (tok.Kind == TokIf || tok.Kind == TokWhile || tok.Kind == TokFor || tok.Kind == TokWith) {
		return TokIdent
	}
	switch tok.Kind {
	case TokAwait:
		if prev == TokFor {
			return TokFor
		}
	case TokIdent:
		if tok.Lit == "of" && len(b.fors) > 0 && b.fors[len(b.fors)-1] && (prev == TokIdent || prev == TokRBracket || prev == TokRBrace) {
			return TokSemi
		}
	case TokSemi:
		if len(b.fors) > 0 {
			b.fors[len(b.fors)-1] = false
		}
	case TokLParen:
		b.fors = append(b.fors, prev == TokFor)
		b.parens = append(b.parens, prev == TokIf || prev == TokWhile || prev == TokFor || prev == TokWith)
	case TokRParen:
		if n := len(b.parens); n > 0 {
			header := b.parens[n-1]
			b.fors = b.fors[:n-1]
			b.parens = b.parens[:n-1]
			if header {
				return TokSemi
			}
		}
	case TokLBrace:
		block := prev == TokLBrace || prev == TokSemi || prev == TokArrow ||
			prev == TokElse || prev == TokTry || prev == TokFinally || prev == TokDo
		b.blocks = append(b.blocks, block)
	case TokRBrace:
		if n := len(b.blocks); n > 0 {
			block := b.blocks[n-1]
			b.blocks = b.blocks[:n-1]
			if block {
				return TokSemi
			}
		}
	}
	return tok.Kind
}

// scanLookaheadRegExp prevents delimiters inside a regexp from confusing
// speculative token scans. Restore the lexer if the heuristic was wrong.
func (p *parser) scanLookaheadRegExp(prevKind TokenKind, prevLit string) {
	if (p.cur.Kind != TokSlash && p.cur.Kind != TokSlashAssign) || !prevTokenAllowsRegExp(prevKind, prevLit) {
		return
	}
	cp := p.lex.Checkpoint()
	if tok, err := p.lex.ScanRegExp(p.cur); err == nil {
		p.cur = tok
	} else {
		p.lex.Restore(cp)
	}
}

// skipBalanced skips a balanced pair of delimiters (e.g., `{ ... }`, `[ ... ]`, `( ... )`),
// starting at the opening delimiter.
func (p *parser) skipBalanced(open, close TokKindAlias) error {
	if p.cur.Kind != open {
		return p.syntaxErr("expected opening delimiter")
	}
	depth := 0
	prevKind := open
	prevLit := p.cur.Lit
	var braces lookaheadBraces
	for p.cur.Kind != TokEOF {
		p.scanLookaheadRegExp(prevKind, prevLit)
		nextPrevKind := braces.token(p.cur, prevKind)
		if p.cur.Kind == open {
			depth++
		} else if p.cur.Kind == close {
			depth--
			if err := p.advance(); err != nil {
				return err
			}
			if depth == 0 {
				return nil
			}
			prevKind = nextPrevKind
			prevLit = ""
			continue
		}
		prevKind = nextPrevKind
		prevLit = p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
	}
	return p.syntaxErr("unterminated balanced delimiter block")
}

// TokKindAlias is an internal alias to keep skipBalanced signature concise.
type TokKindAlias = TokenKind

// skipInterfaceDecl erases `interface Name<T> [extends Base, ...] { ... }`.
func (p *parser) skipInterfaceDecl() error {
	if err := p.advance(); err != nil { // consume 'interface'
		return err
	}
	if p.cur.Kind != TokIdent {
		return p.syntaxErr("expected interface name")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokLt {
		if err := p.skipTypeParamList(); err != nil {
			return err
		}
	}
	if p.cur.Kind == TokExtends {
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
	if p.cur.Kind != TokLBrace {
		return p.syntaxErr("expected '{' in interface declaration")
	}
	return p.skipBalanced(TokLBrace, TokRBrace)
}

// skipTypeAliasDecl erases `type Name<T> = Type;`.
func (p *parser) skipTypeAliasDecl() error {
	if err := p.advance(); err != nil { // consume 'type'
		return err
	}
	if p.cur.Kind != TokIdent {
		return p.syntaxErr("expected type alias name")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind == TokLt {
		if err := p.skipTypeParamList(); err != nil {
			return err
		}
	}
	if p.cur.Kind != TokAssign {
		return p.syntaxErr("expected '=' in type alias declaration")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if err := p.skipType(); err != nil {
		return err
	}
	return p.consumeOptionalSemi()
}

// skipDeclareDecl erases `declare ...` ambient TypeScript declarations.
func (p *parser) skipDeclareDecl() error {
	if err := p.advance(); err != nil { // consume 'declare'
		return err
	}
	switch {
	case p.cur.Kind == TokIdent && p.cur.Lit == "interface":
		return p.skipInterfaceDecl()
	case p.cur.Kind == TokIdent && p.cur.Lit == "type":
		return p.skipTypeAliasDecl()
	case p.cur.Kind == TokConst || p.cur.Kind == TokLet || p.cur.Kind == TokVar:
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokIdent {
			if err := p.advance(); err != nil {
				return err
			}
		}
		if err := p.skipTypeAnnotation(); err != nil {
			return err
		}
		return p.consumeOptionalSemi()
	case p.cur.Kind == TokFunction:
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokIdent {
			if err := p.advance(); err != nil {
				return err
			}
		}
		p.trySkipTypeParams()
		if p.cur.Kind == TokLParen {
			if err := p.skipBalanced(TokLParen, TokRParen); err != nil {
				return err
			}
		}
		if err := p.skipTypeAnnotation(); err != nil {
			return err
		}
		return p.consumeOptionalSemi()
	case p.cur.Kind == TokIdent && (p.cur.Lit == "global" || p.cur.Lit == "module" || p.cur.Lit == "namespace"):
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokString || p.cur.Kind == TokIdent {
			if err := p.advance(); err != nil {
				return err
			}
		}
		if p.cur.Kind == TokLBrace {
			return p.skipBalanced(TokLBrace, TokRBrace)
		}
		return p.consumeOptionalSemi()
	default:
		// Generic ambient declaration fallback: skip to ';' or balanced '{...}'.
		for p.cur.Kind != TokEOF && p.cur.Kind != TokSemi {
			if p.cur.Kind == TokLBrace {
				return p.skipBalanced(TokLBrace, TokRBrace)
			}
			if p.cur.LineTerminatorBefore {
				return nil
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
		return p.consumeOptionalSemi()
	}
}

// skipImportDecl erases `import type ...` and rejects runtime `import` fail-closed.
func (p *parser) skipImportDecl() error {
	line, col := p.cur.Line, p.cur.Col
	if err := p.advance(); err != nil { // consume 'import'
		return err
	}
	// Only `import type ...` is erased; all runtime imports fail closed.
	if p.cur.Kind == TokIdent && p.cur.Lit == "type" && !p.cur.LineTerminatorBefore {
		if err := p.advance(); err != nil { // consume 'type'
			return err
		}
		// Skip default/named/namespace specifiers up to `from "..."` or `;`
		for p.cur.Kind != TokEOF && p.cur.Kind != TokSemi {
			if p.cur.Kind == TokLBrace {
				if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
					return err
				}
				continue
			}
			if p.cur.Kind == TokIdent && p.cur.Lit == "from" {
				if err := p.advance(); err != nil {
					return err
				}
				if p.cur.Kind != TokString {
					return p.syntaxErr("expected module specifier string in 'import type'")
				}
				if err := p.advance(); err != nil {
					return err
				}
				return p.consumeOptionalSemi()
			}
			if err := p.advance(); err != nil {
				return err
			}
		}
		return p.consumeOptionalSemi()
	}
	return fmt.Errorf("%w: runtime ES 'import' is not supported (only 'import type' is erased) at line %d:%d",
		libcm.ErrUnsupportedSyntax, line, col)
}

// skipExportDecl erases `export type ...` / `export interface ...` and rejects
// all runtime `export` statements fail-closed.
func (p *parser) skipExportDecl() error {
	line, col := p.cur.Line, p.cur.Col
	if err := p.advance(); err != nil { // consume 'export'
		return err
	}
	if p.cur.Kind == TokIdent && p.cur.Lit == "interface" && !p.cur.LineTerminatorBefore {
		return p.skipInterfaceDecl()
	}
	if p.cur.Kind == TokIdent && p.cur.Lit == "type" && !p.cur.LineTerminatorBefore {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokLBrace || p.cur.Kind == TokStar {
			// `export type { A, B } [from "..."];` or `export type * from "...";`
			for p.cur.Kind != TokEOF && p.cur.Kind != TokSemi {
				if p.cur.Kind == TokLBrace {
					if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
						return err
					}
					continue
				}
				if p.cur.Kind == TokIdent && p.cur.Lit == "from" {
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind != TokString {
						return p.syntaxErr("expected module specifier string in 'export type'")
					}
					if err := p.advance(); err != nil {
						return err
					}
					return p.consumeOptionalSemi()
				}
				if p.cur.LineTerminatorBefore {
					return nil
				}
				if err := p.advance(); err != nil {
					return err
				}
			}
			return p.consumeOptionalSemi()
		}
		p.restore(cp)
		return p.skipTypeAliasDecl()
	}
	return fmt.Errorf("%w: runtime ES 'export' is not supported at line %d:%d",
		libcm.ErrUnsupportedSyntax, line, col)
}
