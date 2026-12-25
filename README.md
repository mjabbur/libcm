<p align="center">
  <img src="extensions/agy/assets/logo.svg" alt="libcm logo" width="76" height="76" />
</p>

<h1 align="center">libcm</h1>

<p align="center">
  <strong>A pure-Go, zero-dependency, arena-isolated JavaScript/TypeScript engine and zero-MCP codemode CLI built for AI agents.</strong>
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache--2.0-blue.svg" alt="License: Apache-2.0" /></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B%20%7C%20CGO__ENABLED%3D0-00ADD8.svg" alt="Go 1.27+ CGO_ENABLED=0" /></a>
  <a href="#ecmascript-conformance-test262"><img src="https://img.shields.io/badge/Test262-100%25%20(39%2C802%2F39%2C802)-22c55e.svg" alt="Test262 100% (39,802/39,802)" /></a>
  <a href="#benchmarks-1313-wins-vs-rust--quickjs"><img src="https://img.shields.io/badge/vs%20Rust%2FQuickJS-13%2F13%20wins%20(up%20to%202.74x)-6366f1.svg" alt="13/13 wins vs Rust/QuickJS" /></a>
  <a href="#why-libcm"><img src="https://img.shields.io/badge/Dependencies-0-0f172a.svg" alt="Zero Dependencies" /></a>
</p>

---

AI coding agents burn context windows and latency making 10–20 sequential `read_file`, `grep`, and `git` tool calls — or pulling in Node, Python, Docker, or heavy MCP servers just to run a 5-line script.

**`libcm`** solves both problems in one zero-dependency Go repository:

1. **`libcm` (Embeddable Go Runtime):** A stackless, arena-bounded ES2026 + TypeScript VM (`CGO_ENABLED=0`, zero external dependencies) with deterministic fuel metering, hard memory caps, fail-closed security boundaries, and idle-point durable coroutine snapshots.
2. **`cm` (Zero-MCP Codemode CLI + Agent Plugins):** A single static binary with built-in `lib.*` filesystem/search/refactor helpers, `lib.rw.*` [Ripwire](https://github.com/mjabbur/agy-ripwire) code-intelligence helpers, and `lib.git.*` read-only Git helpers — shipping with first-class plugins for **Google Antigravity** (`extensions/agy`) and **Mistral Vibe** (`extensions/vibe`).

> **Zero Node. Zero Python. Zero WASM. Zero CGO. Zero MCP. Zero external Go dependencies.**

---

## Why `libcm`?

| Metric | Verified Result | What It Means for You |
| --- | --- | --- |
| **External Go Dependencies** | **`0`** (`CGO_ENABLED=0`) | Static cross-compiled binaries for Linux, macOS, and Windows* with zero host runtime or `glibc` requirements. |
| **Embedded VM Cold Start** | **`16.2 µs/op`** (`3 allocs/op`) | Spin up isolated per-request sandboxes inside Go services without pool warm-up pain. |
| **CLI End-to-End vs. Rust/QuickJS** | **`13 / 13` wins** (`1.03×`–`2.74×`) | Beats legacy Rust `0.3.0` (`rquickjs`) on every microbenchmark and agent workflow (`4.0 ms` full CLI cold start). |
| **ECMAScript Conformance** | **`100.00%` Test262** (`39,802 / 39,802`) | **`0` failures, `0` panics, `0` OOMs, `0` OOFs** across all executed strict ES2026 tests in `22.7s` (only explicit fail-closed cut-list items skipped). |
| **Arena GC & Arithmetic** | **`0 B/op`, `0 allocs/op`** | All guest objects, strings, closures, and call frames live in one `uint32`-addressed `[]byte` arena with safepoint mark-compact GC. |
| **Native TypeScript** | **Single-pass inline erasure** | Run `.ts` directly (`: Type`, `<T>`, `as`, `satisfies`, `interface`, `type`, `import type`) with no transpiler step. |
| **Durable Snapshots** | **`60.2 µs` encode / `133.2 µs` restore** | Serialize a suspended agent VM/coroutine at an idle point and resume it later or on another machine. |

---

## Quick Start

### 1. Install `cm` CLI + Agent Plugins (30 Seconds)

Download the SHA-256 verified prebuilt static binary into `~/.local/bin` and install your agent plugin(s):

```bash
# Google Antigravity (binary + extensions/agy plugin)
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --agy

# Mistral Vibe (binary + ${VIBE_HOME:-~/.vibe}/plugins/cm)
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --vibe

# Both Antigravity and Mistral Vibe
curl -fsSL https://raw.githubusercontent.com/mjabbur/libcm/main/scripts/install.sh | bash -s -- --all
```

Or install directly from Go source (requires Go 1.27+, see [`mise.toml`](mise.toml)):

```bash
go install github.com/mjabbur/libcm/cmd/cm@latest
```

> [!NOTE]
> Prebuilt release binaries are published for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, and `windows/amd64`. **Windows (`windows/amd64`) prebuilt binaries are currently experimental** (cross-compiled on Linux and not yet tested on native Windows CI).

---

### 2. Replace 10+ Agent Tool Calls with One Bounded Script

Every `cm run` call executes inside a hardened `libops` sandbox (`os.Root` workspace containment, symlink escape blocking, `.git`/`.ssh`/`.aws`/`.env*`/`*.pem`/`*.key` protection) and enforces a <!-- sc:cm-default-cap -->12 KiB<!-- /sc:cm-default-cap --> default output cap (`--max-output 512..1048576`) so noisy outputs never blow up your LLM context window.

```bash
# 1. Read exact slices from multiple files as raw, unescaped text
cm run 'return lib.text(lib.slices([
  { path: "vm/vm.go", start: 1, end: 40 },
  { path: "arena/gc.go", start: 1, end: 40 }
]))'

# 2. Check git status + latest commit across an entire multi-repo workspace in 1 call
cm run 'return lib.git.multiStatus(["repos/api", "repos/web", "repos/worker"])'

# 3. Map a codebase or compute transitive blast radius (via optional Ripwire CLI)
cm run 'return lib.rw.open("session recovery", "packages/core", { top: 3 })'

# 4. Dry-run a mechanical refactor first, then commit atomically with --apply
cm run 'return lib.batchReplace("src/**/*.go", "oldSymbol", "newSymbol")'
cm run --apply 'return lib.batchReplace("src/**/*.go", "oldSymbol", "newSymbol")'

# 5. Track local non-sensitive token/helper adoption metrics
cm stats --days 7 --json
```

> [!TIP]
> `lib.*` (FS, docs, grep, glob, tree, atomic `batchReplace`) and `lib.git.*` work completely standalone with zero extra tools. `lib.rw.*` integrates automatically when the `ripwire` CLI is on `PATH` (e.g. via [`agy-ripwire`](https://github.com/mjabbur/agy-ripwire)).

---

### 3. Embed `libcm` in Go

```bash
go get github.com/mjabbur/libcm
```

```go
package main

import (
	"fmt"
	"log"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/host"
	"github.com/mjabbur/libcm/vm"
)

func main() {
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 16 * 1024 * 1024 // 16 MiB hard contiguous arena cap
	cfg.FuelLimit = 5_000_000               // 5M deterministic VM steps

	v, err := vm.NewDirect(cfg)
	if err != nil {
		log.Fatal(err)
	}

	// Native TypeScript type erasure + ES2026 execution, zero external deps
	val, err := v.Eval(`
		const scores: number[] = [10, 20, 30];
		scores.reduce((acc: number, n: number) => acc + n, 0);
	`, compiler.CompileOptions{Mode: compiler.ModeScript})
	if err != nil {
		log.Fatal(err)
	}

	out, err := host.ValueToGo(v, val, host.DefaultConvertLimits())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(out) // 60
}
```

Want to expose workspace-sandboxed `lib.*` helpers to embedded scripts? Bind `libops.Bind(v, libops.DefaultConfig(workspaceDir))` (see [`internal/cmcli/runner.go`](internal/cmcli/runner.go) for a complete production example).

---

## Security & Isolation Guarantees

`libcm` is engineered **fail-closed by default** for untrusted or LLM-generated code:

- **Hard Contiguous Memory Cap (`ErrOutOfMemory`):** All JS objects, strings, closures, typed arrays, and call frames live inside one bounded `[]byte` arena with safepoint mark-compact GC. Guest code cannot trigger unbounded Go heap growth.
- **Stackless Iterative VM & Fuel Metering (`ErrOutOfFuel` / `ErrDeadlock`):** Zero Go call-stack recursion on guest calls; infinite loops, catastrophic regex backtracking (`internal/jsregexp`), and unsettled promise deadlocks terminate deterministically.
- **Explicit Fail-Closed Language Cut-List:** Dynamic code generation and unsafe/unbounded surfaces (`eval`, `new Function`, `with`, sloppy mode/`noStrict`, Annex B, `Intl`/`Temporal`, `SharedArrayBuffer`/`Atomics`, and Node/browser I/O globals) fail closed with `ErrUnsupportedSyntax` / `ErrSyntax`. ES modules (`import`/`export`, dynamic `import()`) require an explicit host `Config.ModuleResolver`.
- **Hardened `libops` Workspace Sandbox:** Strict `os.Root` containment, symlink escape prevention, secret/sensitive path filtering (`.git`, `.ssh`, `.aws`, `.env*`, `*.pem`, `*.key`, `id_rsa*`) across FS, Git, and Ripwire outputs, and staging-first atomic writes (`--apply`).
- **Frozen Built-in Intrinsics:** Built-in prototypes and constructors are locked against prototype pollution across host/guest boundaries.

See [`docs/SPEC.md`](docs/SPEC.md) for the complete architecture, bytecode specification, and fail-closed cut-list.

---

## Benchmarks: 13/13 Wins vs. Rust / QuickJS

Verified end-to-end CLI medians comparing the legacy Rust `0.3.0` (`rquickjs`) binary against Pure-Go `libcm` (`CGO_ENABLED=0`) under identical `--workspace` and `--max-output 12288` flags (full dataset, p95, peak RSS, and reproducible scripts in [`bench/README.md`](bench/README.md)):

| Workload | Rust `0.3.0` (`rquickjs`) | Pure-Go `libcm` | Speedup |
| --- | ---: | ---: | ---: |
| `M0` Cold start (`return 1 + 1`) | `4.70 ms` | **`4.04 ms`** | **`1.16×`** |
| `M1` CPU loop (100k int ops) | `10.19 ms` | **`6.97 ms`** | **`1.46×`** |
| `M2` JSON stringify + parse (1k objs) | `8.62 ms` | **`7.89 ms`** | **`1.09×`** |
| `M3` RegExp match (500 lines) | `5.54 ms` | **`4.16 ms`** | **`1.33×`** |
| `M4` FS `lib.tree` + `lib.slices` | `5.65 ms` | **`4.48 ms`** | **`1.26×`** |
| `S1` `lib.rw.orient` | `25.99 ms` | **`22.32 ms`** | **`1.16×`** |
| `S2` `lib.rw.open` | `46.09 ms` | **`39.09 ms`** | **`1.18×`** |
| `S3` `lib.rw.blast` | `46.72 ms` | **`17.08 ms`** | **`2.74×`** |
| `S4` Multi-file `lib.grep*` | `6.60 ms` | **`5.53 ms`** | **`1.19×`** |
| `S5` Markdown `lib.sections` | `5.41 ms` | **`4.09 ms`** | **`1.32×`** |
| `S6` `lib.git.multiStatus` | `47.45 ms` | **`43.44 ms`** | **`1.09×`** |
| `S7` `lib.rw.multiCheck` | `197.07 ms` | **`190.86 ms`** | **`1.03×`** |
| `S8` `lib.batchReplace` (dry-run) | `10.06 ms` | **`5.98 ms`** | **`1.68×`** |

- **Portability trade-off:** `10.57 MiB` fully static `CGO_ENABLED=0` binary (zero shared libraries) vs. `2.86 MiB` dynamic `glibc`-linked Rust binary.
- **Extra capabilities:** Native TypeScript execution (`E1`), strict unknown-flag exit `2` (`E2`), and full `--max-output` range compliance up to <!-- sc:cm-max-cap -->1 MiB<!-- /sc:cm-max-cap --> (`E3`).

### Pure-Go Runtime Comparison: `libcm` vs. `goja`

Side-by-side embedded VM comparison against [`dop251/goja`](https://github.com/dop251/goja) (`61795315d335`, Go `1.27.5`, `linux/amd64`, Intel Core i7-14650HX, medians of `-count=5 -benchmem`), isolated in [`bench/goja/`](bench/goja/) so root `libcm/go.mod` remains strictly zero-dependency:

```bash
go test -C bench/goja -run='^$' -bench=. -benchmem -count=5 .
```

| Benchmark | `goja` (time) | `libcm` (time) | Speedup | `goja` (Go heap / allocs) | `libcm` (Go heap / allocs) |
| --- | ---: | ---: | ---: | ---: | ---: |
| **Object Churn (`1k` objs)** | `297.4 µs` | **`69.4 µs`** | **`4.28×`** | `199.7 KB` / `5,880` | **`22 B` / `0`** |
| **Closure Loop (`100` closures)** | `51.8 µs` | **`15.5 µs`** | **`3.35×`** | `44.1 KB` / `622` | **`6 B` / `0`** |
| **JSON Round-Trip** | `9.28 µs` | **`3.82 µs`** | **`2.43×`** | `6.5 KB` / `218` | **`1 B` / `0`** |
| **Arithmetic Loop (`100k` ops)** | `35.96 ms` | **`19.47 ms`** | **`1.85×`** | `13.16 MB` / `645,163` | **`0 B` / `0`** |
| **RegExp Match (`500` lines)** | `623.9 µs` | **`377.2 µs`** | **`1.65×`** | `531.0 KB` / `8,525` | **`230 B` / `0`** |
| **Richards (`COUNT=1000`, V8 v7)** | **`8.03 ms`** | `11.26 ms` | `0.71×` | `36.1 KB` / `1,381` | **`4.3 KB` / `0`** |
| **DeltaBlue (`50`, V8 v7)** | **`3.91 ms`** | `5.27 ms` | `0.74×` | `257.2 KB` / `4,227` | **`9.2 KB` / `659`** |
| **Host Bridge (Go↔JS map)** | **`1.71 µs`** | `2.03 µs` | `0.84×` | `2.2 KB` / `34` | **`348 B` / `3`** |
| **Cold Start (`New` + `1+1`)** | **`2.56 µs`** | `21.16 µs` | `0.12×` | `5.2 KB` / `50` | `138.1 KB` / **`16`** |

**Honest architectural summary:**
- **Execution & Go GC pressure:** `libcm` is **`1.65×`–`4.28×` faster** on arithmetic, closures, JSON, RegExp, and object-allocation workloads with **`0` Go heap allocs/op** (vs. up to `645,163 allocs/op` / `13.16 MB/op` in `goja`). On classic polymorphic OOP suites (`Richards`, `DeltaBlue`), `goja` leads in wall time (`~1.35×`–`1.40×`) while `libcm` cuts Go heap pressure by **`8.5×`–`27.9×`** and enforces deterministic fuel metering + hard arena caps on every step.
- **Cold start & host bridge:** `goja` initializes intrinsics lazily on the Go heap (`2.56 µs` empty cold start) and wraps Go maps directly, whereas `libcm` clones a pre-hardened ES2026 arena image (`21.16 µs`, `16` allocs) and deep-marshals across the isolation boundary (`11.3×` fewer allocs).
- **Feature delta:** `libcm` adds **ES2026 (`100%` Test262)**, **native TypeScript type erasure**, **hard contiguous memory limits**, **fuel metering**, **idle-point durable snapshots**, and **zero external dependencies**.

<details>
<summary><strong>Embedded Engine Microbenchmarks (Go 1.27.5, linux/amd64, Intel Core i7-14650HX)</strong></summary>

Median results from `go test -run='^$' -bench=. -benchmem -count=6`:

| Benchmark | Time | Memory | Allocs |
| --- | ---: | ---: | ---: |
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

</details>

---

## ECMAScript Conformance (Test262)

`libcm` ships an opt-in pure-Go Test262 runner (`internal/test262`) with zero Node or external harness dependencies:

```bash
LIBCM_TEST262_DIR=/path/to/test262 go test -v -run Test262Baseline ./internal/test262
```

Verified live against `tc39/test262` (`24` workers, **`22.7s`** wall time):
- **Discovered:** `53,999` · **Skipped (explicit fail-closed cut-list):** `14,197` · **Executed:** `39,802`
- **Passed:** **`39,802 / 39,802` (`100.00%` of executed)**
  - `language`: **`100.00%`** (`21,661 / 21,661`)
  - `built-ins`: **`100.00%`** (`18,026 / 18,026`)
  - `harness`: **`100.00%`** (`115 / 115`)
- **Failed:** **`0`** · **Panics:** **`0`** · **Out-of-memory:** **`0`** · **Out-of-fuel:** **`0`**
- **Skipped cut-list categories:** `Temporal` (`4,628`), `intl402` (`3,421`), `noStrict` (`1,745`), `staging` (`1,487`), `annexB` (`1,086`), `eval` (`654`), `Atomics` (`389`), `Function` (`233`), `cross-realm` (`173`), `SharedArrayBuffer` (`216`), `ShadowRealm` (`64`), and other explicit fail-closed/out-of-scope features.
- **Implemented ES2026 & Stdlib Scope:** ES classes (`extends`, `super`, private/static fields & blocks), `Symbol`, `async function*` / `for await..of`, static/dynamic/deferred ESM (`import defer`), RegExp `/v` & ES2026 features, `BigInt`, resizable/immutable `ArrayBuffer`, `DataView`, `TypedArray` (incl. `Float16Array` & `Uint8Array` Base64/Hex), `Iterator` helpers, `Promise.{try,allKeyed}`, `Proxy`, `Reflect`, `WeakMap`/`WeakSet`/`WeakRef`/`FinalizationRegistry`, `URL`/`URLSearchParams`, and `TextEncoder`/`TextDecoder`.

---

## Repository Layout

| Path | Role |
| --- | --- |
| `cmd/cm/` & `internal/cmcli/` | Zero-MCP `cm` CLI (`cm run`, `cm stats`, `cm --version`), strict flag validation, output cap, telemetry. |
| `extensions/agy/` | Google Antigravity plugin (`plugin.json`, `rules/AGENTS.md`, `skills/codemode/`). |
| `extensions/vibe/` | Mistral Vibe plugin (`plugin.json`, `skills/cm/SKILL.md`). |
| `scripts/install.sh` | SHA-256 verified prebuilt binary + Antigravity/Vibe plugin installer. |
| `bench/` | Portable A/B engine benchmark harness (`compare-engines.ts`, `codemode-bench.ts`, `compare-ab.ts`). |
| `value/` & `arena/` | 64-bit NaN-boxed `Value`, contiguous `[]byte` arena, interned atoms, safepoint mark-compact GC. |
| `compiler/` & `vm/` | Single-pass TS-erasing lexer/compiler, stackless bytecode VM, fuel metering, ESM loader, stdlib. |
| `host/` & `libops/` | `GoToValue`/`ValueToGo` marshaling, host tool bridge, and workspace-sandboxed `lib.*` prelude. |
| `snapshot/` | Idle-point durable heap/coroutine serializer and validator (`FormatVersion = 3`). |
| `internal/jsregexp/` | Pure-Go ECMAScript RegExp compiler & fuel-metered iterative backtracking VM. |
| `internal/oracle/` & `internal/test262/` | Differential behavioral harness and pure-Go Test262 conformance runner. |

---

## Testing & Validation

```bash
go vet ./...
CGO_ENABLED=0 go build ./...
go test -race ./...
agy plugin validate --strict extensions/agy
```

## License

Licensed under the [Apache License, Version 2.0](LICENSE). Copyright 2026 Marlon Jabbur.
