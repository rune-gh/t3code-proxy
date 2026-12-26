package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCodexConfigRequestCompressionMinBytes(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  *CodexConfig
		want int
	}{
		{name: "nil", want: 8192},
		{name: "zero", cfg: &CodexConfig{}, want: 8192},
		{name: "negative", cfg: &CodexConfig{UpstreamRequestCompressionMinBytes: -1}, want: 8192},
		{name: "explicit", cfg: &CodexConfig{UpstreamRequestCompressionMinBytes: 2048}, want: 2048},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.RequestCompressionMinBytes(); got != tt.want {
				t.Fatalf("RequestCompressionMinBytes()=%d, want %d", got, tt.want)
			}
		})
	}
}

func TestCodexConfigRequestCompressionSerialization(t *testing.T) {
	var cfg CodexConfig
	if !cfg.RequestCompressionEnabled() || !(*CodexConfig)(nil).RequestCompressionEnabled() {
		t.Fatal("request compression must default to enabled")
	}
	if data, errMarshal := json.Marshal(cfg); errMarshal != nil || strings.Contains(string(data), "upstream-request-compression") {
		t.Fatalf("an unset option must stay out of the JSON: %s (%v)", data, errMarshal)
	}
	if errUnmarshal := yaml.Unmarshal([]byte("upstream-request-compression: true\nupstream-request-compression-min-bytes: 4096\n"), &cfg); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if cfg.UpstreamRequestCompression == nil || !*cfg.UpstreamRequestCompression || cfg.RequestCompressionMinBytes() != 4096 {
		t.Fatalf("unexpected YAML config: %+v", cfg)
	}
	data, errMarshal := json.Marshal(cfg)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	var values map[string]any
	if errUnmarshal := json.Unmarshal(data, &values); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if values["upstream-request-compression"] != true || values["upstream-request-compression-min-bytes"] != float64(4096) {
		t.Fatalf("unexpected JSON: %s", data)
	}
}

// The option is on when absent, so a save must keep an explicit false, whether it was in the file
// or is new, and must not write the default down.
func TestCodexConfigRequestCompressionSurvivesSave(t *testing.T) {
	enabled, disabled := true, false
	for _, layout := range []struct{ name, file, section string }{
		{"v8", "config-version: 8\nserver:\n  port: 8317\n", "upstream:\n  codex:\n    upstream-request-compression: "},
		{"legacy", "port: 8317\n", "codex:\n  upstream-request-compression: "},
	} {
		for _, tt := range []struct {
			name    string
			before  string // value in the file, "" when absent
			set     *bool
			want    string // value in the file afterwards
			enabled bool
		}{
			{name: "absent stays absent", enabled: true},
			{name: "false stays", before: "false", set: &disabled, want: "false"},
			{name: "true stays", before: "true", set: &enabled, want: "true", enabled: true},
			{name: "new false", set: &disabled, want: "false"},
			{name: "true to false", before: "true", set: &disabled, want: "false"},
			{name: "false to true", before: "false", set: &enabled, want: "true", enabled: true},
		} {
			t.Run(layout.name+"/"+tt.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				content := layout.file
				if tt.before != "" {
					content += layout.section + tt.before + "\n"
				}
				if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
					t.Fatal(errWrite)
				}
				cfg, errLoad := LoadConfig(path)
				if errLoad != nil {
					t.Fatal(errLoad)
				}
				if (cfg.Codex.UpstreamRequestCompression != nil) != (tt.before != "") {
					t.Fatalf("loaded %v from %q", cfg.Codex.UpstreamRequestCompression, tt.before)
				}
				cfg.Codex.UpstreamRequestCompression = tt.set
				if errSave := SaveConfigPreserveComments(path, cfg); errSave != nil {
					t.Fatal(errSave)
				}
				saved, errRead := os.ReadFile(path)
				if errRead != nil {
					t.Fatal(errRead)
				}
				want := ""
				if tt.want != "" {
					want = "upstream-request-compression: " + tt.want
				}
				if got := strings.Contains(string(saved), "upstream-request-compression"); got != (want != "") || !strings.Contains(string(saved), want) {
					t.Fatalf("saved file, want %q:\n%s", want, saved)
				}
				reloaded, errReload := LoadConfig(path)
				if errReload != nil {
					t.Fatal(errReload)
				}
				if got := reloaded.Codex.RequestCompressionEnabled(); got != tt.enabled {
					t.Fatalf("enabled after save and reload = %v, want %v", got, tt.enabled)
				}
			})
		}
	}
}
