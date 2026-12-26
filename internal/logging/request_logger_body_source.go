package logging

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

// FileBodySource stores large log sections as ordered temp-file parts.
type FileBodySource struct {
	mu      sync.Mutex
	dir     string
	paths   []string
	cleaned bool

	current  *os.File // the last part, while it stays open between appends
	kept     bool     // current holds a place from keepFileOpen
	reported bool
}

// Release closes the open part until the next append, for a source that will be idle.
func (s *FileBodySource) Release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	errClose := s.closeCurrentLocked()
	s.mu.Unlock()
	if errClose != nil {
		s.ReportError(errClose, "failed to close log part file")
	}
}

// ReportError logs the first error of this source. A full disk fails every event of a reply.
func (s *FileBodySource) ReportError(err error, message string) {
	s.mu.Lock()
	first := !s.reported
	s.reported = true
	s.mu.Unlock()
	if first {
		log.WithError(err).Warn(message)
	}
}

func (s *FileBodySource) closeCurrentLocked() error {
	if s.current == nil {
		return nil
	}
	errClose := s.current.Close()
	s.current = nil
	if s.kept {
		s.kept = false
		releaseKeptFile()
	}
	return errClose
}

// openCurrentLocked makes current the file to append to: the open one, else a new part, else the last part.
func (s *FileBodySource) openCurrentLocked(newPart bool) error {
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	if s.current != nil {
		// Someone may delete the log folder during a reply.
		if _, errStat := os.Stat(s.current.Name()); errStat == nil {
			return nil
		}
		if errClose := s.closeCurrentLocked(); errClose != nil {
			return errClose
		}
	}
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return errMkdir
	}
	if len(s.paths) > 0 && !newPart {
		file, errOpen := openSpoolFile(s.paths[len(s.paths)-1], os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
		if errOpen != nil {
			return errOpen
		}
		s.current = file
		return nil
	}
	file, errCreate := createSpoolFile(s.dir, "part")
	if errCreate != nil {
		return errCreate
	}
	s.current = file
	s.paths = append(s.paths, file.Name())
	return nil
}

// settleLocked ends an append: the file stays open after a good write while there is room.
func (s *FileBodySource) settleLocked(errWrite error) error {
	if errWrite == nil && (s.kept || keepFileOpen()) {
		s.kept = true
		return nil
	}
	errClose := s.closeCurrentLocked()
	if errWrite != nil {
		return errWrite
	}
	return errClose
}

// NewFileBodySourceInDir creates a temp-backed source under baseDir.
func NewFileBodySourceInDir(baseDir string, prefix string) (*FileBodySource, error) {
	prefix = sanitizeTempPrefix(prefix)
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("base directory is required")
	}
	if errMkdir := os.MkdirAll(baseDir, 0755); errMkdir != nil {
		return nil, errMkdir
	}
	dir, errCreate := os.MkdirTemp(baseDir, "request-log-parts-"+prefix+"-*")
	if errCreate != nil {
		return nil, errCreate
	}
	return &FileBodySource{dir: dir}, nil
}

func sanitizeTempPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "log"
	}
	var builder strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r == '-' || r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := strings.Trim(builder.String(), "-_")
	if out == "" {
		return "log"
	}
	return out
}

// CreatePart creates one ordered detail log part.
func (s *FileBodySource) CreatePart(prefix string) (*os.File, error) {
	if s == nil {
		return nil, fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return nil, fmt.Errorf("file body source has been cleaned")
	}
	prefix = sanitizeTempPrefix(prefix)
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return nil, errMkdir
	}
	if errClose := s.closeCurrentLocked(); errClose != nil {
		return nil, errClose
	}
	file, errCreate := createSpoolFile(s.dir, prefix)
	if errCreate != nil {
		return nil, errCreate
	}
	s.paths = append(s.paths, file.Name())
	return file, nil
}

// AppendPart appends one complete ordered part to the source. Parts are merged with one line break
// between them, so a part that follows one still open here goes into the same file.
func (s *FileBodySource) AppendPart(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.current
	if errOpen := s.openCurrentLocked(true); errOpen != nil {
		return errOpen
	}
	return s.settleLocked(writeLogPart(s.current, data, s.current == before))
}

// AppendBytes appends raw bytes to a single ordered part.
func (s *FileBodySource) AppendBytes(data []byte) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if errOpen := s.openCurrentLocked(false); errOpen != nil {
		return errOpen
	}
	_, errWrite := s.current.Write(data)
	return s.settleLocked(errWrite)
}

// HasPayload reports whether any detail parts were recorded.
func (s *FileBodySource) HasPayload() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths) > 0 && !s.cleaned
}

// Paths returns a copy of the ordered part paths.
func (s *FileBodySource) Paths() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.paths))
	copy(out, s.paths)
	return out
}

// WriteTo merges all ordered parts into w. It takes the open part over instead of holding the
// lock, so an append never waits for a slow copy.
func (s *FileBodySource) WriteTo(w io.Writer) (int64, error) {
	if s == nil || w == nil {
		return 0, nil
	}
	s.mu.Lock()
	paths := slices.Clone(s.paths)
	open := FileBodySource{current: s.current, kept: s.kept}
	s.current, s.kept = nil, false
	s.mu.Unlock()
	defer func() {
		if errClose := open.closeCurrentLocked(); errClose != nil {
			log.WithError(errClose).Warn("failed to close log part file")
		}
	}()

	var totalWritten int64
	wrote := false
	for _, path := range paths {
		n, errPart := writePart(w, path, open.current, wrote)
		totalWritten += n
		if os.IsNotExist(errPart) {
			continue
		}
		if errPart != nil {
			return totalWritten, errPart
		}
		wrote = true
	}
	return totalWritten, nil
}

// writePart copies the part at path, through the open file if that is the one.
func writePart(w io.Writer, path string, open *os.File, separate bool) (int64, error) {
	file := open
	if file == nil || file.Name() != path {
		opened, errOpen := os.Open(path)
		if errOpen != nil {
			return 0, errOpen
		}
		defer func() {
			if errClose := opened.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close log part file")
			}
		}()
		file = opened
	}
	separator := 0
	if separate {
		var errWrite error
		if separator, errWrite = io.WriteString(w, "\n"); errWrite != nil {
			return int64(separator), errWrite
		}
	}
	n, errCopy := io.Copy(w, wholeFile(file))
	return int64(separator) + n, errCopy
}

// Bytes merges all ordered parts into memory.
func (s *FileBodySource) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	if _, errWrite := s.WriteTo(&buf); errWrite != nil {
		return nil, errWrite
	}
	return buf.Bytes(), nil
}

// Cleanup removes all temp detail parts and their directory.
func (s *FileBodySource) Cleanup() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.cleaned {
		s.mu.Unlock()
		return nil
	}
	paths := make([]string, len(s.paths))
	copy(paths, s.paths)
	dir := s.dir
	s.paths = nil
	s.cleaned = true
	firstErr := s.closeCurrentLocked()
	s.mu.Unlock()

	for _, path := range paths {
		if errRemove := os.Remove(path); errRemove != nil && !os.IsNotExist(errRemove) && firstErr == nil {
			firstErr = errRemove
		}
	}
	if dir != "" {
		if errRemove := os.RemoveAll(dir); errRemove != nil && firstErr == nil {
			firstErr = errRemove
		}
	}
	return firstErr
}

func cleanupFileBodySources(sources ...*FileBodySource) {
	for _, source := range sources {
		if source == nil {
			continue
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up log part files")
		}
	}
}
