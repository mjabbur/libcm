//go:build linux

package cmcli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxAncestorWalk = 6

func detectCallerFromAncestors() string {
	pid := os.Getppid()
	seen := make(map[int]struct{}, maxAncestorWalk)
	for step := 0; step < maxAncestorWalk && pid > 1; step++ {
		if _, ok := seen[pid]; ok {
			break
		}
		seen[pid] = struct{}{}

		commBytes, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		comm := strings.TrimSpace(string(commBytes))

		cmdlineBytes, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		args := splitProcCmdline(cmdlineBytes)

		if caller := matchAncestorCaller(comm, args); caller != "" {
			return caller
		}

		statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		ppid, ok := parseProcStatPPID(string(statBytes))
		if !ok {
			break
		}
		pid = ppid
	}
	return ""
}

func splitProcCmdline(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	args := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			args = append(args, string(p))
		}
	}
	return args
}

// parseProcStatPPID extracts the parent PID (field 4) from /proc/<pid>/stat.
// Anchoring after the last ')' of (<comm>) prevents spaces or parens in comm from shifting field indices.
func parseProcStatPPID(stat string) (int, bool) {
	rparen := strings.LastIndexByte(stat, ')')
	if rparen < 0 || rparen+1 >= len(stat) {
		return 0, false
	}
	fields := strings.Fields(stat[rparen+1:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil || ppid < 0 {
		return 0, false
	}
	return ppid, true
}

func matchAncestorCaller(comm string, args []string) string {
	if isVibeName(comm) {
		return "vibe"
	}
	if len(args) == 0 {
		return ""
	}
	base0 := filepath.Base(strings.TrimSpace(args[0]))
	if isVibeName(base0) {
		return "vibe"
	}
	if isRuntimeName(base0) {
		for _, arg := range args[1:] {
			trimmed := strings.TrimSpace(arg)
			if trimmed == "" || strings.HasPrefix(trimmed, "-") {
				continue
			}
			if isVibeName(filepath.Base(trimmed)) {
				return "vibe"
			}
			break
		}
	}
	return ""
}

func isVibeName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "vibe", "vibe-acp", "mistral-vibe":
		return true
	default:
		return false
	}
}

func isRuntimeName(base string) bool {
	b := strings.ToLower(strings.TrimSpace(base))
	return strings.HasPrefix(b, "python") || b == "node" || b == "nodejs" || b == "bun" || b == "uv" || b == "uvx"
}
