---
name: codemode
description: >-
  Run compact JavaScript/TypeScript scripts via the zero-MCP `cm run` CLI (pure-Go
  `libcm` engine, `0.5.0-libcm`) with built-in `lib.*` FS/docs/grep/batch helpers,
  `lib.rw.*` Ripwire helpers (XML-legend-stripped), and `lib.git.*` read-only git
  helpers (12 KiB default cap, up to 1 MiB via `--max-output`). Use for multi-file
  reads, filtered searches, Ripwire+FS pipelines, multi-repo git status, and
  mechanical refactors without context bloat.
---

# `cm` — Zero-MCP Codemode CLI (Go `libcm`)

Run ES2023/TypeScript scripts inside an isolated pure-Go `libcm` VM (<!-- sc:cm-version -->0.5.0-libcm<!-- /sc:cm-version -->) directly from the terminal sandbox — **no MCP, no `BypassSandbox`, no `fs` global** (synchronous or `await` supported, with native TS type erasure). Always use workspace-relative paths.

```bash
# Multi-file slice formatted as raw unescaped text (default 12 KiB cap)
cm run 'return lib.text(lib.slices([{ path: "src/a.go", start: 1, end: 20 }]))'

# Ripwire 1-shot locate + exact source slices
cm run 'return lib.rw.open("session recovery", "packages/core", { top: 2 })'

# Mechanical refactor (dry-run by default; pass --apply to write staged changes)
cm run --apply 'return lib.batchReplace("src/**/*.go", "oldName", "newName")'

# Inspect local non-sensitive execution telemetry
cm stats --days 7 --json
```

Subcommands: `cm run` · `cm stats [--days N] [--json]` · `cm --version`
Run flags: `--workspace DIR` (alias `--cwd`) · `--apply` · `--verbose|-v` · `--max-output BYTES` (default `12288`, range `512`..`1048576` / <!-- sc:cm-max-cap -->1 MiB<!-- /sc:cm-max-cap -->) · `--timeout MS` (default `60000`, max `300000`).

Invalid, repeated or conflicting flags, extra positionals, flags after the script, and out-of-range values are rejected with exit 2; values are not silently clamped. `-` remains supported for stdin. Calls from Vibe must pass an absolute canonical `--workspace DIR` and keep `--max-output` within `512..32768`; the environment fallback without the flag remains only for Antigravity compatibility.

## Task → Best Helper (Replaces)

| Task | Best Helper | Replaces |
| --- | --- | --- |
| Map an unfamiliar codebase once | `lib.rw.orient(dir)` | `lib.tree` + manual file guessing |
| Find & read code for a task in 1 shot | `lib.rw.open(task, dir, { top: 3 })` | `grep` + multiple `read_file` calls |
| Inspect symbol body / callers / blast radius | `lib.rw.inspect(sym, dir)` / `lib.rw.blast(sym, dir)` | Ad-hoc `grepSummary` for symbol name |
| Trace path between 2+ symbols | `lib.rw.connect([symA, symB], dir)` | Reading intermediate files manually |
| Quality-delta & edit-check gate | `lib.rw.check(dir, symbols)` / `lib.rw.multiCheck(dirs)` | Raw `ripwire --quality-delta` XML |
| Search 2+ patterns in one script | `lib.multiGrep([q1, /q2/i], { path })` | Sequential `grepSummary` / `rg` calls |
| Count matches without snippet noise | `lib.grepCount(query, { path })` | `grepSummary` + manual `.length` |
| Read lines around a known hit | `lib.aroundLine(path, line, radius)` | `lib.read(path)` + `.split("\n").slice(...)` |
| Check repo status / diff / commit / multi-repo | `lib.git.{status,diffStat,diff,show,log,multiStatus}(dir)` | Shell `git` loops across repos |
| Rename / replace across 3+ files | `lib.batchReplace(glob, from, to)` (`--apply`) | Sequential `edit_file` loops |

## Common Pitfalls

- **`lib.sections(...)` returns an array** `[{ level, title, line, endLine, truncated, content, text }]`, not an object — pass it directly to `lib.text(...)` or iterate/filter it.
- **`lib.slices(path, start?, end?)` returns a single object** (`{ path, start, end, totalLines, truncated, content }`), while `lib.slices([spec...])` returns an array of slice objects — wrap either with `lib.text(...)` for raw `--- path:start-end ---` output.
- **`lib.grepSummary(...)` and `lib.grepContext(...)` return wrapper objects**, not arrays — access `.files` on `grepSummary` and `.hits` on `grepContext`.
- **`lib.toc` / `lib.sections` expect a file path** (e.g. `lib.toc("SPEC.md")`, not `lib.toc(lib.read("SPEC.md"))`). Inline markdown is tolerated as a fallback, but passing the path directly avoids double work.
- **`lib.git.*` expects a repository directory path** (`"."`, `"repos/a"`), never a file path. To scope a diff to specific files, pass `{ paths: ["src/foo.go"] }` to `lib.git.diff(dir, opts)`.
- **`lib.multiGrep(queries, opts)` requires an array** of queries (`["TODO", /FIXME/i]`) **and returns an array of `grepSummary` wrapper objects** (one per query) — access `.query` / `.totalMatches` / `.files` / `.truncated` on each element, not on the outer array. See `references/search.md` for the full return-shape table.
- **Telemetry attribution:** caller detection uses env vars (`CM_CALLER`, `VIBE_*`, `ANTIGRAVITY_CONVERSATION_ID`, `CLAUDE_*`, `CODEX_*`) with a Linux parent-process ancestor fallback for Vibe. When invoking `cm` from hooks, scripts, or other agents that do not export caller env vars, set `CM_CALLER=<agent-name>` explicitly so `cm stats` `by_caller` stays accurate.
- **No `fs` global, no `tools.*`, no `lib.lines`** — use `lib.read`, `lib.exists`, `lib.slices`, and `lib.aroundLine`.

## Reference Index (Consult Only What You Need)

- [Files, Markdown & Batch](references/files.md) — `lib.exists`, `lib.read`, `lib.readJson`, `lib.slices`, `lib.text`, `lib.sections`, `lib.toc`, `lib.aroundLine`, `lib.glob`, `lib.tree`, `lib.scanFiles`, `lib.batchReplace`
- [Text Search & Counts](references/search.md) — `lib.grepSummary`, `lib.grepCount`, `lib.multiGrep`, `lib.grepContext`
- [Ripwire Code Intelligence](references/ripwire.md) — `lib.rw.{orient,locate,open,inspect,blast,grep,connect,check,multiCheck}`
- [Read-Only Git](references/git.md) — `lib.git.{status,diffStat,diff,show,log,changedFiles,worktrees,multiStatus}`
