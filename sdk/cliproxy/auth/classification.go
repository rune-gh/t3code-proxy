package auth

import (
	"strings"

	"github.com/rune-oai/t3code-proxy/internal/registry"
)

const (
	AuthKindAPIKey = "apikey"
	AuthKindOAuth  = "oauth"

	AuthSourceConfig      = "config"
	AuthSourceFile        = "file"
	AuthSourceGit         = "git"
	AuthSourceMemory      = "memory"
	AuthSourceObjectStore = "objectstore"
	AuthSourcePostgres    = "postgres"

	AttributeAPIKey               = "api_key"
	AttributeAuthKind             = "auth_kind"
	AttributeCodexAlphaSearch     = "codex_alpha_search"
	AttributeCodexDisableCloaking = "codex_disable_cloaking"
	AttributeConfigIndex          = "config_index"
	// AttributeDiscoverModels marks an OpenAI-compatible upstream credential
	// whose upstream lists its own models (discover-models).
	AttributeDiscoverModels = "discover_models"
	AttributePath           = "path"
	AttributeReservedFor    = "reserved_for"
	AttributeRuntimeOnly    = "runtime_only"
	AttributeSource         = "source"
	AttributeSourceBackend  = "source_backend"
	AttributeWeight         = "weight"
)

// IsClaudeSubscription identifies a Claude OAuth credential independently of its model aliases.
func (a *Auth) IsClaudeSubscription() bool {
	if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "claude") {
		return false
	}
	key := authAttribute(a, AttributeAPIKey)
	if key == "" {
		key = authMetadataString(a, "access_token")
	}
	return a.AuthKind() == AuthKindOAuth || IsClaudeOAuthToken(key)
}

// ReservedClient returns the only client a credential may serve, or "" when any client
// may use it. A Claude subscription is for Claude Code and a Google Antigravity login is
// for the Antigravity CLI. Other credentials are open unless their configuration
// reserves them (reserved-for, such as a Mistral Vibe key reserved for OpenCode).
func (a *Auth) ReservedClient() string {
	if a == nil {
		return ""
	}
	if reserved := authAttribute(a, AttributeReservedFor); reserved != "" {
		return reserved
	}
	if a.IsClaudeSubscription() {
		return registry.ReservedForClaudeCode
	}
	if strings.EqualFold(strings.TrimSpace(a.Provider), "antigravity") {
		return registry.ReservedForAntigravityCLI
	}
	return ""
}

// IsClaudeOAuthToken recognizes Claude setup tokens even in an API-key configuration.
func IsClaudeOAuthToken(token string) bool {
	return strings.Contains(token, "sk-ant-oat")
}

// AuthKind returns the credential kind using explicit metadata first and legacy
// field-shape fallbacks second.
func (a *Auth) AuthKind() string {
	if a == nil {
		return ""
	}
	if IsCodexUseSIWC(a) {
		return AuthKindOAuth
	}
	if kind := normalizeAuthKind(authAttribute(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if kind := normalizeAuthKind(authMetadataString(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if authAttribute(a, AttributeAPIKey) != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadata(a) {
		return AuthKindOAuth
	}
	return ""
}

// AuthSourceKind returns where the Auth entry came from at runtime.
func (a *Auth) AuthSourceKind() string {
	if a == nil {
		return ""
	}
	if strings.EqualFold(authAttribute(a, AttributeRuntimeOnly), "true") {
		return AuthSourceMemory
	}
	if source := normalizeAuthSourceKind(authAttribute(a, AttributeSourceBackend)); source != "" {
		return source
	}
	source := authAttribute(a, AttributeSource)
	if source != "" {
		sourceLower := strings.ToLower(source)
		if strings.HasPrefix(sourceLower, AuthSourceConfig+":") {
			return AuthSourceConfig
		}
		if normalized := normalizeAuthSourceKind(source); normalized != "" {
			return normalized
		}
		return AuthSourceFile
	}
	if authAttribute(a, AttributePath) != "" {
		return AuthSourceFile
	}
	if strings.TrimSpace(a.FileName) != "" {
		return AuthSourceFile
	}
	return ""
}

func normalizeAuthKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AuthKindAPIKey, "api_key", "api-key":
		return AuthKindAPIKey
	case AuthKindOAuth, "oauth2":
		return AuthKindOAuth
	default:
		return ""
	}
}

func normalizeAuthSourceKind(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case AuthSourceConfig:
		return AuthSourceConfig
	case AuthSourceFile, "filesystem":
		return AuthSourceFile
	case AuthSourceGit:
		return AuthSourceGit
	case AuthSourceMemory, "runtime", "runtime_only":
		return AuthSourceMemory
	case AuthSourceObjectStore, "object-store":
		return AuthSourceObjectStore
	case AuthSourcePostgres, "postgresql", "database", "db":
		return AuthSourcePostgres
	default:
		return ""
	}
}

func authHasOAuthMetadata(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataString(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	if siwc, ok := auth.Metadata["siwc"].(map[string]any); ok && len(siwc) > 0 {
		return true
	}
	if sa, ok := auth.Metadata["service_account"].(map[string]any); ok && len(sa) > 0 {
		return true
	}
	return false
}

func authAttribute(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataString(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	switch value := auth.Metadata[key].(type) {
	case string:
		return strings.TrimSpace(value)
	default:
		return ""
	}
}
