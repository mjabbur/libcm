# `libcm` & `cm` CLI

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go: 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8.svg)](go.mod)

Pure-Go (`CGO_ENABLED=0`), zero-dependency engine (`libcm`) and zero-MCP codemode CLI (`cm run`) for executing an agent-codemode JS/TS subset inside a single contiguous memory arena with deterministic fuel metering, native TypeScript type erasure, hardened `libops` workspace sandboxing, idle-point durable snapshots, and first-class agent plugins for **Google Antigravity** and **Mistral Vibe**.

See [docs/SPEC.md](docs/SPEC.md) for the complete engine architecture, subset definition, fail-closed cut-list, and phased implementation plan.

## Installation

### Go Library

Requires Go 1.27+ (see [`mise.toml`](mise.toml)):

```bash
go get github.com/mjabbur/libcm
```

### `cm` CLI + Agent Plugins (Prebuilt Static Binaries)

Install the SHA-256 verified prebuilt static `cm` binary (`CGO_ENABLED=0`) into `~/.local/bin` and optionally configure your AI agent plugin(s):

```bash
# Antigravity binary + plugin (extensions/agy)
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --agy

# Mistral Vibe binary + plugin (${VIBE_HOME:-~/.vibe}/plugins/cm)
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --vibe

# Both Antigravity and Mistral Vibe
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --all
```

From a local checkout, run `./scripts/install.sh --agy`, `--vibe`, or `--all` (optional flags: `--version vX.Y.Z`, `--bin-dir DIR`).

> [!NOTE]
> Prebuilt release binaries are published for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, and `windows/amd64`. **Windows (`windows/amd64`) prebuilt binaries are experimental** (cross-compiled on Linux and not yet tested on native Windows CI).

### Build `cm` from Source

```bash
go install github.com/mjabbur/libcm/cmd/cm@latest
```

Or build a stripped static binary from a local checkout:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/cm ./cmd/cm
```

## `cm` CLI Usage

```bash
# Run a one-shot JS/TS script locally (12 KiB default output cap)
cm run --workspace /path/to/repo 'return lib.rw.orient()'

# Multi-line script via stdin + apply staged edits atomically
cm run --apply - <<'EOF'
return lib.batchReplace("src/**/*.go", "oldName", "newName");
EOF

# Inspect git status across multiple repositories in one call
cm run 'return lib.git.multiStatus(["repos/a", "repos/b"])'

# Inspect local non-sensitive telemetry
cm stats --days 7 --json

# Optional flags: --max-output BYTES (512..1048576) | --timeout MS | --verbose
```

> [!NOTE]
> `lib.rw.*` helpers invoke the `ripwire` CLI when available (for example via [`agy-ripwire`](https://github.com/mjabbur/agy-ripwire)). All `lib.*` and `lib.git.*` helpers work standalone without Ripwire.

## Guarantees

- **Pure Go (`CGO_ENABLED=0`)**: Zero external Go dependencies and zero C/WASM/FFI bindings.
- **Hard Arena Memory Cap**: All VM objects, strings, call frames, and closures live in a single `uint32`-addressed `[]byte` arena with safepoint mark-compact GC (`ErrOutOfMemory`).
- **Stackless Iterative VM & Fuel Metering**: Zero Go call-stack recursion on guest calls; bounded execution (`ErrOutOfFuel`) and unsettled-promise deadlock detection (`ErrDeadlock`).
- **Native TypeScript Type Erasure**: Single-pass inline erasure for `: Type`, `<T>`, `as`, `satisfies`, `!`, `interface`, `type`, and `import type`.
- **Fail-Closed Cut-List**: Excluded dynamic or unbounded constructs (`eval`, `new Function` — global `Function` exists as a frozen fail-closed stub — `with`, sloppy mode/`noStrict`, Annex B, `Intl`/`Temporal`, `SharedArrayBuffer`/`Atomics`, and Node/browser I/O APIs) fail closed with `ErrUnsupportedSyntax` / `ErrSyntax`. Runtime ES modules (`import`/`export`, dynamic `import()`) require an explicit host-supplied `Config.ModuleResolver` and fail closed when unset.

## Implemented Scope (Phases 0–5 + A1–A3 + Conformance & Perf Waves)

Beyond the core stackless arena VM, fuel metering, host bridge, `libops` codemode prelude, and idle-point durable snapshots, `libcm` includes:
- **Language & Classes**: ES classes (`extends`, `super`, private/static fields & methods, static blocks, getters/setters), `Symbol` and property descriptors, `async function*` / `for await..of`, and static/dynamic/deferred ESM (`import`/`export`, `import defer`, `import()` via `Config.ModuleResolver`).
- **Stdlib & Binary Types**: `BigInt`, `ArrayBuffer` (resizable & immutable), `DataView`, `TypedArray` (including `Float16Array` and `Uint8Array` Base64/Hex), `Iterator` helpers (`Iterator.from`/`concat`/`zip`/`zipKeyed`), `Promise` (`try`/`allKeyed`), `Proxy`, `Reflect`, `WeakMap`, `WeakSet`, `WeakRef`, `FinalizationRegistry`, `URL`/`URLSearchParams`, `TextEncoder`/`TextDecoder`, plus frozen built-in intrinsics.

## Package Layout

- `cmd/cm/` — Zero-MCP `cm` CLI entrypoint (`cm run`, `cm stats`, `cm --version`).
- `internal/cmcli/` — CLI parser, strict flag validation, bounded output cap (`512 B`–`1 MiB`), and local telemetry.
- `extensions/agy/` — Google Antigravity plugin (`plugin.json`, `rules/AGENTS.md`, `skills/codemode/`).
- `extensions/vibe/` — Mistral Vibe plugin (`plugin.json`, `skills/cm/SKILL.md`).
- `scripts/install.sh` — SHA-256 verified prebuilt binary + Antigravity/Vibe plugin installer.
- `bench/` — Portable A/B engine benchmark harness (`compare-engines.ts`, `codemode-bench.ts`, `compare-ab.ts`) and full Rust vs. Go analysis (`bench/README.md`).
- `value/` — 64-bit NaN-boxed `Value` representation and immediate/arena tag helpers.
- `arena/` — Contiguous `[]byte` arena allocator, cell headers, interned atoms, and safepoint mark-compact GC.
- `compiler/` — Single-pass lexer with TS type erasure, recursive-descent bytecode emitter, ESM parser, and deferred upvalue resolver.
- `vm/` — Stackless iterative bytecode VM, arena frames, continuations, fuel metering, ESM loader, and built-in stdlib intrinsics (`stdlib*.go`).
- `host/` — Direct `GoToValue` / `ValueToGo` marshaling, host tool bridge, and base-image cloning.
- `libops/` — Built-in `lib.*` codemode prelude and host adapter contracts.
- `snapshot/` — Idle-point durable heap/coroutine serializer and validator (`FormatVersion = 3`).
- `internal/jsregexp/` — Pure-Go ECMAScript RegExp parser, compiler, and iterative backtracking VM with fuel metering.
- `internal/oracle/` — Behavioral differential test harness and golden agent-codemode corpus (`testdata/corpus/`).
- `internal/test262/` — Opt-in pure-Go ECMAScript Test262 conformance runner.

## ECMAScript Conformance (Test262)

`internal/test262` provides an opt-in pure-Go Test262 runner (no Node or external harness dependencies):

```bash
LIBCM_TEST262_DIR=/path/to/test262 go test -v -run Test262Baseline ./internal/test262
```

Verified baseline against `tc39/test262` (24 workers, `testFuelLimit = 5_000_000`):
- **Discovered:** `53,999` · **Skipped (cut-list):** `15,628` · **Executed:** `38,371`
- **Passed:** `37,747 / 38,371` (**`98.37%`**)
  - `language`: **`98.93%`** (`21,029 / 21,257`)
  - `built-ins`: **`97.70%`** (`16,606 / 16,997`)
  - `harness`: **`95.73%`** (`112 / 117`)
- **Panics:** **`0`** · **Out-of-memory:** **`0`** · **Out-of-fuel:** `15`

Skipped tests reflect the explicit security/scope cut-list (`Temporal`, `intl402`, `staging`, `annexB`, `noStrict`, `eval`, `new Function`, `with`, `Atomics`, `SharedArrayBuffer`, `cross-realm`). Of the `624` remaining non-passing tests (`609` failures + `15` OOFs), `594` exercise fail-closed/out-of-scope constructs (`eval`, `new Function`, `Function`-family constructors, `ShadowRealm`, omitted `$262` realm/eval hooks, `import.meta`, `import-attributes`), `12` exercise the unskipped `/v` RegExp flag (`CharacterClassEscapes`), `3` are harness/runner-locked items, and `15` hit the `5M`-step fuel cap (0 in-scope engine/stdlib failures remaining).

## End-to-End CLI Benchmarks: Rust `0.3.0` vs. Pure-Go `libcm`

Verified median timings (`libcm` vs. legacy Rust `0.3.0` `rquickjs` — **13/13 wins** across all microbenchmarks and workflows; full dataset and RSS/p95 analysis in [`bench/README.md`](bench/README.md)):

| Workload | Rust `0.3.0` | Go / `libcm` | Speedup |
| --- | ---: | ---: | ---: |
| `M0` Cold start (`return 1+1`) | `4.7 ms` | `4.0 ms` | `1.16x` |
| `M1` CPU loop (100k ops) | `10.2 ms` | `7.0 ms` | `1.46x` |
| `M2` JSON stringify+parse (1k objs) | `8.6 ms` | `7.9 ms` | `1.09x` |
| `M3` RegExp match (500 lines) | `5.5 ms` | `4.2 ms` | `1.33x` |
| `M4` FS `lib.tree` + `lib.slices` | `5.7 ms` | `4.5 ms` | `1.26x` |
| `S1` `lib.rw.orient` | `26.0 ms` | `22.3 ms` | `1.16x` |
| `S2` `lib.rw.open` | `46.1 ms` | `39.1 ms` | `1.18x` |
| `S3` `lib.rw.blast` | `46.7 ms` | `17.1 ms` | `2.74x` |
| `S4` Multi-file `lib.grep*` | `6.6 ms` | `5.5 ms` | `1.19x` |
| `S5` Markdown `lib.sections` | `5.4 ms` | `4.1 ms` | `1.32x` |
| `S6` `lib.git.multiStatus` | `47.5 ms` | `43.4 ms` | `1.09x` |
| `S7` `lib.rw.multiCheck` | `197.1 ms` | `190.9 ms` | `1.03x` |
| `S8` `lib.batchReplace` (dry-run) | `10.1 ms` | `6.0 ms` | `1.68x` |

- **Binary**: `10.57 MiB` static (`CGO_ENABLED=0`, zero deps) vs. `2.86 MiB` dynamic (`glibc`).

## Engine Microbenchmarks (Perf Wave 3)

Median results (`go test -run='^$' -bench=. -benchmem -count=6`, Go 1.27.5 `linux/amd64`, Intel Core i7-14650HX):

| Benchmark | Time | Memory | Allocs |
|---|---:|---:|---:|
| `BenchmarkVM_ColdStart_New` | `16.2 µs/op` | `98.6 KiB/op` | `3 allocs/op` |
| `BenchmarkVM_ColdStart_NewFromBase` | `17.1 µs/op` | `98.6 KiB/op` | `3 allocs/op` |
| `BenchmarkVM_LocalArithmetic` | `29.2 µs/op` | `0 B/op` | `0 allocs/op` |
| `BenchmarkVM_CapturedLoop` | `25.5 µs/op` | `13 B/op` | `0 allocs/op` |
| `BenchmarkVM_JSONParseAndStringify` | `4.0 µs/op` | `2 B/op` | `0 allocs/op` |
| `BenchmarkSnapshot_Encode` | `60.2 µs/op` | `96.9 KiB/op` | `9 allocs/op` |
| `BenchmarkSnapshot_Restore` | `133.2 µs/op` | `208.9 KiB/op` | `35 allocs/op` |
| `BenchmarkHost_GoToValue` | `7.3 µs/op` | `262 B/op` | `0 allocs/op` |
| `BenchmarkHost_ValueToGo` | `5.6 µs/op` | `7.7 KiB/op` | `85 allocs/op` |
| `BenchmarkLibops_AgentPipeline` | `353.2 µs/op` | `329.2 KiB/op` | `481 allocs/op` |
| `BenchmarkArenaClone` | `4.7 µs/op` | `40.4 KiB/op` | `2 allocs/op` |
| `BenchmarkGC_DenseObjectGraph` | `17.7 µs/op` | `0 B/op` | `0 allocs/op` |
| `BenchmarkGC_HighMortality` | `3.6 µs/op` | `0 B/op` | `0 allocs/op` |

## License

Licensed under the [Apache License, Version 2.0](LICENSE) (Copyright 2026 Marlon Jabbur).
