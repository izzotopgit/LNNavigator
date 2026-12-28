//go:build !windows

package ui

import (
	"os/exec"
	"syscall"
)

// setDetachedProcAttr puts a background GUI child in its own session so it
// never inherits controlling-terminal signals and survives exiting lnn.
func setDetachedProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
