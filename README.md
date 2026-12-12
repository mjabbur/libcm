# `libcm`

Pure-Go (`CGO_ENABLED=0`), zero-dependency engine for executing an agent-codemode JS/TS subset inside a single contiguous memory arena with deterministic fuel metering, native TypeScript type erasure, and idle-point durable snapshots.

See [docs/SPEC.md](docs/SPEC.md) for the complete architecture, subset definition, fail-closed cut-list, and phased implementation plan.

## Guarantees

- **Pure Go (`CGO_ENABLED=0`)**: Zero external Go dependencies and zero C/WASM/FFI bindings.
- **Hard Arena Memory Cap**: All VM objects, strings, call frames, and closures live in a single `uint32`-addressed `[]byte` arena with safepoint mark-compact GC (`ErrOutOfMemory`).
- **Stackless Iterative VM & Fuel Metering**: Zero Go call-stack recursion on guest calls; bounded execution (`ErrOutOfFuel`) and unsettled-promise deadlock detection (`ErrDeadlock`).
- **Native TypeScript Type Erasure**: Single-pass inline erasure for `: Type`, `<T>`, `as`, `satisfies`, `!`, `interface`, `type`, and `import type`.
- **Fail-Closed Cut-List**: Excluded dynamic or unbounded constructs (`eval`, `new Function`, `with`, `Proxy`, `BigInt`, runtime `import`/`export`) fail closed with `ErrUnsupportedSyntax` / `ErrSyntax`.

## Package Layout

- `value/` — 64-bit NaN-boxed `Value` representation and immediate/arena tag helpers.
- `arena/` — Contiguous `[]byte` arena allocator, cell headers, interned atoms, and safepoint mark-compact GC.
- `compiler/` — Single-pass lexer with TS type erasure, recursive-descent bytecode emitter, and deferred upvalue resolver.
- `vm/` — Stackless iterative bytecode VM, arena frames, continuations, and fuel metering.
- `stdlib/` — Go `@leaf` intrinsics (`Object`, `Array`, `String`, `JSON`, `Math`, `Map`, `Set`, RE2 `RegExp`, `Error`) and JS prelude.
- `host/` — Direct `GoToValue` / `ValueToGo` marshaling, host tool bridge, and base-image cloning.
- `snapshot/` — Idle-point durable heap/coroutine serializer and validator.
- `internal/oracle/` — Behavioral differential test harness and golden agent-codemode corpus (`testdata/corpus/`).
