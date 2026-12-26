package helps

import (
	"crypto/sha256"
	"encoding/binary"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	cliproxysession "github.com/rune-oai/t3code-proxy/sdk/cliproxy/session"
)

// GrokConversationHeader carries the conversation ID xAI routes cache lookups by.
const GrokConversationHeader = "X-Grok-Conv-Id"

// DerivedSessionID returns the first context-derived session identity in metadata order.
func DerivedSessionID(metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if derivedID := cliproxysession.DerivedID(metadata); derivedID != "" {
			return derivedID
		}
	}
	return ""
}

// DerivedSessionUUID maps a derived session identity to a provider-scoped stable UUID.
func DerivedSessionUUID(provider string, metadataSets ...map[string]any) string {
	return stableProviderSessionUUID(provider, "derived-session", DerivedSessionID(metadataSets...))
}

// ProviderSessionUUID prefers a long-lived execution session and falls back to the derived identity.
func ProviderSessionUUID(provider string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if executionID := metadataString(metadata, cliproxyexecutor.ExecutionSessionMetadataKey); executionID != "" {
			return stableProviderSessionUUID(provider, "execution-session", executionID)
		}
	}
	return DerivedSessionUUID(provider, metadataSets...)
}

// conversationIdentityPrefixes are the canonical session identities that name one conversation. Others do
// not: "user:" names a person, "clientreq:" may change on every request, "geminicache:" names shared content.
var conversationIdentityPrefixes = []string{
	"claude:", "codex:", "agy:", "header:", "affinity:", "slot:", "task:", "conv:", "thread:", "session:", "pck:",
}

// ConversationCacheKey returns a stable, opaque prompt cache key for the client's conversation, or "" when
// nothing identifies one. It hashes the caller scope with the conversation ID, so a key neither reveals the
// ID nor matches the key of another hub API key. ProviderSessionUUID finds nothing for clients that name
// their session, because session enrichment then drops the derived identity.
func ConversationCacheKey(provider string, headers http.Header, metadataSets ...map[string]any) string {
	conversation := ""
	// Vibe and Grok Build name the conversation in the header their own provider routes caches by.
	for _, name := range []string{"X-Affinity", GrokConversationHeader} {
		if id := cliproxysession.NormalizeExplicitID(headerValueCaseInsensitive(headers, name)); id != "" {
			conversation = strings.ToLower(name) + ":" + id
			break
		}
	}
	if conversation == "" {
		if key := DerivedSessionUUID(provider, metadataSets...); key != "" {
			return key
		}
		id := firstMetadataString(cliproxyexecutor.CanonicalSessionIDMetadataKey, metadataSets...)
		if slices.ContainsFunc(conversationIdentityPrefixes, func(prefix string) bool { return strings.HasPrefix(id, prefix) }) {
			conversation = id
		}
	}
	if conversation == "" {
		return ""
	}
	callerScope := firstMetadataString(cliproxyexecutor.CallerScopeMetadataKey, metadataSets...)
	return stableProviderSessionUUID(provider, "conversation", callerScope+"\x00"+conversation)
}

func firstMetadataString(key string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if value := metadataString(metadata, key); value != "" {
			return value
		}
	}
	return ""
}

// ClientPromptCacheKey returns the prompt_cache_key the client itself sent, if any.
func ClientPromptCacheKey(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		if key := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "prompt_cache_key").String()); key != "" {
			return strings.Clone(key)
		}
	}
	return ""
}

func stableProviderSessionUUID(provider string, kind string, identityValue string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	identityValue = strings.TrimSpace(identityValue)
	if provider == "" || identityValue == "" {
		return ""
	}
	identity := strings.Join([]string{"cli-proxy-api", provider, kind, identityValue}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
}

// DerivedAntigravitySessionID maps a derived session identity to Antigravity's negative decimal format.
func DerivedAntigravitySessionID(metadataSets ...map[string]any) string {
	derivedID := DerivedSessionID(metadataSets...)
	if derivedID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("cli-proxy-api:antigravity:derived-session\x00" + derivedID))
	value := int64(binary.BigEndian.Uint64(sum[:8])) & 0x7FFFFFFFFFFFFFFF
	return "-" + strconv.FormatInt(value, 10)
}

func metadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}
