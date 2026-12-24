package libops

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ErrStagedConflict is returned when a staged destination changed on disk
// (modified, deleted, or created) between staging and commit.
var ErrStagedConflict = errors.New("libcm/libops: staged destination changed on disk since staging")

// stagedEntry is a pending in-memory file replacement. The original snapshot
// is retained so repeated writes form one cumulative change.
type stagedEntry struct {
	relPath  string
	original []byte
	content  []byte
	mode     os.FileMode
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte{}, b...)
}

func (r *Runtime) renameStaged(root *os.Root, oldPath, newPath string) error {
	if r.stageRename != nil {
		return r.stageRename(filepath.Join(r.resolvedRoot, oldPath), filepath.Join(r.resolvedRoot, newPath))
	}
	return root.Rename(oldPath, newPath)
}

func (r *Runtime) initStaged() {
	r.stageMu.Lock()
	if r.staged == nil {
		r.staged = make(map[string]*stagedEntry)
	}
	r.stageMu.Unlock()
}

func stagedEntryBytes(e *stagedEntry) int {
	if e == nil {
		return 0
	}
	return len(e.original) + len(e.content)
}

// stageWriteLocked publishes one entry, enforcing MaxStagedFiles and MaxStagedBytes.
// stageMu must be held.
func (r *Runtime) stageWriteLocked(relPath string, original, content []byte, mode os.FileMode) error {
	relPath = filepath.ToSlash(relPath)
	if r.staged == nil {
		r.staged = make(map[string]*stagedEntry)
	}
	prev, exists := r.staged[relPath]
	origSlice := original
	if exists {
		origSlice = prev.original
		if mode == 0 {
			mode = prev.mode
		}
	}
	newFiles := len(r.staged)
	if !exists {
		newFiles++
	}
	if r.cfg.MaxStagedFiles > 0 && newFiles > r.cfg.MaxStagedFiles {
		return fmt.Errorf("%w: staged files %d exceeds MaxStagedFiles (%d)", ErrLimitExceeded, newFiles, r.cfg.MaxStagedFiles)
	}
	oldBytes := stagedEntryBytes(prev)
	entryBytes := len(origSlice) + len(content)
	newTotalBytes := r.stagedBytes - oldBytes + entryBytes
	if r.cfg.MaxStagedBytes > 0 && newTotalBytes > r.cfg.MaxStagedBytes {
		return fmt.Errorf("%w: staged bytes %d exceeds MaxStagedBytes (%d)", ErrLimitExceeded, newTotalBytes, r.cfg.MaxStagedBytes)
	}
	r.staged[relPath] = &stagedEntry{relPath: relPath, original: cloneBytes(origSlice), content: cloneBytes(content), mode: mode}
	r.stagedBytes = newTotalBytes
	return nil
}

func (r *Runtime) stageWrite(relPath string, original, content []byte, mode os.FileMode) error {
	r.stageMu.Lock()
	defer r.stageMu.Unlock()
	return r.stageWriteLocked(relPath, original, content, mode)
}

// StagedPaths returns an independent, sorted snapshot.
func (r *Runtime) StagedPaths() []string {
	r.stageMu.Lock()
	defer r.stageMu.Unlock()
	paths := make([]string, 0, len(r.staged))
	for p := range r.staged {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// StagedDiff returns a deterministic, bounded unified diff.
func (r *Runtime) StagedDiff() string {
	r.stageMu.Lock()
	entries := make([]*stagedEntry, 0, len(r.staged))
	for _, e := range r.staged {
		entries = append(entries, &stagedEntry{relPath: e.relPath, original: cloneBytes(e.original), content: cloneBytes(e.content)})
	}
	r.stageMu.Unlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].relPath < entries[j].relPath })
	limit := r.cfg.MaxOutputBytes
	var b strings.Builder
	for _, e := range entries {
		if b.Len() >= limit {
			break
		}
		piece, _ := buildUnifiedDiffBounded(e.relPath, string(e.original), string(e.content), limit-b.Len())
		b.WriteString(piece)
	}
	return b.String()
}

// DiscardStaged clears all pending changes without touching disk.
func (r *Runtime) DiscardStaged() {
	r.stageMu.Lock()
	r.staged = make(map[string]*stagedEntry)
	r.stagedBytes = 0
	r.stageMu.Unlock()
}

// CommitStaged writes every staged file. Each replacement uses a same-directory
// temporary file and rename. If a later rename fails, already replaced files
// are restored from same-directory backups before the error is returned.
func (r *Runtime) CommitStaged() error {
	if !r.cfg.AllowWrite {
		return fmt.Errorf("%w: CommitStaged requires Config.AllowWrite", ErrDisabled)
	}
	r.stageMu.Lock()
	defer r.stageMu.Unlock()
	return r.commitStagedLocked()
}

type pendingCommit struct {
	relPath     string
	dst         string
	expected    []byte
	data        []byte
	mode        os.FileMode
	backup      string
	temp        string
	origExisted bool
	dstExisted  bool
	replacement bool
	keepBackup  bool
}

// commitStagedLocked performs a commit while stageMu is held.
func (r *Runtime) commitStagedLocked() error {
	if len(r.staged) == 0 {
		return nil
	}
	return r.commitPathsLocked(r.sortedStagedPathsLocked())
}

// commitPathsLocked commits only the specified staged paths while stageMu is held.
func (r *Runtime) commitPathsLocked(paths []string) error {
	targets := r.filterStagedPathsLocked(paths)
	if len(targets) == 0 {
		return nil
	}
	root, _, err := r.openWorkspacePath(r.resolvedRoot)
	if err != nil {
		return err
	}
	if err := r.checkWorkspaceRoot(); err != nil {
		return err
	}
	plan, err := r.buildCommitPlan(root, targets)
	if err != nil {
		return err
	}
	if err := r.prepareCommitTemps(root, plan); err != nil {
		cleanupCommitPlan(root, plan)
		return err
	}
	if err := r.executeCommitRenames(root, plan); err != nil {
		cleanupCommitPlan(root, plan)
		return err
	}
	cleanupCommitPlan(root, plan)
	for _, p := range targets {
		if prev := r.staged[p]; prev != nil {
			r.stagedBytes -= stagedEntryBytes(prev)
			if r.stagedBytes < 0 {
				r.stagedBytes = 0
			}
		}
		delete(r.staged, p)
	}
	return nil
}

func (r *Runtime) filterStagedPathsLocked(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		norm := filepath.ToSlash(p)
		if seen[norm] || r.staged[norm] == nil {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

func (r *Runtime) sortedStagedPathsLocked() []string {
	paths := make([]string, 0, len(r.staged))
	for p := range r.staged {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func (r *Runtime) buildCommitPlan(root *os.Root, paths []string) ([]pendingCommit, error) {
	plan := make([]pendingCommit, 0, len(paths))
	// Resolve and validate all destinations before creating any files.
	for _, p := range paths {
		item, err := r.planCommitItem(root, p, r.staged[p])
		if err != nil {
			return nil, err
		}
		plan = append(plan, item)
	}
	return plan, nil
}

func validateCommitDestination(relPath string, info os.FileInfo, origExisted, dstExisted bool, fallbackMode os.FileMode) (os.FileMode, error) {
	if origExisted && !dstExisted {
		return 0, fmt.Errorf("%w: %q was deleted since staging", ErrStagedConflict, relPath)
	}
	if !origExisted && dstExisted {
		return 0, fmt.Errorf("%w: %q was created since staging", ErrStagedConflict, relPath)
	}
	if !dstExisted {
		if fallbackMode&0111 != 0 {
			return 0755, nil
		}
		return 0644, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("%w: staged destination became a symlink", ErrSandboxEscape)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("staged destination %q is not a regular file", relPath)
	}
	return info.Mode().Perm(), nil
}

func (r *Runtime) planCommitItem(root *os.Root, relPath string, e *stagedEntry) (pendingCommit, error) {
	dst, err := r.resolvePath(relPath)
	if err != nil {
		return pendingCommit{}, err
	}
	dst, err = filepath.Rel(r.resolvedRoot, dst)
	if err != nil {
		return pendingCommit{}, err
	}
	// Reject writes through any symlinked parent or target along both the
	// original staged path and the resolved destination.
	origCandidate := filepath.Clean(relPath)
	if filepath.IsAbs(origCandidate) {
		if origRel, rerr := filepath.Rel(r.resolvedRoot, origCandidate); rerr == nil {
			origCandidate = origRel
		}
	}
	if err := rejectSymlinkComponents(root, origCandidate); err != nil {
		return pendingCommit{}, err
	}
	if err := rejectSymlinkComponents(root, dst); err != nil {
		return pendingCommit{}, err
	}
	info, err := root.Lstat(dst)
	dstExisted := err == nil
	if err != nil && !os.IsNotExist(err) {
		return pendingCommit{}, err
	}
	origExisted := e.original != nil
	mode, err := validateCommitDestination(relPath, info, origExisted, dstExisted, e.mode)
	if err != nil {
		return pendingCommit{}, err
	}
	return pendingCommit{
		relPath:     relPath,
		dst:         dst,
		expected:    e.original,
		data:        e.content,
		mode:        mode,
		origExisted: origExisted,
		dstExisted:  dstExisted,
	}, nil
}

func (r *Runtime) prepareCommitTemps(root *os.Root, plan []pendingCommit) error {
	for i := range plan {
		p := &plan[i]
		if err := r.prepareCommitItemTemp(root, p); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) prepareCommitItemTemp(root *os.Root, p *pendingCommit) error {
	if err := rejectSymlinkComponents(root, p.dst); err != nil {
		return err
	}
	var err error
	if p.dstExisted {
		old, tr, err := r.readRootFile(root, p.dst, p.relPath, r.cfg.MaxBytes, nil)
		if err != nil {
			return err
		}
		if tr {
			return fmt.Errorf("%w: staged destination %q exceeds MaxBytes", ErrLimitExceeded, p.dst)
		}
		if !bytes.Equal(old, p.expected) {
			return fmt.Errorf("%w: %q modified on disk since staging", ErrStagedConflict, p.relPath)
		}
		p.backup, err = writeTempFile(root, filepath.Dir(p.dst), ".libcm-backup-*", old, p.mode)
		if err != nil {
			return err
		}
	}
	p.temp, err = writeTempFile(root, filepath.Dir(p.dst), ".libcm-staged-*", p.data, p.mode)
	return err
}

func (r *Runtime) executeCommitRenames(root *os.Root, plan []pendingCommit) error {
	for i := range plan {
		p := &plan[i]
		if err := rejectSymlinkComponents(root, p.dst); err != nil {
			if rbErr := r.rollbackCommitPlan(root, plan, i); rbErr != nil {
				return fmt.Errorf("commit failed: %w (rollback failed: %w)", err, rbErr)
			}
			return err
		}
		if err := r.renameStaged(root, p.temp, p.dst); err != nil {
			if rbErr := r.rollbackCommitPlan(root, plan, i); rbErr != nil {
				return fmt.Errorf("commit failed: %w (rollback failed: %w)", err, rbErr)
			}
			return err
		}
		p.temp = ""
		p.replacement = true
	}
	return nil
}

func (r *Runtime) rollbackCommitPlan(root *os.Root, plan []pendingCommit, replaced int) error {
	var errs []error
	for i := replaced - 1; i >= 0; i-- {
		p := &plan[i]
		if !p.replacement {
			continue
		}
		if err := r.restoreCommitItem(root, p); err != nil {
			errs = append(errs, err)
		}
		p.replacement = false
	}
	return errors.Join(errs...)
}

func (r *Runtime) restoreCommitItem(root *os.Root, p *pendingCommit) error {
	if p.backup == "" {
		err := root.Remove(p.dst)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	err := r.renameStaged(root, p.backup, p.dst)
	if err == nil {
		p.backup = ""
		return nil
	}
	p.keepBackup = true
	return fmt.Errorf("restore %s (backup preserved at %s): %w", p.dst, filepath.Join(r.resolvedRoot, p.backup), err)
}

func cleanupCommitPlan(root *os.Root, plan []pendingCommit) {
	for i := range plan {
		if plan[i].temp != "" {
			_ = root.Remove(plan[i].temp)
		}
		if plan[i].backup != "" && !plan[i].keepBackup {
			_ = root.Remove(plan[i].backup)
		}
	}
}

func writeTempFile(root *os.Root, dir, pattern string, data []byte, mode os.FileMode) (string, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	name := filepath.Join(dir, strings.TrimSuffix(pattern, "*")+hex.EncodeToString(suffix[:]))
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return "", err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode & 0755)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = root.Remove(name)
		return "", err
	}
	return name, nil
}

type diffLine struct {
	text       string
	terminated bool
}

type diffOp struct {
	kind byte
	line diffLine
}

func splitDiffLines(s string) []diffLine {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "\n")
	lines := make([]diffLine, 0, len(parts))
	for i, part := range parts {
		if i == len(parts)-1 && part == "" {
			continue
		}
		lines = append(lines, diffLine{text: part, terminated: i < len(parts)-1})
	}
	return lines
}

// diffLinesBounded uses Myers' algorithm while its trace fits workLimit. When
// the edit script is too expensive, a coarse replacement script is returned.
func diffLinesBounded(a, b []diffLine, workLimit int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	// Trim identical leading and trailing lines before running Myers so localized
	// edits in large files avoid O((N+M)^2) trace work.
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}
	midA := a[prefix : n-suffix]
	midB := b[prefix : m-suffix]

	var midOps []diffOp
	if len(midA) > 0 || len(midB) > 0 {
		midOps = diffLinesCore(midA, midB, workLimit)
	}
	if prefix == 0 && suffix == 0 {
		return midOps
	}
	ops := make([]diffOp, 0, prefix+len(midOps)+suffix)
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: ' ', line: a[i]})
	}
	ops = append(ops, midOps...)
	for i := n - suffix; i < n; i++ {
		ops = append(ops, diffOp{kind: ' ', line: a[i]})
	}
	return ops
}

func diffLinesCore(a, b []diffLine, workLimit int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	maxD := n + m
	vectorBytes := (2*maxD + 1) * 8
	if workLimit < 0 || vectorBytes > workLimit {
		return coarseDiff(a, b)
	}
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, maxD+1)
	for d := 0; d <= maxD; d++ {
		if (len(trace)+1)*vectorBytes > workLimit {
			return coarseDiff(a, b)
		}
		vc := make([]int, len(v))
		copy(vc, v)
		trace = append(trace, vc)
		if myersStep(v, a, b, d, offset) {
			return backtrackDiff(trace, a, b, d, offset)
		}
	}
	return coarseDiff(a, b)
}

func myersStep(v []int, a, b []diffLine, d, offset int) bool {
	n, m := len(a), len(b)
	for k := -d; k <= d; k += 2 {
		x := myersNextX(v, k, d, offset)
		y := x - k
		for x < n && y < m && a[x] == b[y] {
			x++
			y++
		}
		v[k+offset] = x
		if x >= n && y >= m {
			return true
		}
	}
	return false
}

func myersNextX(v []int, k, d, offset int) int {
	if k == -d || (k != d && v[k-1+offset] < v[k+1+offset]) {
		return v[k+1+offset]
	}
	return v[k-1+offset] + 1
}

func coarseDiff(a, b []diffLine) []diffOp {
	ops := make([]diffOp, 0, len(a)+len(b))
	for _, line := range a {
		ops = append(ops, diffOp{kind: '-', line: line})
	}
	for _, line := range b {
		ops = append(ops, diffOp{kind: '+', line: line})
	}
	return ops
}

func backtrackDiff(trace [][]int, a, b []diffLine, d, offset int) []diffOp {
	x, y := len(a), len(b)
	ops := make([]diffOp, 0)
	for depth := d; depth >= 0; depth-- {
		v := trace[depth]
		k := x - y
		var prevK int
		if k == -depth || (k != depth && v[k-1+offset] < v[k+1+offset]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := v[prevK+offset]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			ops = append(ops, diffOp{kind: ' ', line: a[x]})
		}
		if depth > 0 {
			if x == prevX {
				y--
				ops = append(ops, diffOp{kind: '+', line: b[y]})
			} else {
				x--
				ops = append(ops, diffOp{kind: '-', line: a[x]})
			}
		}
	}
	for i, j := 0, len(ops)-1; i < j; i, j = i+1, j-1 {
		ops[i], ops[j] = ops[j], ops[i]
	}
	return ops
}

func buildUnifiedDiff(relPath, oldContent, newContent string) string {
	s, _ := buildUnifiedDiffBounded(relPath, oldContent, newContent, 0)
	return s
}

type hunkRange struct{ start, end int }

const maxMyersDiffLines = 16384

func buildUnifiedDiffBounded(relPath, oldContent, newContent string, outputLimit int) (string, bool) {
	if oldContent == newContent {
		return "", false
	}
	oldLineCount := countLines(oldContent)
	newLineCount := countLines(newContent)
	if outputLimit > 0 && oldLineCount+newLineCount > maxMyersDiffLines {
		return buildStreamingCoarseDiff(relPath, oldContent, newContent, oldLineCount, newLineCount, outputLimit)
	}
	workLimit := max(1<<18, outputLimit*8)
	ops := diffLinesBounded(splitDiffLines(oldContent), splitDiffLines(newContent), workLimit)
	if len(ops) == 0 {
		return "", false
	}
	oldNum, newNum := computeDiffLineNumbers(ops)
	hunks := collectDiffHunks(ops)

	var bld strings.Builder
	if !appendBounded(&bld, "--- a/"+relPath+"\n+++ b/"+relPath+"\n", outputLimit) {
		return bld.String(), true
	}
	for _, h := range hunks {
		if !formatDiffHunk(&bld, ops, h, oldNum, newNum, outputLimit) {
			return bld.String(), true
		}
	}
	return bld.String(), false
}

func buildStreamingCoarseDiff(relPath, oldContent, newContent string, oldCount, newCount, outputLimit int) (string, bool) {
	var bld strings.Builder
	if !appendBounded(&bld, "--- a/"+relPath+"\n+++ b/"+relPath+"\n", outputLimit) {
		return bld.String(), true
	}
	oldStart, newStart := 1, 1
	if oldCount == 0 {
		oldStart = 0
	}
	if newCount == 0 {
		newStart = 0
	}
	header := fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	if !appendBounded(&bld, header, outputLimit) {
		return bld.String(), true
	}
	emitLines := func(prefix, content string) bool {
		if content == "" {
			return true
		}
		for pos := 0; pos < len(content); {
			nl := strings.IndexByte(content[pos:], '\n')
			var line string
			terminated := false
			if nl < 0 {
				line = content[pos:]
				pos = len(content)
			} else {
				line = content[pos : pos+nl]
				pos += nl + 1
				terminated = true
			}
			if !appendBounded(&bld, prefix+line+"\n", outputLimit) {
				return false
			}
			if !terminated && !appendBounded(&bld, "\\ No newline at end of file\n", outputLimit) {
				return false
			}
		}
		return true
	}
	if !emitLines("-", oldContent) || !emitLines("+", newContent) {
		return bld.String(), true
	}
	return bld.String(), false
}

func computeDiffLineNumbers(ops []diffOp) ([]int, []int) {
	oldNum := make([]int, len(ops)+1)
	newNum := make([]int, len(ops)+1)
	o, n := 1, 1
	for i, op := range ops {
		oldNum[i], newNum[i] = o, n
		if op.kind != '+' {
			o++
		}
		if op.kind != '-' {
			n++
		}
	}
	oldNum[len(ops)], newNum[len(ops)] = o, n
	return oldNum, newNum
}

func collectDiffHunks(ops []diffOp) []hunkRange {
	var hunks []hunkRange
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(0, i-3)
		end := findHunkEnd(ops, i)
		hunks = append(hunks, hunkRange{start, end})
		i = end
	}
	return hunks
}

func findHunkEnd(ops []diffOp, start int) int {
	end := start
	for {
		j := end
		for j < len(ops) && ops[j].kind == ' ' {
			j++
		}
		if j >= len(ops) || j-end > 6 {
			return min(len(ops), end+3)
		}
		end = j + 1
	}
}

func formatDiffHunk(bld *strings.Builder, ops []diffOp, h hunkRange, oldNum, newNum []int, outputLimit int) bool {
	oldStart, newStart := oldNum[h.start], newNum[h.start]
	oldCount, newCount := countHunkLines(ops[h.start:h.end])
	if oldCount == 0 {
		oldStart--
	}
	if newCount == 0 {
		newStart--
	}
	header := fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	if !appendBounded(bld, header, outputLimit) {
		return false
	}
	for _, op := range ops[h.start:h.end] {
		if !appendBounded(bld, string(op.kind)+op.line.text+"\n", outputLimit) {
			return false
		}
		if !op.line.terminated && !appendBounded(bld, "\\ No newline at end of file\n", outputLimit) {
			return false
		}
	}
	return true
}

func countHunkLines(ops []diffOp) (int, int) {
	oldCount, newCount := 0, 0
	for _, op := range ops {
		if op.kind != '+' {
			oldCount++
		}
		if op.kind != '-' {
			newCount++
		}
	}
	return oldCount, newCount
}

func appendBounded(bld *strings.Builder, s string, outputLimit int) bool {
	if outputLimit > 0 && bld.Len()+len(s) > outputLimit {
		remaining := outputLimit - bld.Len()
		if remaining > 0 {
			bld.WriteString(s[:remaining])
		}
		return false
	}
	bld.WriteString(s)
	return true
}
