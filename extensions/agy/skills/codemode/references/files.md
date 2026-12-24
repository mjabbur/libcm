# Files, Markdown & Batch (`lib.*`)

Synchronous or `await` supported; native TypeScript type erasure is built in. Line numbers are 1-based and inclusive, all paths are workspace-relative, and symlinked targets/ancestors or secret path segments (including trailing dot/space and NTFS ADS `:` forms) are rejected fail-closed.

| Call | Return shape |
| --- | --- |
| `lib.exists(path)` | `boolean` (`true` if inside workspace and passes policy, `false` if missing; uses `Lstat` without following symlinks and throws `SecurityError` on outside-workspace escape, symlinked targets/ancestors, or secret/protected paths) |
| `lib.read(path, opts?)` or `lib.read({ path\|file, start?, end?, maxBytes? })` | `string` (alias: `lib.readFile`; returns `""` safely on empty files even with `start`/`end`) |
| `lib.readJson(path)` | Parsed JSON value (files up to `2 MiB`) |
| `lib.slices(path, start?, end?)` | `{ path, start, end, totalLines, truncated, content }` |
| `lib.slices([spec...])` | Array of `{ path, start, end, totalLines, truncated, content }` |
| `lib.text(value)` | Raw unescaped `--- path:start-end ---` text string (formats single slice objects, slice arrays, `{sections}`, `{hits}`, `{slices}`, or strings) |
| `lib.sections(pathOrContent, query, opts?)` | **Array** `[{ level, title, line, endLine, truncated, content, text }]` (`opts`: `{ maxSections?, maxLines?, maxBytes?, isRegex? }`; pass `/regex/` or `{ isRegex: true }` for regex string) |
| `lib.toc(pathOrContent)` | Array of `{ level, line, endLine, title }` |
| `lib.aroundLine(path, line, radius = 15)` | `{ path, line, start, end, text }` |
| `lib.glob(patternOrDir, { cwd?, maxDepth?, limit? })` | String array of workspace paths (alias: `lib.listFiles`) |
| `lib.tree(dir = ".", { maxDepth = 3, limit = 120 })` | `{ root, total, truncated, tree }` |
| `lib.scanFiles(pattern, (src, file) => val, { cwd?, limit = 20 })` | `{ scanned, matched, truncated, results }` |
| `lib.batchReplace(pattern, from, to, { cwd?, isRegex?, maxFiles = 50 })` | Stages replacements (dry-run by default; pass `--apply` to write to disk) |

```js
// Read matching Markdown sections and format slices cleanly
const secs = lib.sections("docs/SPEC.md", /workflow|bbs/i, { maxBytes: 4096 });
return lib.text({ sections: secs });
```
