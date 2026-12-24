# `libcm` — Pure-Go Agent-CodeMode JS/TS Subset Engine Specification

> **Status:** Design & Specification (`2026-12-12`, `libcm`).
> **Language & Runtime:** Pure Go (`CGO_ENABLED=0`), zero external C/WASM/FFI dependencies.
> **Target Consumers:** Host agent runtimes (tool orchestration & hooks), durable JS workflow engines, and built-in `lib.*` codemode helpers.

---

## 1. Problem Statement & Empirical Baseline

Audit of existing Go-embedded JS host stacks (agent tool orchestration, durable JS workflows, and codemode helper suites) established the following facts:

1. **Conventional Go-embedded JS runtimes (`dop251/goja`):**
   - Fast pure-Go cold start (`22.8 µs`), warm (`79.8 µs`), hooks (`4.6 µs`), and already supports `async`/`await` + `Promise.all`.
   - **Structural gaps that `goja` cannot solve natively:**
     - **No hard per-VM memory cap (`memoryLimit`):** Allocations live on the Go GC heap; a pathological agent script can pressure or OOM the entire host runtime.
     - **No suspend-anywhere / heap snapshot:** Durable JS workflow engines must replay scripts from the top on every resume/restart; mid-script state cannot be suspended and resumed durably across process restarts.
     - **No native TypeScript type erasure:** Agents frequently emit TS annotations (`: string`, `interface`, `as`, `satisfies`), which fail to parse in `goja` unless stripped externally.
2. **Host-runtime codemode integration gaps:**
   - Legacy tool contracts often carry mismatched meta-tool names or inconsistent declaration schemas between advertised TypeScript signatures and runtime bindings (`state.{get,set,del}`).
   - Host profiles need explicit opt-in configuration flags (`enable_code_mode` and `code_mode_only`) rather than ad-hoc per-session toggles.
3. **Actual agent & codemode workload profile:**
   - The `lib.*` codemode specification exposes **35 host-facing `lib.*` helpers** across 5 families (Files/Docs: 10, Search: 5, Execution/Composition: 5, Git: 7, Ripwire: 8) plus **7 pure context-reduction helpers** (`truncate`, `headTail`, `numberLines`, `groupBy`, `pick`, `dedupe`, `compact`).
   - Agent scripts do **not** need full browser/Node/ECMAScript `test262` compliance. They orchestrate host calls (`tools.call`, `mcp.call`, `lib.*`, `wf.step`, `state.*`), filter/transform JSON/strings/arrays/regex, handle `async`/`await` + `Promise.all`, and return a bounded structured JSON payload.

---

## 2. Design Goals & Non-Goals

### Goals
1. **Single-Arena Deterministic Memory (`memoryLimit`):** All VM state (values, strings, objects, arrays, frames, bytecode, closures, pending host calls) lives in a single contiguous `[]byte` arena addressed by `uint32` 8-byte-aligned offsets. Hitting `memoryLimit` runs one GC pass and, if still full, aborts immediately (`ErrOutOfMemory`, uncatchable by JS `try/catch`).
2. **Stackless Iterative VM with Fuel Metering & Suspend-Anywhere:** Zero Go-stack recursion on JS calls. Deterministic fuel charging (`ErrOutOfFuel` / `StatusOutOfFuel`) and clean parking on sync/async host calls (`StatusHostCall` / `StatusIdle`).
3. **Idle-Point Durable Snapshots:** Ability to serialize and restore VM heap + suspended `async` frames + pending `HostCall` records across process restarts (enabling true suspend/resume for durable workflow engines without requiring top-to-bottom replay).
4. **Native TypeScript Type Erasure:** Single-pass inline TS type-skipper (`: Type`, generics `<T>`, `as`, `satisfies`, `!`, `interface`, `type`, `import type`) so LLM-authored TS/JS snippets run out of the box.
5. **First-Class `lib.*` Compatibility & Native Go Bridge:** Direct Go `any`/JSON <-> Arena materialization (zero double-JSON overhead) and ability to run the 35+7 `lib.*` codemode helpers cleanly (either via Go host ops + JS prelude or direct native Go leaf ops).
6. **Strict Security & Determinism by Construction:** Always strict mode; zero ambient authority (no FS, network, wall-clock, or PRNG unless injected by host); immutable frozen globals/intrinsics.

### Non-Goals (Explicit Fail-Closed Cut-List)
Every omitted construct fails closed at parse or runtime with `ErrUnsupportedSyntax` / a clear `SyntaxError` or `TypeError` — never silently misbehaving:
- **No `eval`, `new Function`, `with`, or sloppy mode (`noStrict`).** Global `Function` exists only as a frozen fail-closed stub returning `ErrUnsupportedSyntax`.
- **No Annex B** legacy browser semantics.
- **No `SharedArrayBuffer`, `Atomics`, `Intl`, or `Temporal`.**
- **No Node/browser I/O APIs** (zero ambient filesystem, network, timer, or process APIs; only host-injected capabilities and `Config.ModuleResolver` when configured).
- **No `decorators`, `using`/`await using`, `Symbol.species`, or `Symbol.unscopables`.**
- **No external bytecode transpiler or duplicate hot-interpreter loop:** Re-entrant builtins (`Array.prototype.map`, `Promise.all`, etc.) are compiled into the prebuilt base image calling Go `@leaf` intrinsics (`vm/stdlib*.go`).
- **No custom backtracking JS RegExp VM:** Uses Go stdlib `regexp` (RE2 — linear-time, ReDoS-immune) with LRU cache and fail-closed rejection of unsupported JS-only regex features (`\1` backreferences, lookaround `(?=...)`/`(?<=...)`, named groups, `/v` flag).

---

## 3. Architecture (Pure-Go Stackless Arena Design)

```mermaid
flowchart LR
    Src["JS / TS Source"] --> Lex["Single-Pass Lexer + TS Type Eraser"]
    Lex --> Comp["Bytecode Compiler + Deferred Var Resolver"]
    Comp --> VM["Stackless Arena VM (Fuel + Safepoints)"]
    Base["Prebuilt Base Image (Prelude + Intrinsics)"] -->|"memcpy"| Arena["Contiguous []byte Arena (u32 offsets, hard memoryLimit)"]
    VM <--> Arena
    VM -->|"StatusHostCall / StatusIdle"| Host["Go Host Bridge (tools, mcp, lib.*, wf.*, state, log)"]
    Arena -->|"Mark-Compact GC at Safepoints"| Arena
    Arena -->|"Idle-Point Snapshot"| Snap["Durable Snapshot Codec (JSON/Binary)"]
```

### 3.1 Arena & Value Representation (`arena/`, `value/`)
- **64-bit NaN-boxed `Value` (`uint64`):**
  - Canonical IEEE-754 `float64` for numbers; upper 16 bits `0xFFF8` for immediate tags (`undefined`, `null`, `bool`, `int32`, `hole`, `tdz`) and traced `uint32` arena handles (`string`, `object`, `host_ref`, `internal`).
- **8-byte Cell Header:** `[kind uint8, gcBits uint8, flags uint16, size uint32]`.
- **Strings:** UTF-8/Latin-1 flat cells + optional slice view (add ropes only if benchmarks prove `+=` pressure). Interned `Atom` table for property keys.
- **Objects & Arrays:** Dense `ValueArray` for arrays; simple open-addressed `PropTable` (or shape + prop table) for objects.
- **Safepoint-Only Mark-Compact GC:** Allocation bump-allocates and sets `gcPending` on threshold; collection runs only at instruction/frame safepoints using a 4-pass in-place sliding mark-compact collector (single generation in v1; immutable base-image prefix skipped).
- **Hard `memoryLimit`:** Enforced on every arena growth; triggers one GC + retry; if still exceeded, aborts immediately with `ErrOutOfMemory` (never catchable in JS).

### 3.2 Language Subset & Compiler (`compiler/`)
- **Single-pass recursive-descent parser + lexer checkpoint/rewind** (no AST) emitting compact stack bytecode, followed by a deferred variable/closure resolver (`BoxCell` upvalues, TDZ checks).
- **Supported JS/TS subset (calibrated to agent scripts, `lib.*` codemode, and Phases A1–A3):**
  - Declarations & control flow: `const`, `let`, `var`, `if`/`else`, `for`, `for..of`, `for..in`, `for await..of`, `while`, `do..while`, `switch`, `break`, `continue`, `return`, `try`/`catch`/`finally`, `throw`.
  - Functions, classes & coroutines: `function`, arrow `=>`, `class`/`extends`/`super` (private/static fields & methods, getters/setters), default params, rest/spread (`...`), destructuring (`{a, b}`, `[x, y]`), `async`/`await`, `Promise.all`/`race`/`resolve`/`reject`, `function*`/`yield`/`yield*`, and `async function*`.
  - ES Modules (Phase A3): static `import`/`export` and dynamic `import()`, resolved exclusively through a host-supplied `Config.ModuleResolver` (failing closed when unset).
  - Modern ergonomic syntax LLMs write constantly: template literals `` `${x}` ``, optional chaining `?.`, nullish coalescing `??`, logical assignment (`||=`, `&&=`, `??=`), `BigInt` literals (`1n`), computed property names, shorthand properties.
  - TS type erasure: `: Type`, generics `<T>`, `as Type`, `satisfies Type`, non-null `!`, `interface`, `type`, `import type`.

### 3.3 Stackless VM, Host Bridge & Snapshots (`vm/`, `host/`, `snapshot/`)
- **Arena Call Frames:** `[callee, this, args..., 6-Value header (prevBP, prevHP, retPC, argc, flags/continuation, newTarget), locals..., operand stack]`.
- **Continuation Tags:** `PushResult`, `DiscardResult`, `Replace(slot)`, `Retry(slot)` for re-entrant calls into prelude builtins without Go stack recursion.
- **Host Integration (`host/`):**
  - Direct `GoToValue(arena, any)` and `ValueToGo(arena, val, limits)` with strict depth/node/byte budgets.
  - Sync host calls (`StatusHostCall`) and async host calls (`StatusIdle` + pending call table + `Promise` resolution).
  - Prebuilt base image (`Image`) cached in Go memory so `Instance` creation is a single `copy()` (~tens of microseconds).
- **Idle-Point Snapshots (`snapshot/`):**
  - Export/import at `StatusIdle` (no active stack frames or pending microtasks; only heap objects, suspended `async` frames, closures, and open `HostCall` records).
  - Named intrinsic/host-fn registry + script source hash verification on restore.

### 3.4 Built-in Stdlib & `lib.*` Codemode Alignment (`vm/stdlib*.go`, `libops/`)
- **Core JS stdlib (Go `@leaf` intrinsics + JS prelude):**
  - `Object` (`keys`, `values`, `entries`, `fromEntries`, `assign`, `hasOwn`, `freeze`, `isFrozen`, `defineProperty`, `getOwnPropertyDescriptor`, `getPrototypeOf`, `setPrototypeOf`, `create`, etc.)
  - `Array` (`isArray`, `from`, `of`, `push`, `pop`, `shift`, `unshift`, `slice`, `splice`, `concat`, `join`, `indexOf`, `includes`, `find`, `findIndex`, `filter`, `map`, `reduce`, `some`, `every`, `forEach`, `sort`, `reverse`, `flat`, `flatMap`)
  - `String` (`length`, `slice`, `substring`, `split`, `trim`, `trimStart`, `trimEnd`, `toLowerCase`, `toUpperCase`, `startsWith`, `endsWith`, `includes`, `indexOf`, `lastIndexOf`, `replace`, `replaceAll`, `match`, `matchAll`, `padStart`, `padEnd`, `repeat` [capped], `charCodeAt`, `codePointAt`, `fromCharCode`)
  - `Number`, `BigInt`, `Math`, `Boolean`, `Symbol`, `JSON` (`parse`, `stringify`), `Error`/`TypeError`/`RangeError`/`SyntaxError`, `Map`, `Set`, `WeakMap`, `WeakSet`, `WeakRef`, `FinalizationRegistry`, `Proxy`, `Reflect`, `ArrayBuffer`, `DataView`, `TypedArray`, `URL`/`URLSearchParams`, `TextEncoder`/`TextDecoder`, `Promise`, `Date` (host-seeded clock only), `RegExp` (Go RE2 wrapper), and frozen fail-closed `Function` stub.
- **Built-in `lib.*` Codemode Prelude:**
  - Pure context-reduction helpers (`truncate`, `headTail`, `numberLines`, `groupBy`, `pick`, `dedupe`, `compact`) compiled directly into the base image.
  - Adapter contract matching `createLibWithOps(ops)` (`read`, `range`, `list`, `search`, `run`, `git.*`, `rw.*`) so host runtimes can expose all 35 `lib.*` helpers behind existing sandbox, read-only, and audit boundaries.

### 3.5 MCP-over-CodeMode & Script Ergonomics
Prior art in MCP-over-codemode architectures (such as `@earendil-works/pi-codemode` and `@earendil-works/pi-mcp`) established high-leverage patterns that `libcm` and host integrations adopt directly:
- **MCP `exposure: "codemode"` by default:** MCP servers connect without bloating the LLM prompt with dozens of tool schemas; instead, tools are exposed inside the VM under unified identifier-normalized `tools.<name>(args)` (e.g. `tools.mcp__server__tool` / `tools["my-tool"]`) plus `ALL_TOOLS` (`{name, description}`) and on-demand schema discovery (`tool-search` / `mcp.search` returning compact `.d.ts` signatures).
- **Rich, bounded script outputs:** First-class `text(val)` (appends structured output item), `image(dataURLOrBlock)` (accepts base64 `data:` / MCP image blocks, rejects remote URLs), `console.{log,info,warn,error,debug}`, and `exit()` (clean early exit preserving emitted outputs and `store` writes).
- **Unsettled-promise deadlock detection:** Because the VM has zero timers/ambient I/O, if the microtask queue drains with `0` pending host calls while the top-level promise is still pending, `libcm` fails fast with `ErrDeadlock` instead of hanging until `timeoutMs`.
- **Synchronous `store(key, val)` / `load(key)`:** Lightweight JSON KV persistence across script invocations (complementing host CAS `state.{get,set,del}`), keeping large intermediate tool results out of the LLM context.
- **Zero nested-call context leakage:** Intermediate MCP/tool call payloads live only inside the VM arena and never enter the LLM conversation transcript; only `text`/`image` outputs and the final `return` value cross the boundary.

---

## 4. Phased Implementation Plan (Idle-Quota Friendly)

Each phase is self-contained, independently testable (`go test -race ./...`), and verified against external JS engines (QuickJS / Node) via a behavioral oracle plus stress tests (`--gc-stress`, `--fuel-slice`, `memoryLimit` fuzzing).

| Phase | Scope | Deliverables | Verification & Audit Gate |
|---|---|---|---|
| **Phase 0: Scaffolding & Oracle Harness** | `libcm` Go module (`go.mod`, `CGO_ENABLED=0`), package layout, test oracle runner (`testdata/` corpus of real agent codemode scripts + `lib.*` tests). | `go.mod`, `internal/oracle`, initial benchmark harness (`goja` vs `libcm`). | `go vet`, `go test -race`, deterministic CI baseline. |
| **Phase 1: Arena, Values & Mark-Compact GC** | Contiguous `[]byte` arena, 64-bit NaN-boxed `Value`, cell headers, flat strings, `Atom` table, dense arrays, `PropTable` objects, 4-pass sliding mark-compact GC, hard `memoryLimit` (`ErrOutOfMemory`). | `arena/`, `value/`, `gc/`. | GC stress tests (collect every allocation safepoint), OOM boundary tests, zero Go heap leaks. |
| **Phase 2: Compiler & TS Type Eraser** | Single-pass lexer with checkpoint/rewind, strict JS parser + TS type-skipper (`: Type`, `<T>`, `as`, `satisfies`, `interface`, `type`, `import type`), stack bytecode emitter, deferred var/upvalue resolver, fail-closed rejection of excluded features (`eval`, `new Function`, `with`, etc.). | `compiler/` (`lexer`, `ts`, `parser`, `resolve`, `bytecode`). | Golden bytecode/disasm tests + TS erasure oracle tests + negative fail-closed tests. |
| **Phase 3: Stackless VM, Fuel & Core Stdlib** | Iterative trampoline (`step`), arena frames, `Continuation` tags, fuel metering (`OutOfFuel`), exceptions/`try`/`catch`/`finally`, closures, JS prelude + Go `@leaf` intrinsics (`Object`, `Array`, `String`, `JSON`, `Math`, `Map`, `Set`, Go RE2 `RegExp`, `Error`), base image `memcpy` cloning. | `vm/` (`vm.go`, `step.go`, `ops.go`, `stdlib*.go`). | Differential oracle tests against QuickJS/Node + `--fuel-slice` determinism tests + benchmark vs `goja`. |
| **Phase 4: `async`/`await`, Coroutines, Host Bridge & `lib.*`** | Suspended `async` & `function*`/`yield`/`yield*` frames, microtask queue, `Promise` + `Promise.all`, sync/async Go host bridge (`GoToValue`/`ValueToGo`), deadlock detection, and full 35+7 `lib.*` test suite running inside `libcm`. | `vm/promise.go`, `vm/suspend.go`, `host/`, `libops/`. | Run full `lib.*` helper suite + agent codemode corpus inside `libcm`; compare latency/allocs/peak RSS against `goja`. |
| **Phase 5 & 5.5: Idle-Point Durable Snapshots & Base Image** | Snapshot serializer/deserializer at `StatusIdle` (heap + suspended `async` frames + pending `HostCall` table + named host-fn bindings + script hash check) and fast base-image cloning. | `snapshot/`, `vm/base_image.go`. | Suspend-at-every-idle-point round-trip tests (serialize -> fresh `Instance` -> resume -> identical result). |
| **Phases A1–A3: Language & Stdlib Expansion + Test262 Baseline** | **A1:** ES classes (`extends`/`super`/private/static), `Symbol`, property descriptors. **A2:** `BigInt`, `ArrayBuffer`/`DataView`/`TypedArray`, `async function*`/`for await..of`, `URL`/`TextEncoder`/`TextDecoder`. **A3:** `Proxy`/`Reflect`, `WeakMap`/`WeakSet`/`WeakRef`/`FinalizationRegistry`, static/dynamic ESM (`Config.ModuleResolver`), and opt-in `internal/test262` runner (`16,735 / 37,557` executed passing, `0` panics; see [README.md](../README.md#ecmascript-conformance-test262)). | `compiler/esm.go`, `compiler/parser_class.go`, `vm/class_ops.go`, `vm/esm.go`, `vm/stdlib_*.go`, `internal/test262/`. | `go test -race ./...`, differential corpus, snapshot round-trips, and Test262 baseline (`LIBCM_TEST262_DIR=... go test -v -run Test262Baseline ./internal/test262`). |
| **Phase 6: Host Runtime Integration (Opt-In)** | Implement host codemode & hook runners backed by `libcm` (clean `codemode` tool name, aligned `state.{get,set,del}` declarations, profile-level `enable_code_mode`/`code_mode_only` flags, MCP `exposure: "codemode"`, and `lib.*` helpers) + snapshot-based durable JS workflows. | Host runtime adapters (external consumers). | Paired cohort benchmark (`goja` vs \`libcm\`), security audit, soak verification. |

---

## 5. Decisions (All Locked)
1. **[Locked] Coroutine IR for `lib.*` Helpers:** `libcm` Phase 4 **includes** `function*`/`yield`/`yield*` (reusing the same arena frame-suspension mechanism as `async`/`await`) so coroutine-based `lib.*` helpers run verbatim without rewriting the 35+7 helper suite.
2. **[Locked] Tool Name & Profile Wiring Deferred to Phase 6:** Keep host-side tool naming (`codemode`), `state.*` declaration alignment, and profile-level codemode wiring (`enable_code_mode`/`code_mode_only`) in Phase 6 host adapters rather than retrofitting legacy `goja` layers.
