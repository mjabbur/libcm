# Formal Verification Specifications (TLA+)

This directory contains Layer 2 formal TLA+ specifications modeling `libcm`'s core async/GC and untrusted snapshot-restore state machines.

## Specifications

| Spec | Config | Scope |
| --- | --- | --- |
| `AsyncLifecycle.tla` | `AsyncLifecycle.cfg` | Coordinated `vm.promises` table, Promise arena object identity (`objOff` / `slotPromiseObj`), resolving closures, suspended frames (`async` / `generator` / `async_generator`), microtasks, moving mark-compact GC, and follow-up sweep. |
| `SnapshotLifecycle.tla` | `SnapshotLifecycle.cfg` | `Capture -> Serialize -> UntrustedWireMutate -> Validate -> Restore -> Resume <-> GC`, covering adversarial wire corruption and host resource-budget clamping. |

## Running TLC

Once Java (`java` >= 17) and `tla2tools.jar` (from [TLA+ releases](https://github.com/tlaplus/tlaplus/releases)) are installed:

```bash
# Check AsyncLifecycle (exhaustive BFS)
java -XX:+UseParallelGC -cp /path/to/tla2tools.jar tlc2.TLC \
  -workers auto -config docs/formal/AsyncLifecycle.cfg docs/formal/AsyncLifecycle.tla

# Check SnapshotLifecycle (exhaustive BFS)
java -XX:+UseParallelGC -cp /path/to/tla2tools.jar tlc2.TLC \
  -workers auto -config docs/formal/SnapshotLifecycle.cfg docs/formal/SnapshotLifecycle.tla
```

Syntax-only validation (SANY):

```bash
java -cp /path/to/tla2tools.jar tla2sany.SANY docs/formal/AsyncLifecycle.tla docs/formal/SnapshotLifecycle.tla
```

Both `.cfg` files use small finite model bounds (`MaxPIDs = 2`, `MaxObjs = 3`, `HostMaxFuelLimit = 3`, etc.) so exhaustive model checking finishes in seconds.

## Invariant-to-Code Mapping

### `AsyncLifecycle.tla`

| TLA+ Invariant | Go Implementation | Go Tests |
| --- | --- | --- |
| `TypeOK` | `vm/promise.go` (`promiseRecord`, `promiseState`), `vm/suspend.go` (`SuspendedFrame`, `SuspendState`) | `vm/wave5c_date_promise_test.go`, `vm/wave6c_promise_esm_test.go` |
| `NoPIDAliasing` | `vm/promise.go` (`makeResolvingFunctions` stores `slotPromiseObj`, `invokeResolvingFunc` verifies `vm.promises[pid].objOff == pObj.RefOffset()`), `vm/vm.go` (`collectGC` remaps `objOff` and roots reachable resolver slots) | `vm/gc_zeal_test.go`, `vm/security_phase4a_test.go`, `vm/fuzz_test.go` |
| `NoDanglingSuspendedAwait` | `vm/vm.go` (`collectGC` `pinnedPIDs` marks `sf.PromiseID`, reaction `childPID`, combinators, microtasks), `vm/suspend.go` (`execAwait`), `vm/step.go` (`canReclaimSuspendedFrames`) | `vm/gc_zeal_test.go`, `vm/security_phase4a_test.go`, `vm/fuzz_test.go` |
| `NoDeadSettledLeak` | `vm/promise.go` (`maxLivePromises`, `isPromiseReclaimable`, `newPromise`), `vm/vm.go` (`collectGC` promise reclamation + `reclaimedRefResult` / `inPromiseSweepGC` follow-up sweep) | `vm/perf_wave2b_promise_test.go`, `vm/security_phase4a_test.go` |
| `NoDoubleSettle` | `vm/promise.go` (`slotAlreadyResolved` `KindBoxCell` gate in `invokeResolvingFunc`, `pr.state != promisePending` guard in `resolvePromise` / `fulfillPromise` / `rejectPromise`) | `vm/wave5c_date_promise_test.go`, `vm/wave6c_promise_esm_test.go` |

### `SnapshotLifecycle.tla`

| TLA+ Invariant | Go Implementation | Go Tests |
| --- | --- | --- |
| `TypeOK` | `arena/snapshot.go`, `vm/snapshot.go`, `snapshot/snapshot.go` | `snapshot/snapshot_test.go`, `snapshot/audit_snapshot_test.go` |
| `HostLimitsNeverInflated` | `snapshot/snapshot.go` (`Restore` clamps `MemoryLimitBytes` and `FuelLimit` to host ceilings and enforces `MinFuelUsed` floor), `vm/snapshot.go` (`RestoreIdleState` validates `FuelUsed <= FuelLimit` and `<= effectiveFuelLimit`) | `snapshot/security_phase3_test.go`, `snapshot/audit_snapshot_test.go` |
| `RootsKindSafe` (`SEC-10`) | `arena/snapshot.go` (`expectedRootSlotKind`, `validateCellRefs` `KindRoots`) | `snapshot/security_phase3_test.go`, `snapshot/fuzz_test.go` |
| `ValueArrayTailClean` (`SEC-11`) | `arena/snapshot.go` (`validateCellBounds` `vaLen <= vaCap`, `validateCellRefs` zero-check on `[n, capVal)`) | `snapshot/security_phase3_test.go`, `snapshot/fuzz_test.go` |
| `SuspendedPCValid` (`SEC-18`) | `vm/snapshot.go` (`buildProtoCodeMap`, `RestoreIdleState` suspended `PC`, `TryStack`, and `Pending` boundary checks) | `snapshot/security_phase3_test.go`, `snapshot/wave8c_fuzz_test.go` |
| `SymbolIDsUniqueMonotonic` (`SEC-35`) | `arena/snapshot.go` (`validateLiveCells` `KindSymbol` checks `symID != 0`, `symID <= symCounter`, and duplicate `seenSymIDs`) | `snapshot/security_phase3_test.go`, `snapshot/class_symbol_snapshot_test.go` |
| `NoCorruptRestoreEntersRun` | `arena/snapshot.go` (`RestoreSnapshotWithStarts`), `vm/snapshot.go` (`RestoreIdleState`), `snapshot/snapshot.go` (`Restore`) | `snapshot/fuzz_test.go`, `snapshot/onda3_fuzz_test.go`, `snapshot/wave8c_fuzz_test.go` |
