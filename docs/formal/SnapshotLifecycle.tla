---- MODULE SnapshotLifecycle ----
(***************************************************************************)
(* Formal TLA+ specification of libcm's untrusted snapshot lifecycle:      *)
(*   Capture -> Serialize -> UntrustedWireMutate -> Validate               *)
(*           -> Restore -> Resume <-> GC                                   *)
(*                                                                         *)
(* Mirrors exact fail-closed validation and host budget clamping in:       *)
(*   - arena/snapshot.go (SEC-10 root kinds, SEC-11 ValueArray tail zero,  *)
(*                        SEC-35 unique/bounded KindSymbol symIDs)         *)
(*   - vm/snapshot.go    (SEC-18 suspended frame PC instruction boundary,  *)
(*                        fuelUsed <= fuelLimit & effectiveFuelLimit)      *)
(*   - snapshot/snapshot.go (host ceiling clamping & MinFuelUsed floor)    *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    HostMaxFuelLimit,    \* Host ceiling on FuelLimit (e.g., 4)
    HostMinFuelUsed,     \* Host cumulative fuel floor MinFuelUsed (e.g., 1)
    HostMaxMemoryLimit,  \* Host ceiling on MemoryLimitBytes (e.g., 4)
    MinMemoryLimit,      \* arena.MinMemoryLimit (e.g., 1)
    MaxVACap,            \* Maximum KindValueArray capacity in model (e.g., 2)
    MaxSymID,            \* Upper bound on nextSymID in model (e.g., 4)
    NumSymSlots,         \* Number of KindSymbol cells modeled (e.g., 2)
    MaxPC,               \* Maximum bytecode PC value (e.g., 4)
    ValidPCs             \* Set of valid instruction boundaries in 0..MaxPC (e.g., {0, 2})

Phases == {
    "Idle", "Captured", "Serialized", "Validated",
    "Rejected", "Restored", "Running", "GC"
}

RootSlots == {"RootGlobalObject", "RootArrayProto", "RootAtomTable"}
CellKinds == {"Null", "KindObject", "KindArray", "KindValueArray", "KindString"}
TailIdxs  == 0..(MaxVACap - 1)
SymSlots  == 1..NumSymSlots
PCVals    == 0..MaxPC

\* Wire budget domains extend past host ceilings so adversary can forge inflated limits.
FuelVals  == 0..(HostMaxFuelLimit + 2)
MemVals   == 0..(HostMaxMemoryLimit + 2)
SymVals   == 0..(MaxSymID + 1)

\* Exact per-slot CellKind requirements (arena/snapshot.go:428-441, SEC-10).
ExpectedRootKind(s) ==
    CASE s = "RootGlobalObject" -> "KindObject"
      [] s = "RootArrayProto"   -> "KindArray"
      [] s = "RootAtomTable"    -> "KindValueArray"

StateRec == [
    fuelLimit    : FuelVals,
    fuelUsed     : FuelVals,
    memLimit     : MemVals,
    arenaTop     : MemVals,
    rootKind     : [RootSlots -> CellKinds],
    vaLen        : 0..(MaxVACap + 1),
    vaCap        : 0..MaxVACap,
    vaTail       : [TailIdxs -> {0, 1}],
    hasSuspended : BOOLEAN,
    suspendedPC  : PCVals,
    symIDs       : [SymSlots -> SymVals],
    nextSymID    : 0..MaxSymID
]

VARIABLES
    phase,                 \* Current lifecycle phase
    live,                  \* Live VM state (StateRec)
    wire,                  \* Serialized wire snapshot (possibly adversary-mutated)
    wireMutated,           \* TRUE if adversary mutated wire in "Serialized"
    wireCorruptAtValidate  \* TRUE if last Validate observed structural corruption

vars == <<phase, live, wire, wireMutated, wireCorruptAtValidate>>

-----------------------------------------------------------------------------
(* Validation & Clamping Predicates mirroring arena/vm/snapshot Go code *)

\* Host budget clamping (snapshot/snapshot.go:706-727, 761-766; vm/snapshot.go:513-525).
EffectiveMemLimit ==
    IF wire.memLimit >= MinMemoryLimit /\ wire.memLimit < HostMaxMemoryLimit
    THEN wire.memLimit
    ELSE HostMaxMemoryLimit

EffectiveFuelLimit ==
    IF wire.fuelLimit > 0 /\ wire.fuelLimit < HostMaxFuelLimit
    THEN wire.fuelLimit
    ELSE HostMaxFuelLimit

EffectiveFuelUsed ==
    IF wire.fuelUsed < HostMinFuelUsed
    THEN HostMinFuelUsed
    ELSE wire.fuelUsed

\* SEC-10: Every non-null root slot has its exact required CellKind.
WireRootsValid ==
    \A s \in RootSlots :
        wire.rootKind[s] # "Null" => wire.rootKind[s] = ExpectedRootKind(s)

\* SEC-11: KindValueArray len <= cap and all [len, cap) tail slots are zeroed.
WireValueArrayValid ==
    /\ wire.vaLen <= wire.vaCap
    /\ \A i \in TailIdxs :
         (i >= wire.vaLen /\ i < wire.vaCap) => wire.vaTail[i] = 0

\* SEC-18: Suspended frame PC lies on a valid instruction boundary.
WireSuspendedPCValid ==
    wire.hasSuspended => wire.suspendedPC \in ValidPCs

\* SEC-35: All KindSymbol symIDs are in [1, nextSymID] and pairwise distinct.
WireSymIDsValid ==
    /\ \A i \in SymSlots : wire.symIDs[i] >= 1 /\ wire.symIDs[i] <= wire.nextSymID
    /\ \A i, j \in SymSlots : (i # j) => (wire.symIDs[i] # wire.symIDs[j])

\* Budget consistency checks (arena/snapshot.go:48-53, snapshot/snapshot.go:713-727,
\* vm/snapshot.go:509-525).
WireBudgetValid ==
    /\ wire.memLimit >= MinMemoryLimit
    /\ wire.arenaTop >= MinMemoryLimit
    /\ wire.arenaTop <= wire.memLimit
    /\ wire.arenaTop <= EffectiveMemLimit
    /\ wire.fuelLimit > 0
    /\ wire.fuelUsed <= wire.fuelLimit
    /\ wire.fuelUsed <= EffectiveFuelLimit
    /\ HostMinFuelUsed <= EffectiveFuelLimit

WireValid ==
    /\ WireRootsValid
    /\ WireValueArrayValid
    /\ WireSuspendedPCValid
    /\ WireSymIDsValid
    /\ WireBudgetValid

-----------------------------------------------------------------------------
(* Initial State: clean idle VM within host budgets *)

CleanState == [
    fuelLimit    |-> HostMaxFuelLimit,
    fuelUsed     |-> HostMinFuelUsed,
    memLimit     |-> HostMaxMemoryLimit,
    arenaTop     |-> MinMemoryLimit,
    rootKind     |-> [ s \in RootSlots |-> ExpectedRootKind(s) ],
    vaLen        |-> 1,
    vaCap        |-> MaxVACap,
    vaTail       |-> [ i \in TailIdxs |-> 0 ],
    hasSuspended |-> TRUE,
    suspendedPC  |-> 0,
    symIDs       |-> [ i \in SymSlots |-> i ],
    nextSymID    |-> NumSymSlots
]

Init ==
    /\ phase                 = "Idle"
    /\ live                  = CleanState
    /\ wire                  = CleanState
    /\ wireMutated           = FALSE
    /\ wireCorruptAtValidate = FALSE

-----------------------------------------------------------------------------
(* Lifecycle Transitions *)

\* 1. Capture: export idle VM state (vm/snapshot.go ExportIdleState).
Capture ==
    /\ phase \in {"Idle", "Running"}
    /\ phase'                 = "Captured"
    /\ wire'                  = live
    /\ wireMutated'           = FALSE
    /\ wireCorruptAtValidate' = FALSE
    /\ UNCHANGED live

\* 2. Serialize: encode SnapshotState into binary wire envelope (snapshot/snapshot.go Encode).
Serialize ==
    /\ phase = "Captured"
    /\ phase' = "Serialized"
    /\ UNCHANGED <<live, wire, wireMutated, wireCorruptAtValidate>>

\* 3. UntrustedWireMutate: adversary mutates serialized wire bytes before Restore/Validate.
\*    Covers all five corruption/attack classes:
\*      (a) forged root slot CellKind (SEC-10)
\*      (b) forged ValueArray vaLen/vaCap or non-zero tail slot (SEC-11)
\*      (c) forged suspended frame PC (SEC-18)
\*      (d) forged FuelLimit, FuelUsed, or ArenaLimit/ArenaTop
\*      (e) forged duplicate, zero, or out-of-range KindSymbol symID (SEC-35)
MutateForgeRoot(s, k) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ s \in RootSlots
    /\ k \in CellKinds
    /\ wire'        = [wire EXCEPT !.rootKind[s] = k]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

MutateForgeValueArray(newLen, tailIdx, tailVal) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ newLen \in 0..(MaxVACap + 1)
    /\ tailIdx \in TailIdxs
    /\ tailVal \in {0, 1}
    /\ wire'        = [wire EXCEPT !.vaLen = newLen, !.vaTail[tailIdx] = tailVal]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

MutateForgePC(pc) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ pc \in PCVals
    /\ wire'        = [wire EXCEPT !.hasSuspended = TRUE, !.suspendedPC = pc]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

MutateForgeFuel(fLim, fUsed) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ fLim  \in FuelVals
    /\ fUsed \in FuelVals
    /\ wire' = [wire EXCEPT !.fuelLimit = fLim, !.fuelUsed = fUsed]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

MutateForgeMem(mLim, aTop) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ mLim \in MemVals
    /\ aTop \in MemVals
    /\ wire' = [wire EXCEPT !.memLimit = mLim, !.arenaTop = aTop]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

MutateForgeSymID(slot, sid) ==
    /\ phase = "Serialized"
    /\ ~wireMutated
    /\ slot \in SymSlots
    /\ sid  \in SymVals
    /\ wire'        = [wire EXCEPT !.symIDs[slot] = sid]
    /\ wireMutated' = TRUE
    /\ UNCHANGED <<phase, live, wireCorruptAtValidate>>

\* 4. Validate: fail-closed arena + VM + budget validation (arena/snapshot.go, vm/snapshot.go,
\*    snapshot/snapshot.go). Rejects any structurally corrupt wire snapshot.
Validate ==
    /\ phase = "Serialized"
    /\ IF WireValid THEN
          /\ phase'                 = "Validated"
          /\ wireCorruptAtValidate' = FALSE
       ELSE
          /\ phase'                 = "Rejected"
          /\ wireCorruptAtValidate' = TRUE
    /\ UNCHANGED <<live, wire, wireMutated>>

\* 5. Restore: commit validated state into live VM with host budget clamping and MinFuelUsed floor.
Restore ==
    /\ phase = "Validated"
    /\ phase' = "Restored"
    /\ live'  = [wire EXCEPT
           !.memLimit  = EffectiveMemLimit,
           !.fuelLimit = EffectiveFuelLimit,
           !.fuelUsed  = EffectiveFuelUsed
       ]
    /\ UNCHANGED <<wire, wireMutated, wireCorruptAtValidate>>

\* 6. Resume: enter or continue VM execution, consuming fuel, updating PC/ValueArray/Symbols safely.
ResumeStep(nextPC, newVALen, allocSymSlot) ==
    /\ phase \in {"Restored", "Running"}
    /\ live.fuelUsed < live.fuelLimit
    /\ nextPC \in ValidPCs
    /\ newVALen \in 0..live.vaCap
    /\ allocSymSlot \in ({0} \cup SymSlots)
    /\ (allocSymSlot # 0 => live.nextSymID < MaxSymID)
    /\ phase' = "Running"
    /\ live'  = [live EXCEPT
           !.fuelUsed    = @ + 1,
           !.suspendedPC = nextPC,
           !.vaLen       = newVALen,
           !.vaTail      = [ i \in TailIdxs |-> IF i >= newVALen THEN 0 ELSE live.vaTail[i] ],
           !.nextSymID   = IF allocSymSlot # 0 THEN @ + 1 ELSE @,
           !.symIDs      = IF allocSymSlot # 0
                           THEN [live.symIDs EXCEPT ![allocSymSlot] = live.nextSymID + 1]
                           ELSE live.symIDs
       ]
    /\ UNCHANGED <<wire, wireMutated, wireCorruptAtValidate>>

\* 7. GC: moving mark-compact GC during execution compacts arenaTop without breaking invariants.
BeginGC(newTop) ==
    /\ phase = "Running"
    /\ newTop \in MinMemoryLimit..live.arenaTop
    /\ phase' = "GC"
    /\ live'  = [live EXCEPT !.arenaTop = newTop]
    /\ UNCHANGED <<wire, wireMutated, wireCorruptAtValidate>>

FinishGC ==
    /\ phase = "GC"
    /\ phase' = "Running"
    /\ UNCHANGED <<live, wire, wireMutated, wireCorruptAtValidate>>

\* 8. ResetAfterReject: discard rejected wire payload and return to Idle.
ResetAfterReject ==
    /\ phase = "Rejected"
    /\ phase'                 = "Idle"
    /\ wire'                  = live
    /\ wireMutated'           = FALSE
    /\ wireCorruptAtValidate' = FALSE
    /\ UNCHANGED live

-----------------------------------------------------------------------------
(* Next-State Relation & Specification *)

Next ==
    \/ Capture
    \/ Serialize
    \/ \E s \in RootSlots, k \in CellKinds : MutateForgeRoot(s, k)
    \/ \E n \in 0..(MaxVACap + 1), i \in TailIdxs, v \in {0, 1} : MutateForgeValueArray(n, i, v)
    \/ \E pc \in PCVals : MutateForgePC(pc)
    \/ \E fl \in FuelVals, fu \in FuelVals : MutateForgeFuel(fl, fu)
    \/ \E ml \in MemVals, at \in MemVals : MutateForgeMem(ml, at)
    \/ \E slot \in SymSlots, sid \in SymVals : MutateForgeSymID(slot, sid)
    \/ Validate
    \/ Restore
    \/ \E pc \in ValidPCs, n \in 0..MaxVACap, slot \in ({0} \cup SymSlots) :
         ResumeStep(pc, n, slot)
    \/ \E t \in MinMemoryLimit..HostMaxMemoryLimit : BeginGC(t)
    \/ FinishGC
    \/ ResetAfterReject

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

TypeOK ==
    /\ phase                 \in Phases
    /\ live                  \in StateRec
    /\ wire                  \in StateRec
    /\ wireMutated           \in BOOLEAN
    /\ wireCorruptAtValidate \in BOOLEAN

\* 1. HostLimitsNeverInflated:
\*    Restored and running VMs never exceed host FuelLimit/MemoryLimit ceilings,
\*    never reset FuelUsed below HostMinFuelUsed, and never have FuelUsed > FuelLimit.
HostLimitsNeverInflated ==
    (phase \in {"Idle", "Captured", "Validated", "Restored", "Running", "GC"}) =>
        /\ live.fuelLimit <= HostMaxFuelLimit
        /\ live.memLimit  <= HostMaxMemoryLimit
        /\ live.fuelUsed  >= HostMinFuelUsed
        /\ live.fuelUsed  <= live.fuelLimit
        /\ live.arenaTop  <= live.memLimit

\* 2. RootsKindSafe (SEC-10):
\*    Every non-null root slot in the live VM points to a cell of its exact required CellKind.
RootsKindSafe ==
    \A s \in RootSlots :
        live.rootKind[s] # "Null" => live.rootKind[s] = ExpectedRootKind(s)

\* 3. ValueArrayTailClean (SEC-11):
\*    vaLen <= vaCap and every unused tail slot in [vaLen, vaCap) is zeroed.
ValueArrayTailClean ==
    /\ live.vaLen <= live.vaCap
    /\ \A i \in TailIdxs :
         (i >= live.vaLen /\ i < live.vaCap) => live.vaTail[i] = 0

\* 4. SuspendedPCValid (SEC-18):
\*    Every suspended frame's PC is a valid instruction boundary.
SuspendedPCValid ==
    live.hasSuspended => live.suspendedPC \in ValidPCs

\* 5. SymbolIDsUniqueMonotonic (SEC-35):
\*    All KindSymbol symIDs in the live VM are pairwise distinct and bounded by [1, nextSymID].
SymbolIDsUniqueMonotonic ==
    /\ \A i \in SymSlots : live.symIDs[i] >= 1 /\ live.symIDs[i] <= live.nextSymID
    /\ \A i, j \in SymSlots : (i # j) => (live.symIDs[i] # live.symIDs[j])

\* 6. NoCorruptRestoreEntersRun:
\*    Any structurally corrupt wire payload is rejected at Validate and never
\*    reaches Validated, Restored, Running, or GC.
NoCorruptRestoreEntersRun ==
    (phase \in {"Validated", "Restored", "Running", "GC"}) =>
        /\ ~wireCorruptAtValidate
        /\ WireValid

====
