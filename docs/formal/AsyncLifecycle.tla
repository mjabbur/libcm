---- MODULE AsyncLifecycle ----
(***************************************************************************)
(* Formal TLA+ specification of libcm's coordinated async lifecycle:       *)
(*   - vm.promises table (vm/promise.go)                                   *)
(*   - Promise arena objects (objOff) & slotPromiseObj identity checks     *)
(*   - Resolving closures with per-pair [[AlreadyResolved]] gate           *)
(*   - Suspended frames (async, generator, async_generator in vm/suspend.go) *)
(*   - Moving mark-compact GC, pinned/referenced PIDs, and follow-up sweep *)
(*     (vm/vm.go collectGC, vm/step.go canReclaimSuspendedFrames)          *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    MaxPIDs,          \* Maximum promise table slots (e.g., 2)
    MaxObjs,          \* Maximum arena Promise object offsets (e.g., 3)
    MaxFrames,        \* Maximum suspended frame slots (e.g., 2)
    MaxResolvers,     \* Maximum resolve/reject closure slots (e.g., 2)
    MaxBirth,         \* Finite bound on monotonic promise births (e.g., 3)
    MaxLivePromises,  \* Cap corresponding to vm.maxLivePromises() (e.g., 2)
    MaxMicrotasks     \* Finite bound on queued microtasks (e.g., 2)

PIDs        == 1..MaxPIDs
ObjIDs      == 1..MaxObjs
FrameIDs    == 1..MaxFrames
ResolverIDs == 1..MaxResolvers
BirthIDs    == 0..MaxBirth
NullOff     == 0
NullPID     == -1
NullFrame   == -1

PromiseStates == {"pending", "fulfilled", "rejected"}
ResultKinds   == {"undef", "prim", "ref"}
FrameKinds    == {"async", "generator", "async_generator"}
FrameStates   == {"start", "suspended", "running", "completed", "delegating"}
MicrotaskKinds == {"then_child", "async_resume"}

PromiseRec == [
    allocated          : BOOLEAN,
    birth              : BirthIDs,
    objOff             : {NullOff} \cup ObjIDs,
    state              : PromiseStates,
    resultKind         : ResultKinds,
    resultRefPID       : {NullPID} \cup PIDs,
    handled            : BOOLEAN,
    reported           : BOOLEAN,
    hasReaction        : BOOLEAN,
    childPID           : {NullPID} \cup PIDs,
    awaitFrame         : {NullFrame} \cup FrameIDs,
    \* Ghost fields for NoDoubleSettle verification (not read by runtime guards):
    settledOnce        : BOOLEAN,
    firstSettledState  : PromiseStates,
    firstSettledResult : ResultKinds
]

ResolverRec == [
    active          : BOOLEAN,
    reachable       : BOOLEAN,
    pid             : {NullPID} \cup PIDs,
    promiseObj      : {NullOff} \cup ObjIDs,
    alreadyResolved : BOOLEAN,
    \* Ghost field for NoPIDAliasing verification (not read by runtime guards):
    targetBirth     : BirthIDs
]

FrameRec == [
    allocated : BOOLEAN,
    kind      : FrameKinds,
    state     : FrameStates,
    promiseID : {NullPID} \cup PIDs,
    awaitPID  : {NullPID} \cup PIDs
]

MicrotaskRec == [
    kind       : MicrotaskKinds,
    promiseID  : {NullPID} \cup PIDs,
    childPID   : {NullPID} \cup PIDs,
    frameID    : {NullFrame} \cup FrameIDs,
    state      : {"fulfilled", "rejected"},
    resultKind : ResultKinds
]

VARIABLES
    promises,        \* [PIDs -> PromiseRec] (models vm.promises)
    resolvers,       \* [ResolverIDs -> ResolverRec] (models resolve/reject closures)
    frames,          \* [FrameIDs -> FrameRec] (models vm.suspended)
    microtasks,      \* SUBSET MicrotaskRec (bounded by MaxMicrotasks)
    userPromiseRefs, \* SUBSET PIDs (JS-reachable Promise object references)
    topPromiseID,    \* {NullPID} \cup PIDs (models vm.topPromiseID)
    livePromises,    \* 0..MaxPIDs (models vm.livePromises)
    birthSeq,        \* BirthIDs (monotonic ghost identity counter)
    gcClean          \* BOOLEAN (TRUE immediately after CollectGC completes)

vars == <<promises, resolvers, frames, microtasks, userPromiseRefs,
          topPromiseID, livePromises, birthSeq, gcClean>>

EmptyPromise == [
    allocated          |-> FALSE,
    birth              |-> 0,
    objOff             |-> NullOff,
    state              |-> "pending",
    resultKind         |-> "undef",
    resultRefPID       |-> NullPID,
    handled            |-> FALSE,
    reported           |-> FALSE,
    hasReaction        |-> FALSE,
    childPID           |-> NullPID,
    awaitFrame         |-> NullFrame,
    settledOnce        |-> FALSE,
    firstSettledState  |-> "pending",
    firstSettledResult |-> "undef"
]

EmptyResolver == [
    active          |-> FALSE,
    reachable       |-> FALSE,
    pid             |-> NullPID,
    promiseObj      |-> NullOff,
    alreadyResolved |-> FALSE,
    targetBirth     |-> 0
]

EmptyFrame == [
    allocated |-> FALSE,
    kind      |-> "async",
    state     |-> "completed",
    promiseID |-> NullPID,
    awaitPID  |-> NullPID
]

-----------------------------------------------------------------------------
(* Derived Sets & Helpers mirroring vm/promise.go, vm/vm.go, vm/step.go *)

\* Models pinnedPIDs in vm/vm.go:1502-1547 (collectGC).
ReferencedPIDs ==
    { pid \in PIDs :
        \/ pid = topPromiseID
        \/ \E fid \in FrameIDs :
             frames[fid].allocated /\ frames[fid].state # "completed"
             /\ frames[fid].promiseID = pid
        \/ \E m \in microtasks :
             m.promiseID = pid \/ m.childPID = pid
        \/ \E p2 \in PIDs :
             promises[p2].allocated /\ promises[p2].hasReaction
             /\ promises[p2].childPID = pid
    }

\* Models needsRoot in vm/vm.go:1301.
NeedsRoot(pr, pid) ==
    \/ pr.state = "pending"
    \/ pid = topPromiseID
    \/ (pr.state = "rejected" /\ ~pr.handled /\ ~pr.reported)

\* Models vm.isPromiseReclaimable(pr) in vm/promise.go:127-134 plus !pidReferenced.
IsPromiseReclaimable(pid) ==
    /\ promises[pid].allocated
    /\ pid \notin ReferencedPIDs
    /\ promises[pid].objOff = NullOff
    /\ promises[pid].state # "pending"
    /\ ~promises[pid].hasReaction
    /\ ~(promises[pid].state = "rejected" /\ ~promises[pid].handled /\ ~promises[pid].reported)

\* All arena offsets currently occupied by live Promise objects or reachable resolver slots.
LiveArenaObjs ==
    ( { promises[p].objOff : p \in { q \in PIDs : promises[q].allocated } }
      \cup
      { resolvers[r].promiseObj : r \in { k \in ResolverIDs : resolvers[k].active /\ resolvers[k].reachable } }
    ) \ {NullOff}

\* Models vm.canReclaimSuspendedFrames() in vm/step.go:603-613.
CanReclaimSuspendedFrames ==
    /\ microtasks = {}
    /\ \A fid \in FrameIDs :
         frames[fid].allocated => frames[fid].state = "completed"

\* Helper: settle a pending promiseRecord (vm/promise.go fulfillPromise/rejectPromise).
SettledRecord(pr, newState, rKind, rRefPID) ==
    [ pr EXCEPT
        !.state              = newState,
        !.resultKind         = rKind,
        !.resultRefPID       = rRefPID,
        !.hasReaction        = FALSE,
        !.childPID           = NullPID,
        !.awaitFrame         = NullFrame,
        !.settledOnce        = TRUE,
        !.firstSettledState  = IF pr.settledOnce THEN pr.firstSettledState ELSE newState,
        !.firstSettledResult = IF pr.settledOnce THEN pr.firstSettledResult ELSE rKind
    ]

-----------------------------------------------------------------------------
(* Initial State *)

Init ==
    /\ promises        = [p \in PIDs |-> EmptyPromise]
    /\ resolvers       = [r \in ResolverIDs |-> EmptyResolver]
    /\ frames          = [f \in FrameIDs |-> EmptyFrame]
    /\ microtasks      = {}
    /\ userPromiseRefs = {}
    /\ topPromiseID    = NullPID
    /\ livePromises    = 0
    /\ birthSeq        = 0
    /\ gcClean         = TRUE

-----------------------------------------------------------------------------
(* Actions *)

\* 1. Allocate a new pending Promise (vm/promise.go:137 newPromise).
\*    Reuses any free PID slot when livePromises < MaxLivePromises.
NewPromise(pid, obj, asTop) ==
    /\ livePromises < MaxLivePromises
    /\ birthSeq < MaxBirth
    /\ pid \in PIDs
    /\ ~promises[pid].allocated
    /\ obj \in ObjIDs \ LiveArenaObjs
    /\ (asTop => topPromiseID = NullPID)
    /\ promises' = [promises EXCEPT ![pid] = [
           EmptyPromise EXCEPT
               !.allocated = TRUE,
               !.birth     = birthSeq + 1,
               !.objOff    = obj,
               !.state     = "pending"
       ]]
    /\ userPromiseRefs' = userPromiseRefs \cup {pid}
    /\ topPromiseID'    = IF asTop THEN pid ELSE topPromiseID
    /\ livePromises'    = livePromises + 1
    /\ birthSeq'        = birthSeq + 1
    /\ gcClean'         = FALSE
    /\ UNCHANGED <<resolvers, frames, microtasks>>

\* 2. Create resolving closure pair storing slotPromiseID + slotPromiseObj + gate
\*    (vm/promise.go:227 makeResolvingFunctions).
MakeResolver(r, pid) ==
    /\ r \in ResolverIDs
    /\ ~resolvers[r].active
    /\ pid \in PIDs
    /\ promises[pid].allocated
    /\ promises[pid].objOff # NullOff
    /\ resolvers' = [resolvers EXCEPT ![r] = [
           active          |-> TRUE,
           reachable       |-> TRUE,
           pid             |-> pid,
           promiseObj      |-> promises[pid].objOff,
           alreadyResolved |-> FALSE,
           targetBirth     |-> promises[pid].birth
       ]]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, frames, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

\* 3. Invoke resolve/reject closure (vm/promise.go:277 invokeResolvingFunc).
\*    Enforces slotPromiseObj identity match AND [[AlreadyResolved]] gate.
InvokeResolver(r, isResolve, rKind, rRefPID) ==
    /\ r \in ResolverIDs
    /\ resolvers[r].active
    /\ resolvers[r].reachable
    /\ rKind \in ResultKinds
    /\ (rKind = "ref" => (rRefPID \in PIDs /\ promises[rRefPID].allocated /\ promises[rRefPID].objOff # NullOff))
    /\ (rKind # "ref" => rRefPID = NullPID)
    /\ LET pid == resolvers[r].pid
           newState == IF isResolve THEN "fulfilled" ELSE "rejected"
       IN
       IF /\ pid \in PIDs
          /\ promises[pid].allocated
          /\ resolvers[r].promiseObj # NullOff
          /\ promises[pid].objOff = resolvers[r].promiseObj
          /\ ~resolvers[r].alreadyResolved
       THEN
          /\ resolvers' = [resolvers EXCEPT ![r].alreadyResolved = TRUE]
          /\ IF promises[pid].state = "pending" THEN
                /\ (~promises[pid].hasReaction \/ Cardinality(microtasks) < MaxMicrotasks)
                /\ promises' = [promises EXCEPT ![pid] = SettledRecord(@, newState, rKind, rRefPID)]
                /\ IF promises[pid].hasReaction /\ promises[pid].awaitFrame # NullFrame THEN
                      /\ microtasks' = microtasks \cup {[
                             kind       |-> "async_resume",
                             promiseID  |-> NullPID,
                             childPID   |-> NullPID,
                             frameID    |-> promises[pid].awaitFrame,
                             state      |-> newState,
                             resultKind |-> rKind
                         ]}
                      /\ frames' = [frames EXCEPT ![promises[pid].awaitFrame].awaitPID = NullPID]
                   ELSE IF promises[pid].hasReaction /\ promises[pid].childPID # NullPID THEN
                      /\ microtasks' = microtasks \cup {[
                             kind       |-> "then_child",
                             promiseID  |-> NullPID,
                             childPID   |-> promises[pid].childPID,
                             frameID    |-> NullFrame,
                             state      |-> newState,
                             resultKind |-> rKind
                         ]}
                      /\ UNCHANGED frames
                   ELSE
                      UNCHANGED <<microtasks, frames>>
             ELSE
                UNCHANGED <<promises, microtasks, frames>>
          /\ gcClean' = FALSE
          /\ UNCHANGED <<userPromiseRefs, topPromiseID, livePromises, birthSeq>>
       ELSE
          \* Identity mismatch (stale PID) or alreadyResolved gate tripped: safe no-op.
          UNCHANGED vars

\* 4. Direct VM settlement (e.g., async return/throw or Promise.resolve fast path)
\*    (vm/promise.go:623 fulfillPromise, 655 rejectPromise).
SettleDirect(pid, isResolve, rKind, rRefPID) ==
    /\ pid \in PIDs
    /\ promises[pid].allocated
    /\ promises[pid].state = "pending"
    /\ rKind \in ResultKinds
    /\ (rKind = "ref" => (rRefPID \in PIDs /\ promises[rRefPID].allocated /\ promises[rRefPID].objOff # NullOff))
    /\ (rKind # "ref" => rRefPID = NullPID)
    /\ (~promises[pid].hasReaction \/ Cardinality(microtasks) < MaxMicrotasks)
    /\ LET newState == IF isResolve THEN "fulfilled" ELSE "rejected"
       IN
       /\ promises' = [promises EXCEPT ![pid] = SettledRecord(@, newState, rKind, rRefPID)]
       /\ IF promises[pid].hasReaction /\ promises[pid].awaitFrame # NullFrame THEN
             /\ microtasks' = microtasks \cup {[
                    kind       |-> "async_resume",
                    promiseID  |-> NullPID,
                    childPID   |-> NullPID,
                    frameID    |-> promises[pid].awaitFrame,
                    state      |-> newState,
                    resultKind |-> rKind
                ]}
             /\ frames' = [frames EXCEPT ![promises[pid].awaitFrame].awaitPID = NullPID]
          ELSE IF promises[pid].hasReaction /\ promises[pid].childPID # NullPID THEN
             /\ microtasks' = microtasks \cup {[
                    kind       |-> "then_child",
                    promiseID  |-> NullPID,
                    childPID   |-> promises[pid].childPID,
                    frameID    |-> NullFrame,
                    state      |-> newState,
                    resultKind |-> rKind
                ]}
             /\ UNCHANGED frames
          ELSE
             UNCHANGED <<microtasks, frames>>
       /\ gcClean' = FALSE
       /\ UNCHANGED <<resolvers, userPromiseRefs, topPromiseID, livePromises, birthSeq>>

\* 5. Attach a .then reaction from parent to child promise (vm/promise.go attachReaction).
AttachThenReaction(parent, child) ==
    /\ parent \in PIDs
    /\ child \in PIDs
    /\ parent # child
    /\ promises[parent].allocated
    /\ promises[child].allocated
    /\ promises[child].state = "pending"
    /\ IF promises[parent].state = "pending" THEN
          /\ ~promises[parent].hasReaction
          /\ promises' = [promises EXCEPT ![parent] = [
                 @ EXCEPT
                     !.handled     = TRUE,
                     !.hasReaction = TRUE,
                     !.childPID    = child,
                     !.awaitFrame  = NullFrame
             ]]
          /\ UNCHANGED microtasks
       ELSE
          /\ Cardinality(microtasks) < MaxMicrotasks
          /\ promises' = [promises EXCEPT ![parent].handled = TRUE]
          /\ microtasks' = microtasks \cup {[
                 kind       |-> "then_child",
                 promiseID  |-> NullPID,
                 childPID   |-> child,
                 frameID    |-> NullFrame,
                 state      |-> promises[parent].state,
                 resultKind |-> promises[parent].resultKind
             ]}
    /\ gcClean' = FALSE
    /\ UNCHANGED <<resolvers, frames, userPromiseRefs, topPromiseID, livePromises, birthSeq>>

\* 6. Start a suspended-capable frame (async, generator, or async_generator)
\*    (vm/suspend.go).
StartFrame(fid, kind, retPID) ==
    /\ fid \in FrameIDs
    /\ ~frames[fid].allocated
    /\ kind \in FrameKinds
    /\ IF kind = "generator" THEN
          /\ retPID = NullPID
          /\ frames' = [frames EXCEPT ![fid] = [
                 allocated |-> TRUE,
                 kind      |-> "generator",
                 state     |-> "start",
                 promiseID |-> NullPID,
                 awaitPID  |-> NullPID
             ]]
       ELSE
          /\ retPID \in PIDs
          /\ promises[retPID].allocated
          /\ promises[retPID].state = "pending"
          /\ frames' = [frames EXCEPT ![fid] = [
                 allocated |-> TRUE,
                 kind      |-> kind,
                 state     |-> "running",
                 promiseID |-> retPID,
                 awaitPID  |-> NullPID
             ]]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

\* 7. Execute OpAwait on an active async/async_generator frame (vm/suspend.go:315 execAwait).
AwaitPromise(fid, awaitedPID) ==
    /\ fid \in FrameIDs
    /\ frames[fid].allocated
    /\ frames[fid].kind \in {"async", "async_generator"}
    /\ frames[fid].state = "running"
    /\ awaitedPID \in PIDs
    /\ promises[awaitedPID].allocated
    /\ IF promises[awaitedPID].state = "pending" THEN
          /\ ~promises[awaitedPID].hasReaction
          /\ promises' = [promises EXCEPT ![awaitedPID] = [
                 @ EXCEPT
                     !.handled     = TRUE,
                     !.hasReaction = TRUE,
                     !.childPID    = NullPID,
                     !.awaitFrame  = fid
             ]]
          /\ frames' = [frames EXCEPT ![fid] = [
                 @ EXCEPT !.state = "suspended", !.awaitPID = awaitedPID
             ]]
          /\ UNCHANGED microtasks
       ELSE
          /\ Cardinality(microtasks) < MaxMicrotasks
          /\ promises' = [promises EXCEPT ![awaitedPID].handled = TRUE]
          /\ frames' = [frames EXCEPT ![fid] = [
                 @ EXCEPT !.state = "suspended", !.awaitPID = NullPID
             ]]
          /\ microtasks' = microtasks \cup {[
                 kind       |-> "async_resume",
                 promiseID  |-> NullPID,
                 childPID   |-> NullPID,
                 frameID    |-> fid,
                 state      |-> promises[awaitedPID].state,
                 resultKind |-> promises[awaitedPID].resultKind
             ]}
    /\ gcClean' = FALSE
    /\ UNCHANGED <<resolvers, userPromiseRefs, topPromiseID, livePromises, birthSeq>>

\* 8. Generator / async-generator yield, yield* delegation, and resume transitions.
StepGeneratorFrame(fid, nextState) ==
    /\ fid \in FrameIDs
    /\ frames[fid].allocated
    /\ frames[fid].kind \in {"generator", "async_generator"}
    /\ frames[fid].awaitPID = NullPID
    /\ \/ (frames[fid].state = "start"      /\ nextState = "running")
       \/ (frames[fid].state = "running"    /\ nextState \in {"suspended", "delegating"})
       \/ (frames[fid].state = "suspended"  /\ nextState = "running")
       \/ (frames[fid].state = "delegating" /\ nextState = "running")
    /\ frames' = [frames EXCEPT ![fid].state = nextState]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

\* 9. Complete a running frame (clears arena handles via sf.clearState()).
CompleteFrame(fid) ==
    /\ fid \in FrameIDs
    /\ frames[fid].allocated
    /\ frames[fid].state = "running"
    /\ frames[fid].awaitPID = NullPID
    /\ frames' = [frames EXCEPT ![fid] = [
           @ EXCEPT !.state = "completed", !.awaitPID = NullPID
       ]]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

\* 10. Drain one microtask (resumes an async frame or settles a chained child promise).
DrainMicrotask(m) ==
    /\ m \in microtasks
    /\ IF m.kind = "async_resume" THEN
          /\ microtasks' = microtasks \ {m}
          /\ m.frameID \in FrameIDs
          /\ IF frames[m.frameID].allocated /\ frames[m.frameID].state = "suspended" THEN
                frames' = [frames EXCEPT ![m.frameID].state = "running"]
             ELSE
                UNCHANGED frames
          /\ UNCHANGED promises
       ELSE
          /\ IF m.childPID \in PIDs /\ promises[m.childPID].allocated
                /\ promises[m.childPID].state = "pending"
             THEN
                /\ promises' = [promises EXCEPT ![m.childPID] =
                       SettledRecord(@, m.state, m.resultKind, NullPID)]
                /\ IF promises[m.childPID].hasReaction /\ promises[m.childPID].awaitFrame # NullFrame THEN
                      /\ microtasks' = (microtasks \ {m}) \cup {[
                             kind       |-> "async_resume",
                             promiseID  |-> NullPID,
                             childPID   |-> NullPID,
                             frameID    |-> promises[m.childPID].awaitFrame,
                             state      |-> m.state,
                             resultKind |-> m.resultKind
                         ]}
                      /\ frames' = [frames EXCEPT ![promises[m.childPID].awaitFrame].awaitPID = NullPID]
                   ELSE IF promises[m.childPID].hasReaction /\ promises[m.childPID].childPID # NullPID THEN
                      /\ microtasks' = (microtasks \ {m}) \cup {[
                             kind       |-> "then_child",
                             promiseID  |-> NullPID,
                             childPID   |-> promises[m.childPID].childPID,
                             frameID    |-> NullFrame,
                             state      |-> m.state,
                             resultKind |-> m.resultKind
                         ]}
                      /\ UNCHANGED frames
                   ELSE
                      /\ microtasks' = microtasks \ {m}
                      /\ UNCHANGED frames
             ELSE
                /\ microtasks' = microtasks \ {m}
                /\ UNCHANGED <<promises, frames>>
    /\ gcClean' = FALSE
    /\ UNCHANGED <<resolvers, userPromiseRefs, topPromiseID, livePromises, birthSeq>>

\* 11. Mutator drops a JS reference to a Promise or resolver, or reports rejection at checkpoint.
DropUserPromiseRef(pid) ==
    /\ pid \in userPromiseRefs
    /\ userPromiseRefs' = userPromiseRefs \ {pid}
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, frames, microtasks, topPromiseID, livePromises, birthSeq>>

DropResolverRef(r) ==
    /\ r \in ResolverIDs
    /\ resolvers[r].active
    /\ resolvers[r].reachable
    /\ resolvers' = [resolvers EXCEPT ![r].reachable = FALSE]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, frames, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

MarkRejectionReported(pid) ==
    /\ pid \in PIDs
    /\ promises[pid].allocated
    /\ promises[pid].state = "rejected"
    /\ ~promises[pid].handled
    /\ ~promises[pid].reported
    /\ promises' = [promises EXCEPT ![pid].reported = TRUE]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<resolvers, frames, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

ClearTopPromise ==
    /\ topPromiseID # NullPID
    /\ promises[topPromiseID].allocated
    /\ promises[topPromiseID].state # "pending"
    /\ topPromiseID' = NullPID
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, frames, microtasks, userPromiseRefs,
                   livePromises, birthSeq>>

\* 12. Moving mark-compact GC with offset relocation, pinnedPIDs, promise reclamation,
\*     and synchronous follow-up sweep when a reclaimed promise held a ref result
\*     (vm/vm.go:1297-1676 collectGC).
CollectGC ==
    LET \* Pass 1 rooted arena objects:
        \*   - promises needing root (pending, topPromiseID, unhandled-unreported rejection)
        \*   - promises reachable from JS user references
        \*   - promise objects pinned by any allocated promise's resultRefPID (vm/vm.go:1305)
        \*   - promise objects pinned by reachable resolver closures (slotPromiseObj)
        RootedObjs1 ==
            ( { promises[p].objOff : p \in { q \in PIDs :
                    promises[q].allocated
                    /\ (NeedsRoot(promises[q], q) \/ q \in userPromiseRefs) } }
              \cup
              { promises[promises[p].resultRefPID].objOff : p \in { q \in PIDs :
                    promises[q].allocated
                    /\ promises[q].resultKind = "ref"
                    /\ promises[q].resultRefPID \in PIDs
                    /\ promises[promises[q].resultRefPID].allocated } }
              \cup
              { resolvers[r].promiseObj : r \in { k \in ResolverIDs :
                    resolvers[k].active /\ resolvers[k].reachable } }
            ) \ {NullOff}
    IN
    \E remap \in [RootedObjs1 -> ObjIDs] :
        /\ \A o1, o2 \in RootedObjs1 : o1 # o2 => remap[o1] # remap[o2]
        /\ LET
               ObjAfter1(p) ==
                   IF promises[p].allocated /\ promises[p].objOff \in RootedObjs1
                   THEN remap[promises[p].objOff]
                   ELSE NullOff
               Reclaim1(p) ==
                   /\ promises[p].allocated
                   /\ p \notin ReferencedPIDs
                   /\ ObjAfter1(p) = NullOff
                   /\ promises[p].state # "pending"
                   /\ ~promises[p].hasReaction
                   /\ ~(promises[p].state = "rejected" /\ ~promises[p].handled /\ ~promises[p].reported)
               PromAfter1 == [ p \in PIDs |->
                   IF Reclaim1(p) THEN EmptyPromise
                   ELSE IF promises[p].allocated THEN [promises[p] EXCEPT !.objOff = ObjAfter1(p)]
                   ELSE promises[p] ]
               ResAfter1 == [ r \in ResolverIDs |->
                   IF resolvers[r].active /\ resolvers[r].reachable
                   THEN [resolvers[r] EXCEPT !.promiseObj = remap[resolvers[r].promiseObj]]
                   ELSE EmptyResolver ]
               ReclaimedRefResult ==
                   \E p \in PIDs : Reclaim1(p) /\ promises[p].resultKind = "ref"
               \* Follow-up sweep (vm/vm.go:1672-1676 inPromiseSweepGC):
               \* Re-computes roots now that reclaimed promises no longer pin resultRefPID.
               RootedObjs2 ==
                   ( { PromAfter1[p].objOff : p \in { q \in PIDs :
                           PromAfter1[q].allocated
                           /\ (NeedsRoot(PromAfter1[q], q) \/ q \in userPromiseRefs) } }
                     \cup
                     { PromAfter1[PromAfter1[p].resultRefPID].objOff : p \in { q \in PIDs :
                           PromAfter1[q].allocated
                           /\ PromAfter1[q].resultKind = "ref"
                           /\ PromAfter1[q].resultRefPID \in PIDs
                           /\ PromAfter1[PromAfter1[q].resultRefPID].allocated } }
                     \cup
                     { ResAfter1[r].promiseObj : r \in { k \in ResolverIDs :
                           ResAfter1[k].active /\ ResAfter1[k].reachable } }
                   ) \ {NullOff}
               ObjAfter2(p) ==
                   IF PromAfter1[p].allocated /\ PromAfter1[p].objOff \in RootedObjs2
                   THEN PromAfter1[p].objOff
                   ELSE NullOff
               Reclaim2(p) ==
                   /\ PromAfter1[p].allocated
                   /\ p \notin ReferencedPIDs
                   /\ ObjAfter2(p) = NullOff
                   /\ PromAfter1[p].state # "pending"
                   /\ ~PromAfter1[p].hasReaction
                   /\ ~(PromAfter1[p].state = "rejected" /\ ~PromAfter1[p].handled /\ ~PromAfter1[p].reported)
               PromFinal ==
                   IF ReclaimedRefResult THEN
                       [ p \in PIDs |->
                           IF Reclaim2(p) THEN EmptyPromise
                           ELSE IF PromAfter1[p].allocated THEN [PromAfter1[p] EXCEPT !.objOff = ObjAfter2(p)]
                           ELSE PromAfter1[p] ]
                   ELSE PromAfter1
           IN
           /\ promises'     = PromFinal
           /\ resolvers'    = ResAfter1
           /\ livePromises' = Cardinality({ p \in PIDs : PromFinal[p].allocated })
           /\ gcClean'      = TRUE
           /\ UNCHANGED <<frames, microtasks, userPromiseRefs, topPromiseID, birthSeq>>

\* 13. Reclaim completed suspended frames at warm Eval boundary (vm/step.go:651).
ReclaimSuspendedFrames ==
    /\ CanReclaimSuspendedFrames
    /\ \E fid \in FrameIDs : frames[fid].allocated
    /\ frames'  = [f \in FrameIDs |-> EmptyFrame]
    /\ gcClean' = FALSE
    /\ UNCHANGED <<promises, resolvers, microtasks, userPromiseRefs,
                   topPromiseID, livePromises, birthSeq>>

-----------------------------------------------------------------------------
(* Next-State Relation & Specification *)

Next ==
    \/ \E pid \in PIDs, obj \in ObjIDs, asTop \in BOOLEAN : NewPromise(pid, obj, asTop)
    \/ \E r \in ResolverIDs, pid \in PIDs : MakeResolver(r, pid)
    \/ \E r \in ResolverIDs, isRes \in BOOLEAN, rk \in ResultKinds, rpid \in ({NullPID} \cup PIDs) :
         InvokeResolver(r, isRes, rk, rpid)
    \/ \E pid \in PIDs, isRes \in BOOLEAN, rk \in ResultKinds, rpid \in ({NullPID} \cup PIDs) :
         SettleDirect(pid, isRes, rk, rpid)
    \/ \E p1, p2 \in PIDs : AttachThenReaction(p1, p2)
    \/ \E fid \in FrameIDs, k \in FrameKinds, pid \in ({NullPID} \cup PIDs) : StartFrame(fid, k, pid)
    \/ \E fid \in FrameIDs, pid \in PIDs : AwaitPromise(fid, pid)
    \/ \E fid \in FrameIDs, st \in FrameStates : StepGeneratorFrame(fid, st)
    \/ \E fid \in FrameIDs : CompleteFrame(fid)
    \/ \E m \in microtasks : DrainMicrotask(m)
    \/ \E pid \in PIDs : DropUserPromiseRef(pid)
    \/ \E r \in ResolverIDs : DropResolverRef(r)
    \/ \E pid \in PIDs : MarkRejectionReported(pid)
    \/ ClearTopPromise
    \/ CollectGC
    \/ ReclaimSuspendedFrames

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

TypeOK ==
    /\ promises        \in [PIDs -> PromiseRec]
    /\ resolvers       \in [ResolverIDs -> ResolverRec]
    /\ frames          \in [FrameIDs -> FrameRec]
    /\ microtasks      \subseteq MicrotaskRec
    /\ Cardinality(microtasks) <= MaxMicrotasks
    /\ userPromiseRefs \subseteq PIDs
    /\ topPromiseID    \in ({NullPID} \cup PIDs)
    /\ livePromises    \in 0..MaxPIDs
    /\ birthSeq        \in BirthIDs
    /\ gcClean         \in BOOLEAN

\* 1. NoPIDAliasing:
\*    (a) Distinct allocated promises with live arena objects have distinct objOffs.
\*    (b) Whenever a reachable resolver passes the runtime objOff identity check
\*        (promises[r.pid].objOff = r.promiseObj), it MUST refer to the exact
\*        original Promise instance (r.targetBirth = promises[r.pid].birth).
NoPIDAliasing ==
    /\ \A p1, p2 \in PIDs :
         (p1 # p2 /\ promises[p1].allocated /\ promises[p2].allocated
          /\ promises[p1].objOff # NullOff)
         => promises[p1].objOff # promises[p2].objOff
    /\ \A r \in ResolverIDs :
         (resolvers[r].active /\ resolvers[r].reachable
          /\ resolvers[r].pid \in PIDs
          /\ promises[resolvers[r].pid].allocated
          /\ resolvers[r].promiseObj # NullOff
          /\ promises[resolvers[r].pid].objOff = resolvers[r].promiseObj)
         => resolvers[r].targetBirth = promises[resolvers[r].pid].birth

\* 2. NoDanglingSuspendedAwait:
\*    No live suspended frame references a reclaimed/nonexistent return promiseID,
\*    and no live frame awaiting a pending promise waits on a reclaimed promise.
NoDanglingSuspendedAwait ==
    \A fid \in FrameIDs :
        (frames[fid].allocated /\ frames[fid].state # "completed") =>
            /\ (frames[fid].promiseID # NullPID => promises[frames[fid].promiseID].allocated)
            /\ (frames[fid].awaitPID # NullPID =>
                  /\ promises[frames[fid].awaitPID].allocated
                  /\ promises[frames[fid].awaitPID].state = "pending"
                  /\ promises[frames[fid].awaitPID].hasReaction
                  /\ promises[frames[fid].awaitPID].awaitFrame = fid)

\* 3. NoDeadSettledLeak:
\*    Table count matches allocated promises and stays within MaxLivePromises;
\*    immediately after CollectGC (including follow-up ref-result sweep), no
\*    reclaimable dead settled promise remains allocated.
NoDeadSettledLeak ==
    /\ livePromises = Cardinality({ p \in PIDs : promises[p].allocated })
    /\ livePromises <= MaxLivePromises
    /\ gcClean => \A pid \in PIDs : ~IsPromiseReclaimable(pid)

\* 4. NoDoubleSettle:
\*    Once a promise leaves "pending", its state and result never change for
\*    the lifetime of that promise instance.
NoDoubleSettle ==
    \A pid \in PIDs :
        (promises[pid].allocated /\ promises[pid].settledOnce) =>
            /\ promises[pid].state # "pending"
            /\ promises[pid].state = promises[pid].firstSettledState
            /\ promises[pid].resultKind = promises[pid].firstSettledResult

====
