//go:build unix

package libops

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const workspaceNonblock = syscall.O_NONBLOCK

func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
