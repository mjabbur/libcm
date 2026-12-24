package libops

import (
	"fmt"

	"github.com/mjabbur/libcm"
	"github.com/mjabbur/libcm/value"
	"github.com/mjabbur/libcm/vm"
)

// BaseSlots holds the immutable HostSlotID table registered on a custom vm.BaseImage
// by PrepareBaseImage. Reuse a single BaseSlots across all VMs created or reset from
// that BaseImage by calling BindSlots per run.
type BaseSlots struct {
	entries []slotEntry
}

type slotEntry struct {
	id   vm.HostSlotID
	bind func(*Runtime) vm.HostFunc
}

type slotSpec struct {
	propName string
	slotName string
	bind     func(*Runtime) vm.HostFunc
}

var (
	libTopSlotSpecs = []slotSpec{
		// Pure context-reduction helpers (8)
		{"truncate", "lib.truncate", func(r *Runtime) vm.HostFunc { return r.opTruncate }},
		{"headTail", "lib.headTail", func(r *Runtime) vm.HostFunc { return r.opHeadTail }},
		{"numberLines", "lib.numberLines", func(r *Runtime) vm.HostFunc { return r.opNumberLines }},
		{"__groupByKey", "lib.__groupByKey", func(r *Runtime) vm.HostFunc { return r.opGroupByKey }},
		{"pick", "lib.pick", func(r *Runtime) vm.HostFunc { return r.opPick }},
		{"__dedupeKey", "lib.__dedupeKey", func(r *Runtime) vm.HostFunc { return r.opDedupeKey }},
		{"compact", "lib.compact", func(r *Runtime) vm.HostFunc { return r.opCompact }},
		{"text", "lib.text", func(r *Runtime) vm.HostFunc { return r.opText }},
		// FS & docs helpers (12)
		{"read", "lib.read", func(r *Runtime) vm.HostFunc { return r.opRead }},
		{"readFile", "lib.readFile", func(r *Runtime) vm.HostFunc { return r.opRead }},
		{"exists", "lib.exists", func(r *Runtime) vm.HostFunc { return r.opExists }},
		{"range", "lib.range", func(r *Runtime) vm.HostFunc { return r.opRange }},
		{"slices", "lib.slices", func(r *Runtime) vm.HostFunc { return r.opSlices }},
		{"aroundLine", "lib.aroundLine", func(r *Runtime) vm.HostFunc { return r.opAroundLine }},
		{"readJson", "lib.readJson", func(r *Runtime) vm.HostFunc { return r.opReadJSON }},
		{"glob", "lib.glob", func(r *Runtime) vm.HostFunc { return r.opGlob }},
		{"listFiles", "lib.listFiles", func(r *Runtime) vm.HostFunc { return r.opGlob }},
		{"tree", "lib.tree", func(r *Runtime) vm.HostFunc { return r.opTree }},
		{"toc", "lib.toc", func(r *Runtime) vm.HostFunc { return r.opTOC }},
		{"sections", "lib.sections", func(r *Runtime) vm.HostFunc { return r.opSections }},
		// Search & scan helpers (8)
		{"grepSummary", "lib.grepSummary", func(r *Runtime) vm.HostFunc { return r.opGrepSummary }},
		{"grepContext", "lib.grepContext", func(r *Runtime) vm.HostFunc { return r.opGrepContext }},
		{"grepCount", "lib.grepCount", func(r *Runtime) vm.HostFunc { return r.opGrepCount }},
		{"multiGrep", "lib.multiGrep", func(r *Runtime) vm.HostFunc { return r.opMultiGrep }},
		{"scanFiles", "lib.scanFiles", func(r *Runtime) vm.HostFunc { return r.opScanFiles }},
		{"__scanFilesList", "lib.__scanFilesList", func(r *Runtime) vm.HostFunc { return r.opScanFilesList }},
		{"__scanFileText", "lib.__scanFileText", func(r *Runtime) vm.HostFunc { return r.opScanFileText }},
		{"batchReplace", "lib.batchReplace", func(r *Runtime) vm.HostFunc { return r.opBatchReplace }},
	}

	libGitSlotSpecs = []slotSpec{
		// Read-only git helpers (8)
		{"status", "lib.git.status", func(r *Runtime) vm.HostFunc { return r.opGitStatus }},
		{"diffStat", "lib.git.diffStat", func(r *Runtime) vm.HostFunc { return r.opGitDiffStat }},
		{"log", "lib.git.log", func(r *Runtime) vm.HostFunc { return r.opGitLog }},
		{"multiStatus", "lib.git.multiStatus", func(r *Runtime) vm.HostFunc { return r.opGitMultiStatus }},
		{"diff", "lib.git.diff", func(r *Runtime) vm.HostFunc { return r.opGitDiff }},
		{"show", "lib.git.show", func(r *Runtime) vm.HostFunc { return r.opGitShow }},
		{"worktrees", "lib.git.worktrees", func(r *Runtime) vm.HostFunc { return r.opGitWorktrees }},
		{"changedFiles", "lib.git.changedFiles", func(r *Runtime) vm.HostFunc { return r.opGitChangedFiles }},
	}

	libRWSlotSpecs = []slotSpec{
		// Ripwire helpers (9)
		{"orient", "lib.rw.orient", func(r *Runtime) vm.HostFunc { return r.opRWOrient }},
		{"locate", "lib.rw.locate", func(r *Runtime) vm.HostFunc { return r.opRWLocate }},
		{"grep", "lib.rw.grep", func(r *Runtime) vm.HostFunc { return r.opRWGrep }},
		{"blast", "lib.rw.blast", func(r *Runtime) vm.HostFunc { return r.opRWBlast }},
		{"check", "lib.rw.check", func(r *Runtime) vm.HostFunc { return r.opRWCheck }},
		{"open", "lib.rw.open", func(r *Runtime) vm.HostFunc { return r.opRWOpen }},
		{"inspect", "lib.rw.inspect", func(r *Runtime) vm.HostFunc { return r.opRWInspect }},
		{"connect", "lib.rw.connect", func(r *Runtime) vm.HostFunc { return r.opRWConnect }},
		{"multiCheck", "lib.rw.multiCheck", func(r *Runtime) vm.HostFunc { return r.opRWMultiCheck }},
	}
)

// SlotCount returns the number of HostSlotIDs installed by PrepareBaseImage.
func (s *BaseSlots) SlotCount() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

// PrepareBaseImage installs stateless HostSlotID trampolines for all 45 lib.*
// methods (including lib.git.* and lib.rw.*) onto v and executes the JS prelude
// once so the resulting VM can be sealed via vm.BuildBaseImageWithInit.
//
// All slots remain unbound (fail-closed vm.ErrUnboundHostSlot) until BindSlots
// is called on each VM created or reset from the sealed BaseImage.
func PrepareBaseImage(v *vm.VM) (*BaseSlots, error) {
	if v == nil {
		return nil, fmt.Errorf("libcm/libops: nil vm")
	}

	totalSlots := len(libTopSlotSpecs) + len(libGitSlotSpecs) + len(libRWSlotSpecs)
	slots := &BaseSlots{entries: make([]slotEntry, 0, totalSlots)}

	libObj, err := v.NewObjectWithCap(48)
	if err != nil {
		return nil, err
	}
	poLib := v.PushPinOff(libObj.RefOffset())

	if err := installSlotGroup(v, poLib, libTopSlotSpecs, slots); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}

	gitObj, err := v.NewObjectWithCap(10)
	if err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	poGit := v.PushPinOff(gitObj.RefOffset())
	if err := installSlotGroup(v, poGit, libGitSlotSpecs, slots); err != nil {
		v.PopPinOff(poGit)
		v.PopPinOff(poLib)
		return nil, err
	}
	gitVal := value.ObjectRef(v.PopPinOff(poGit))
	if err := v.ObjectSetPinned(poLib, "git", gitVal); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}

	rwObj, err := v.NewObjectWithCap(12)
	if err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}
	poRW := v.PushPinOff(rwObj.RefOffset())
	if err := installSlotGroup(v, poRW, libRWSlotSpecs, slots); err != nil {
		v.PopPinOff(poRW)
		v.PopPinOff(poLib)
		return nil, err
	}
	rwVal := value.ObjectRef(v.PopPinOff(poRW))
	if err := v.ObjectSetPinned(poLib, "rw", rwVal); err != nil {
		v.PopPinOff(poLib)
		return nil, err
	}

	libVal := value.ObjectRef(v.PopPinOff(poLib))
	if err := v.SetGlobal("lib", libVal); err != nil {
		return nil, err
	}

	preludeUnit, err := getCompiledPrelude()
	if err != nil {
		return nil, fmt.Errorf("libcm/libops: compile JS prelude: %w", err)
	}
	if err := v.StartCompiled(preludeUnit); err != nil {
		return nil, fmt.Errorf("libcm/libops: start JS prelude: %w", err)
	}
	status, _, err := v.Step()
	if err != nil {
		return nil, fmt.Errorf("libcm/libops: install JS prelude: %w", err)
	}
	if status == vm.StatusIdle {
		return nil, fmt.Errorf("libcm/libops: install JS prelude: %w", libcm.ErrDeadlock)
	}

	return slots, nil
}

func installSlotGroup(v *vm.VM, poTarget int, specs []slotSpec, slots *BaseSlots) error {
	for _, sp := range specs {
		id, fnVal, err := v.NewHostSlot(sp.slotName)
		if err != nil {
			return err
		}
		if err := v.ObjectSetPinned(poTarget, sp.propName, fnVal); err != nil {
			return err
		}
		slots.entries = append(slots.entries, slotEntry{
			id:   id,
			bind: sp.bind,
		})
	}
	return nil
}

// BindSlots binds a fresh per-run Runtime for cfg into the pre-allocated HostSlotIDs
// on v (created or reset from a BaseImage prepared with PrepareBaseImage).
// This performs zero arena allocations and executes zero JS prelude bytecode.
// Close the returned Runtime after the run, before reusing the VM.
func BindSlots(v *vm.VM, slots *BaseSlots, cfg Config) (*Runtime, error) {
	if v == nil {
		return nil, fmt.Errorf("libcm/libops: nil vm")
	}
	if slots == nil || len(slots.entries) == 0 {
		return nil, fmt.Errorf("libcm/libops: nil or empty BaseSlots")
	}
	rt, err := newRuntime(cfg)
	if err != nil {
		return nil, err
	}
	for _, entry := range slots.entries {
		if err := v.BindHostSlot(entry.id, entry.bind(rt)); err != nil {
			rt.Close()
			return nil, err
		}
	}
	return rt, nil
}
