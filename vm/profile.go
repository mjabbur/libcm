package vm

//go:generate go run gen_profiled_loop.go

import (
	"fmt"
	"sort"
	"time"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/compiler"
	"github.com/mjabbur/libcm/value"
)

// ProfileMode controls VM runtime profiling detail.
type ProfileMode uint8

const (
	// ProfileOff disables profiling hooks (zero overhead on runLoopImpl; basic counters
	// such as StepCount, FuelUsed, ArenaUsedBytes, ArenaPeakBytes, and GCCount remain readable).
	ProfileOff ProfileMode = iota
	// ProfileSummary tracks aggregate host-call count and re-entrancy-aware host-call time
	// without changing the bytecode dispatch loop.
	ProfileSummary
	// ProfileDetailed enables the generated opcode histogram loop (runLoopProfiled)
	// and per-host-function timing breakdown.
	ProfileDetailed
)

// OpcodeCount holds the execution count for a single bytecode opcode.
type OpcodeCount struct {
	Opcode string `json:"opcode"`
	Count  uint64 `json:"count"`
}

// HostCallStat holds aggregated invocation statistics for a single native/host function.
type HostCallStat struct {
	Name    string `json:"name"`
	Calls   uint64 `json:"calls"`
	TotalNS int64  `json:"total_ns"`
	MaxNS   int64  `json:"max_ns"`
}

// ProfileSnapshot captures VM execution counters and optional detailed profiling histograms.
type ProfileSnapshot struct {
	Steps          uint64         `json:"steps"`
	FuelUsed       uint64         `json:"fuel_used"`
	ArenaUsedBytes uint32         `json:"arena_used_bytes"`
	ArenaPeakBytes uint32         `json:"arena_peak_bytes"`
	GCCount        uint32         `json:"gc_count"`
	HostCallCount  uint64         `json:"host_call_count"`
	HostCallNS     int64          `json:"host_call_ns"`
	// Populated only when ProfileDetailed was active:
	OpcodeCounts []OpcodeCount  `json:"opcode_counts,omitempty"` // non-zero sorted desc, top N
	HostCalls    []HostCallStat `json:"host_calls,omitempty"`    // sorted by TotalNS desc, top N
}

type hostTimingFrame struct {
	name         string
	startNS      int64
	accumNS      int64
	paused       bool
	pausedParent bool
}

type vmProfiler struct {
	mode          ProfileMode
	baseTime      time.Time
	hasBaseTime   bool
	hasOpCounts   bool
	opCounts      [256]uint64
	hostCallCount uint64
	hostCallNS    int64
	hostMap       map[string]HostCallStat
	stack         []hostTimingFrame
	stackBuf      [16]hostTimingFrame
}

func (p *vmProfiler) nowNS() int64 {
	if !p.hasBaseTime {
		p.baseTime = time.Now()
		p.hasBaseTime = true
		return 0
	}
	return time.Since(p.baseTime).Nanoseconds()
}

func (p *vmProfiler) reset() {
	p.mode = ProfileOff
	if p.hasOpCounts {
		p.opCounts = [256]uint64{}
		p.hasOpCounts = false
	}
	p.hostCallCount = 0
	p.hostCallNS = 0
	if len(p.hostMap) > 0 {
		clear(p.hostMap)
	}
	clear(p.stackBuf[:])
	p.stack = p.stackBuf[:0]
}

func (p *vmProfiler) enterHost(name string) {
	now := p.nowNS()
	p.hostCallCount++
	pausedParent := false
	if n := len(p.stack); n > 0 {
		top := &p.stack[n-1]
		if !top.paused {
			if dt := now - top.startNS; dt > 0 {
				top.accumNS += dt
				p.hostCallNS += dt
			}
			top.paused = true
			pausedParent = true
		}
	}
	p.stack = append(p.stack, hostTimingFrame{
		name:         name,
		startNS:      now,
		pausedParent: pausedParent,
	})
}

func (p *vmProfiler) exitHost() {
	n := len(p.stack)
	if n == 0 {
		return
	}
	now := p.nowNS()
	cur := p.stack[n-1]
	p.stack = p.stack[:n-1]
	if !cur.paused {
		if dt := now - cur.startNS; dt > 0 {
			cur.accumNS += dt
			p.hostCallNS += dt
		}
	}
	if p.mode == ProfileDetailed {
		if p.hostMap == nil {
			p.hostMap = make(map[string]HostCallStat, 32)
		}
		st := p.hostMap[cur.name]
		st.Name = cur.name
		st.Calls++
		st.TotalNS += cur.accumNS
		if cur.accumNS > st.MaxNS {
			st.MaxNS = cur.accumNS
		}
		p.hostMap[cur.name] = st
	}
	if cur.pausedParent && len(p.stack) > 0 {
		parent := &p.stack[len(p.stack)-1]
		parent.startNS = now
		parent.paused = false
	}
}

// enterJS pauses the currently active host-call timer (if any) when Go host code
// re-enters JS execution via vm.Call/runLoop, so nested JS bytecode time is excluded
// from HostCallNS and PureJSNS = RunNS - HostCallNS remains exact.
func (p *vmProfiler) enterJS() bool {
	if n := len(p.stack); n > 0 {
		top := &p.stack[n-1]
		if !top.paused {
			now := p.nowNS()
			if dt := now - top.startNS; dt > 0 {
				top.accumNS += dt
				p.hostCallNS += dt
			}
			top.paused = true
			return true
		}
	}
	return false
}

func (p *vmProfiler) exitJS() {
	if n := len(p.stack); n > 0 {
		top := &p.stack[n-1]
		top.startNS = p.nowNS()
		top.paused = false
	}
}

// SetProfileMode configures VM profiling mode (ProfileOff, ProfileSummary, or ProfileDetailed).
// ResetFromBase automatically resets mode to ProfileOff and zeroes counters while reusing
// the backing profiler storage with zero heap allocations.
func (vm *VM) SetProfileMode(mode ProfileMode) {
	if mode == ProfileOff {
		if vm.prof != nil {
			vm.prof.mode = ProfileOff
		}
		return
	}
	if vm.prof == nil {
		p := &vmProfiler{
			baseTime:    time.Now(),
			hasBaseTime: true,
		}
		p.stack = p.stackBuf[:0]
		vm.prof = p
	}
	vm.prof.mode = mode
}

// ProfileSnapshot returns a point-in-time snapshot of VM execution counters and
// (when ProfileDetailed was active) the top opcode and host-call histograms.
// topOpcodes > 0 caps OpcodeCounts to the top N entries (<= 0 returns all non-zero).
// topHostCalls > 0 caps HostCalls to the top N entries (<= 0 returns all recorded).
func (vm *VM) ProfileSnapshot(topOpcodes, topHostCalls int) ProfileSnapshot {
	snap := ProfileSnapshot{
		Steps:    vm.stepCount,
		FuelUsed: vm.fuelUsed,
	}
	if vm.arena != nil {
		snap.ArenaUsedBytes = vm.arena.UsedBytes()
		snap.ArenaPeakBytes = vm.arena.PeakBytes()
		snap.GCCount = uint32(vm.arena.GCCount())
	}
	p := vm.prof
	if p == nil {
		return snap
	}
	snap.HostCallCount = p.hostCallCount
	snap.HostCallNS = p.hostCallNS
	if p.hasOpCounts {
		snap.OpcodeCounts = collectOpcodeCounts(&p.opCounts, topOpcodes)
	}
	if len(p.hostMap) > 0 {
		snap.HostCalls = collectHostCallStats(p.hostMap, topHostCalls)
	}
	return snap
}

func collectOpcodeCounts(counts *[256]uint64, topN int) []OpcodeCount {
	var ops []OpcodeCount
	for i := 0; i < len(counts); i++ {
		if c := counts[i]; c > 0 {
			ops = append(ops, OpcodeCount{
				Opcode: compiler.Opcode(i).String(),
				Count:  c,
			})
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].Count != ops[j].Count {
			return ops[i].Count > ops[j].Count
		}
		return ops[i].Opcode < ops[j].Opcode
	})
	if topN > 0 && len(ops) > topN {
		ops = ops[:topN]
	}
	return ops
}

func collectHostCallStats(hostMap map[string]HostCallStat, topN int) []HostCallStat {
	hc := make([]HostCallStat, 0, len(hostMap))
	for _, st := range hostMap {
		hc = append(hc, st)
	}
	sort.Slice(hc, func(i, j int) bool {
		if hc[i].TotalNS != hc[j].TotalNS {
			return hc[i].TotalNS > hc[j].TotalNS
		}
		if hc[i].Calls != hc[j].Calls {
			return hc[i].Calls > hc[j].Calls
		}
		return hc[i].Name < hc[j].Name
	})
	if topN > 0 && len(hc) > topN {
		hc = hc[:topN]
	}
	return hc
}

func (vm *VM) invokeHostEntry(entry nativeEntry, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
	if vm.prof == nil || vm.prof.mode == ProfileOff {
		return entry.fn(vm, thisVal, args, isNew)
	}
	return vm.invokeHostEntryProfiled(entry, thisVal, args, isNew)
}

//go:noinline
func (vm *VM) invokeHostEntryProfiled(entry nativeEntry, thisVal value.Value, args []value.Value, isNew bool) (value.Value, error) {
	p := vm.prof
	name := entry.name
	if entry.slotIDPlus1 > 0 {
		if idx := int(entry.slotIDPlus1 - 1); idx < len(vm.hostSlotNames) && vm.hostSlotNames[idx] != "" {
			name = vm.hostSlotNames[idx]
		}
	}
	if name == "" {
		name = "<anonymous>"
	}
	p.enterHost(name)
	defer p.exitHost()
	return entry.fn(vm, thisVal, args, isNew)
}

//go:noinline
func (vm *VM) runLoopWithProf(stopDepth int) (retVal value.Value, retErr error) {
	p := vm.prof
	if p.enterJS() {
		defer p.exitJS()
	}
	vm.nestingDepth++
	if vm.restoredFromSnapshot {
		defer func() {
			vm.nestingDepth--
			if r := recover(); r != nil {
				if len(vm.frames) > stopDepth {
					vm.frames = vm.frames[:stopDepth]
				}
				retVal = value.Undefined()
				retErr = fmt.Errorf("%w: execution invariant violation: %v", libcm.ErrSnapshotCorrupt, r)
			}
		}()
	} else {
		defer func() { vm.nestingDepth-- }()
	}
	if p.mode == ProfileDetailed {
		return vm.runLoopProfiled(stopDepth)
	}
	return vm.runLoopImpl(stopDepth)
}
