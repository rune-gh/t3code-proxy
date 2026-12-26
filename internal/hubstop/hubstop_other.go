//go:build !windows

package hubstop

import "time"

// Listen does nothing: SIGTERM stops the hub.
func Listen(string, func()) error { return nil }

// Request returns ErrUnsupported.
func Request(string, time.Duration) error { return ErrUnsupported }
