package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/managementasset"
)

func TestManagementControlPanelServesBuiltInPanelWithoutRepository(t *testing.T) {
	t.Setenv("MANAGEMENT_STATIC_PATH", t.TempDir())
	server := newTestServer(t)
	server.cfg.RemoteManagement.PanelGitHubRepository = ""

	req := httptest.NewRequest(http.MethodGet, "/management.html", nil)
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rr.Code, http.StatusOK, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	want := managementasset.PlaceholderHTML()
	if embedded, ok := managementasset.EmbeddedHTML(); ok {
		want = embedded
	}
	if rr.Body.String() != string(want) {
		t.Fatalf("body does not match the built-in panel (len=%d)", rr.Body.Len())
	}
}

func TestManagementControlPanelServesStaticPathOverride(t *testing.T) {
	staticDir := t.TempDir()
	t.Setenv("MANAGEMENT_STATIC_PATH", staticDir)
	if errWrite := os.WriteFile(filepath.Join(staticDir, "management.html"), []byte("<html>override panel</html>"), 0o600); errWrite != nil {
		t.Fatalf("write override: %v", errWrite)
	}
	server := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/management.html", nil)
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "override panel") {
		t.Fatalf("status = %d body=%s, want override panel", rr.Code, rr.Body.String())
	}
}

func getManagementPanel(t *testing.T, server *Server, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/management.html", nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)
	return rr
}

func TestManagementControlPanelRevalidation(t *testing.T) {
	staticDir := t.TempDir()
	panelFile := filepath.Join(staticDir, "management.html")
	for _, source := range []string{"built-in", "disk"} {
		t.Run(source, func(t *testing.T) {
			t.Setenv("MANAGEMENT_STATIC_PATH", staticDir)
			if source == "disk" {
				if errWrite := os.WriteFile(panelFile, []byte("<html>disk panel</html>"), 0o600); errWrite != nil {
					t.Fatalf("write panel: %v", errWrite)
				}
			}
			server := newTestServer(t)

			first := getManagementPanel(t, server, nil)
			etag := first.Header().Get("ETag")
			if first.Code != http.StatusOK || !strings.HasPrefix(etag, `W/"`) {
				t.Fatalf("status = %d ETag = %q, want 200 with a weak tag", first.Code, etag)
			}

			for _, tt := range []struct {
				name        string
				ifNoneMatch string
				want        int
			}{
				{"same tag", etag, http.StatusNotModified},
				{"proxy dropped the weak prefix", strings.TrimPrefix(etag, "W/"), http.StatusNotModified},
				{"list", `"other", W/"a,b", ` + etag, http.StatusNotModified},
				{"any", "*", http.StatusNotModified},
				{"other tag", `W/"other"`, http.StatusOK},
				{"list without the tag", `"other", W/"another"`, http.StatusOK},
				{"unquoted", strings.Trim(etag, `W/"`), http.StatusOK},
			} {
				t.Run(tt.name, func(t *testing.T) {
					rr := getManagementPanel(t, server, map[string]string{"If-None-Match": tt.ifNoneMatch, "Accept-Encoding": "zstd"})
					if rr.Code != tt.want {
						t.Fatalf("status = %d, want %d", rr.Code, tt.want)
					}
					for name, want := range map[string]string{"ETag": etag, "Cache-Control": "no-cache", "Vary": "Accept-Encoding"} {
						if got := rr.Header().Get(name); got != want {
							t.Errorf("%s = %q, want %q", name, got, want)
						}
					}
					if tt.want != http.StatusNotModified {
						if rr.Body.Len() == 0 {
							t.Error("200 has no body")
						}
						return
					}
					if rr.Body.Len() != 0 {
						t.Errorf("304 body length = %d, want 0", rr.Body.Len())
					}
					for _, name := range []string{"Content-Type", "Content-Encoding", "Content-Length"} {
						if got := rr.Header().Get(name); got != "" {
							t.Errorf("304 %s = %q, want none", name, got)
						}
					}
				})
			}
		})
	}
}

func TestManagementControlPanelEncodingsShareETag(t *testing.T) {
	staticDir := t.TempDir()
	t.Setenv("MANAGEMENT_STATIC_PATH", staticDir)
	page := "<html>" + strings.Repeat("panel ", 4096) + "</html>"
	if errWrite := os.WriteFile(filepath.Join(staticDir, "management.html"), []byte(page), 0o600); errWrite != nil {
		t.Fatalf("write panel: %v", errWrite)
	}
	server := newTestServer(t)
	etag := getManagementPanel(t, server, nil).Header().Get("ETag")

	for _, encoding := range []string{"", "gzip", "zstd"} {
		rr := getManagementPanel(t, server, map[string]string{"Accept-Encoding": encoding})
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Encoding") != encoding {
			t.Fatalf("%q: status = %d Content-Encoding = %q", encoding, rr.Code, rr.Header().Get("Content-Encoding"))
		}
		if got := rr.Header().Get("ETag"); got != etag || got == "" {
			t.Errorf("%q: ETag = %q, want %q", encoding, got, etag)
		}
		if got := rr.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("%q: Vary = %q", encoding, got)
		}
		if got := string(compressionTestBody(t, encoding, rr.Body.Bytes())); got != page {
			t.Errorf("%q: decoded body differs from the panel (len=%d)", encoding, len(got))
		}
	}
}

// A rollback can bring back a file with an older modification time, so only the content may
// decide whether the browser's copy is current.
func TestManagementControlPanelServesReplacedPanel(t *testing.T) {
	staticDir := t.TempDir()
	t.Setenv("MANAGEMENT_STATIC_PATH", staticDir)
	panelFile := filepath.Join(staticDir, "management.html")
	server := newTestServer(t)
	builtIn := getManagementPanel(t, server, nil)
	previous := builtIn.Header().Get("ETag")

	modified := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, page := range []string{"<html>new</html>", "<html>old</html>"} {
		if errWrite := os.WriteFile(panelFile, []byte(page), 0o600); errWrite != nil {
			t.Fatalf("write panel: %v", errWrite)
		}
		if errChtimes := os.Chtimes(panelFile, modified, modified); errChtimes != nil {
			t.Fatalf("set panel time: %v", errChtimes)
		}
		rr := getManagementPanel(t, server, map[string]string{
			"If-None-Match":     previous,
			"If-Modified-Since": modified.Add(24 * time.Hour).Format(http.TimeFormat),
		})
		if rr.Code != http.StatusOK || rr.Body.String() != page {
			t.Fatalf("status = %d body = %q, want 200 %q", rr.Code, rr.Body.String(), page)
		}
		previous = rr.Header().Get("ETag")
		modified = modified.Add(-time.Hour)
	}

	if errRemove := os.Remove(panelFile); errRemove != nil {
		t.Fatalf("remove panel: %v", errRemove)
	}
	rr := getManagementPanel(t, server, map[string]string{"If-None-Match": previous})
	if rr.Code != http.StatusOK || rr.Body.String() != builtIn.Body.String() {
		t.Fatalf("status = %d len = %d, want the built-in panel again", rr.Code, rr.Body.Len())
	}
}
