package logging

// Windows allows millions of open files per process, and opening one again is what is slow.
func spoolFileLimit() int64 { return 4096 }
