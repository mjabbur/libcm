# Codemode Benchmark Suite

Benchmark suite to quantify:
1. Context-token, tool-call, and latency savings under full `cm run` adoption (`lib.*`, `lib.rw.*`, `lib.git.*`).
2. End-to-end LLM token compounding across real Antigravity sessions.
3. Side-by-side runtime engine performance (`compare-engines.ts`), including the verified Rust `0.3.0` (`rquickjs`) vs. Pure-Go `libcm` `v0.4.1` analysis.

## Layer 1 — Deterministic 8-Scenario Payload Benchmark

Runs 8 realistic developer tasks side-by-side (native tools vs. `cm run`) against any local workspace:

```bash
# Against the current repository
bun bench/codemode-bench.ts --workspace .

# Against any target repository or multi-repo workspace
bun bench/codemode-bench.ts --workspace /path/to/your-workspace

# Machine-readable JSON output
bun bench/codemode-bench.ts --workspace /path/to/your-workspace --json
```

Scenarios measured:
- **S1:** Cold repo orientation (`ripwire --max-tokens=2000` vs `lib.rw.orient`)
- **S2:** Locate + open target function (`ripwire --for` + full file read vs `lib.rw.open`)
- **S3:** Blast radius (`ripwire --callers` + `--impact` vs `lib.rw.blast`)
- **S4:** Multi-file grep + inspect (`rg` + top-3 full file reads vs `lib.grepSummary` + `lib.grepContext`)
- **S5:** Large Markdown spec lookup (full doc read vs `lib.sections`)
- **S6:** Multi-repo git status + log (`2×N` git calls vs `lib.git.multiStatus`)
- **S7:** Multi-repo quality-delta gate (`N` raw `ripwire --quality-delta` vs `lib.rw.multiCheck`)
- **S8:** Batch refactor dry-run (`rg -l` + full file reads vs `lib.batchReplace` dry-run)

## Layer 2 — Real End-to-End A/B Transcript Benchmark

Measures true LLM token compounding (`turns`, `peakCtx`, `totalGrowth`, `avgDeltaPerTurn`, cumulative `input_tokens` + `cache_read_tokens` + `output_tokens`) across two fresh `agy` sessions:

1. **Session A (Baseline):** Temporarily run `agy plugin disable cm`, open a fresh `agy` session in `/path/to/your-workspace`, and run the 4 prompts below. Note the conversation ID.
2. **Session B (Full Codemode):** Run `agy plugin enable cm`, open a fresh `agy` session in `/path/to/your-workspace`, and run the exact same 4 prompts. Note the conversation ID.
3. **Compare transcripts:**
   ```bash
   bun bench/compare-ab.ts <baseline_conv_id> <codemode_conv_id>
   ```

### Standardized A/B Prompt Template

1. **Multi-repo status & orientation:**
   > Check git status and latest commit across `repos/a`, `repos/b`, and `repos/c`, and map the main subsystems of `repos/a`.
2. **Trace a cross-module feature:**
   > Locate `<TargetSymbol>` in `repos/a`, inspect its implementation, and compute its callers and transitive blast radius.
3. **Spec + code cross-check:**
   > Read the relevant sections of `docs/SPEC.md` and verify where `<feature_flag_or_error>` is handled in `src/`.
4. **Multi-repo quality gate:**
   > Run a quality-delta check across `repos/a`, `repos/b`, and `repos/c` and report only repos with `gating > 0`.

## Layer 3 — Engine Comparison (`compare-engines.ts`)

`bench/compare-engines.ts` runs two `cm` binaries side-by-side under identical `--workspace` and `--max-output` flags, measuring wall-clock latency (median, p95, min), peak RSS via `/usr/bin/time -v` (when available), stdout bytes, and CLI/runtime capabilities across 16 cases (`M0`–`M4`, `S1`–`S8`, `E1`–`E3`):

```bash
bun bench/compare-engines.ts \
  --cm-a /path/to/cm-baseline \
  --cm-b /path/to/cm-candidate \
  --workspace /path/to/workspace \
  --max-output 12288

# Emit machine-readable JSON
bun bench/compare-engines.ts --cm-a /path/to/cm-a --cm-b /path/to/cm-b --workspace . --json
```

### Verified Analysis: Rust `0.3.0` (`rquickjs`) vs. Pure-Go `libcm` `v0.4.1`

- **Result summary:** Pure-Go `libcm` wins **13/13** timed benchmarks (`M0`–`M4` microbenchmarks and `S1`–`S8` agent workflows), delivering speedups from `1.03x` (subprocess-bound `ripwire` quality gate) up to `2.74x` (`lib.rw.blast`), while also adding native TypeScript type erasure (`E1`), strict CLI flag rejection (`E2`), and full `--max-output` compliance (`E3`).
- **Methodology:** Both binaries (`cm 0.3.0` release build vs. stripped static `CGO_ENABLED=0` `libcm` `v0.4.1` build) were executed sequentially in the same workspace with normalized `--max-output 12288`, warmups (`3` for `M0`, `2` for `M1`–`M4`/`S5`, `1` for `S1`–`S4`/`S6`–`S8`, `0` for `E1`–`E3`), and multiple timed iterations (`15` for `M0`, `10` for `M1`–`M4`/`S4`–`S5`, `7` for `S1`–`S3`/`S6`/`S8`, `5` for `S7`) wrapped in `/usr/bin/time -v` for process-tree peak RSS.
- **Binary footprint vs. portability:** `10.57 MiB` (`11,079,840 B`) fully static `CGO_ENABLED=0` Pure-Go binary with zero host library dependencies vs. `2.86 MiB` (`2,999,416 B`) dynamic `glibc`-linked Rust/`rquickjs` binary.
- **RSS trade-offs:** On short pure-JS and FS calls (`M0`–`M4`, `S4`–`S6`, `S8`), the Go runtime initializes a larger baseline heap (`12.3–17.0 MiB` peak RSS vs. `4.1–5.8 MiB` for Rust/QuickJS). On `ripwire`-backed workflows (`S1`–`S3`, `S7`), peak RSS converges (`16.3 MiB` vs. `16.2–16.4 MiB` on `S1`/`S3`, `38.6 MiB` vs. `38.8 MiB` on `S7`) because process-tree RSS is dominated by the `ripwire` child process.

#### Microbenchmarks (`M0`–`M4`) & Agent Workflows (`S1`–`S8`)

| ID | Workload | Runs | Rust `0.3.0` Median (p95) | Go `libcm` `v0.4.1` Median (p95) | Speedup | Rust RSS | Go RSS | Rust / Go Out |
| --- | --- | ---: | --- | --- | ---: | ---: | ---: | ---: |
| `M0` | Cold start (`return 1 + 1;`) | 15 | `4.70 ms` (`5.33 ms`) | `4.04 ms` (`4.70 ms`) | `1.16x` | `4.2 MiB` | `14.0 MiB` | `17 B` / `17 B` |
| `M1` | CPU loop (100k int ops) | 10 | `10.19 ms` (`11.64 ms`) | `6.97 ms` (`9.19 ms`) | `1.46x` | `4.1 MiB` | `13.9 MiB` | `27 B` / `27 B` |
| `M2` | JSON stringify+parse (1k objs) | 10 | `8.62 ms` (`10.77 ms`) | `7.89 ms` (`9.33 ms`) | `1.09x` | `5.3 MiB` | `16.8 MiB` | `60 B` / `60 B` |
| `M3` | RegExp match (500 lines) | 10 | `5.54 ms` (`5.87 ms`) | `4.16 ms` (`4.58 ms`) | `1.33x` | `4.4 MiB` | `12.3 MiB` | `20 B` / `20 B` |
| `M4` | FS `lib.tree` + `lib.slices` (3 files) | 10 | `5.65 ms` (`6.52 ms`) | `4.48 ms` (`4.89 ms`) | `1.26x` | `4.6 MiB` | `13.1 MiB` | `5,048 B` / `5,112 B` |
| `S1` | Repo orientation (`lib.rw.orient`) | 7 | `25.99 ms` (`26.85 ms`) | `22.32 ms` (`23.97 ms`) | `1.16x` | `16.2 MiB` | `16.3 MiB` | `734 B` / `2,884 B` |
| `S2` | Locate + open (`lib.rw.open`) | 7 | `46.09 ms` (`46.53 ms`) | `39.09 ms` (`43.54 ms`) | `1.18x` | `17.3 MiB` | `20.4 MiB` | `626 B` / `1,183 B` |
| `S3` | Blast radius (`lib.rw.blast`) | 7 | `46.72 ms` (`47.84 ms`) | `17.08 ms` (`18.53 ms`) | `2.74x` | `16.4 MiB` | `16.3 MiB` | `1,827 B` / `2,510 B` |
| `S4` | Multi-file grep+ctx (`lib.grep*`) | 10 | `6.60 ms` (`8.31 ms`) | `5.53 ms` (`6.59 ms`) | `1.19x` | `4.7 MiB` | `14.1 MiB` | `3,065 B` / `2,563 B` |
| `S5` | Markdown sections (`lib.sections`) | 10 | `5.41 ms` (`6.36 ms`) | `4.09 ms` (`4.63 ms`) | `1.32x` | `4.2 MiB` | `13.2 MiB` | `2,458 B` / `4,449 B` |
| `S6` | Git status+log (`lib.git.multiStatus`) | 7 | `47.45 ms` (`48.09 ms`) | `43.44 ms` (`61.32 ms`) | `1.09x` | `5.8 MiB` | `14.3 MiB` | `232 B` / `424 B` |
| `S7` | Quality gate (`lib.rw.multiCheck`) | 5 | `197.07 ms` (`207.10 ms`) | `190.86 ms` (`199.83 ms`) | `1.03x` | `38.8 MiB` | `38.6 MiB` | `148 B` / `114 B` |
| `S8` | Batch replace dry-run (`lib.batchReplace`) | 7 | `10.06 ms` (`10.90 ms`) | `5.98 ms` (`7.12 ms`) | `1.68x` | `4.8 MiB` | `17.0 MiB` | `726 B` / `8,428 B` |

#### Capabilities & CLI Contract (`E1`–`E3`)

| ID | Capability Check | Rust `0.3.0` | Go `libcm` `v0.4.1` |
| --- | --- | --- | --- |
| `E1` | Native TypeScript (type erasure) | Failed (`exit=1`, `4.93 ms`, `4.2 MiB` RSS) | Passed (`exit=0`, `4.16 ms`, `12.1 MiB` RSS, `22 B` out) |
| `E2` | Strict unknown flag rejection (`--bogus-flag`) | Accepted silently (`exit=0`, `5.09 ms`, `4.4 MiB` RSS) | Rejected strictly (`exit=2`, `2.96 ms`, `8.2 MiB` RSS) |
| `E3` | Large `--max-output` (`65536` B, `40000`-char payload) | Clamped output (`32,889 B`, `4.83 ms`, `4.3 MiB` RSS) | Honored full output (`40,016 B`, `4.55 ms`, `14.1 MiB` RSS) |
