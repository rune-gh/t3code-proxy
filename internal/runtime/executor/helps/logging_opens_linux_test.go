package helps

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/logging"
	"golang.org/x/sys/unix"
)

// The hub must not open a file per streamed event: with a virus scanner on Windows, that made
// replies seconds late when several streamed at once. The kernel counts the opens here.
func TestRequestLogDoesNotOpenAFilePerEvent(t *testing.T) {
	const events = 500
	var limit unix.Rlimit
	if errLimit := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); errLimit != nil || limit.Cur < 4096 {
		t.Skip("with few descriptors the log keeps no file open")
	}
	for name, appendEvent := range map[string]func(context.Context, *config.Config, []byte){
		"http":      AppendAPIResponseChunk,
		"websocket": AppendAPIWebsocketResponse,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			for _, key := range []string{logging.APIResponseSourceContextKey, logging.APIWebsocketTimelineSourceContextKey} {
				source, errSource := logging.NewFileBodySourceInDir(dir, key)
				if errSource != nil {
					t.Fatal(errSource)
				}
				defer func() { _ = source.Cleanup() }()
				c.Set(key, source)
			}
			watch, errInit := unix.InotifyInit1(unix.IN_NONBLOCK)
			if errInit != nil {
				t.Skipf("inotify: %v", errInit)
			}
			defer func() { _ = unix.Close(watch) }()
			folders, _ := filepath.Glob(filepath.Join(dir, "*"))
			if len(folders) != 2 {
				t.Fatalf("part folders = %v", folders)
			}
			// Closes are watched only because the kernel merges equal events that follow each other.
			for _, folder := range folders {
				if _, errAdd := unix.InotifyAddWatch(watch, folder, unix.IN_OPEN|unix.IN_CLOSE); errAdd != nil {
					t.Fatal(errAdd)
				}
			}
			ctx := context.WithValue(context.Background(), "gin", c)
			cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}
			for range events {
				appendEvent(ctx, cfg, []byte(`data: {"type":"delta"}`))
			}
			opens := 0
			buffer := make([]byte, 1<<20)
			for {
				n, errRead := unix.Read(watch, buffer)
				if errRead != nil || n <= 0 {
					break
				}
				for at := 0; at < n; {
					event := (*unix.InotifyEvent)(unsafe.Pointer(&buffer[at]))
					if event.Mask&unix.IN_OPEN != 0 && event.Mask&unix.IN_ISDIR == 0 {
						opens++
					}
					at += unix.SizeofInotifyEvent + int(event.Len)
				}
			}
			files := 0
			for _, folder := range folders {
				entries, errRead := os.ReadDir(folder)
				if errRead != nil {
					t.Fatal(errRead)
				}
				files += len(entries)
			}
			if opens == 0 || opens > 5 || files > 2 {
				t.Fatalf("%d events opened files %d times and made %d files", events, opens, files)
			}
		})
	}
}
