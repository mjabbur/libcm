package compiler

import (
	"fmt"
	"strings"
)

func (p *parser) ensureModule() *ModuleMeta {
	if p.module == nil {
		p.module = &ModuleMeta{}
	}
	return p.module
}

func (p *parser) addModuleDep(spec string) {
	m := p.ensureModule()
	for _, existing := range m.Dependencies {
		if existing == spec {
			return
		}
	}
	m.Dependencies = append(m.Dependencies, spec)
}

// isKeywordOrIdent returns true if the current token is an identifier or keyword
// that can legally appear as an exported/imported module property name (e.g. `default`).
func (p *parser) isModuleNameToken() bool {
	if p.cur.Kind == TokIdent {
		return true
	}
	return p.cur.Kind >= TokBreak && p.cur.Kind <= TokYield
}

// parseDynamicImportExpr parses `import(specifierExpr)` and emits OpImportDynamic.
func (p *parser) parseDynamicImportExpr() error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'import'
		return err
	}
	if err := p.expect(TokLParen); err != nil {
		return err
	}
	if err := p.parseAssignExpr(true); err != nil {
		return err
	}
	if p.cur.Kind == TokComma {
		if err := p.advance(); err != nil {
			return err
		}
		// Optional second argument (import options/attributes); evaluate and discard if present.
		if p.cur.Kind != TokRParen {
			if err := p.parseAssignExpr(true); err != nil {
				return err
			}
			p.fn.emitOp(OpPop, p.cur.Line)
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
	p.fn.emitOp(OpImportDynamic, line)
	return nil
}

// parseImportDecl parses static ES `import` declarations while preserving
// TypeScript `import type ...` erasure.
func (p *parser) parseImportDecl() error {
	if p.fn.parent != nil || p.curScopeID != 0 {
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

	// Side-effect import: `import "spec";`
	if p.cur.Kind == TokString {
		spec := p.cur.Lit
		if err := p.advance(); err != nil {
			return err
		}
		p.addModuleDep(spec)
		m := p.ensureModule()
		m.Imports = append(m.Imports, ImportEntry{
			Specifier: spec,
			Kind:      ImportSideEffect,
		})
		return p.consumeOptionalSemi()
	}

	var entries []ImportEntry

	// Optional default import: `import defaultName ...`
	if p.cur.Kind == TokIdent {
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
			Kind:      ImportNamespace,
			LocalName: localName,
		})
	} else if p.cur.Kind == TokLBrace {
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

			if !p.isModuleNameToken() {
				return p.syntaxErr(fmt.Sprintf("expected import binding name, got %q", p.cur.Lit))
			}
			impName := p.cur.Lit
			localName := impName
			localValidIdent := p.isValidIdent()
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

	p.addModuleDep(spec)
	m := p.ensureModule()
	for i := range entries {
		entries[i].Specifier = spec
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
		})
	}
	return p.consumeOptionalSemi()
}

// parseExportDecl parses static ES `export` declarations while preserving
// TypeScript `export type ...` and `export interface ...` erasure.
func (p *parser) parseExportDecl() error {
	if p.fn.parent != nil || p.curScopeID != 0 {
		return p.syntaxErr("'export' declarations may only appear at the top level")
	}
	if err := p.advance(); err != nil { // consume 'export'
		return err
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

	m := p.ensureModule()

	// `export default ...`
	if p.cur.Kind == TokDefault {
		return p.parseExportDefault()
	}

	// `export * [as ns] from "spec";`
	if p.cur.Kind == TokStar {
		if err := p.advance(); err != nil {
			return err
		}
		var nsName string
		if p.isContextual("as") {
			if err := p.advance(); err != nil {
				return err
			}
			if !p.isModuleNameToken() {
				return p.syntaxErr("expected identifier after 'as' in 'export * as'")
			}
			nsName = p.cur.Lit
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
		p.addModuleDep(spec)
		if nsName != "" {
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportStarAs,
				ExportName: nsName,
				Specifier:  spec,
			})
		} else {
			m.Exports = append(m.Exports, ExportEntry{
				Kind:      ExportStar,
				Specifier: spec,
			})
		}
		return p.consumeOptionalSemi()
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
			if !p.isModuleNameToken() {
				return p.syntaxErr(fmt.Sprintf("expected export name, got %q", p.cur.Lit))
			}
			localName := p.cur.Lit
			exportName := localName
			localValidIdent := p.isValidIdent()
			if err := p.advance(); err != nil {
				return err
			}
			if p.isContextual("as") {
				if err := p.advance(); err != nil {
					return err
				}
				if !p.isModuleNameToken() {
					return p.syntaxErr("expected export alias after 'as'")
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
			p.addModuleDep(spec)
			for _, sp := range specs {
				m.Exports = append(m.Exports, ExportEntry{
					Kind:       ExportReexport,
					ExportName: sp.export,
					ImportName: sp.local,
					Specifier:  spec,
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
				})
			}
		}
		return p.consumeOptionalSemi()
	}

	// Exported declaration: `export const/let/var/function/async function/class ...`
	prevLen := len(p.fn.scopes[0].declOrder)
	switch p.cur.Kind {
	case TokConst, TokLet, TokVar:
		if err := p.parseVarDeclStmt(); err != nil {
			return err
		}
	case TokFunction:
		if err := p.parseFuncDecl(false); err != nil {
			return err
		}
	case TokClass:
		if err := p.parseClassDecl(); err != nil {
			return err
		}
	case TokIdent:
		if p.isContextual("async") {
			cp := p.checkpoint()
			if err := p.advance(); err != nil {
				return err
			}
			if p.cur.Kind == TokFunction && !p.cur.LineTerminatorBefore {
				if err := p.parseFuncDecl(true); err != nil {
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

func (p *parser) parseExportDefault() error {
	line := p.cur.Line
	if err := p.advance(); err != nil { // consume 'default'
		return err
	}
	m := p.ensureModule()

	// `export default function [name](...) { ... }` or `export default function* [name](...)`
	if p.cur.Kind == TokFunction {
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
			if err := p.parseFuncDecl(false); err != nil {
				return err
			}
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportLocal,
				ExportName: "default",
				LocalName:  fnName,
			})
			return nil
		}
		decl, err := p.declareVar("*default*", varConst, 0)
		if err != nil {
			return err
		}
		if err := p.parseFuncExpr(false); err != nil {
			return err
		}
		p.emitInitName("*default*", 0, decl, line)
		m.Exports = append(m.Exports, ExportEntry{
			Kind:       ExportLocal,
			ExportName: "default",
			LocalName:  "*default*",
		})
		return p.consumeOptionalSemi()
	}

	// `export default async function [name](...) { ... }`
	if p.cur.Kind == TokIdent && p.cur.Lit == "async" {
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
				if err := p.parseFuncDecl(true); err != nil {
					return err
				}
				m.Exports = append(m.Exports, ExportEntry{
					Kind:       ExportLocal,
					ExportName: "default",
					LocalName:  fnName,
				})
				return nil
			}
			decl, err := p.declareVar("*default*", varConst, 0)
			if err != nil {
				return err
			}
			if err := p.parseFuncExpr(true); err != nil {
				return err
			}
			p.emitInitName("*default*", 0, decl, line)
			m.Exports = append(m.Exports, ExportEntry{
				Kind:       ExportLocal,
				ExportName: "default",
				LocalName:  "*default*",
			})
			return p.consumeOptionalSemi()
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
			if err := p.parseClassDecl(); err != nil {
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
		if err := p.parseClassExpr(); err != nil {
			return err
		}
		p.emitInitName("*default*", 0, decl, line)
		m.Exports = append(m.Exports, ExportEntry{
			Kind:       ExportLocal,
			ExportName: "default",
			LocalName:  "*default*",
		})
		return p.consumeOptionalSemi()
	}

	// `export default <AssignExpr>;`
	decl, err := p.declareVar("*default*", varConst, 0)
	if err != nil {
		return err
	}
	if err := p.parseAssignExpr(true); err != nil {
		return err
	}
	p.emitInitName("*default*", 0, decl, line)
	m.Exports = append(m.Exports, ExportEntry{
		Kind:       ExportLocal,
		ExportName: "default",
		LocalName:  "*default*",
	})
	return p.consumeOptionalSemi()
}
