# Ripwire Code Intelligence (`lib.rw.*`)

XML legends and comments are stripped automatically, secret/protected file references (including `file://`, non-web URLs, and XML meta tokens) are filtered out, and `<quality-delta>` output is strictly parsed. Default `dir` is `"."`.

| Call | Return shape |
| --- | --- |
| `lib.rw.orient(dir = ".", opts?)` | `{ dir, output }` (`opts`: number `maxTokens` or `{ maxTokens = 2000, topK? }`) |
| `lib.rw.locate(task, dir = ".")` | `{ dir, task, output, symbols: [{ file, name, line, endLine }] }` |
| `lib.rw.open(task, dir = ".", opts?)` | `{ dir, task, located, slices: [{ path, start, end, totalLines, truncated, content, name }] }` (`opts`: `{ top = 3, maxLines = 80 }`) |
| `lib.rw.inspect(symbol, dir = ".")` | `{ dir, symbol, output }` (runs `--expand=<symbol>`) |
| `lib.rw.blast(symbol, dir = ".")` | `{ dir, symbol, output }` (runs `--impact=<symbol>`) |
| `lib.rw.grep(query, dir = ".", opts?)` / `(dir, query, opts?)` | `{ dir, query, output }` (runs `--grep=<query>`) |
| `lib.rw.connect(symbols, dir = ".")` / `(a, b, dir = ".")` | `{ symbols, path, output }` (2 to 16 symbol names, runs `--connect`) |
| `lib.rw.check(dir = ".", symbols?)` | `{ dir, ok, status ("ok"\|"gating_regressions"\|"partial"\|"error"), partial (exitCode===6), exitCode, gating, regressions (<=20), truncated, output, checks }` (`symbols` accepts string or array for `--edit-check`) |
| `lib.rw.multiCheck(dirs, opts?)` | Compact array `[{ dir, ok, status, partial, exitCode, gating, regressionsCount, regressions?, output?, error? }]` (`opts.verbose` for full raw output) |

```js
// Trace path between symbols or run final quality-delta gate across repos
return lib.rw.multiCheck(["repos/libcm", "repos/agy-agent"]);
```
