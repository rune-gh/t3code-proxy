package auth

import (
	"encoding/json"
	"strings"
)

// ProxyConnectionPoolMetadataKey is the auth-file field that opts a file-backed
// credential into a pooled upstream transport, mirroring the per-api-key
// `connection-pool` config block. Without it, a credential with a proxy_url gets a
// fresh transport, and so a fresh proxied TCP and TLS handshake, on every request.
const ProxyConnectionPoolMetadataKey = "proxy_connection_pool"

// ApplyProxyConnectionPoolMetadata sets auth.ProxyConnectionPool from the
// credential metadata. The value is either a boolean (true asks for the pool
// defaults, false keeps the historical per-request transport) or an object with
// the config block's fields: enabled, idle-conn-timeout and
// max-idle-conns-per-host. An absent field leaves the override untouched; an
// unrecognized value clears it.
func ApplyProxyConnectionPoolMetadata(auth *Auth, metadata map[string]any) {
	if auth == nil {
		return
	}
	raw, ok := metadata[ProxyConnectionPoolMetadataKey]
	if !ok {
		return
	}
	auth.ProxyConnectionPool = proxyConnectionPoolFromMetadata(raw)
}

func proxyConnectionPoolFromMetadata(raw any) *ProxyConnectionPoolOverride {
	switch value := raw.(type) {
	case bool:
		return &ProxyConnectionPoolOverride{Enabled: &value}
	case map[string]any:
		// An empty object is still the opt-in, matching `connection-pool: {}`.
		out := &ProxyConnectionPoolOverride{}
		if enabled, ok := value["enabled"].(bool); ok {
			out.Enabled = &enabled
		}
		if idle, ok := value["idle-conn-timeout"].(string); ok {
			out.IdleConnTimeout = strings.TrimSpace(idle)
		}
		if maxIdle, ok := metadataInt(value["max-idle-conns-per-host"]); ok {
			out.MaxIdleConnsPerHost = &maxIdle
		}
		return out
	default:
		return nil
	}
}

// metadataInt reads an integer from file-decoded (float64) or management-decoded
// (json.Number) metadata.
func metadataInt(raw any) (int, bool) {
	switch value := raw.(type) {
	case float64:
		return int(value), true
	case int:
		return value, true
	case int64:
		return int(value), true
	case json.Number:
		n, err := value.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}
