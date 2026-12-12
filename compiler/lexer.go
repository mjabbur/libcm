package compiler

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
)

// TokenKind identifies the lexical category of a Token.
type TokenKind uint16

const (
	TokEOF TokenKind = iota
	TokIdent
	TokPrivateIdent // #name
	TokNumber
	TokBigInt
	TokString
	TokNoSubTemplate  // `...`
	TokTemplateHead   // `...${
	TokTemplateMiddle // }...${
	TokTemplateTail   // }...`
	TokRegExp         // /pattern/flags (via ScanRegExp)

	// Punctuators & operators
	TokLParen        // (
	TokRParen        // )
	TokLBrace        // {
	TokRBrace        // }
	TokLBracket      // [
	TokRBracket      // ]
	TokDot           // .
	TokEllipsis      // ...
	TokSemi          // ;
	TokComma         // ,
	TokLt            // <
	TokGt            // >
	TokLte           // <=
	TokGte           // >=
	TokEq            // ==
	TokNeq           // !=
	TokStrictEq      // ===
	TokStrictNeq     // !==
	TokPlus          // +
	TokMinus         // -
	TokStar          // *
	TokSlash         // /
	TokPercent       // %
	TokExp           // **
	TokPlusPlus      // ++
	TokMinusMinus    // --
	TokShl           // <<
	TokShr           // >>
	TokUShr          // >>>
	TokBitAnd        // &
	TokBitOr         // |
	TokBitXor        // ^
	TokBang          // !
	TokBitNot        // ~
	TokAnd           // &&
	TokOr            // ||
	TokNullish       // ??
	TokQuestion      // ?
	TokOptChain      // ?.
	TokColon         // :
	TokAssign        // =
	TokPlusAssign    // +=
	TokMinusAssign   // -=
	TokStarAssign    // *=
	TokSlashAssign   // /=
	TokPercentAssign // %=
	TokExpAssign     // **=
	TokShlAssign     // <<=
	TokShrAssign     // >>=
	TokUShrAssign    // >>>=
	TokAndAssign     // &=
	TokOrAssign      // |=
	TokXorAssign     // ^=
	TokLogAndAssign  // &&=
	TokLogOrAssign   // ||=
	TokNullishAssign // ??=
	TokArrow         // =>

	// Keywords
	TokAwait
	TokBreak
	TokCase
	TokCatch
	TokClass
	TokConst
	TokContinue
	TokDebugger
	TokDefault
	TokDelete
	TokDo
	TokElse
	TokEnum
	TokExport
	TokExtends
	TokFalse
	TokFinally
	TokFor
	TokFunction
	TokIf
	TokImport
	TokIn
	TokInstanceof
	TokLet
	TokNew
	TokNull
	TokReturn
	TokSuper
	TokSwitch
	TokThis
	TokThrow
	TokTrue
	TokTry
	TokTypeof
	TokVar
	TokVoid
	TokWhile
	TokWith
	TokYield
)

var keywords = map[string]TokenKind{
	"await":      TokAwait,
	"break":      TokBreak,
	"case":       TokCase,
	"catch":      TokCatch,
	"class":      TokClass,
	"const":      TokConst,
	"continue":   TokContinue,
	"debugger":   TokDebugger,
	"default":    TokDefault,
	"delete":     TokDelete,
	"do":         TokDo,
	"else":       TokElse,
	"enum":       TokEnum,
	"export":     TokExport,
	"extends":    TokExtends,
	"false":      TokFalse,
	"finally":    TokFinally,
	"for":        TokFor,
	"function":   TokFunction,
	"if":         TokIf,
	"import":     TokImport,
	"in":         TokIn,
	"instanceof": TokInstanceof,
	"let":        TokLet,
	"new":        TokNew,
	"null":       TokNull,
	"return":     TokReturn,
	"super":      TokSuper,
	"switch":     TokSwitch,
	"this":       TokThis,
	"throw":      TokThrow,
	"true":       TokTrue,
	"try":        TokTry,
	"typeof":     TokTypeof,
	"var":        TokVar,
	"void":       TokVoid,
	"while":      TokWhile,
	"with":       TokWith,
	"yield":      TokYield,
}

// IsKeyword reports whether k is a reserved keyword token.
func (k TokenKind) IsKeyword() bool {
	return k >= TokAwait && k <= TokYield
}

// Token represents a single lexed JS/TS token.
type Token struct {
	Kind                 TokenKind
	Lit                  string // identifier name, decoded string/template text, raw number, or regex pattern
	Flags                string // regex flags when Kind == TokRegExp
	Pos                  int    // byte offset of token start
	Line                 uint32 // 1-based line number
	Col                  uint32 // 1-based column number
	LineTerminatorBefore bool   // true if a line terminator preceded this token
}

const maxTemplateDepth = 32

// LexerState is a value-copy snapshot of Lexer state for zero-AST lookahead.
type LexerState struct {
	pos            int
	line           uint32
	col            uint32
	templateDepth  int
	templateBraces [maxTemplateDepth]int
}

// Lexer is a single-pass JS/TS scanner supporting Checkpoint/Restore and
// context-sensitive RegExp and template-literal scanning.
type Lexer struct {
	src   string
	state LexerState
}

// NewLexer creates a Lexer for src.
func NewLexer(src string) *Lexer {
	return &Lexer{
		src: src,
		state: LexerState{
			pos:  0,
			line: 1,
			col:  1,
		},
	}
}

// Checkpoint saves the current lexer position and template nesting state.
func (l *Lexer) Checkpoint() LexerState {
	return l.state
}

// Restore rewinds the lexer to a previously saved LexerState.
func (l *Lexer) Restore(st LexerState) {
	l.state = st
}

// RewindTo resets the lexer cursor directly to a byte offset and line/col
// (preserving template nesting state). Used for splitting `>>` / `>>>` / `>=`
// inside nested TypeScript generic type argument lists.
func (l *Lexer) RewindTo(pos int, line, col uint32) {
	l.state.pos = pos
	l.state.line = line
	l.state.col = col
}

func (l *Lexer) peek() byte {
	if l.state.pos >= len(l.src) {
		return 0
	}
	return l.src[l.state.pos]
}

func (l *Lexer) peekAt(delta int) byte {
	idx := l.state.pos + delta
	if idx < 0 || idx >= len(l.src) {
		return 0
	}
	return l.src[idx]
}

func (l *Lexer) advance() byte {
	if l.state.pos >= len(l.src) {
		return 0
	}
	b := l.src[l.state.pos]
	l.state.pos++
	if b == '\n' {
		l.state.line++
		l.state.col = 1
	} else {
		l.state.col++
	}
	return b
}

func (l *Lexer) skipWhitespaceAndComments() (bool, error) {
	lineTerm := false
	for l.state.pos < len(l.src) {
		ch := l.src[l.state.pos]
		switch ch {
		case ' ', '\t', '\v', '\f':
			l.advance()
		case '\n':
			lineTerm = true
			l.advance()
		case '\r':
			lineTerm = true
			l.state.pos++
			if l.state.pos < len(l.src) && l.src[l.state.pos] == '\n' {
				l.state.pos++
			}
			l.state.line++
			l.state.col = 1
		case '/':
			next := l.peekAt(1)
			if next == '/' {
				l.state.pos += 2
				l.state.col += 2
				for l.state.pos < len(l.src) && l.src[l.state.pos] != '\n' && l.src[l.state.pos] != '\r' {
					l.state.pos++
					l.state.col++
				}
			} else if next == '*' {
				startLine := l.state.line
				l.state.pos += 2
				l.state.col += 2
				closed := false
				for l.state.pos < len(l.src) {
					if l.src[l.state.pos] == '*' && l.peekAt(1) == '/' {
						l.state.pos += 2
						l.state.col += 2
						closed = true
						break
					}
					if l.src[l.state.pos] == '\n' {
						lineTerm = true
						l.advance()
					} else if l.src[l.state.pos] == '\r' {
						lineTerm = true
						l.state.pos++
						if l.state.pos < len(l.src) && l.src[l.state.pos] == '\n' {
							l.state.pos++
						}
						l.state.line++
						l.state.col = 1
					} else {
						l.advance()
					}
				}
				if !closed {
					return false, fmt.Errorf("%w: unterminated block comment at line %d", libcm.ErrSyntax, startLine)
				}
			} else {
				return lineTerm, nil
			}
		default:
			if ch >= 0x80 {
				r, sz := utf8.DecodeRuneInString(l.src[l.state.pos:])
				if r == '\u2028' || r == '\u2029' {
					lineTerm = true
					l.state.pos += sz
					l.state.line++
					l.state.col = 1
					continue
				}
				if unicode.IsSpace(r) {
					l.state.pos += sz
					l.state.col++
					continue
				}
			}
			return lineTerm, nil
		}
	}
	return lineTerm, nil
}

// Next scans and returns the next token.
func (l *Lexer) Next() (Token, error) {
	lineTerm, err := l.skipWhitespaceAndComments()
	if err != nil {
		return Token{}, err
	}
	pos := l.state.pos
	line := l.state.line
	col := l.state.col
	if pos >= len(l.src) {
		return Token{Kind: TokEOF, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
	}

	ch := l.src[pos]

	// Fail-closed lexical rejection: decorators (@).
	if ch == '@' {
		return Token{}, fmt.Errorf("%w: decorators ('@') are not supported at line %d:%d", libcm.ErrUnsupportedSyntax, line, col)
	}
	// Private identifier (`#name`)
	if ch == '#' {
		l.advance()
		nextCh := l.peek()
		if !isIdentStart(nextCh) && !(nextCh >= 0x80 && isUnicodeIdentStart(l.src[l.state.pos:])) {
			return Token{}, fmt.Errorf("%w: expected identifier after '#' at line %d:%d", libcm.ErrSyntax, line, col)
		}
		tok := l.scanIdent(l.state.pos, line, col, lineTerm)
		return Token{
			Kind:                 TokPrivateIdent,
			Lit:                  "#" + tok.Lit,
			Pos:                  pos,
			Line:                 line,
			Col:                  col,
			LineTerminatorBefore: lineTerm,
		}, nil
	}

	// Identifiers and keywords
	if isIdentStart(ch) || (ch >= 0x80 && isUnicodeIdentStart(l.src[pos:])) {
		return l.scanIdent(pos, line, col, lineTerm), nil
	}

	// Numeric literals (including .5)
	if isDigit(ch) || (ch == '.' && isDigit(l.peekAt(1))) {
		return l.scanNumber(pos, line, col, lineTerm)
	}

	// String literals
	if ch == '"' || ch == '\'' {
		return l.scanString(pos, line, col, lineTerm)
	}

	// Template literals
	if ch == '`' {
		return l.scanTemplate(pos, line, col, lineTerm, false)
	}

	// Braces (with template interpolation tracking)
	if ch == '{' {
		l.advance()
		if l.state.templateDepth > 0 {
			l.state.templateBraces[l.state.templateDepth-1]++
		}
		return Token{Kind: TokLBrace, Lit: "{", Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
	}
	if ch == '}' {
		if l.state.templateDepth > 0 {
			if l.state.templateBraces[l.state.templateDepth-1] == 0 {
				return l.scanTemplate(pos, line, col, lineTerm, true)
			}
			l.state.templateBraces[l.state.templateDepth-1]--
		}
		l.advance()
		return Token{Kind: TokRBrace, Lit: "}", Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
	}

	// Punctuators & operators
	return l.scanPunct(pos, line, col, lineTerm)
}

func (l *Lexer) scanIdent(pos int, line, col uint32, lineTerm bool) Token {
	start := pos
	for l.state.pos < len(l.src) {
		ch := l.src[l.state.pos]
		if isIdentPart(ch) {
			l.advance()
			continue
		}
		if ch >= 0x80 {
			r, sz := utf8.DecodeRuneInString(l.src[l.state.pos:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' {
				l.state.pos += sz
				l.state.col++
				continue
			}
		}
		break
	}
	lit := l.src[start:l.state.pos]
	kind := TokIdent
	if kw, ok := keywords[lit]; ok {
		kind = kw
	}
	return Token{Kind: kind, Lit: lit, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}
}

func (l *Lexer) scanNumber(pos int, line, col uint32, lineTerm bool) (Token, error) {
	start := pos
	if l.peek() == '0' {
		next := l.peekAt(1)
		if next == 'x' || next == 'X' {
			l.advance()
			l.advance()
			digits := 0
			for isHexDigit(l.peek()) || l.peek() == '_' {
				if l.peek() != '_' {
					digits++
				}
				l.advance()
			}
			if digits == 0 {
				return Token{}, fmt.Errorf("%w: invalid hex literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
		if next == 'b' || next == 'B' {
			l.advance()
			l.advance()
			digits := 0
			for l.peek() == '0' || l.peek() == '1' || l.peek() == '_' {
				if l.peek() != '_' {
					digits++
				}
				l.advance()
			}
			if digits == 0 {
				return Token{}, fmt.Errorf("%w: invalid binary literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
		if next == 'o' || next == 'O' {
			l.advance()
			l.advance()
			digits := 0
			for (l.peek() >= '0' && l.peek() <= '7') || l.peek() == '_' {
				if l.peek() != '_' {
					digits++
				}
				l.advance()
			}
			if digits == 0 {
				return Token{}, fmt.Errorf("%w: invalid octal literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
	}

	for isDigit(l.peek()) || l.peek() == '_' {
		l.advance()
	}
	if l.peek() == '.' {
		l.advance()
		for isDigit(l.peek()) || l.peek() == '_' {
			l.advance()
		}
	}
	if l.peek() == 'e' || l.peek() == 'E' {
		l.advance()
		if l.peek() == '+' || l.peek() == '-' {
			l.advance()
		}
		expDigits := 0
		for isDigit(l.peek()) || l.peek() == '_' {
			if l.peek() != '_' {
				expDigits++
			}
			l.advance()
		}
		if expDigits == 0 {
			return Token{}, fmt.Errorf("%w: invalid exponent in number literal at line %d:%d", libcm.ErrSyntax, line, col)
		}
	}
	return l.finishNumber(start, pos, line, col, lineTerm)
}

func (l *Lexer) finishNumber(start, pos int, line, col uint32, lineTerm bool) (Token, error) {
	if l.peek() == 'n' {
		raw := l.src[start:l.state.pos]
		l.advance()
		if isIdentStart(l.peek()) || isDigit(l.peek()) {
			return Token{}, fmt.Errorf("%w: identifier immediately after BigInt literal at line %d:%d",
				libcm.ErrSyntax, line, col)
		}
		// BigInt literals cannot have decimal points, exponents (unless 0x hex), or legacy octal leading zero.
		isPrefixed := len(raw) >= 2 && raw[0] == '0' &&
			(raw[1] == 'x' || raw[1] == 'X' || raw[1] == 'b' || raw[1] == 'B' || raw[1] == 'o' || raw[1] == 'O')
		if !isPrefixed {
			if strings.ContainsAny(raw, ".eE") {
				return Token{}, fmt.Errorf("%w: invalid BigInt literal %qn at line %d:%d",
					libcm.ErrSyntax, raw, line, col)
			}
			if len(raw) > 1 && raw[0] == '0' {
				return Token{}, fmt.Errorf("%w: invalid BigInt literal %qn with leading zero at line %d:%d",
					libcm.ErrSyntax, raw, line, col)
			}
		}
		return Token{
			Kind:                 TokBigInt,
			Lit:                  raw,
			Pos:                  pos,
			Line:                 line,
			Col:                  col,
			LineTerminatorBefore: lineTerm,
		}, nil
	}
	if isIdentStart(l.peek()) {
		return Token{}, fmt.Errorf("%w: identifier immediately after number literal at line %d:%d",
			libcm.ErrSyntax, line, col)
	}
	return Token{
		Kind:                 TokNumber,
		Lit:                  l.src[start:l.state.pos],
		Pos:                  pos,
		Line:                 line,
		Col:                  col,
		LineTerminatorBefore: lineTerm,
	}, nil
}

func (l *Lexer) scanString(pos int, line, col uint32, lineTerm bool) (Token, error) {
	quote := l.advance()
	var sb strings.Builder
	for l.state.pos < len(l.src) {
		ch := l.peek()
		if ch == quote {
			l.advance()
			return Token{
				Kind:                 TokString,
				Lit:                  sb.String(),
				Pos:                  pos,
				Line:                 line,
				Col:                  col,
				LineTerminatorBefore: lineTerm,
			}, nil
		}
		if ch == '\n' || ch == '\r' {
			return Token{}, fmt.Errorf("%w: unterminated string literal at line %d:%d", libcm.ErrSyntax, line, col)
		}
		if ch == '\\' {
			l.advance()
			if err := l.scanEscape(&sb, line, col); err != nil {
				return Token{}, err
			}
			continue
		}
		sb.WriteByte(l.advance())
	}
	return Token{}, fmt.Errorf("%w: unterminated string literal at line %d:%d", libcm.ErrSyntax, line, col)
}

func (l *Lexer) scanTemplate(pos int, line, col uint32, lineTerm bool, continuation bool) (Token, error) {
	l.advance() // consume '`' or '}'
	var sb strings.Builder
	for l.state.pos < len(l.src) {
		ch := l.peek()
		if ch == '`' {
			l.advance()
			if continuation {
				l.state.templateDepth--
				return Token{Kind: TokTemplateTail, Lit: sb.String(), Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
			}
			return Token{Kind: TokNoSubTemplate, Lit: sb.String(), Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
		}
		if ch == '$' && l.peekAt(1) == '{' {
			l.advance()
			l.advance()
			if !continuation {
				if l.state.templateDepth >= maxTemplateDepth {
					return Token{}, fmt.Errorf("%w: template literal nesting exceeds %d at line %d:%d", libcm.ErrSyntax, maxTemplateDepth, line, col)
				}
				l.state.templateBraces[l.state.templateDepth] = 0
				l.state.templateDepth++
				return Token{Kind: TokTemplateHead, Lit: sb.String(), Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
			}
			l.state.templateBraces[l.state.templateDepth-1] = 0
			return Token{Kind: TokTemplateMiddle, Lit: sb.String(), Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
		}
		if ch == '\\' {
			l.advance()
			if err := l.scanEscape(&sb, line, col); err != nil {
				return Token{}, err
			}
			continue
		}
		if ch == '\r' {
			l.state.pos++
			if l.state.pos < len(l.src) && l.src[l.state.pos] == '\n' {
				l.state.pos++
			}
			l.state.line++
			l.state.col = 1
			sb.WriteByte('\n')
			continue
		}
		sb.WriteByte(l.advance())
	}
	return Token{}, fmt.Errorf("%w: unterminated template literal at line %d:%d", libcm.ErrSyntax, line, col)
}

func (l *Lexer) scanEscape(sb *strings.Builder, line, col uint32) error {
	if l.state.pos >= len(l.src) {
		return fmt.Errorf("%w: unterminated escape sequence at line %d:%d", libcm.ErrSyntax, line, col)
	}
	ch := l.advance()
	switch ch {
	case 'n':
		sb.WriteByte('\n')
	case 'r':
		sb.WriteByte('\r')
	case 't':
		sb.WriteByte('\t')
	case 'b':
		sb.WriteByte('\b')
	case 'f':
		sb.WriteByte('\f')
	case 'v':
		sb.WriteByte('\v')
	case '0':
		sb.WriteByte(0)
	case '\\', '\'', '"', '`':
		sb.WriteByte(ch)
	case '\n':
		// Line continuation
	case '\r':
		if l.peek() == '\n' {
			l.advance()
		}
	case 'x':
		if l.state.pos+2 > len(l.src) {
			return fmt.Errorf("%w: invalid hex escape at line %d:%d", libcm.ErrSyntax, line, col)
		}
		hexStr := l.src[l.state.pos : l.state.pos+2]
		v, err := strconv.ParseUint(hexStr, 16, 8)
		if err != nil {
			return fmt.Errorf("%w: invalid hex escape \\x%s at line %d:%d", libcm.ErrSyntax, hexStr, line, col)
		}
		l.state.pos += 2
		l.state.col += 2
		sb.WriteRune(rune(v))
	case 'u':
		if l.peek() == '{' {
			l.advance()
			start := l.state.pos
			for l.state.pos < len(l.src) && l.peek() != '}' {
				l.advance()
			}
			if l.peek() != '}' {
				return fmt.Errorf("%w: unterminated unicode escape at line %d:%d", libcm.ErrSyntax, line, col)
			}
			hexStr := l.src[start:l.state.pos]
			l.advance() // consume '}'
			v, err := strconv.ParseUint(hexStr, 16, 32)
			if err != nil || v > 0x10FFFF {
				return fmt.Errorf("%w: invalid unicode escape \\u{%s} at line %d:%d", libcm.ErrSyntax, hexStr, line, col)
			}
			sb.WriteRune(rune(v))
		} else {
			if l.state.pos+4 > len(l.src) {
				return fmt.Errorf("%w: invalid unicode escape at line %d:%d", libcm.ErrSyntax, line, col)
			}
			hexStr := l.src[l.state.pos : l.state.pos+4]
			v, err := strconv.ParseUint(hexStr, 16, 16)
			if err != nil {
				return fmt.Errorf("%w: invalid unicode escape \\u%s at line %d:%d", libcm.ErrSyntax, hexStr, line, col)
			}
			l.state.pos += 4
			l.state.col += 4
			sb.WriteRune(rune(v))
		}
	default:
		sb.WriteByte(ch)
	}
	return nil
}

// ScanRegExp rescans from the leading '/' of a TokSlash or TokSlashAssign token
// as a JavaScript regular expression literal /pattern/flags.
func (l *Lexer) ScanRegExp(slashTok Token) (Token, error) {
	l.state.pos = slashTok.Pos + 1
	l.state.line = slashTok.Line
	l.state.col = slashTok.Col + 1

	patStart := l.state.pos
	inClass := false
	escaped := false
	for l.state.pos < len(l.src) {
		ch := l.peek()
		if ch == '\n' || ch == '\r' {
			return Token{}, fmt.Errorf("%w: unterminated RegExp literal at line %d:%d", libcm.ErrSyntax, slashTok.Line, slashTok.Col)
		}
		if escaped {
			escaped = false
			l.advance()
			continue
		}
		if ch == '\\' {
			escaped = true
			l.advance()
			continue
		}
		if ch == '[' {
			inClass = true
			l.advance()
			continue
		}
		if ch == ']' && inClass {
			inClass = false
			l.advance()
			continue
		}
		if ch == '/' && !inClass {
			pattern := l.src[patStart:l.state.pos]
			l.advance() // consume closing '/'
			flagStart := l.state.pos
			for l.state.pos < len(l.src) && isIdentPart(l.peek()) {
				l.advance()
			}
			flags := l.src[flagStart:l.state.pos]
			return Token{
				Kind:                 TokRegExp,
				Lit:                  pattern,
				Flags:                flags,
				Pos:                  slashTok.Pos,
				Line:                 slashTok.Line,
				Col:                  slashTok.Col,
				LineTerminatorBefore: slashTok.LineTerminatorBefore,
			}, nil
		}
		l.advance()
	}
	return Token{}, fmt.Errorf("%w: unterminated RegExp literal at line %d:%d", libcm.ErrSyntax, slashTok.Line, slashTok.Col)
}

func (l *Lexer) scanPunct(pos int, line, col uint32, lineTerm bool) (Token, error) {
	ch := l.advance()
	makeTok := func(k TokenKind, lit string) Token {
		return Token{Kind: k, Lit: lit, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}
	}

	switch ch {
	case '(':
		return makeTok(TokLParen, "("), nil
	case ')':
		return makeTok(TokRParen, ")"), nil
	case '[':
		return makeTok(TokLBracket, "["), nil
	case ']':
		return makeTok(TokRBracket, "]"), nil
	case ';':
		return makeTok(TokSemi, ";"), nil
	case ',':
		return makeTok(TokComma, ","), nil
	case ':':
		return makeTok(TokColon, ":"), nil
	case '~':
		return makeTok(TokBitNot, "~"), nil
	case '.':
		if l.peek() == '.' && l.peekAt(1) == '.' {
			l.advance()
			l.advance()
			return makeTok(TokEllipsis, "..."), nil
		}
		return makeTok(TokDot, "."), nil
	case '?':
		if l.peek() == '.' && !isDigit(l.peekAt(1)) {
			l.advance()
			return makeTok(TokOptChain, "?."), nil
		}
		if l.peek() == '?' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokNullishAssign, "??="), nil
			}
			return makeTok(TokNullish, "??"), nil
		}
		return makeTok(TokQuestion, "?"), nil
	case '=':
		if l.peek() == '=' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokStrictEq, "==="), nil
			}
			return makeTok(TokEq, "=="), nil
		}
		if l.peek() == '>' {
			l.advance()
			return makeTok(TokArrow, "=>"), nil
		}
		return makeTok(TokAssign, "="), nil
	case '!':
		if l.peek() == '=' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokStrictNeq, "!=="), nil
			}
			return makeTok(TokNeq, "!="), nil
		}
		return makeTok(TokBang, "!"), nil
	case '<':
		if l.peek() == '<' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokShlAssign, "<<="), nil
			}
			return makeTok(TokShl, "<<"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokLte, "<="), nil
		}
		return makeTok(TokLt, "<"), nil
	case '>':
		if l.peek() == '>' {
			l.advance()
			if l.peek() == '>' {
				l.advance()
				if l.peek() == '=' {
					l.advance()
					return makeTok(TokUShrAssign, ">>>="), nil
				}
				return makeTok(TokUShr, ">>>"), nil
			}
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokShrAssign, ">>="), nil
			}
			return makeTok(TokShr, ">>"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokGte, ">="), nil
		}
		return makeTok(TokGt, ">"), nil
	case '+':
		if l.peek() == '+' {
			l.advance()
			return makeTok(TokPlusPlus, "++"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokPlusAssign, "+="), nil
		}
		return makeTok(TokPlus, "+"), nil
	case '-':
		if l.peek() == '-' {
			l.advance()
			return makeTok(TokMinusMinus, "--"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokMinusAssign, "-="), nil
		}
		return makeTok(TokMinus, "-"), nil
	case '*':
		if l.peek() == '*' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokExpAssign, "**="), nil
			}
			return makeTok(TokExp, "**"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokStarAssign, "*="), nil
		}
		return makeTok(TokStar, "*"), nil
	case '/':
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokSlashAssign, "/="), nil
		}
		return makeTok(TokSlash, "/"), nil
	case '%':
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokPercentAssign, "%="), nil
		}
		return makeTok(TokPercent, "%"), nil
	case '&':
		if l.peek() == '&' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokLogAndAssign, "&&="), nil
			}
			return makeTok(TokAnd, "&&"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokAndAssign, "&="), nil
		}
		return makeTok(TokBitAnd, "&"), nil
	case '|':
		if l.peek() == '|' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				return makeTok(TokLogOrAssign, "||="), nil
			}
			return makeTok(TokOr, "||"), nil
		}
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokOrAssign, "|="), nil
		}
		return makeTok(TokBitOr, "|"), nil
	case '^':
		if l.peek() == '=' {
			l.advance()
			return makeTok(TokXorAssign, "^="), nil
		}
		return makeTok(TokBitXor, "^"), nil
	default:
		return Token{}, fmt.Errorf("%w: unexpected character %q at line %d:%d", libcm.ErrSyntax, ch, line, col)
	}
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || isDigit(b)
}

func isUnicodeIdentStart(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsLetter(r)
}
