//go:build !windows

package limits

import (
	"os/exec"
	"syscall"
)

// killGroup runs cmd in its own process group and makes cancelling it
// (the timeout) kill the whole group, so a helper the status line script
// started doesn't outlive it.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
