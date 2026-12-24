package libops

import (
	"strings"
	"testing"
)

func TestValidateReadOnlyGitArgsSecurityMatrix(t *testing.T) {
	accept := [][]string{
		{"worktree", "list", "--porcelain"},
		{"worktree", "list"},
		{"diff"},
		{"diff", "--stat"},
		{"diff", "--no-ext-diff", "--name-only", "--cached"},
		{"diff", "--no-ext-diff", "--name-status", "--cached"},
		{"diff", "--no-ext-diff", "--", "a.go", "b.go"},
		{"diff", "-U3", "--", "src/main.go"},
		{"diff", "--staged"},
		{"status", "--porcelain"},
		{"log", "-n", "5"},
		{"show", "--no-ext-diff", "--stat", "HEAD"},
		{"show", "--no-ext-diff", "--no-patch", "HEAD"},
	}
	for _, args := range accept {
		if err := validateReadOnlyGitArgs(args); err != nil {
			t.Errorf("expected accept %v, got error: %v", args, err)
		}
	}

	reject := [][]string{
		{},
		{"worktree"},
		{"worktree", "add", "/tmp/x"},
		{"worktree", "remove", "/tmp/x"},
		{"worktree", "prune"},
		{"worktree", "move", "a", "b"},
		{"worktree", "lock", "a"},
		{"worktree", "unlock", "a"},
		{"worktree", "repair", "a"},
		{"worktree", "list", "--output=/tmp/evil"},
		{"diff", "--output=/tmp/evil"},
		{"diff", "--output", "/tmp/evil"},
		{"diff", "--ext-diff"},
		{"diff", "--textconv"},
		{"diff", "-c", "core.pager=sh"},
		{"diff", "--config=core.pager=sh"},
		{"diff", "--git-dir=/tmp/x"},
		{"diff", "--work-tree=/tmp/x"},
		{"diff", "--exec-path=/tmp/x"},
		{"diff", "--upload-pack=/tmp/x"},
		{"diff", "a\x00b"},
		{"push", "origin", "main"},
		{"reset", "--hard"},
		{"checkout", "main"},
	}
	for _, args := range reject {
		if err := validateReadOnlyGitArgs(args); err == nil {
			t.Errorf("expected reject %v, got nil error", args)
		}
	}

	// Verify the blocklist is case-insensitive and prefix-matched.
	if err := validateReadOnlyGitArgs([]string{"diff", "--TEXTCONV"}); err == nil {
		t.Error("expected case-insensitive --TEXTCONV rejection")
	}
	if err := validateReadOnlyGitArgs([]string{"diff", "--ext-diff=foo"}); err == nil {
		t.Error("expected --ext-diff= prefix rejection")
	}
	// make sure the error text is descriptive
	err := validateReadOnlyGitArgs([]string{"worktree", "prune"})
	if err == nil || !strings.Contains(err.Error(), "worktree") {
		t.Errorf("expected descriptive worktree error, got %v", err)
	}
}
