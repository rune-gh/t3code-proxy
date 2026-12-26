package helps

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// OpenCodeSessionHeader names the conversation on requests to opencode.ai. OpenCode Go routes by it and
// refuses chat requests without it (400 MissingSessionID).
const OpenCodeSessionHeader = "X-Opencode-Session"

// SetOpenCodeSession names the conversation on a request to opencode.ai and leaves every other request alone.
// The ID is opaque and stays the same through a conversation. A request that nothing ties to a conversation
// gets an ID of its own.
func SetOpenCodeSession(httpReq *http.Request, provider string, clientHeaders http.Header, metadataSets ...map[string]any) {
	if httpReq == nil || !isOpenCodeHost(httpReq.URL) {
		return
	}
	sessionID := ConversationCacheKey(provider, clientHeaders, metadataSets...)
	if sessionID == "" {
		sessionID = ProviderSessionUUID(provider, metadataSets...)
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	httpReq.Header.Set(OpenCodeSessionHeader, sessionID)
}

func isOpenCodeHost(target *url.URL) bool {
	if target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	return host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai")
}
