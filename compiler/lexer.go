package compiler

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/internal/jsregexp"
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
	TokAt            // @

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
	RawLit               string // raw template segment text (TRV) for template tokens
	EscapeErr            error  // deferred escape syntax error for template literals (fatal if untagged; undefined cooked if tagged)
	Flags                string // regex flags when Kind == TokRegExp
	Pos                  int    // byte offset of token start
	Line                 uint32 // 1-based line number
	Col                  uint32 // 1-based column number
	LineTerminatorBefore bool   // true if a line terminator preceded this token
	Escaped              bool   // true if identifier contained a Unicode escape sequence
	HasLoneSurrogate     bool   // true if string literal contained an unpaired UTF-16 surrogate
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
	src := l.src
	// ES262 §12.5 HashbangComment: `#!` is valid ONLY at byte offset 0 of source text
	// (not after whitespace, comments, or BOM). Skip through (not including) the next
	// LineTerminator or EOF.
	if l.state.pos == 0 && len(src) >= 2 && src[0] == '#' && src[1] == '!' {
		p := 2
		for p < len(src) {
			c := src[p]
			if c == '\n' || c == '\r' {
				break
			}
			if c >= 0x80 {
				r, _ := utf8.DecodeRuneInString(src[p:])
				if r == '\u2028' || r == '\u2029' {
					break
				}
			}
			p++
		}
		l.state.col += uint32(p)
		l.state.pos = p
	}
	for l.state.pos < len(src) {
		ch := src[l.state.pos]
		if ch == ' ' || ch == '\t' {
			p := l.state.pos + 1
			for p < len(src) && (src[p] == ' ' || src[p] == '\t') {
				p++
			}
			l.state.col += uint32(p - l.state.pos)
			l.state.pos = p
			continue
		}
		switch ch {
		case '\v', '\f':
			l.advance()
		case '\n':
			lineTerm = true
			l.state.pos++
			l.state.line++
			l.state.col = 1
		case '\r':
			lineTerm = true
			l.state.pos++
			if l.state.pos < len(src) && src[l.state.pos] == '\n' {
				l.state.pos++
			}
			l.state.line++
			l.state.col = 1
		case '/':
			next := l.peekAt(1)
			if next == '/' {
				p := l.state.pos + 2
				for p < len(src) {
					c := src[p]
					if c == '\n' || c == '\r' {
						break
					}
					if c >= 0x80 {
						r, _ := utf8.DecodeRuneInString(src[p:])
						if r == '\u2028' || r == '\u2029' {
							break
						}
					}
					p++
				}
				l.state.col += uint32(p - l.state.pos)
				l.state.pos = p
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
					} else if l.src[l.state.pos] >= 0x80 {
						r, sz := utf8.DecodeRuneInString(l.src[l.state.pos:])
						if r == '\u2028' || r == '\u2029' {
							lineTerm = true
							l.state.pos += sz
							l.state.line++
							l.state.col = 1
						} else {
							l.state.pos += sz
							l.state.col++
						}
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
				if r == '\uFEFF' || unicode.IsSpace(r) {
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

	if ch == '@' {
		l.advance()
		return Token{Kind: TokAt, Lit: "@", Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
	}
	// Private identifier (`#name`)
	if ch == '#' {
		l.advance()
		nextCh := l.peek()
		if !isIdentStart(nextCh) && !(nextCh >= 0x80 && isUnicodeIdentStart(l.src[l.state.pos:])) && !(nextCh == '\\' && l.peekAt(1) == 'u') {
			return Token{}, fmt.Errorf("%w: expected identifier after '#' at line %d:%d", libcm.ErrSyntax, line, col)
		}
		tok, err := l.scanIdent(pos, line, col, lineTerm)
		if err != nil {
			return Token{}, err
		}
		return Token{
			Kind:                 TokPrivateIdent,
			Lit:                  "#" + tok.Lit,
			Escaped:              tok.Escaped,
			Pos:                  pos,
			Line:                 line,
			Col:                  col,
			LineTerminatorBefore: lineTerm,
		}, nil
	}

	// Identifiers and keywords
	if isIdentStart(ch) || (ch >= 0x80 && isUnicodeIdentStart(l.src[pos:])) || (ch == '\\' && l.peekAt(1) == 'u') {
		return l.scanIdent(pos, line, col, lineTerm)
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

func (l *Lexer) scanIdent(tokPos int, line, col uint32, lineTerm bool) (Token, error) {
	src := l.src
	start := l.state.pos
	if start < len(src) && asciiIdentStart[src[start]] {
		p := start + 1
		for p < len(src) && asciiIdentPart[src[p]] {
			p++
		}
		if p >= len(src) || (src[p] < 0x80 && src[p] != '\\') {
			lit := src[start:p]
			l.state.col += uint32(p - start)
			l.state.pos = p
			kind := TokIdent
			if len(lit) >= 2 && len(lit) <= 10 {
				if kw, ok := keywords[lit]; ok {
					kind = kw
				}
			}
			return Token{
				Kind:                 kind,
				Lit:                  lit,
				Pos:                  tokPos,
				Line:                 line,
				Col:                  col,
				LineTerminatorBefore: lineTerm,
			}, nil
		}
		l.state.col += uint32(p - start)
		l.state.pos = p
	}

	hasEscape := false
	var sb strings.Builder
	for l.state.pos < len(l.src) {
		isFirst := l.state.pos == start
		ch := l.src[l.state.pos]
		if !isFirst && isIdentPart(ch) {
			if hasEscape {
				sb.WriteByte(ch)
			}
			l.advance()
			continue
		}
		if isFirst && isIdentStart(ch) {
			l.advance()
			continue
		}
		if ch >= 0x80 {
			r, sz := utf8.DecodeRuneInString(l.src[l.state.pos:])
			valid := isECMAIdentPartRune(r)
			if isFirst {
				valid = isECMAIdentStartRune(r)
			}
			if valid {
				if hasEscape {
					sb.WriteString(l.src[l.state.pos : l.state.pos+sz])
				}
				l.state.pos += sz
				l.state.col++
				continue
			}
		}
		if ch == '\\' {
			if !hasEscape {
				sb.WriteString(l.src[start:l.state.pos])
				hasEscape = true
			}
			l.advance() // consume '\'
			r, err := l.scanIdentUnicodeEscape(line, col)
			if err != nil {
				return Token{}, err
			}
			valid := isECMAIdentPartRune(r)
			if isFirst {
				valid = isECMAIdentStartRune(r)
			}
			if !valid {
				return Token{}, fmt.Errorf("%w: invalid unicode escape %q in identifier at line %d:%d", libcm.ErrSyntax, r, line, col)
			}
			sb.WriteRune(r)
			continue
		}
		break
	}
	var lit string
	if hasEscape {
		lit = sb.String()
	} else {
		lit = l.src[start:l.state.pos]
	}
	kind := TokIdent
	// Escaped reserved words cannot become keyword tokens per ECMAScript spec.
	if !hasEscape {
		if kw, ok := keywords[lit]; ok {
			kind = kw
		}
	}
	return Token{
		Kind:                 kind,
		Lit:                  lit,
		Escaped:              hasEscape,
		Pos:                  tokPos,
		Line:                 line,
		Col:                  col,
		LineTerminatorBefore: lineTerm,
	}, nil
}

// scanIdentUnicodeEscape parses `\uXXXX` or `\u{...}` after the leading `\`
// has already been consumed.
func (l *Lexer) scanIdentUnicodeEscape(line, col uint32) (rune, error) {
	if l.peek() != 'u' {
		return 0, fmt.Errorf("%w: invalid escape sequence in identifier at line %d:%d", libcm.ErrSyntax, line, col)
	}
	l.advance() // consume 'u'
	if l.peek() == '{' {
		l.advance() // consume '{'
		var val uint32
		digits := 0
		for l.state.pos < len(l.src) {
			ch := l.peek()
			if ch == '}' {
				break
			}
			d, ok := hexVal(ch)
			if !ok {
				return 0, fmt.Errorf("%w: invalid unicode escape in identifier at line %d:%d", libcm.ErrSyntax, line, col)
			}
			val = (val << 4) | d
			if val > 0x10FFFF {
				return 0, fmt.Errorf("%w: unicode code point out of range in identifier at line %d:%d", libcm.ErrSyntax, line, col)
			}
			digits++
			l.advance()
		}
		if l.peek() != '}' || digits == 0 {
			return 0, fmt.Errorf("%w: invalid unicode escape in identifier at line %d:%d", libcm.ErrSyntax, line, col)
		}
		l.advance() // consume '}'
		return rune(val), nil
	}

	if l.state.pos+4 > len(l.src) {
		return 0, fmt.Errorf("%w: invalid unicode escape in identifier at line %d:%d", libcm.ErrSyntax, line, col)
	}
	var val uint32
	for i := 0; i < 4; i++ {
		d, ok := hexVal(l.peek())
		if !ok {
			return 0, fmt.Errorf("%w: invalid unicode escape in identifier at line %d:%d", libcm.ErrSyntax, line, col)
		}
		val = (val << 4) | d
		l.advance()
	}
	return rune(val), nil
}

func isValidSepDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] == '_' || s[len(s)-1] == '_' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '_' && s[i-1] == '_' {
			return false
		}
	}
	return true
}

func (l *Lexer) scanNumber(pos int, line, col uint32, lineTerm bool) (Token, error) {
	start := pos
	if l.peek() == '0' {
		next := l.peekAt(1)
		if next == 'x' || next == 'X' {
			l.advance()
			l.advance()
			digitStart := l.state.pos
			for isHexDigit(l.peek()) || l.peek() == '_' {
				l.advance()
			}
			if !isValidSepDigits(l.src[digitStart:l.state.pos]) {
				return Token{}, fmt.Errorf("%w: invalid hex literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
		if next == 'b' || next == 'B' {
			l.advance()
			l.advance()
			digitStart := l.state.pos
			for l.peek() == '0' || l.peek() == '1' || l.peek() == '_' {
				l.advance()
			}
			if !isValidSepDigits(l.src[digitStart:l.state.pos]) {
				return Token{}, fmt.Errorf("%w: invalid binary literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
		if next == 'o' || next == 'O' {
			l.advance()
			l.advance()
			digitStart := l.state.pos
			for (l.peek() >= '0' && l.peek() <= '7') || l.peek() == '_' {
				l.advance()
			}
			if !isValidSepDigits(l.src[digitStart:l.state.pos]) {
				return Token{}, fmt.Errorf("%w: invalid octal literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			return l.finishNumber(start, pos, line, col, lineTerm)
		}
	}

	intStart := l.state.pos
	for isDigit(l.peek()) || l.peek() == '_' {
		l.advance()
	}
	intPart := l.src[intStart:l.state.pos]
	if len(intPart) > 0 {
		if !isValidSepDigits(intPart) {
			return Token{}, fmt.Errorf("%w: invalid numeric separator in literal at line %d:%d", libcm.ErrSyntax, line, col)
		}
		if intPart[0] == '0' && len(intPart) > 1 {
			return Token{}, fmt.Errorf("%w: legacy octal/non-octal decimal literal %q not allowed in strict mode at line %d:%d", libcm.ErrSyntax, intPart, line, col)
		}
	}
	if l.peek() == '.' {
		l.advance()
		fracStart := l.state.pos
		for isDigit(l.peek()) || l.peek() == '_' {
			l.advance()
		}
		fracPart := l.src[fracStart:l.state.pos]
		if len(fracPart) > 0 && !isValidSepDigits(fracPart) {
			return Token{}, fmt.Errorf("%w: invalid numeric separator in fraction at line %d:%d", libcm.ErrSyntax, line, col)
		}
	}
	if l.peek() == 'e' || l.peek() == 'E' {
		l.advance()
		if l.peek() == '+' || l.peek() == '-' {
			l.advance()
		}
		expStart := l.state.pos
		for isDigit(l.peek()) || l.peek() == '_' {
			l.advance()
		}
		if !isValidSepDigits(l.src[expStart:l.state.pos]) {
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
	if isIdentStart(l.peek()) || (l.peek() == '\\' && l.peekAt(1) == 'u') || (l.peek() >= 0x80 && isUnicodeIdentStart(l.src[l.state.pos:])) {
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
	start := l.state.pos
	rest := l.src[start:]
	if endRel := strings.IndexByte(rest, quote); endRel >= 0 {
		seg := rest[:endRel]
		if strings.IndexByte(seg, '\\') < 0 && strings.IndexByte(seg, '\n') < 0 && strings.IndexByte(seg, '\r') < 0 {
			l.state.pos = start + endRel + 1
			l.state.col += uint32(endRel + 1)
			return Token{
				Kind:                 TokString,
				Lit:                  seg,
				Pos:                  pos,
				Line:                 line,
				Col:                  col,
				LineTerminatorBefore: lineTerm,
			}, nil
		}
	}
	var sb strings.Builder
	for l.state.pos < len(l.src) {
		ch := l.peek()
		if ch == quote {
			rawEnd := l.state.pos
			l.advance()
			return Token{
				Kind:                 TokString,
				Lit:                  sb.String(),
				Pos:                  pos,
				Line:                 line,
				Col:                  col,
				LineTerminatorBefore: lineTerm,
				HasLoneSurrogate:     rawStringHasLoneSurrogate(l.src[pos+1 : rawEnd]),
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

// rawStringHasLoneSurrogate reports whether a raw JS string literal body (without
// surrounding quotes) encodes an unpaired UTF-16 surrogate code unit (0xD800..0xDFFF).
func rawStringHasLoneSurrogate(raw string) bool {
	if !strings.Contains(raw, `\u`) {
		return false
	}
	pendingHigh := false
	i := 0
	for i < len(raw) {
		if raw[i] == '\\' && i+1 < len(raw) {
			if raw[i+1] == 'u' {
				var cp uint64
				var ok bool
				var next int
				if i+2 < len(raw) && raw[i+2] == '{' {
					closeIdx := strings.IndexByte(raw[i+3:], '}')
					if closeIdx >= 0 {
						v, err := strconv.ParseUint(raw[i+3:i+3+closeIdx], 16, 32)
						if err == nil {
							cp, ok, next = v, true, i+3+closeIdx+1
						}
					}
				} else if i+6 <= len(raw) {
					v, err := strconv.ParseUint(raw[i+2:i+6], 16, 16)
					if err == nil {
						cp, ok, next = v, true, i+6
					}
				}
				if ok {
					if cp >= 0xD800 && cp <= 0xDBFF {
						if pendingHigh {
							return true
						}
						pendingHigh = true
					} else if cp >= 0xDC00 && cp <= 0xDFFF {
						if !pendingHigh {
							return true
						}
						pendingHigh = false
					} else {
						if pendingHigh {
							return true
						}
					}
					i = next
					continue
				}
			}
			if pendingHigh {
				return true
			}
			i += 2
			continue
		}
		if pendingHigh {
			return true
		}
		i++
	}
	return pendingHigh
}

func (l *Lexer) scanTemplate(pos int, line, col uint32, lineTerm bool, continuation bool) (Token, error) {
	l.advance() // consume '`' or '}'
	var sb strings.Builder
	var rawSB strings.Builder
	var escErr error
	for l.state.pos < len(l.src) {
		ch := l.peek()
		if ch == '`' {
			l.advance()
			if continuation {
				l.state.templateDepth--
				return Token{Kind: TokTemplateTail, Lit: sb.String(), RawLit: rawSB.String(), EscapeErr: escErr, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
			}
			return Token{Kind: TokNoSubTemplate, Lit: sb.String(), RawLit: rawSB.String(), EscapeErr: escErr, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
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
				return Token{Kind: TokTemplateHead, Lit: sb.String(), RawLit: rawSB.String(), EscapeErr: escErr, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
			}
			l.state.templateBraces[l.state.templateDepth-1] = 0
			return Token{Kind: TokTemplateMiddle, Lit: sb.String(), RawLit: rawSB.String(), EscapeErr: escErr, Pos: pos, Line: line, Col: col, LineTerminatorBefore: lineTerm}, nil
		}
		if ch == '\\' {
			l.advance() // consume '\'
			if l.state.pos >= len(l.src) {
				return Token{}, fmt.Errorf("%w: unterminated template literal at line %d:%d", libcm.ErrSyntax, line, col)
			}
			rawSB.WriteByte('\\')
			next := l.peek()
			if next == '\r' {
				l.state.pos++
				if l.state.pos < len(l.src) && l.src[l.state.pos] == '\n' {
					l.state.pos++
				}
				l.state.line++
				l.state.col = 1
				rawSB.WriteByte('\n')
				continue
			}
			if next == '\n' {
				l.advance()
				rawSB.WriteByte('\n')
				continue
			}
			if next == 0xE2 && l.state.pos+2 < len(l.src) && l.src[l.state.pos+1] == 0x80 && (l.src[l.state.pos+2] == 0xA8 || l.src[l.state.pos+2] == 0xA9) {
				b1 := l.src[l.state.pos+1]
				b2 := l.src[l.state.pos+2]
				l.state.pos += 3
				l.state.line++
				l.state.col = 1
				rawSB.WriteByte(0xE2)
				rawSB.WriteByte(b1)
				rawSB.WriteByte(b2)
				continue
			}
			saved := l.Checkpoint()
			if err := l.scanEscape(&sb, line, col); err != nil {
				if escErr == nil {
					escErr = err
				}
				l.Restore(saved)
				rawSB.WriteByte(l.advance())
				continue
			}
			rawSB.WriteString(l.src[saved.pos:l.state.pos])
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
			rawSB.WriteByte('\n')
			continue
		}
		b := l.advance()
		sb.WriteByte(b)
		rawSB.WriteByte(b)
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
		if l.peek() >= '0' && l.peek() <= '9' {
			return fmt.Errorf("%w: invalid octal escape sequence at line %d:%d", libcm.ErrSyntax, line, col)
		}
		sb.WriteByte(0)
	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return fmt.Errorf("%w: invalid octal escape sequence at line %d:%d", libcm.ErrSyntax, line, col)
	case '\\', '\'', '"', '`':
		sb.WriteByte(ch)
	case '\n':
		// Line continuation
	case '\r':
		if l.peek() == '\n' {
			l.advance()
		}
		l.state.line++
		l.state.col = 1
	case 0xE2:
		if l.state.pos+1 < len(l.src) && l.src[l.state.pos] == 0x80 && (l.src[l.state.pos+1] == 0xA8 || l.src[l.state.pos+1] == 0xA9) {
			l.state.pos += 2
			l.state.line++
			l.state.col = 1
			return nil
		}
		sb.WriteByte(ch)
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
		v, err := l.scanUnicodeCodePoint(line, col)
		if err != nil {
			return err
		}
		if v >= 0xD800 && v <= 0xDBFF && l.state.pos+1 < len(l.src) && l.src[l.state.pos] == '\\' && l.src[l.state.pos+1] == 'u' {
			cp := l.Checkpoint()
			l.advance() // consume '\'
			l.advance() // consume 'u'
			if v2, err2 := l.scanUnicodeCodePoint(line, col); err2 == nil && v2 >= 0xDC00 && v2 <= 0xDFFF {
				combined := 0x10000 + ((v - 0xD800) << 10) + (v2 - 0xDC00)
				sb.WriteRune(rune(combined))
				return nil
			}
			l.Restore(cp)
		}
		appendWTF8(sb, v)
	default:
		sb.WriteByte(ch)
	}
	return nil
}

func (l *Lexer) scanUnicodeCodePoint(line, col uint32) (uint32, error) {
	if l.peek() == '{' {
		l.advance()
		start := l.state.pos
		for l.state.pos < len(l.src) && l.peek() != '}' {
			l.advance()
		}
		if l.peek() != '}' {
			return 0, fmt.Errorf("%w: unterminated unicode escape at line %d:%d", libcm.ErrSyntax, line, col)
		}
		hexStr := l.src[start:l.state.pos]
		l.advance() // consume '}'
		v, err := strconv.ParseUint(hexStr, 16, 32)
		if err != nil || v > 0x10FFFF {
			return 0, fmt.Errorf("%w: invalid unicode escape \\u{%s} at line %d:%d", libcm.ErrSyntax, hexStr, line, col)
		}
		return uint32(v), nil
	}
	if l.state.pos+4 > len(l.src) {
		return 0, fmt.Errorf("%w: invalid unicode escape at line %d:%d", libcm.ErrSyntax, line, col)
	}
	hexStr := l.src[l.state.pos : l.state.pos+4]
	v, err := strconv.ParseUint(hexStr, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid unicode escape \\u%s at line %d:%d", libcm.ErrSyntax, hexStr, line, col)
	}
	l.state.pos += 4
	l.state.col += 4
	return uint32(v), nil
}

func appendWTF8(sb *strings.Builder, cp uint32) {
	if cp >= 0xD800 && cp <= 0xDFFF {
		sb.WriteByte(0xE0 | byte(cp>>12))
		sb.WriteByte(0x80 | byte((cp>>6)&0x3F))
		sb.WriteByte(0x80 | byte(cp&0x3F))
		return
	}
	sb.WriteRune(rune(cp))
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
		if l.state.pos-patStart > jsregexp.MaxPatternBytes {
			return Token{}, fmt.Errorf("%w: RegExp pattern exceeds maximum length at line %d:%d", libcm.ErrSyntax, slashTok.Line, slashTok.Col)
		}
		ch := l.peek()
		if ch == '\n' || ch == '\r' ||
			(ch == 0xE2 && l.peekAt(1) == 0x80 && (l.peekAt(2) == 0xA8 || l.peekAt(2) == 0xA9)) {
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
				if l.state.pos-flagStart >= 8 {
					return Token{}, fmt.Errorf("%w: invalid RegExp flags at line %d:%d", libcm.ErrSyntax, slashTok.Line, slashTok.Col)
				}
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

func hexVal(b byte) (uint32, bool) {
	switch {
	case b >= '0' && b <= '9':
		return uint32(b - '0'), true
	case b >= 'a' && b <= 'f':
		return uint32(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return uint32(b-'A') + 10, true
	default:
		return 0, false
	}
}

var asciiIdentStart = [256]bool{
	'$': true, '_': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true, 'H': true, 'I': true, 'J': true, 'K': true, 'L': true, 'M': true,
	'N': true, 'O': true, 'P': true, 'Q': true, 'R': true, 'S': true, 'T': true, 'U': true, 'V': true, 'W': true, 'X': true, 'Y': true, 'Z': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true, 'g': true, 'h': true, 'i': true, 'j': true, 'k': true, 'l': true, 'm': true,
	'n': true, 'o': true, 'p': true, 'q': true, 'r': true, 's': true, 't': true, 'u': true, 'v': true, 'w': true, 'x': true, 'y': true, 'z': true,
}

var asciiIdentPart = [256]bool{
	'$': true, '_': true,
	'0': true, '1': true, '2': true, '3': true, '4': true, '5': true, '6': true, '7': true, '8': true, '9': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true, 'H': true, 'I': true, 'J': true, 'K': true, 'L': true, 'M': true,
	'N': true, 'O': true, 'P': true, 'Q': true, 'R': true, 'S': true, 'T': true, 'U': true, 'V': true, 'W': true, 'X': true, 'Y': true, 'Z': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true, 'g': true, 'h': true, 'i': true, 'j': true, 'k': true, 'l': true, 'm': true,
	'n': true, 'o': true, 'p': true, 'q': true, 'r': true, 's': true, 't': true, 'u': true, 'v': true, 'w': true, 'x': true, 'y': true, 'z': true,
}

func isIdentStart(b byte) bool {
	return asciiIdentStart[b]
}

func isIdentPart(b byte) bool {
	return asciiIdentPart[b]
}

func isUnicodeIdentStart(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return isUnicodeIDStart(r)
}

func isUnicodeIDStart(r rune) bool {
	if unicode.Is(unicode.Pattern_Syntax, r) || unicode.Is(unicode.Pattern_White_Space, r) {
		return false
	}
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_ID_Start, r)
}

func isUnicodeIDContinue(r rune) bool {
	if unicode.Is(unicode.Pattern_Syntax, r) || unicode.Is(unicode.Pattern_White_Space, r) {
		return false
	}
	return unicode.IsLetter(r) ||
		unicode.Is(unicode.Nl, r) ||
		unicode.Is(unicode.Other_ID_Start, r) ||
		unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Nd, r) ||
		unicode.Is(unicode.Pc, r) ||
		unicode.Is(unicode.Other_ID_Continue, r)
}

func isECMAIdentStartRune(r rune) bool {
	if r == '$' || r == '_' {
		return true
	}
	if r < 0x80 {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	}
	return isUnicodeIDStart(r)
}

func isECMAIdentPartRune(r rune) bool {
	if r == '$' || r == '_' || r == '\u200C' || r == '\u200D' {
		return true
	}
	if r < 0x80 {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
	}
	return isUnicodeIDContinue(r)
}
