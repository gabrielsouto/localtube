//go:build !windows

package media

import (
	"os/exec"
	"syscall"
)

func lowPriority(*exec.Cmd) {}

// afterStart lowers FFmpeg's priority (nice 10) so the computer stays responsive.
func afterStart(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, 10)
	}
}

func hideWindow(*exec.Cmd) {}
