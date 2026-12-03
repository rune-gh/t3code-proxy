//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// detachControllingTTY puts the child in a new session so Bubbletea cannot open
// the parent terminal's /dev/tty when tests expect a non-interactive failure.
func detachControllingTTY(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}
