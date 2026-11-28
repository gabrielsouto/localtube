//go:build windows

package media

import (
	"os/exec"
	"syscall"
)

const (
	belowNormalPriorityClass = 0x00004000
	createNoWindow           = 0x08000000
)

// lowPriority starts FFmpeg with "below normal" priority, so the computer stays responsive
// during conversion, and without opening a console window.
func lowPriority(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: belowNormalPriorityClass | createNoWindow, HideWindow: true}
}

func afterStart(*exec.Cmd) {}

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}
