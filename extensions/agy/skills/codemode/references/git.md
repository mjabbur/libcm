# Read-Only Git (`lib.git.*`)

All operations run with `--no-optional-locks`, isolated config, and `GIT_CEILING_DIRECTORIES` bounded to the workspace. Secret/protected paths are filtered across all Git outputs, and host-absolute paths are scrubbed from stderr. Default `dir` is `"."`.

> **Important:** `dir` must be a repository **directory** path, never a file path (passing a file fails with a hint). To filter `diff` by file, pass `{ path }` or `{ paths: ["..."] }` (bounded list).

| Call | Return shape |
| --- | --- |
| `lib.git.status(dir = ".")` | `{ dir, branch, clean, staged, unstaged, untracked, files: [{ status, path }] }` |
| `lib.git.diff(dir?, opts?)` / `lib.git.diff(opts)` | `{ empty, diff, truncated }` (`opts`: `{ dir?, staged\|cached?, stat?, ref\|base\|rev?, path\|file?, paths? }`; rejects `:` and `^{tree}` in refs) |
| `lib.git.diffStat(dir?, opts?)` / `lib.git.diffStat(opts)` | `{ dir, empty, summary, lines }` (`opts`: `{ dir?, staged\|cached?, ref\|base\|rev? }`) |
| `lib.git.log(dir?, limitOrOpts?)` / `lib.git.log(opts)` | `{ dir, commits: [{ hash, date, subject }] }` (`limit` 1..100, default 10; `opts`: `{ dir?, limit\|n?, since?, file? }`) |
| `lib.git.show(dir?, rev = "HEAD", opts?)` / `lib.git.show(opts)` | `{ dir, rev, output, truncated }` (read-only `git show`; `opts`: `{ dir?, rev\|ref?, stat?, patch?, maxBytes? }`; rejects blob/tree OIDs, tags pointing to blobs/trees, and `:`/`:/`/`..`+`:` rev-specs) |
| `lib.git.changedFiles(dir = ".", opts?)` | `{ files: [{ status, path }], truncated }` (`opts`: `{ dir?, staged\|cached?, ref\|base\|rev? }`) |
| `lib.git.worktrees(dir = ".")` | `{ worktrees: [{ path, head, branch, bare, detached, locked, prunable }], truncated }` (`path` is workspace-relative, e.g. `"."` or `"linked"`) |
| `lib.git.multiStatus(dirs, opts?)` | Array of `{ dir, branch, clean, staged, unstaged, untracked, files, recentCommits, recent }` (`opts`: `{ log = 1 }`) |

```js
// Inspect staged diff for specific files and latest commit stat
return {
  diff: lib.git.diff("repos/libcm", { staged: true, paths: ["internal/cmcli/cli.go"] }),
  head: lib.git.show("repos/libcm", "HEAD", { stat: true }),
};
```
