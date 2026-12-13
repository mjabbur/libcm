# `libcm`

Pure-Go (`CGO_ENABLED=0`), zero-dependency engine for executing an agent-codemode JS/TS subset inside a single contiguous memory arena with deterministic fuel metering, native TypeScript type erasure, and idle-point durable snapshots.

See [docs/SPEC.md](docs/SPEC.md) for the complete architecture, subset definition, fail-closed cut-list, and phased implementation plan.

## Guarantees

- **Pure Go (`CGO_ENABLED=0`)**: Zero external Go dependencies and zero C/WASM/FFI bindings.
- **Hard Arena Memory Cap**: All VM objects, strings, call frames, and closures live in a single `uint32`-addressed `[]byte` arena with safepoint mark-compact GC (`ErrOutOfMemory`).
- **Stackless Iterative VM & Fuel Metering**: Zero Go call-stack recursion on guest calls; bounded execution (`ErrOutOfFuel`) and unsettled-promise deadlock detection (`ErrDeadlock`).
- **Native TypeScript Type Erasure**: Single-pass inline erasure for `: Type`, `<T>`, `as`, `satisfies`, `!`, `interface`, `type`, and `import type`.
- **Fail-Closed Cut-List**: Excluded dynamic or unbounded constructs (`eval`, `new Function` — global `Function` exists as a frozen fail-closed stub — `with`, sloppy mode/`noStrict`, Annex B, `Intl`/`Temporal`, `SharedArrayBuffer`/`Atomics`, and Node/browser I/O APIs) fail closed with `ErrUnsupportedSyntax` / `ErrSyntax`. Runtime ES modules (`import`/`export`, dynamic `import()`) require an explicit host-supplied `Config.ModuleResolver` and fail closed when unset.

## Implemented Scope (Phases 0–5 + A1–A3)

Beyond the core stackless arena VM, fuel metering, host bridge, `libops` codemode prelude, and idle-point durable snapshots, Phases A1–A3 added:
- **Language & Classes**: ES classes (`extends`, `super`, private/static fields & methods, getters/setters), `Symbol` and property descriptors, `async function*` / `for await..of`, and static/dynamic ESM (`import`/`export`, `import()` via `Config.ModuleResolver`).
- **Stdlib & Binary Types**: `BigInt`, `ArrayBuffer`, `DataView`, `TypedArray`, `Proxy`, `Reflect`, `WeakMap`, `WeakSet`, `WeakRef`, `FinalizationRegistry`, `URL`/`URLSearchParams`, `TextEncoder`/`TextDecoder`, plus frozen built-in intrinsics.

## Package Layout

- `value/` — 64-bit NaN-boxed `Value` representation and immediate/arena tag helpers.
- `arena/` — Contiguous `[]byte` arena allocator, cell headers, interned atoms, and safepoint mark-compact GC.
- `compiler/` — Single-pass lexer with TS type erasure, recursive-descent bytecode emitter, ESM parser, and deferred upvalue resolver.
- `vm/` — Stackless iterative bytecode VM, arena frames, continuations, fuel metering, ESM loader, and built-in stdlib intrinsics (`stdlib*.go`).
- `host/` — Direct `GoToValue` / `ValueToGo` marshaling, host tool bridge, and base-image cloning.
- `libops/` — Built-in `lib.*` codemode prelude and host adapter contracts.
- `snapshot/` — Idle-point durable heap/coroutine serializer and validator.
- `internal/oracle/` — Behavioral differential test harness and golden agent-codemode corpus (`testdata/corpus/`).
- `internal/test262/` — Opt-in pure-Go ECMAScript Test262 conformance runner.

## ECMAScript Conformance (Test262)

`internal/test262` provides an opt-in pure-Go Test262 runner (no Node or external harness dependencies):

```bash
LIBCM_TEST262_DIR=/path/to/test262 go test -v -run Test262Baseline ./internal/test262
```

Verified baseline against `tc39/test262` (24 workers):
- **Discovered:** `53,999` · **Skipped (cut-list):** `16,442` · **Executed:** `37,557`
- **Passed:** `16,735 / 37,557` (`44.56%`)
  - `language`: `56.48%` (`11,576 / 20,497`)
  - `built-ins`: `29.98%` (`5,079 / 16,943`)
  - `harness`: `68.38%` (`80 / 117`)
- **Panics:** **`0`** (`out-of-fuel`: `25`, `out-of-memory`: `13`)

Skipped tests reflect the explicit security/scope cut-list (`Temporal`, `intl402`, `staging`, `annexB`, `noStrict`, `eval`, `new Function`, `with`, `Atomics`, `SharedArrayBuffer`, `cross-realm`, and `module` pending Test262 harness resolver wiring). A portion of the remaining `built-ins` failures is intentional because `libcm` freezes built-in intrinsics by construction.
