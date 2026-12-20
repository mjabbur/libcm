package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/arena"
	"github.com/mjabbur/libcm/value"
)

func TestRestoreFromAsyncReactionState(t *testing.T) {
	cfg := libcm.DefaultConfig()
	for _, src := range []string{
		`globalThis.ordinary = {}; return (await Array.fromAsync([hold()], x => x + 1))[0];`,
		`globalThis.ordinary = {}; return (await Array.fromAsync({0: hold(), length: 1}, x => x + 1))[0];`,
		`globalThis.ordinary = {}; return (await Array.fromAsync([4], () => hold()))[0] + 1;`,
		`globalThis.ordinary = {}; Number.prototype.length = 1; Number.prototype[0] = hold();
		return (await Array.fromAsync(3, x => x + 1))[0];`,
	} {
		t.Run(src, func(t *testing.T) {
			s := remediationIdle(t, remediationVM(t, cfg), src)
			a, err := arena.RestoreSnapshot(s.Arena)
			if err != nil {
				t.Fatal(err)
			}
			ordinary := snapshotGlobal(t, a, "ordinary")
			found := false
			for _, p := range s.Promises {
				for i := range p.Reactions {
					r := &p.Reactions[i]
					if reactionKind(r.Kind) != reactFromAsync {
						continue
					}
					found = true
					original := *r
					for _, corrupt := range []func(*ReactionSnapshot){
						func(r *ReactionSnapshot) { r.OnFulfilled = ordinary },
						func(r *ReactionSnapshot) { r.CombinatorElemIdx = fromAsyncStepElem + 1 },
						func(r *ReactionSnapshot) { r.CombinatorRef = 0 },
					} {
						corrupt(r)
						if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
							t.Fatalf("malformed fromAsync reaction: %v", err)
						}
						*r = original
					}
				}
			}
			if !found {
				t.Fatal("missing fromAsync reaction")
			}
			v := remediationRestoreTarget(t, cfg)
			if err := v.RestoreIdleState(s, src, nil); err != nil {
				t.Fatal(err)
			}
			settleWave4Host(t, v, 41, 42)
		})
	}
}

func settleWave4Host(t *testing.T, v *VM, result, want int32) {
	t.Helper()
	calls := v.PendingHostCalls()
	if len(calls) != 1 {
		t.Fatalf("want one pending host call, got %d", len(calls))
	}
	if err := v.ResolveHostCall(calls[0].ID, value.Int32(result)); err != nil {
		t.Fatal(err)
	}
	if st, got, err := v.Step(); err != nil || st != StatusDone || got != value.Int32(want) {
		t.Fatalf("Step = %v, %v, %v; want Done, %d", st, got, err, want)
	}
}

func TestRestoreActiveFinally(t *testing.T) {
	cfg := libcm.DefaultConfig()
	const src = `try { return await hold().finally(() => hold()); } catch (e) { return -e; }`
	for _, legacy := range []bool{false, true} {
		for _, reject := range []bool{false, true} {
			t.Run(fmt.Sprintf("legacy=%t/rejected=%t", legacy, reject), func(t *testing.T) {
				v := remediationVM(t, cfg)
				remediationIdle(t, v, src)
				call := v.PendingHostCalls()[0]
				if legacy {
					// V3 also supports the older reactFinally continuation that
					// retains the original result in a finallyPass box record.
					r := &v.promiseAt(v.pendingHostCalls[0].PromiseID).firstReaction
					fin, _ := v.objectGetName(r.onFulfilled.RefOffset(), slotFinallyHandler)
					*r = promiseReaction{kind: reactFinally, childPID: r.childPID, onFinally: fin}
				}
				var err error
				want := int32(41)
				if reject {
					err = v.RejectHostCall(call.ID, value.Int32(41))
					want = -41
				} else {
					err = v.ResolveHostCall(call.ID, value.Int32(41))
				}
				if err != nil {
					t.Fatal(err)
				}
				if st, _, err := v.Step(); err != nil || st != StatusIdle {
					t.Fatalf("awaiting finally callback: %v, %v", st, err)
				}
				s, err := v.ExportIdleState()
				if err != nil {
					t.Fatal(err)
				}
				if legacy {
					found := false
					for _, p := range s.Promises {
						if p.Present && p.ObjOff != arena.NullOffset && v.arena.CellFlagsOf(p.ObjOff)&objFlagNativeFn != 0 {
							found = true
							bad := append([]PromiseSnapshot(nil), s.Promises...)
							bad[p.ID].State = uint8(promisePending)
							invalid := *s
							invalid.Promises = bad
							if err := remediationRestoreTarget(t, cfg).RestoreIdleState(&invalid, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
								t.Fatalf("accepted pending finallyPass box: %v", err)
							}
						}
					}
					if !found {
						t.Fatal("no finallyPass box exported")
					}
				}
				v = remediationRestoreTarget(t, cfg)
				if err := v.RestoreIdleState(s, src, nil); err != nil {
					t.Fatal(err)
				}
				settleWave4Host(t, v, 99, want)
			})
		}
	}
}

func TestRestoreHostDirectoryBudget(t *testing.T) {
	const src = `return await hold().then(x => x);`
	cfg := libcm.DefaultConfig()
	cfg.MemoryLimitBytes = 256 << 10
	for _, tc := range []struct {
		directory string
		grow      func(*SnapshotState)
	}{
		{"promise reactions", func(s *SnapshotState) {
			for i := range s.Promises {
				if p := &s.Promises[i]; len(p.Reactions) > 0 {
					r := p.Reactions[0]
					p.Reactions = make([]ReactionSnapshot, reactionLimit(cfg.MemoryLimitBytes)+1)
					for j := range p.Reactions {
						p.Reactions[j] = r
					}
					return
				}
			}
		}},
		{"suspended locals", func(s *SnapshotState) {
			s.Suspended[0].Locals = make([]value.Value, localsLimit(cfg.MemoryLimitBytes)+1)
		}},
	} {
		t.Run(tc.directory, func(t *testing.T) {
			s := remediationIdle(t, remediationVM(t, cfg), src)
			s.Arena.Limit = 512 << 20
			v := remediationRestoreTarget(t, cfg)
			if err := v.RestoreIdleState(s, src, nil); err != nil {
				t.Fatalf("inflated source limit alone should not prevent restore: %v", err)
			}
			tc.grow(s)
			v = remediationRestoreTarget(t, cfg)
			if err := v.RestoreIdleState(s, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) || !strings.Contains(err.Error(), tc.directory+" exceed VM limit") {
				t.Fatalf("restore budget: %v", err)
			}
		})
	}
}

func TestResetFromBaseRestartsPromiseIDs(t *testing.T) {
	cfg := libcm.DefaultConfig()
	img, err := BuildBaseImageWithInit(cfg, func(v *VM) error { return v.RegisterAsyncHostFunc("hold") })
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewFromBase(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const src = `for (let i = 0; i < 1000; i++) Promise.resolve(i); return await hold();`
	for i := 0; i < 150; i++ {
		if err := v.ResetFromBase(img, cfg); err != nil {
			t.Fatalf("cycle %d reset: %v", i, err)
		}
		if st, _, err := v.RunAsync(src, remediationAsyncOpts); err != nil || st != StatusIdle {
			t.Fatalf("cycle %d run: %v, %v", i, st, err)
		}
		s, err := v.ExportIdleState()
		if err != nil || s.PromiseSlotCount() != 1002 {
			t.Fatalf("cycle %d export: %v", i, err)
		}
		settleWave4Host(t, v, 3, 3)
	}
	const idleSrc = `return await hold();`
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatal(err)
	}
	if st, _, err := v.RunAsync(idleSrc, remediationAsyncOpts); err != nil || st != StatusIdle {
		t.Fatalf("RunAsync: %v, %v", st, err)
	}
	s, err := v.ExportIdleState()
	if err != nil {
		t.Fatal(err)
	}
	settleWave4Host(t, v, 3, 3)
	if err := v.ResetFromBase(img, cfg); err != nil {
		t.Fatal(err)
	}
	v.nextPromiseID = MaxSnapshotPromiseEntries + 1 // Old arena's high-water mark.
	if err := v.RestoreIdleState(s, idleSrc, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := v.ExportIdleState(); err != nil || got.PromiseSlotCount() != s.PromiseSlotCount() {
		t.Fatalf("export after replacing the promise directory: %v", err)
	}
}

func TestRestoreCombinatorBounds(t *testing.T) {
	cfg := libcm.DefaultConfig()
	const src = `return (await Promise.all([hold()]))[0];`
	s := remediationIdle(t, remediationVM(t, cfg), src)
	if len(s.Combinators) != 1 {
		t.Fatalf("expected one fast combinator, got %d", len(s.Combinators))
	}
	remaining := s.Combinators[0].Remaining
	s.Combinators[0].Remaining = -1
	if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
		t.Fatalf("negative remaining: %v", err)
	}
	s.Combinators[0].Remaining = remaining
	for _, p := range s.Promises {
		for j, r := range p.Reactions {
			if reactionKind(r.Kind) == reactAll {
				p.Reactions[j].CombinatorElemIdx = 1
				if err := remediationRestoreTarget(t, cfg).RestoreIdleState(s, src, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
					t.Fatalf("out-of-range result index: %v", err)
				}
				return
			}
		}
	}
	t.Fatal("missing array combinator reaction")
}

func TestRestoreKeyedCombinatorCapabilityState(t *testing.T) {
	cfg := libcm.DefaultConfig()
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"Promise.allKeyed", `return (await Promise.allKeyed({a: hold()})).a;`},
		{"Promise.all", `return (await Promise.all([hold()]))[0];`},
		{"Promise.all slow combElem", `return (await Promise.all([{then(res) { hold().then(res); }}]))[0];`},
	} {
		t.Run(tc.name+"/roundtrip", func(t *testing.T) {
			s := remediationIdle(t, remediationVM(t, cfg), tc.src)
			v := remediationRestoreTarget(t, cfg)
			if err := v.RestoreIdleState(s, tc.src, nil); err != nil {
				t.Fatalf("RestoreIdleState: %v", err)
			}
			settleWave4Host(t, v, 42, 42)
		})
	}

	const keyedSrc = `return (await Promise.allKeyed({a: hold()})).a;`
	base := remediationIdle(t, remediationVM(t, cfg), keyedSrc)
	findCombElem := func(a *arena.Arena) (elemOff, stateOff uint32) {
		modeAtom, ok := a.FindInternedString(slotCombinatorMode)
		if !ok {
			t.Fatal("missing slotCombinatorMode atom")
		}
		stateAtom, ok := a.FindInternedString(slotCapabilityState)
		if !ok {
			t.Fatal("missing slotCapabilityState atom")
		}
		used := a.UsedBytes()
		for off := uint32(0); off < used; off += a.CellSizeOf(off) {
			if a.CellKindOf(off) != arena.KindObject {
				continue
			}
			if mv, ok := a.ObjectGet(off, modeAtom); ok && mv == value.Int32(4) {
				sv, ok := a.ObjectGet(off, stateAtom)
				if !ok || !sv.IsObject() || a.CellKindOf(sv.RefOffset()) != arena.KindArray {
					t.Fatal("missing state array on combElem")
				}
				return off, sv.RefOffset()
			}
		}
		t.Fatal("missing mode-4 combElem object in snapshot")
		return 0, 0
	}

	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *arena.Arena, uint32, uint32)
	}{
		{"poisoned state[4] KindObject", func(t *testing.T, a *arena.Arena, _, stateOff uint32) {
			obj, err := a.AllocObject(arena.NullOffset)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.ArraySet(stateOff, 4, value.ObjectRef(obj)); err != nil {
				t.Fatal(err)
			}
		}},
		{"non-callable state[1]", func(t *testing.T, a *arena.Arena, _, stateOff uint32) {
			if err := a.ArraySet(stateOff, 1, value.Undefined()); err != nil {
				t.Fatal(err)
			}
		}},
		{"negative state[3]", func(t *testing.T, a *arena.Arena, _, stateOff uint32) {
			if err := a.ArraySet(stateOff, 3, value.Int32(-1)); err != nil {
				t.Fatal(err)
			}
		}},
		{"out-of-range index", func(t *testing.T, a *arena.Arena, elemOff, _ uint32) {
			idxAtom, _ := a.FindInternedString(slotCombinatorIndex)
			if err := a.ObjectSet(elemOff, idxAtom, value.Int32(1)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := arena.RestoreSnapshot(base.Arena)
			if err != nil {
				t.Fatal(err)
			}
			elemOff, stateOff := findCombElem(a)
			tc.mutate(t, a, elemOff, stateOff)
			bad := *base
			bad.Arena = a.ExportSnapshot()
			if err := remediationRestoreTarget(t, cfg).RestoreIdleState(&bad, keyedSrc, nil); !errors.Is(err, libcm.ErrSnapshotCorrupt) {
				t.Fatalf("expected ErrSnapshotCorrupt, got %v", err)
			}
		})
	}
}
