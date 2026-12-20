//go:build !unix

package libops

import "os/exec"

const workspaceNonblock = 0

// Keep CommandContext's stdlib child cancellation. On Windows this does
// not kill descendants; WaitDelay bounds waiting on inherited output pipes.
func configureCommand(*exec.Cmd) {}
