package executor

import (
	"time"

	"golang.org/x/sys/unix"
)

// setUndeliveredLimit makes the system end a connection when the peer has not acknowledged sent
// bytes for this long. Zero restores the default, which is many minutes.
func setUndeliveredLimit(fd uintptr, limit time.Duration) error {
	return unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_RXT_CONNDROPTIME, int(limit/time.Second))
}
