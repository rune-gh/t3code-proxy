package executor

import (
	"time"

	"golang.org/x/sys/windows"
)

// setUndeliveredLimit makes the system end a connection when the peer has not acknowledged sent
// bytes for this long. Windows does so after a short time by default and has no value that restores
// the default, so the limit stays once it is set.
func setUndeliveredLimit(fd uintptr, limit time.Duration) error {
	if limit == 0 {
		return nil
	}
	return windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_TCP, windows.TCP_MAXRT, int(limit/time.Second))
}
