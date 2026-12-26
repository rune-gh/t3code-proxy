package logging

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/logging/logtest"
	log "github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

func newTestSource(t *testing.T) (*FileBodySource, string) {
	t.Helper()
	dir := t.TempDir()
	source, errSource := NewFileBodySourceInDir(dir, "test")
	if errSource != nil {
		t.Fatal(errSource)
	}
	t.Cleanup(func() {
		if errCleanup := source.Cleanup(); errCleanup != nil {
			t.Error(errCleanup)
		}
		logtest.RequireFinished(t, dir)
	})
	return source, dir
}

func limitKeptFiles(t *testing.T, limit int64) {
	previous := maxKeptOpen
	maxKeptOpen = keptOpen.Load() + limit
	t.Cleanup(func() { maxKeptOpen = previous })
}

// The merged log must stay byte for byte what one file per part and one open per append gave,
// whatever order of appends, releases and reads comes, with and without room for open files.
func TestFileBodySourceMergesLikeOneFilePerPart(t *testing.T) {
	for _, limit := range []int64{0, 128} {
		limitKeptFiles(t, limit)
		random := rand.New(rand.NewSource(1))
		for round := range 400 {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "test")
			if errSource != nil {
				t.Fatal(errSource)
			}
			var parts [][]byte
			check := func() {
				t.Helper()
				want := bytes.Join(parts, []byte("\n"))
				if got, errBytes := source.Bytes(); errBytes != nil || !bytes.Equal(got, want) {
					t.Fatalf("limit %d round %d: %v\n got %q\nwant %q", limit, round, errBytes, got, want)
				}
			}
			for range random.Intn(25) {
				data := bytes.Repeat([]byte{byte('a' + random.Intn(26))}, 1+random.Intn(40))
				if random.Intn(3) == 0 {
					data = append(data, '\n')
				}
				var errStep error
				switch random.Intn(5) {
				case 0, 1:
					if len(parts) == 0 {
						parts = append(parts, nil)
					}
					parts[len(parts)-1] = append(parts[len(parts)-1], data...)
					errStep = source.AppendBytes(data)
				case 2, 3:
					parts = append(parts, append(bytes.TrimSpace(bytes.Clone(data)), '\n'))
					errStep = source.AppendPart(data)
				case 4:
					parts = append(parts, bytes.Clone(data))
					var file *os.File
					if file, errStep = source.CreatePart("own"); errStep == nil {
						_, errWrite := file.Write(data)
						errStep = errors.Join(errWrite, file.Close())
					}
				}
				if errStep != nil {
					t.Fatal(errStep)
				}
				switch random.Intn(8) {
				case 0:
					check()
				case 1:
					source.Release()
				}
			}
			check()
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatal(errCleanup)
			}
		}
	}
}

type blockedWriter struct{ entered, leave chan struct{} }

func (w blockedWriter) Write(data []byte) (int, error) {
	w.entered <- struct{}{}
	<-w.leave
	return len(data), nil
}

func TestAppendDoesNotWaitForASlowMerge(t *testing.T) {
	source, _ := newTestSource(t)
	if errAppend := source.AppendPart([]byte("before")); errAppend != nil {
		t.Fatal(errAppend)
	}
	slow := blockedWriter{make(chan struct{}), make(chan struct{})}
	merged := make(chan error, 1)
	go func() {
		_, errMerge := source.WriteTo(slow)
		merged <- errMerge
	}()
	<-slow.entered
	appended := make(chan error, 1)
	go func() {
		appended <- errors.Join(source.AppendPart([]byte("during")), source.AppendBytes([]byte("bytes")))
	}()
	select {
	case errAppend := <-appended:
		if errAppend != nil {
			t.Fatal(errAppend)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an append waited for the merge")
	}
	close(slow.leave)
	if errMerge := <-merged; errMerge != nil {
		t.Fatal(errMerge)
	}
}

func TestOpenSpoolFilesAreBounded(t *testing.T) {
	limitKeptFiles(t, 2)
	held := 0
	for range 5 {
		source, dir := newTestSource(t)
		if errAppend := errors.Join(source.AppendBytes([]byte("a")), source.AppendBytes([]byte("b"))); errAppend != nil {
			t.Fatal(errAppend)
		}
		if got, errBytes := os.ReadFile(source.Paths()[0]); errBytes != nil || string(got) != "ab" {
			t.Fatalf("on disk %q, %v", got, errBytes)
		}
		if logtest.HoldsOpenFile(t, dir) {
			held++
		}
	}
	if held > 2 {
		t.Fatalf("%d sources keep a file open, limit 2", held)
	}
}

func TestReleasedSourceHoldsNoFile(t *testing.T) {
	source, dir := newTestSource(t)
	if errAppend := source.AppendPart([]byte("turn 1")); errAppend != nil {
		t.Fatal(errAppend)
	}
	source.Release()
	if logtest.HoldsOpenFile(t, dir) {
		t.Fatal("an idle source keeps a file open")
	}
}

func TestSourceReportsOneErrorPerReply(t *testing.T) {
	hook := logrustest.NewLocal(log.StandardLogger())
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })
	source, _ := newTestSource(t)
	for range 100 {
		source.ReportError(errors.New("no space left on device"), "failed to append")
	}
	if got := len(hook.AllEntries()); got != 1 {
		t.Fatalf("logged %d times", got)
	}
}

func startStreamingLog(t *testing.T, dir string) *FileStreamingLogWriter {
	t.Helper()
	stream, errStream := NewFileRequestLogger(true, dir, "", 0).LogStreamingRequest("/v1/messages", "POST", nil, []byte("request body"), "spool")
	if errStream != nil {
		t.Fatal(errStream)
	}
	return stream.(*FileStreamingLogWriter)
}

// A write that fails during the reply must neither block the reply nor leave a file open.
func TestStreamingLogSurvivesAFailedWrite(t *testing.T) {
	for _, discard := range []bool{false, true} {
		dir := t.TempDir()
		kept := keptOpen.Load()
		writer := startStreamingLog(t, dir)
		if errClose := writer.responseBodyFile.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		for range 500 {
			writer.WriteChunkAsync([]byte("event"))
		}
		end, wantSpools := writer.Close, 2 // kept for recovery, as for a log that cannot be created
		if discard {
			end, wantSpools = writer.Discard, 0
		}
		if errEnd := end(); errEnd == nil {
			t.Fatal("the failed write was not reported")
		}
		if left := logtest.Spools(t, dir); len(left) != wantSpools {
			t.Errorf("discard %v: spool files %v, want %d", discard, left, wantSpools)
		}
		if logtest.HoldsOpenFile(t, dir) || keptOpen.Load() != kept {
			t.Errorf("discard %v: a file is still open or counted", discard)
		}
	}
}

func TestStreamingLogWithoutRoomForOpenFiles(t *testing.T) {
	limitKeptFiles(t, 0)
	dir := t.TempDir()
	writer := startStreamingLog(t, dir)
	writer.WriteChunkAsync([]byte("answer"))
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	logtest.RequireFinished(t, dir)
	logs, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	if len(logs) != 1 {
		t.Fatalf("logs = %v", logs)
	}
	text, errRead := os.ReadFile(logs[0])
	if errRead != nil || !strings.Contains(string(text), "request body") || !strings.Contains(string(text), "answer") {
		t.Fatalf("log %q, %v", text, errRead)
	}
}

// The size limit must keep working while replies hold spool files open, and must leave those alone.
func TestLogSizeLimitDuringAReply(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"old-1.log", "old-2.log"} {
		if errWrite := os.WriteFile(filepath.Join(dir, name), make([]byte, 1<<20), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	writer := startStreamingLog(t, dir)
	writer.WriteChunkAsync([]byte("answer"))
	if deleted, errClean := enforceLogDirSizeLimit(dir, 1, ""); errClean != nil || deleted != 2 {
		t.Fatalf("deleted %d, %v", deleted, errClean)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	logtest.RequireFinished(t, dir)
}
