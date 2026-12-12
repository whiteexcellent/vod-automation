//go:build linux

package childproc

import (
	"os/exec"
	"syscall"
)

// Pdeathsig covers the immediate child when the creating parent thread
// dies. Media adapters launch only the configured local FFmpeg tools.
func Run(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	return cmd.Run()
}
