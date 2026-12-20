//go:build linux

package libops

import (
	"fmt"
	"os"
)

// A child can chdir through the parent's directory handle without reopening
// the untrusted workspace pathname. Keep the handle alive until Wait returns.
func pinnedCommandDir(f *os.File, _ string, _ os.FileInfo) (string, error) {
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd()), nil
}
