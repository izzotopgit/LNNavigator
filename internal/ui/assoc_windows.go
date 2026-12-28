//go:build windows

package ui

import "os/exec"

func setDetachedProcAttr(cmd *exec.Cmd) {}
