# `libcm`

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Pure-Go (`CGO_ENABLED=0`), zero-dependency engine for executing an agent-codemode JS/TS subset inside a single contiguous memory arena with deterministic fuel metering, native TypeScript type erasure, and idle-point durable snapshots.

See [docs/SPEC.md](docs/SPEC.md) for the complete architecture, subset definition, fail-closed cut-list, and phased implementation plan.

## Installation

```bash
go get github.com/mjabbur/libcm
```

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

## Performance Highlights (Perf Wave 3)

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
