# Text Search & Counts (`lib.*`)

All search helpers accept `(query, opts)`, `(dir, query, opts)`, or `(query, dir, opts)`. Pass a `RegExp` literal (`/foo|bar/i`) or `{ isRegex: true }` for regex; strings default to case-sensitive literals.

| Call | Return shape |
| --- | --- |
| `lib.grepSummary(query, opts?)` / `(dir, query, opts?)` | `{ query, totalMatches, totalFiles, truncated, files: [{ path, count, firstLine, preview }], hint? }` (emits regex `hint` on 0 literal matches when query looks like regex) |
| `lib.grepCount(query, opts?)` / `(dir, query, opts?)` | `{ query, count, files, truncated }` (`files` is matched file count, or `[{ path, count }]` when `{ perFile: true }`) |
| `lib.multiGrep(queries, opts?)` | Array of `grepSummary` results (one per query; `opts`: `{ path?, dir?, isRegex?, caseSensitive?, maxFiles?, maxMatches? }`) |
| `lib.grepContext(query, opts?)` / `(dir, query, opts?)` | `{ query, totalHits, truncated, hits: [{ path, line, match, start, end, context }] }` (`opts`: `{ path?, dir?, isRegex?, caseSensitive?, radius = 3, maxFiles?, maxMatches?, maxHits? }`) |

Check `.truncated`: when `true`, results hit `maxFiles`/`maxMatches`/`MaxOutputBytes` or skipped oversized files (>2 MiB) — treat counts as lower bounds.

```js
// Count and sample multiple patterns in one call
return lib.multiGrep(["TODO", /FIXME|HACK/i], { path: "src", maxFiles: 10 })
  .map(r => ({ q: r.query, matches: r.totalMatches, truncated: r.truncated, top: r.files.slice(0, 3) }));
```
