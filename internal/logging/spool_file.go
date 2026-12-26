package logging

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
)

// Request logs are spooled to temp files while a reply streams, and merged at its end. Opening a
// file costs far more than writing to it on Windows, where a virus scanner also checks a changed
// file at every open. So a spool file stays open from its first write until it is read back.

// maxKeptOpen bounds the files kept open between writes, so that logging never takes the
// descriptors that connections need. Above it, a file is closed after each write.
var maxKeptOpen = spoolFileLimit()

var keptOpen atomic.Int64

// keepFileOpen reserves a place for one open file. releaseKeptFile gives it back.
func keepFileOpen() bool {
	if keptOpen.Add(1) <= maxKeptOpen {
		return true
	}
	keptOpen.Add(-1)
	return false
}

func releaseKeptFile() { keptOpen.Add(-1) }

// openSpoolFile opens a file through os.Root, which on Windows lets others delete it while it is
// open. os.OpenFile does not.
func openSpoolFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	root, errRoot := os.OpenRoot(filepath.Dir(path))
	if errRoot != nil {
		return nil, errRoot
	}
	file, errOpen := root.OpenFile(filepath.Base(path), flag, perm)
	if errClose := root.Close(); errClose != nil && errOpen == nil {
		return nil, errors.Join(errClose, file.Close())
	}
	return file, errOpen
}

// createSpoolFile creates a new file named prefix-<random>.tmp.
func createSpoolFile(dir, prefix string) (*os.File, error) {
	for {
		name := prefix + "-" + strconv.FormatUint(rand.Uint64(), 36) + ".tmp"
		file, errCreate := openSpoolFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if !errors.Is(errCreate, fs.ErrExist) {
			return file, errCreate
		}
	}
}

// wholeFile reads a file from its start through the handle that wrote it.
func wholeFile(file *os.File) io.Reader {
	return io.NewSectionReader(file, 0, math.MaxInt64)
}
