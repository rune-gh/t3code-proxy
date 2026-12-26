//go:build !linux && !darwin && !windows

package executor

import "time"

func setUndeliveredLimit(uintptr, time.Duration) error { return nil }
