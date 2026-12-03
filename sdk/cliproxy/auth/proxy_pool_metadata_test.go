package auth

import (
	"encoding/json"
	"testing"
)

func TestApplyProxyConnectionPoolMetadata(t *testing.T) {
	existing := func() *ProxyConnectionPoolOverride {
		enabled := true
		return &ProxyConnectionPoolOverride{Enabled: &enabled, IdleConnTimeout: "9s"}
	}
	tests := []struct {
		name        string
		raw         string
		wantNil     bool
		wantEnabled *bool
		wantIdle    string
		wantMax     *int
	}{
		{name: "absent keeps existing", raw: `{}`, wantEnabled: boolValue(true), wantIdle: "9s"},
		{name: "true asks for defaults", raw: `{"proxy_connection_pool": true}`, wantEnabled: boolValue(true)},
		{name: "false opts out", raw: `{"proxy_connection_pool": false}`, wantEnabled: boolValue(false)},
		{name: "empty object is the opt-in", raw: `{"proxy_connection_pool": {}}`},
		{name: "object fields", raw: `{"proxy_connection_pool": {"enabled": true, "idle-conn-timeout": " 120s ", "max-idle-conns-per-host": 4}}`, wantEnabled: boolValue(true), wantIdle: "120s", wantMax: intValue(4)},
		{name: "unrecognized value clears", raw: `{"proxy_connection_pool": "yes"}`, wantNil: true},
		{name: "null clears", raw: `{"proxy_connection_pool": null}`, wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var metadata map[string]any
			if err := json.Unmarshal([]byte(tt.raw), &metadata); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			auth := &Auth{ProxyConnectionPool: existing()}
			ApplyProxyConnectionPoolMetadata(auth, metadata)
			got := auth.ProxyConnectionPool
			if tt.wantNil {
				if got != nil {
					t.Fatalf("ProxyConnectionPool = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("ProxyConnectionPool = nil, want an override")
			}
			if (got.Enabled == nil) != (tt.wantEnabled == nil) || (got.Enabled != nil && *got.Enabled != *tt.wantEnabled) {
				t.Fatalf("Enabled = %v, want %v", got.Enabled, tt.wantEnabled)
			}
			if got.IdleConnTimeout != tt.wantIdle {
				t.Fatalf("IdleConnTimeout = %q, want %q", got.IdleConnTimeout, tt.wantIdle)
			}
			if (got.MaxIdleConnsPerHost == nil) != (tt.wantMax == nil) || (got.MaxIdleConnsPerHost != nil && *got.MaxIdleConnsPerHost != *tt.wantMax) {
				t.Fatalf("MaxIdleConnsPerHost = %v, want %v", got.MaxIdleConnsPerHost, tt.wantMax)
			}
		})
	}
}

func TestApplyProxyConnectionPoolMetadataNilAuth(t *testing.T) {
	ApplyProxyConnectionPoolMetadata(nil, map[string]any{ProxyConnectionPoolMetadataKey: true})
}

func boolValue(v bool) *bool { return &v }

func intValue(v int) *int { return &v }
