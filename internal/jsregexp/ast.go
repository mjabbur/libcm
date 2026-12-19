package jsregexp

import "errors"

// ErrOutOfFuel is returned when matching exhausts the caller-provided fuel budget.
var ErrOutOfFuel = errors.New("regexp out of fuel")

// ErrBacktrackLimit is returned when matching exceeds internal backtrack or undo safety caps.
var ErrBacktrackLimit = errors.New("regexp backtrack limit exceeded")

const (
	maxPatternDepth       = 512
	maxCompiledInsts      = 131072
	maxBacktrackFrames    = 16384
	maxCaptureUndoEntries = 65536
)

// Flags represents validated ECMAScript RegExp flags.
type Flags struct {
	Global     bool
	IgnoreCase bool
	Multiline  bool
	DotAll     bool
	Unicode    bool
	Sticky     bool
	HasIndices bool
	Canonical  string
}

// Modifiers represents lexically scoped RegExp modifiers (i, m, s).
type Modifiers struct {
	IgnoreCase bool
	Multiline  bool
	DotAll     bool
}

// AnchorKind identifies a RegExp boundary assertion.
type AnchorKind uint8

const (
	AnchorStart AnchorKind = iota
	AnchorEnd
	AnchorWordBoundary
	AnchorNonWordBoundary
)

// BuiltinClassKind identifies \d, \D, \s, \S, \w, \W.
type BuiltinClassKind uint8

const (
	ClassDigit BuiltinClassKind = iota
	ClassNonDigit
	ClassSpace
	ClassNonSpace
	ClassWord
	ClassNonWord
)

// CodeRange is an inclusive range of code points/units [Lo, Hi].
type CodeRange struct {
	Lo uint32
	Hi uint32
}

// Pattern is the parsed ECMAScript RegExp AST.
type Pattern struct {
	Flags       Flags
	NumCaptures int
	GroupNames  []string       // 0-indexed over capture groups 1..NumCaptures ("" if unnamed); nil if no named groups
	GroupIndex  map[string]int // group name -> 1-based capture index; nil if no named groups
	Root        Node
}

// Node is a marker interface implemented by all AST nodes.
type Node interface {
	isNode()
}

// DisjunctionNode represents alt0 | alt1 | ...
type DisjunctionNode struct {
	Alts []Node
}

func (*DisjunctionNode) isNode() {}

// SeqNode represents concatenation of nodes.
type SeqNode struct {
	Items []Node
}

func (*SeqNode) isNode() {}

// EmptyNode represents an empty match (epsilon).
type EmptyNode struct{}

func (*EmptyNode) isNode() {}

// LiteralNode matches a single code point (or code unit when !unicode).
type LiteralNode struct {
	CP   uint32
	Mods Modifiers
}

func (*LiteralNode) isNode() {}

// DotNode matches '.' with lexical dotAll modifier.
type DotNode struct {
	Mods Modifiers
}

func (*DotNode) isNode() {}

// AnchorNode matches ^, $, \b, or \B.
type AnchorNode struct {
	Kind AnchorKind
	Mods Modifiers
}

func (*AnchorNode) isNode() {}

// ClassNode matches a character class [...] or [^...], or a standalone \d/\s/\w/\p{...}.
type ClassNode struct {
	Invert   bool
	Ranges   []CodeRange
	Builtins []BuiltinClassKind
	Props    []UnicodePropMatcher
	Mods     Modifiers
}

func (*ClassNode) isNode() {}

// GroupNode represents (...), (?<name>...), (?:...), or (?mods:...).
type GroupNode struct {
	CaptureIndex int    // 0 for non-capturing, >=1 for capturing
	Name         string // non-empty for (?<name>...)
	Body         Node
}

func (*GroupNode) isNode() {}

// LookaheadNode represents (?=...) or (?!...).
type LookaheadNode struct {
	Negative bool
	Body     Node
}

func (*LookaheadNode) isNode() {}

// BackrefNode represents a numeric backreference \1, \2, ...
type BackrefNode struct {
	Index int
	Mods  Modifiers
}

func (*BackrefNode) isNode() {}

// QuantifierNode represents Body{Min,Max} (Max < 0 means unbounded).
type QuantifierNode struct {
	Body   Node
	Min    uint64
	Max    int64 // -1 = infinity
	Greedy bool
}

func (*QuantifierNode) isNode() {}
