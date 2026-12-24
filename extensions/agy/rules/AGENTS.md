# Codemode Usage Policy (`cm` CLI — Zero-MCP)

> **Priority:** High for multi-file reads/search, Ripwire, read-only git, and batch refactors. Sandboxed (`cm run`, Go `libcm`, `12 KiB` default cap, workspace-only).

- **Prefer `cm run`** over `read_file` loops, raw `ripwire` CLI, or read-only `git` loops:
  - **Files/search (`lib.*`):** `lib.text(lib.slices(...))`, `lib.grepSummary`, `lib.grepContext`, `lib.batchReplace` (`--apply`).
  - **Ripwire (`lib.rw.*`):** `lib.rw.{orient,inspect,check}` (and `open`, `blast`).
  - **Git (`lib.git.*`):** `lib.git.{status,diff,show,log}(dir)` (`dir` only, never a file).
- **Prefer native `edit_file`/`write_file`** for authoring or editing 1–3 files.
- **Full reference:** Read the `codemode` skill (`SKILL.md` + `references/*.md`) for signatures, return shapes, flags (`--max-output`, `--apply`), and pitfalls.
