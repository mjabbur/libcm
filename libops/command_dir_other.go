//go:build !linux

package libops

import (
	"fmt"
	"os"
)

// os/exec can only take a pathname here. Confirm that it still reaches the
// directory opened under os.Root. Unlike Linux's /proc handle, this does not
// protect the final chdir from a concurrent rename after the check.
func pinnedCommandDir(_ *os.File, path string, opened os.FileInfo) (string, error) {
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(current, opened) {
		return "", fmt.Errorf("%w: command directory identity changed: %q", ErrSandboxEscape, path)
	}
	return path, nil
}
