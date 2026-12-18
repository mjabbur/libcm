// Package test262 implements an opt-in, filtered ECMAScript Test262 conformance
// runner for the libcm VM.
//
// The package is a pure-Go, dependency-free harness: the Test262 YAML
// frontmatter reader below is a minimal, purpose-built subset parser (Go
// stdlib only) rather than a general YAML implementation. It understands
// exactly the shapes Test262 test files use:
//
//	/*---
//	description: plain scalar
//	esid: sec-some-clause
//	flags: [onlyStrict, async]
//	features: [Symbol.toPrimitive]
//	includes: [propertyHelper.js]
//	info: |
//	  multi-line block scalar
//	negative:
//	  phase: parse
//	  type: SyntaxError
//	---*/
//
// Everything the runner does not consume (info, esid, author, locale, timezone,
// ...) is parsed structurally and discarded so that unknown keys never break
// discovery.
package test262

import (
	"fmt"
	"slices"
	"strings"
)

const (
	frontmatterOpen  = "/*---"
	frontmatterClose = "---*/"
)

// NegativeSpec mirrors the Test262 `negative` frontmatter block.
//
// Phase is one of "parse", "resolution" or "runtime". Type is the expected
// error constructor name (e.g. "SyntaxError", "TypeError", "RangeError").
type NegativeSpec struct {
	Phase string `json:"phase"`
	Type  string `json:"type"`
}

// Frontmatter is the parsed subset of Test262 YAML frontmatter the runner needs.
//
// Unknown keys are ignored by design: Test262 evolves (esid, es6id, author,
// locale, timezone, ...) and a strict parser would break on every upstream
// change.
type Frontmatter struct {
	Description string        `json:"description,omitempty"`
	ESID        string        `json:"esid,omitempty"`
	Flags       []string      `json:"flags,omitempty"`
	Features    []string      `json:"features,omitempty"`
	Includes    []string      `json:"includes,omitempty"`
	Negative    *NegativeSpec `json:"negative,omitempty"`

	// Present reports whether a /*--- ... ---*/ block was found at all.
	Present bool `json:"present"`
}

// HasFlag reports whether the test declares the given Test262 flag.
func (f Frontmatter) HasFlag(flag string) bool { return slices.Contains(f.Flags, flag) }

// HasFeature reports whether the test declares the given Test262 feature.
func (f Frontmatter) HasFeature(feature string) bool { return slices.Contains(f.Features, feature) }

// SplitFrontmatter returns the raw YAML text found between the leading /*---
// marker and the ---*/ terminator, plus the remaining test source that follows
// the terminator.
//
// ok is false when the source carries no frontmatter block (or an unterminated
// one); body is then the unmodified source.
func SplitFrontmatter(src string) (yaml string, body string, ok bool) {
	start := strings.Index(src, frontmatterOpen)
	if start < 0 {
		return "", src, false
	}
	rest := src[start+len(frontmatterOpen):]
	end := strings.Index(rest, frontmatterClose)
	if end < 0 {
		return "", src, false
	}
	return rest[:end], rest[end+len(frontmatterClose):], true
}

// ParseTest splits src into its parsed frontmatter and its executable body.
//
// A missing or malformed frontmatter block is an error: every file under a
// Test262 `test/` tree is required to carry one, so a missing block is a
// discovery defect that should surface in the baseline report rather than be
// silently executed.
func ParseTest(src string) (Frontmatter, string, error) {
	raw, body, ok := SplitFrontmatter(src)
	if !ok {
		return Frontmatter{}, src, fmt.Errorf("test262: missing /*--- frontmatter ---*/ block")
	}
	doc, err := parseYAMLSubset(raw)
	if err != nil {
		return Frontmatter{}, body, err
	}
	fm := Frontmatter{Present: true}
	if v, ok := doc["description"]; ok {
		fm.Description = v.scalar
	}
	if v, ok := doc["esid"]; ok {
		fm.ESID = v.scalar
	}
	if v, ok := doc["flags"]; ok {
		fm.Flags = v.seq
	}
	if v, ok := doc["features"]; ok {
		fm.Features = v.seq
	}
	if v, ok := doc["includes"]; ok {
		fm.Includes = v.seq
	}
	// Only a non-empty mapping is a negative declaration. A bare `negative:`
	// with no body (or a comment-only body) is treated as absent rather than
	// as a runtime negative expecting `Error`.
	if v, ok := doc["negative"]; ok && len(v.fields) > 0 {
		neg := &NegativeSpec{Phase: v.fields["phase"], Type: v.fields["type"]}
		if neg.Phase == "" {
			neg.Phase = "runtime"
		}
		fm.Negative = neg
	}
	return fm, body, nil
}

// yamlValue is a single decoded frontmatter entry. Exactly one of the three
// shapes is populated: scalar, sequence (flow list) or mapping (nested keys).
type yamlValue struct {
	scalar string
	seq    []string
	fields map[string]string
}

// parseYAMLSubset decodes the small YAML subset used by Test262 frontmatter.
//
// Supported forms:
//   - `key: scalar`
//   - `key: "quoted"` / `key: 'quoted'`
//   - `key: [a, b, c]` including flow sequences split across several lines
//   - `key: |` / `key: >` block scalars (joined into a single scalar)
//   - nested mappings introduced by a bare `key:` line, as used by `negative:`
func parseYAMLSubset(text string) (map[string]yamlValue, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	normalizeFrontmatterIndent(lines)
	out := make(map[string]yamlValue, 8)

	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], " \t")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indentOf(line) != 0 {
			return nil, fmt.Errorf("test262: unexpected indentation in frontmatter near %q", trimmed)
		}
		key, raw, ok := splitKey(trimmed)
		if !ok {
			return nil, fmt.Errorf("test262: malformed frontmatter line %q", trimmed)
		}

		switch {
		case raw == "":
			// A bare `key:` may be:
			//   - a genuinely empty value (`features:` then the next key),
			//   - an indented block mapping (`negative:\n  phase: runtime`),
			//   - a block-style sequence (`features:\n  - Symbol.iterator`,
			//     indented or at the parent's indentation), or
			//   - a blank / comment-only block.
			//
			// Every one of these shapes occurs in the corpus and all must
			// degrade to an empty value rather than aborting discovery. An
			// empty nested mapping/sequence reads back as a nil slice/map.
			if items, consumed, ok := parseBlockSequence(lines[i+1:]); ok {
				out[key] = yamlValue{seq: items}
				i += consumed
				continue
			}
			// Locate the first significant line after the key, skipping blank
			// and comment lines, to decide whether an indented block follows.
			lead := 0
			for i+1+lead < len(lines) {
				t := strings.TrimSpace(lines[i+1+lead])
				if t == "" || strings.HasPrefix(t, "#") {
					lead++
					continue
				}
				break
			}
			if i+1+lead < len(lines) && indentOf(lines[i+1+lead]) > 0 {
				fields, consumed := parseNestedMapping(lines[i+1+lead:])
				if consumed == 0 {
					// Indented content that is neither a mapping nor a
					// sequence (a comment-only block, say). Consume it so the
					// outer loop does not trip over the indentation, and keep
					// the key as an empty value.
					i += lead + skipIndentedBlock(lines[i+1+lead:])
					out[key] = yamlValue{}
					continue
				}
				out[key] = yamlValue{fields: fields}
				i += lead + consumed
				continue
			}
			out[key] = yamlValue{}
		case strings.HasPrefix(raw, "["):
			seq, consumed := collectFlowSequence(raw, lines[i+1:])
			out[key] = yamlValue{seq: seq}
			i += consumed
		case isBlockScalarHeader(raw):
			block, consumed := collectBlockScalar(lines[i+1:])
			if raw[0] == '>' {
				block = strings.Join(strings.Fields(block), " ")
			}
			out[key] = yamlValue{scalar: block}
			i += consumed
		default:
			out[key] = yamlValue{scalar: unquoteScalar(raw)}
		}
	}
	return out, nil
}

// splitKey splits `key: value` at the first colon that terminates the key.
func splitKey(line string) (key, value string, ok bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:idx])
	if key == "" || strings.ContainsAny(key, " \t") {
		return "", "", false
	}
	return key, strings.TrimSpace(line[idx+1:]), true
}

func isBlockScalarHeader(raw string) bool {
	if raw == "" {
		return false
	}
	if raw[0] != '|' && raw[0] != '>' {
		return false
	}
	rest := strings.TrimSpace(raw[1:])
	return rest == "" || rest == "-" || rest == "+"
}

// collectFlowSequence accumulates a `[...]` sequence that may span lines.
// It returns the items and the number of continuation lines consumed.
func collectFlowSequence(first string, rest []string) ([]string, int) {
	buf := first
	consumed := 0
	for !strings.Contains(buf, "]") && consumed < len(rest) {
		buf += "\n" + rest[consumed]
		consumed++
	}
	open := strings.IndexByte(buf, '[')
	closeIdx := strings.LastIndexByte(buf, ']')
	if open < 0 {
		return nil, consumed
	}
	inner := buf[open+1:]
	if closeIdx > open {
		inner = buf[open+1 : closeIdx]
	}
	var items []string
	for _, part := range strings.Split(inner, ",") {
		item := unquoteScalar(strings.TrimSpace(part))
		if item == "" {
			continue
		}
		items = append(items, item)
	}
	return items, consumed
}

// collectBlockScalar consumes the indented body of a `|` or `>` scalar.
func collectBlockScalar(rest []string) (string, int) {
	var b strings.Builder
	consumed := 0
	for _, line := range rest {
		if strings.TrimSpace(line) == "" {
			b.WriteString("\n")
			consumed++
			continue
		}
		if indentOf(line) == 0 {
			break
		}
		b.WriteString(strings.TrimSpace(line))
		b.WriteString("\n")
		consumed++
	}
	return strings.TrimSpace(b.String()), consumed
}

// parseBlockSequence decodes a block-style YAML sequence, which the corpus
// writes either indented under its key or at the parent's indentation:
//
//	features:
//	  - Symbol.iterator
//	  - generators
//
// It reports ok only when at least one `- item` entry was found, so callers
// can fall back to nested-mapping parsing. `consumed` counts every line it
// consumed, including blank and comment lines interleaved with the entries.
func parseBlockSequence(rest []string) (items []string, consumed int, ok bool) {
	for _, line := range rest {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			consumed++
			continue
		}
		if !isSequenceEntry(trimmed) {
			break
		}
		if item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-")); item != "" {
			items = append(items, unquoteScalar(item))
		}
		consumed++
	}
	if len(items) == 0 {
		return nil, 0, false
	}
	return items, consumed, true
}

// isSequenceEntry reports whether a trimmed line is a block-sequence item.
func isSequenceEntry(trimmed string) bool {
	if trimmed == "-" {
		return true
	}
	return strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "-\t")
}

// skipIndentedBlock consumes an indented block that could not be decoded as a
// mapping or sequence (for example a comment-only body), so the outer parser
// resumes at the next top-level key. Blank and comment lines before that key
// are consumed too; the outer loop would skip them anyway.
func skipIndentedBlock(rest []string) int {
	consumed := 0
	for _, line := range rest {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			consumed++
			continue
		}
		if indentOf(line) == 0 {
			break
		}
		consumed++
	}
	return consumed
}

// parseNestedMapping decodes the indented `key: value` lines of a nested map.
// Blank and comment lines inside the block are skipped so a comment between
// two fields does not truncate the mapping.
func parseNestedMapping(rest []string) (map[string]string, int) {
	fields := make(map[string]string, 4)
	consumed := 0
	for _, line := range rest {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			consumed++
			continue
		}
		if indentOf(line) == 0 {
			break
		}
		key, raw, ok := splitKey(trimmed)
		if !ok {
			break
		}
		fields[key] = unquoteScalar(raw)
		consumed++
	}
	return fields, consumed
}

// normalizeFrontmatterIndent strips common leading indentation from uniformly
// indented frontmatter blocks (e.g., Test262 files with a leading space before
// `description: >`), while still rejecting single stray indented lines.
func normalizeFrontmatterIndent(lines []string) {
	minIndent := -1
	nonEmpty := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		nonEmpty++
		ind := indentOf(line)
		if minIndent < 0 || ind < minIndent {
			minIndent = ind
		}
	}
	if minIndent <= 0 {
		return
	}
	if minIndent > 1 && nonEmpty <= 1 {
		return
	}
	for i, line := range lines {
		if len(line) <= minIndent {
			if strings.TrimSpace(line) == "" {
				lines[i] = ""
			}
			continue
		}
		if indentOf(line) >= minIndent {
			lines[i] = line[minIndent:]
		}
	}
}

func indentOf(line string) int {
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	return n
}

// unquoteScalar strips YAML quoting and applies the handful of escapes that
// appear in Test262 descriptions.
func unquoteScalar(s string) string {
	if len(s) < 2 {
		return s
	}
	switch {
	case s[0] == '\'' && s[len(s)-1] == '\'':
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	case s[0] == '"' && s[len(s)-1] == '"':
		body := s[1 : len(s)-1]
		var b strings.Builder
		b.Grow(len(body))
		for i := 0; i < len(body); i++ {
			if body[i] == '\\' && i+1 < len(body) {
				i++
				switch body[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				default:
					b.WriteByte(body[i])
				}
				continue
			}
			b.WriteByte(body[i])
		}
		return b.String()
	}
	return s
}
