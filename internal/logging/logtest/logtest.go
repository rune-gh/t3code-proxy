// Package logtest finds request-log files that a request left behind or still holds open.
package logtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// HoldsOpenFile reports whether this process has a file open under dir.
func HoldsOpenFile(t testing.TB, dir string) bool {
	t.Helper()
	switch runtime.GOOS {
	case "windows":
		// Windows does not rename a folder while a file in it is open.
		if errRename := os.Rename(dir, dir+"-moved"); errRename != nil {
			return true
		}
		if errRename := os.Rename(dir+"-moved", dir); errRename != nil {
			t.Fatal(errRename)
		}
	case "linux":
		links, errGlob := filepath.Glob("/proc/self/fd/*")
		if errGlob != nil {
			t.Fatal(errGlob)
		}
		for _, link := range links {
			if target, errRead := os.Readlink(link); errRead == nil && strings.HasPrefix(target, dir+"/") {
				return true
			}
		}
	}
	return false
}

// Spools lists the temp files and part folders under dir.
func Spools(t testing.TB, dir string) []string {
	t.Helper()
	var found []string
	errWalk := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, errEntry error) error {
		if errEntry != nil {
			return errEntry
		}
		if path != dir && (entry.IsDir() || strings.HasSuffix(path, ".tmp")) {
			found = append(found, path)
		}
		return nil
	})
	if errWalk != nil {
		t.Fatal(errWalk)
	}
	return found
}

// RequireFinished fails if a finished request left a spool file or an open file in dir.
func RequireFinished(t testing.TB, dir string) {
	t.Helper()
	if left := Spools(t, dir); len(left) != 0 {
		t.Errorf("spool files left behind: %v", left)
	}
	if HoldsOpenFile(t, dir) {
		t.Error("a log file is still open")
	}
}
