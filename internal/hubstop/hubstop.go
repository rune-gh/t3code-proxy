// Package hubstop lets one process ask a running hub to shut down cleanly on Windows.
//
// Windows has no SIGTERM, and Task Scheduler ends a task by killing it. A login whose refresh
// token was just sent then loses the new one. The hub therefore waits for a named event that
// belongs to its config file, and "t3code-proxy -stop" sets it.
package hubstop

import "errors"

var (
	// ErrNotRunning means that no hub that can be asked runs with this config.
	ErrNotRunning = errors.New("no running hub uses this config")
	// ErrTimeout means that the hub was asked but has not exited in time.
	ErrTimeout = errors.New("the hub is still running")
	// ErrUnsupported is returned everywhere but on Windows.
	ErrUnsupported = errors.New("-stop is for Windows; elsewhere stop the service or send the hub SIGTERM")
)
