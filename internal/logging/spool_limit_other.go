//go:build !windows

package logging

import "syscall"

// spoolFileLimit is zero where descriptors are scarce: opening a file per write is cheap on these
// systems, and a connection without a descriptor fails. Go has raised the soft limit to the hard one.
func spoolFileLimit() int64 {
	var limit syscall.Rlimit
	if errLimit := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); errLimit != nil || limit.Cur < 4096 {
		return 0
	}
	return 128
}
