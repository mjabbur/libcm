package compiler

import (
	"fmt"
	"sort"
	"strings"
)

func (p *parser) ensureModule() *ModuleMeta {
	if p.module == nil {
		p.module = &ModuleMeta{}
	}
	return p.module
}

func (p *parser) addModuleRequest(spec string, phase ImportPhase, attrs []ImportAttribute) int {
	m := p.ensureModule()
	idx := len(m.Requests)
	m.Requests = append(m.Requests, ModuleRequest{
		Specifier:  spec,
		IsDeferred: phase == ImportPhaseDefer,
		Phase:      phase,
		Attributes: attrs,
	})
	for _, existing := range m.Dependencies {
		if existing == spec {
			return idx
		}
	}
	m.Dependencies = append(m.Dependencies, spec)
	return idx
}

// parseWithClause parses an optional ES2025 import attributes clause:
//
//	WithClause : with { } | with { WithEntries ,_opt }
//
// LineTerminators are allowed before `with` and inside `{ ... }`.
// Duplicate attribute keys (after Unicode escape decoding) are an early SyntaxError.
func (p *parser) parseWithClause() ([]ImportAttribute, error) {
	if p.cur.Kind != TokWith {
		return nil, nil
	}
	if err := p.advance(); err != nil { // consume 'with'
		return nil, err
	}
	if err := p.expect(TokLBrace); err != nil {
		return nil, err
	}
	var attrs []ImportAttribute
	var seen map[string]struct{}
	for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
		if !p.isModuleExportNameToken() {
			return nil, p.syntaxErr(fmt.Sprintf("expected import attribute key, got %q", p.cur.Lit))
		}
		key := p.cur.Lit
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[key]; dup {
			return nil, p.syntaxErr(fmt.Sprintf("duplicate import attribute key %q", key))
		}
		seen[key] = struct{}{}
		if err := p.advance(); err != nil {
			return nil, err
		}
		if err := p.expect(TokColon); err != nil {
			return nil, err
		}
		if p.cur.Kind != TokString {
			return nil, p.syntaxErr("import attribute value must be a string literal")
		}
		val := p.cur.Lit
		if err := p.advance(); err != nil {
			return nil, err
		}
		attrs = append(attrs, ImportAttribute{Key: key, Value: val})
		if p.cur.Kind == TokComma {
			if err := p.advance(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	if err := p.expect(TokRBrace); err != nil {
		return nil, err
	}
	if len(attrs) > 1 {
		sort.Slice(attrs, func(i, j int) bool {
			return attrs[i].Key < attrs[j].Key
		})
	}
	return attrs, nil
}

// isModuleNameToken returns true if the current token is an identifier or keyword
// that can legally appear as an exported/imported module property name (e.g. `default`).
func (p *parser) isModuleNameToken() bool {
	return p.cur.Kind == TokIdent || p.cur.Kind.IsKeyword()
}

// isModuleExportNameToken returns true if the current token is a ModuleExportName
// (IdentifierName or StringLiteral per ES2022 arbitrary module namespace identifier names).
func (p *parser) isModuleExportNameToken() bool {
	return p.isModuleNameToken() || p.cur.Kind == TokString
}

// parseDynamicImportExpr parses `import(specifierExpr [, optionsExpr])` (OpImportDynamic),
// `import.defer(specifierExpr [, optionsExpr])` (OpImportDefer),
// `import.source(specifierExpr [, optionsExpr])` (OpImportSource),
// or `import.meta` (OpImportMeta in module mode).
func (p *parser) parseDynamicImportExpr() error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'import'
		return err
	}
	phase := ImportPhaseEval
	if p.cur.Kind == TokDot {
		if err := p.advance(); err != nil { // consume '.'
			return err
		}
		if p.cur.Kind == TokIdent && !p.cur.Escaped && p.cur.Lit == "meta" {
			if p.opts.Mode != ModeModule {
				return p.syntaxErr("'import.meta' may only be used in a module")
			}
			if err := p.advance(); err != nil { // consume 'meta'
				return err
			}
			p.fn.emitOp(OpImportMeta, line)
			return nil
		}
		if p.cur.Kind == TokIdent && !p.cur.Escaped && p.cur.Lit == "defer" {
			phase = ImportPhaseDefer
			if err := p.advance(); err != nil { // consume 'defer'
				return err
			}
		} else if p.cur.Kind == TokIdent && !p.cur.Escaped && p.cur.Lit == "source" {
			phase = ImportPhaseSource
			if err := p.advance(); err != nil { // consume 'source'
				return err
			}
		} else {
			return p.syntaxErr("expected 'meta', 'defer', or 'source' after 'import.'")
		}
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseAssignExpr(true); err != nil {
		return err
	}
	hasOpts := false
	if p.cur.Kind == TokComma {
		if err := p.advance(); err != nil {
			return err
		}
		// Optional second argument (import options/attributes); evaluated left-to-right and passed on stack.
		if p.cur.Kind != TokRParen {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			hasOpts = true
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
			}
		}
	}
	if err := p.expect(TokRParen); err != nil {
		return err
	}
	if !hasOpts {
		p.fn.emitOp(OpPushUndef, line)
	}
	switch phase {
	case ImportPhaseDefer:
		p.fn.emitOp(OpImportDefer, line)
	case ImportPhaseSource:
		p.fn.emitOp(OpImportSource, line)
	default:
		p.fn.emitOp(OpImportDynamic, line)
	}
	return nil
}

// parseImportDecl parses static ES `import` declarations while preserving
// TypeScript `import type ...` erasure.
func (p *parser) parseImportDecl() error {
	if p.fn.parent != nil || p.curScopeID != 0 || p.stmtDepth != 1 {
		return p.syntaxErr("'import' declarations may only appear at the top level")
	}
	if err := p.advance(); err != nil { // consume 'import'
		return err
	}

	// Erase `import type ...` (TypeScript type-only import).
	if p.isContextual("type") && !p.cur.LineTerminatorBefore {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		// Distinguish `import type from "m"` (default import named `type`)
		// from `import type { A } from "m"` / `import type Foo from "m"` / `import type * as ns from "m"`.
		isTypeOnly := p.cur.Kind == TokLBrace || p.cur.Kind == TokStar ||
			(p.cur.Kind == TokIdent && (p.cur.Escaped || p.cur.Lit != "from"))
		if isTypeOnly {
			for p.cur.Kind != TokEOF && p.cur.Kind != TokSemi {
				if p.cur.Kind == TokLBrace {
					if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
						return err
					}
					continue
				}
				if p.isContextual("from") {
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind != TokString {
						return p.syntaxErr("expected module specifier string in 'import type'")
					}
					if err := p.advance(); err != nil {
						return err
					}
					if _, err := p.parseWithClause(); err != nil {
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
		p.restore(cp)
	}

	if p.opts.Mode == ModeScript {
		return p.syntaxErr("'import' declarations may only appear in modules")
	}

	// `import defer * as ns from "spec" [with {...}];`
	// Distinguish `import defer from "m"` / `import defer, ...` (default import named `defer`)
	// from `import defer * as ns from "m"` and reject `import defer x` / `import defer { a }`.
	phase := ImportPhaseEval
	if p.isContextual("defer") {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokStar {
			phase = ImportPhaseDefer
		} else if p.isContextual("from") || p.cur.Kind == TokComma {
			p.restore(cp)
		} else {
			return p.syntaxErr("expected '* as <ident>' after 'import defer'")
		}
	}

	// `import source <ImportedBinding> from "spec" [with {...}];`
	// Exact 2-token lookahead so `import source from "m"`, `import source, ... from "m"`,
	// `import source source from "m"`, `import source from from "m"`, and LineTerminators
	// between `import`/`source`/`binding` all parse per ES262.
	if phase == ImportPhaseEval && p.isContextual("source") {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokComma {
			p.restore(cp)
		} else if p.isContextual("from") {
			afterSource := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.isContextual("from") {
				p.restore(afterSource)
				phase = ImportPhaseSource
			} else {
				p.restore(cp)
			}
		} else if p.isValidIdent() {
			phase = ImportPhaseSource
		} else {
			return p.syntaxErr("expected identifier after 'import source'")
		}
	}

	// Side-effect import: `import "spec" [with {...}];`
	if phase == ImportPhaseEval && p.cur.Kind == TokString {
		spec := p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
		attrs, err := p.parseWithClause()
		if err != nil {
			return err
		}
		reqIdx := p.addModuleRequest(spec, ImportPhaseEval, attrs)
		m := p.ensureModule()
		m.Imports = append(m.Imports, ImportEntry{
			Specifier: spec,
			Kind:      ImportSideEffect,
			ReqIdx:    reqIdx,
		})
		return p.requireSemi()
	}

	var entries []ImportEntry

	if phase == ImportPhaseSource {
		if !p.isValidIdent() {
			return p.syntaxErr("expected identifier after 'import source'")
		}
		localName := p.cur.Lit
		if isStrictBindingForbidden(localName) {
			return p.syntaxErr(fmt.Sprintf("invalid import binding %q in strict mode", localName))
		}
		if err := p.advance(); err != nil {
			return err
		}
		entries = append(entries, ImportEntry{
			Kind:      ImportSource,
			LocalName: localName,
		})
	} else {
		// Optional default import: `import defaultName ...`
		if phase == ImportPhaseEval && p.cur.Kind == TokIdent {
			localName := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			entries = append(entries, ImportEntry{
				Kind:       ImportNamed,
				ImportName: "default",
				LocalName:  localName,
			})
			if p.cur.Kind == TokComma {
				if err := p.advance(); err != nil {
					return err
				}
			}
		}

		// Namespace import: `* as ns`
		if p.cur.Kind == TokStar {
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isContextual("as") {
				return p.syntaxErr("expected 'as' after '*' in import declaration")
			}
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isValidIdent() {
				return p.syntaxErr("expected identifier after 'as' in namespace import")
			}
			localName := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			entries = append(entries, ImportEntry{
				Kind:       ImportNamespace,
				LocalName:  localName,
				IsDeferred: phase == ImportPhaseDefer,
			})
		} else if phase == ImportPhaseEval && p.cur.Kind == TokLBrace {
			// Named imports: `{ a, b as c, type T }`
			if err := p.advance(); err != nil {
				return err
			}
			for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
				// Support inline TS `import { type Foo, bar } from "..."`
				if p.isContextual("type") {
					cp := p.checkpoint()
					if err := p.advance(); err != nil {
						return err
					}
					if p.isModuleNameToken() && !p.isContextual("as") {
						// Type-only specifier: skip optional `as Alias` and comma.
						if err := p.advance(); err != nil {
							return err
						}
						if p.isContextual("as") {
							if err := p.advance(); err != nil {
								return err
							}
							if err := p.advance(); err != nil {
								return err
							}
						}
						if p.cur.Kind == TokComma {
							if err := p.advance(); err != nil {
								return err
							}
						}
						continue
					}
					p.restore(cp)
				}

				if !p.isModuleExportNameToken() {
					return p.syntaxErr(fmt.Sprintf("expected import binding name, got %q", p.cur.Lit))
				}
				isStrName := p.cur.Kind == TokString
				impName := p.cur.Lit
				if isStrName && p.cur.HasLoneSurrogate {
					return p.syntaxErr("module export name string must not contain lone surrogates")
				}
				localName := impName
				localValidIdent := !isStrName && p.isValidIdent()
				if err := p.advance(); err != nil {
					return err
				}
				if p.isContextual("as") {
					if err := p.advance(); err != nil {
						return err
					}
					if !p.isValidIdent() {
						return p.syntaxErr("expected local identifier after 'as' in import")
					}
					localName = p.cur.Lit
					localValidIdent = true
					if err := p.advance(); err != nil {
						return err
					}
				} else if isStrName {
					return p.syntaxErr("string literal import name requires 'as' binding")
				}
				if !localValidIdent {
					return p.syntaxErr(fmt.Sprintf("unexpected reserved word %q in import binding", localName))
				}
				entries = append(entries, ImportEntry{
					Kind:       ImportNamed,
					ImportName: impName,
					LocalName:  localName,
				})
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
		}
	}

	if !p.isContextual("from") {
		return p.syntaxErr("expected 'from' in import declaration")
	}
	if err := p.advance(); err != nil {
		return err
	}
	if p.cur.Kind != TokString {
		return p.syntaxErr("expected module specifier string after 'from'")
	}
	spec := p.cur.Lit
	if err := p.advance(); err != nil {
		return err
	}
	attrs, err := p.parseWithClause()
	if err != nil {
		return err
	}

	reqIdx := p.addModuleRequest(spec, phase, attrs)
	m := p.ensureModule()
	for i := range entries {
		entries[i].Specifier = spec
		entries[i].ReqIdx = reqIdx
		if _, err := p.declareVar(entries[i].LocalName, varConst, 0); err != nil {
			return err
		}
		m.Imports = append(m.Imports, entries[i])
	}
	if len(entries) == 0 {
		// e.g. `import {} from "spec";` still has a side-effect dependency.
		m.Imports = append(m.Imports, ImportEntry{
			Specifier: spec,
			Kind:      ImportSideEffect,
			ReqIdx:    reqIdx,
		})
	}
	return p.requireSemi()
}

// parseExportDecl parses static ES `export` declarations while preserving
// TypeScript `export type ...` and `export interface ...` erasure.
func (p *parser) parseExportDecl(decs classDecorators) error {
	if p.fn.parent != nil || p.curScopeID != 0 || p.stmtDepth != 1 {
		return p.syntaxErr("'export' declarations may only appear at the top level")
	}
	if err := p.advance(); err != nil { // consume 'export'
		return err
	}

	if decs.list != "" && (p.opts.Mode != ModeModule || (p.cur.Kind != TokClass && p.cur.Kind != TokDefault)) {
		return p.syntaxErr("expected class after decorated export")
	}

	// TypeScript erasure: `export interface ...`
	if p.isContextual("interface") && !p.cur.LineTerminatorBefore {
		return p.skipInterfaceDecl()
	}
	// TypeScript erasure: `export type ...`
	if p.isContextual("type") && !p.cur.LineTerminatorBefore {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokLBrace || p.cur.Kind == TokStar {
			for p.cur.Kind != TokEOF && p.cur.Kind != TokSemi {
				if p.cur.Kind == TokLBrace {
					if err := p.skipBalanced(TokLBrace, TokRBrace); err != nil {
						return err
					}
					continue
				}
				if p.isContextual("from") {
					if err := p.advance(); err != nil {
						return err
					}
					if p.cur.Kind != TokString {
						return p.syntaxErr("expected module specifier string in 'export type'")
					}
					if err := p.advance(); err != nil {
						return err
					}
					if _, err := p.parseWithClause(); err != nil {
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

	if p.opts.Mode != ModeModule {
		return p.syntaxErr("'export' declarations may only appear in modules")
	}

	m := p.ensureModule()

	// `export default ...`
	if p.cur.Kind == TokDefault {
		return p.parseExportDefault(decs)
	}

	// `export * [as ns] from "spec";`
	if p.cur.Kind == TokStar {
		if err := p.advance(); err != nil {
			return err
		}
		var nsName string
		hasNSName := false
		if p.isContextual("as") {
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isModuleExportNameToken() {
				return p.syntaxErr("expected identifier after 'as' in 'export * as'")
			}
			if p.cur.Kind == TokString && p.cur.HasLoneSurrogate {
				return p.syntaxErr("module export name string must not contain lone surrogates")
			}
			nsName = p.cur.Lit
			hasNSName = true
			if err := p.advance(); err != nil {
				return err
			}
		}
		if !p.isContextual("from") {
			return p.syntaxErr("expected 'from' in 'export *'")
		}
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind != TokString {
			return p.syntaxErr("expected module specifier string after 'from'")
		}
		spec := p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
		attrs, err := p.parseWithClause()
		if err != nil {
			return err
		}
		reqIdx := p.addModuleRequest(spec, ImportPhaseEval, attrs)
		if hasNSName {
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportStarAs,
				ExportName: nsName,
				Specifier:  spec,
				ReqIdx:     reqIdx,
			})
		} else {
			m.Exports = append(m.Exports, ExportEntry{
				Kind:      ExportStar,
				Specifier: spec,
				ReqIdx:    reqIdx,
			})
		}
		return p.requireSemi()
	}

	// `export { a, b as c } [from "spec"];`
	if p.cur.Kind == TokLBrace {
		if err := p.advance(); err != nil {
			return err
		}
		type rawSpec struct {
			local           string
			export          string
			localValidIdent bool
		}
		var specs []rawSpec
		for p.cur.Kind != TokRBrace && p.cur.Kind != TokEOF {
			// Inline TS `export { type Foo, bar }`
			if p.isContextual("type") {
				cp := p.checkpoint()
				if err := p.advance(); err != nil {
					return err
				}
				if p.isModuleNameToken() && !p.isContextual("as") {
					if err := p.advance(); err != nil {
						return err
					}
					if p.isContextual("as") {
						if err := p.advance(); err != nil {
							return err
						}
						if err := p.advance(); err != nil {
							return err
						}
					}
					if p.cur.Kind == TokComma {
						if err := p.advance(); err != nil {
							return err
						}
					}
					continue
				}
				p.restore(cp)
			}
			if !p.isModuleExportNameToken() {
				return p.syntaxErr(fmt.Sprintf("expected export name, got %q", p.cur.Lit))
			}
			isLocalStr := p.cur.Kind == TokString
			localName := p.cur.Lit
			if isLocalStr && p.cur.HasLoneSurrogate {
				return p.syntaxErr("module export name string must not contain lone surrogates")
			}
			exportName := localName
			localValidIdent := !isLocalStr && p.isValidIdent()
			if err := p.advance(); err != nil {
				return err
			}
			if p.isContextual("as") {
				if err := p.advance(); err != nil {
					return err
				}
				if !p.isModuleExportNameToken() {
					return p.syntaxErr("expected export alias after 'as'")
				}
				if p.cur.Kind == TokString && p.cur.HasLoneSurrogate {
					return p.syntaxErr("module export name string must not contain lone surrogates")
				}
				exportName = p.cur.Lit
				if err := p.advance(); err != nil {
					return err
				}
			}
			specs = append(specs, rawSpec{local: localName, export: exportName, localValidIdent: localValidIdent})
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
		if p.isContextual("from") {
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind != TokString {
				return p.syntaxErr("expected module specifier string after 'from'")
			}
			spec := p.cur.Lit
			if err := p.advance(); err != nil {
				return err
			}
			attrs, err := p.parseWithClause()
			if err != nil {
				return err
			}
			reqIdx := p.addModuleRequest(spec, ImportPhaseEval, attrs)
			for _, sp := range specs {
				m.Exports = append(m.Exports, ExportEntry{
					Kind:       ExportReexport,
					ExportName: sp.export,
					ImportName: sp.local,
					Specifier:  spec,
					ReqIdx:     reqIdx,
				})
			}
		} else {
			for _, sp := range specs {
				if !sp.localValidIdent {
					return p.syntaxErr(fmt.Sprintf("unexpected reserved word %q in export", sp.local))
				}
				m.Exports = append(m.Exports, ExportEntry{
					Kind:       ExportLocal,
					ExportName: sp.export,
					LocalName:  sp.local,
					ReqIdx:     -1,
				})
			}
		}
		return p.requireSemi()
	}

	// Exported declaration: `export const/let/var/function/async function/class ...`
	prevLen := len(p.fn.scopes[0].declOrder)
	switch p.cur.Kind {
	case TokConst, TokLet, TokVar:
		if err := p.parseVarDeclStmt(); err != nil {
			return err
		}
	case TokFunction:
		if err := p.parseFuncDecl(false, p.cur.Pos); err != nil {
			return err
		}
	case TokClass, TokAt:
		var err error
		decs, err = p.parseExportClassDecorators(decs)
		if err != nil {
			return err
		}
		if err := p.parseClassDeclDecorated(decs); err != nil {
			return err
		}
	case TokIdent:
		if p.isContextual("async") {
			asyncStart := p.cur.Pos
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
				if err := p.parseFuncDecl(true, asyncStart); err != nil {
					return err
				}
				break
			}
			p.restore(cp)
		}
		if p.cur.Lit == "abstract" {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokClass && !p.cur.LineTerminatorBefore {
				if err := p.parseClassDecl(); err != nil {
					return err
				}
				break
			}
			p.restore(cp)
		}
		return p.syntaxErr(fmt.Sprintf("unexpected token %q after 'export'", p.cur.Lit))
	default:
		return p.syntaxErr(fmt.Sprintf("unexpected token %q after 'export'", p.cur.Lit))
	}

	for _, d := range p.fn.scopes[0].declOrder[prevLen:] {
		if strings.HasPrefix(d.name, "$tmp") || strings.HasPrefix(d.name, "\x00") {
			continue
		}
		m.Exports = append(m.Exports, ExportEntry{
			Kind:       ExportLocal,
			ExportName: d.name,
			LocalName:  d.name,
		})
	}
	return nil
}

func (p *parser) parseExportDefault(decs classDecorators) error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'default'
		return err
	}
	m := p.ensureModule()

	var err error
	decs, err = p.parseExportClassDecorators(decs)
	if err != nil {
		return err
	}

	// `export default function [name](...) { ... }` or `export default function* [name](...)`
	if p.cur.Kind == TokFunction {
		fnStart := p.cur.Pos
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokStar {
			if err := p.advance(); err != nil {
				return err
			}
		}
		isNamed := p.cur.Kind == TokIdent
		fnName := p.cur.Lit
		p.restore(cp)
		if isNamed {
			if err := p.parseFuncDecl(false, fnStart); err != nil {
				return err
			}
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportLocal,
				ExportName: "default",
				LocalName:  fnName,
			})
			return nil
		}
		if err := p.parseAnonDefaultFuncDecl(false, fnStart, line); err != nil {
			return err
		}
		m.Exports = append(m.Exports, ExportEntry{
			Kind:       ExportLocal,
			ExportName: "default",
			LocalName:  "*default*",
		})
		return nil
	}

	// `export default async function [name](...) { ... }`
	if p.cur.Kind == TokIdent && p.cur.Lit == "async" {
		asyncStart := p.cur.Pos
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokStar {
				if err := p.advance(); err != nil {
					return err
				}
			}
			isNamed := p.cur.Kind == TokIdent
			fnName := p.cur.Lit
			p.restore(cp)
			if err := p.advance(); err != nil { // consume 'async'
				return err
			}
			if isNamed {
				if err := p.parseFuncDecl(true, asyncStart); err != nil {
					return err
				}
				m.Exports = append(m.Exports, ExportEntry{
					Kind:       ExportLocal,
					ExportName: "default",
					LocalName:  fnName,
				})
				return nil
			}
			if err := p.parseAnonDefaultFuncDecl(true, asyncStart, line); err != nil {
				return err
			}
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportLocal,
				ExportName: "default",
				LocalName:  "*default*",
			})
			return nil
		}
		p.restore(cp)
	}

	// `export default class [Name] { ... }`
	if p.cur.Kind == TokClass {
		cp := p.checkpoint()
		if err := p.advance(); err != nil {
			return err
		}
		isNamed := p.cur.Kind == TokIdent && p.cur.Lit != "extends"
		clsName := p.cur.Lit
		p.restore(cp)
		if isNamed {
			if err := p.parseClassDeclDecorated(decs); err != nil {
				return err
			}
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportLocal,
				ExportName: "default",
				LocalName:  clsName,
			})
			return nil
		}
		decl, err := p.declareVar("*default*", varConst, 0)
		if err != nil {
			return err
		}
		if err := p.parseClassExprDecorated(decs, "default"); err != nil {
			p.pendingClassName = ""
			return err
		}
		if err := p.emitInitName("*default*", 0, decl, line); err != nil {
			return err
		}
		m.Exports = append(m.Exports, ExportEntry{
			Kind:       ExportLocal,
			ExportName: "default",
			LocalName:  "*default*",
		})
		return nil
	}

	// `export default <AssignExpr>;`
	decl, err := p.declareVar("*default*", varConst, 0)
	if err != nil {
		return err
	}
	prevCodeLen := len(p.fn.Code)
	p.pendingClassName = "default"
	if err := p.parseAssignExpr(true); err != nil {
		p.pendingClassName = ""
		return err
	}
	p.pendingClassName = ""
	// SetFunctionName(value, "default") for anonymous function/arrow definitions.
	if len(p.fn.Code) == prevCodeLen+3 && Opcode(p.fn.Code[prevCodeLen]) == OpNewClosure {
		childIdx := readU16(p.fn.Code, prevCodeLen+1)
		if int(childIdx) < len(p.fn.ChildFuncs) && p.fn.ChildFuncs[childIdx].Name == "" {
			p.fn.ChildFuncs[childIdx].Name = "default"
		}
	}
	if err := p.emitInitName("*default*", 0, decl, line); err != nil {
		return err
	}
	m.Exports = append(m.Exports, ExportEntry{
		Kind:       ExportLocal,
		ExportName: "default",
		LocalName:  "*default*",
	})
	return p.requireSemi()
}

// parseAnonDefaultFuncDecl compiles hoisted anonymous `export default [async] function[*] (...) { ... }`
// with function name "default" and hoisted module binding "*default*".
func (p *parser) parseAnonDefaultFuncDecl(isAsync bool, startPos int, line uint32) error {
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
	if _, err := p.declareVar("*default*", varFunc, 0); err != nil {
		return err
	}
	childIdx, err := p.parseFuncBody("default", isAsync, isGen, false)
	if err != nil {
		return err
	}
	p.fn.ChildFuncs[childIdx].SourceText = p.sourceSlice(startPos, p.prevEnd)
	sc := p.fn.scopes[0]
	sc.hasHoisted = true
	p.fn.hoistedFuncs = append(p.fn.hoistedFuncs, hoistedFunc{
		scopeID:  0,
		entryPC:  sc.entryPC,
		childIdx: childIdx,
		name:     "*default*",
		line:     line,
	})
	return nil
}
