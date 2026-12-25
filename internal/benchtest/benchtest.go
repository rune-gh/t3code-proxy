// Package benchtest runs benchmark functions inside ordinary tests at a small, fixed cost.
package benchtest

import (
	"flag"
	"fmt"
	"sync"
	"testing"
)

var benchtimeMu sync.Mutex

// Run is testing.Benchmark with a fixed iteration count. testing.Benchmark repeats f until a
// full second has passed, so every allocation or ratio check in the regular suite costs seconds
// of CPU for a figure that a few dozen iterations already settle.
func Run(iterations int, f func(b *testing.B)) testing.BenchmarkResult {
	benchtimeMu.Lock()
	defer benchtimeMu.Unlock()

	benchtime := flag.Lookup("test.benchtime")
	if benchtime == nil {
		return testing.Benchmark(f)
	}
	previous := benchtime.Value.String()
	if errSet := benchtime.Value.Set(fmt.Sprintf("%dx", iterations)); errSet != nil {
		panic(fmt.Sprintf("benchtest: set benchtime: %v", errSet))
	}
	defer func() {
		if errRestore := benchtime.Value.Set(previous); errRestore != nil {
			panic(fmt.Sprintf("benchtest: restore benchtime: %v", errRestore))
		}
	}()
	return testing.Benchmark(f)
}
