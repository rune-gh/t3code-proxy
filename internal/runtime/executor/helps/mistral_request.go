package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/internal/registry"
)

const (
	mistralToolCallIDLen  = 9
	mistralBase62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

var toolCallsMarker = []byte(`"tool_calls"`)

// mistralEchoedReasoningKeys are the reasoning fields OpenAI-compatible
// clients (OpenCode's AI SDK among them) echo back on earlier assistant turns.
// Mistral's chat completions API forbids unknown message keys and answers any
// of them with 422 extra_forbidden, so a multi-turn conversation with a
// reasoning model (GLM, DeepSeek, Magistral) fails on its second turn.
var mistralEchoedReasoningKeys = []string{
	"reasoning_content",
	"reasoning",
	"reasoning_details",
	"reasoning_text",
	"reasoning_opaque",
}

// IsMistralBaseURL reports whether baseURL points at Mistral's API.
func IsMistralBaseURL(baseURL string) bool {
	return registry.IsMistralBaseURL(baseURL)
}

// StripMistralEchoedReasoningDoc removes echoed reasoning fields from every
// chat message. It reports whether the document changed.
func StripMistralEchoedReasoningDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	modified := false
	for idx, msg := range messages.Array() {
		for _, key := range mistralEchoedReasoningKeys {
			if !msg.Get(key).Exists() {
				continue
			}
			if doc.Delete(fmt.Sprintf("messages.%d.%s", idx, key)) == nil {
				modified = true
			}
		}
	}
	return modified
}

type pendingMistralToolCall struct {
	newID string
	name  string
}

// DeduplicateMistralToolCallIDsDoc disambiguates duplicate tool_calls[].id
// values within any assistant message and updates the following tool messages
// to match. Clients such as OpenCode normalize Mistral tool call IDs by
// stripping punctuation and taking the first nine characters, which collapses
// distinct IDs like chatcmpl-tool-* emitted by Mistral-hosted GLM models into
// "chatcmplt". Mistral rejects duplicate IDs in an assistant message with HTTP
// 400 code 3230. It reports whether the document changed.
func DeduplicateMistralToolCallIDsDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	msgList := messages.Array()
	if !hasDuplicateMistralToolCallIDs(msgList) {
		return false
	}

	used := make(map[string]struct{})
	for _, msg := range msgList {
		if tcID := msg.Get("tool_call_id").String(); tcID != "" {
			used[tcID] = struct{}{}
		}
		if tcs := msg.Get("tool_calls"); tcs.IsArray() {
			for _, tc := range tcs.Array() {
				if id := tc.Get("id").String(); id != "" {
					used[id] = struct{}{}
				}
			}
		}
	}

	modified := false
	var pending map[string][]pendingMistralToolCall
	for i, msg := range msgList {
		switch msg.Get("role").String() {
		case "assistant":
			pending = nil
			tcs := msg.Get("tool_calls")
			if !tcs.IsArray() {
				continue
			}
			tcList := tcs.Array()
			seen := make(map[string]struct{}, len(tcList))
			entries := make([]struct {
				origID string
				entry  pendingMistralToolCall
			}, 0, len(tcList))
			dupIDs := make(map[string]bool)

			for j, tc := range tcList {
				id := tc.Get("id").String()
				if id == "" {
					continue
				}
				newID := id
				if _, exists := seen[id]; exists {
					dupIDs[id] = true
					newID = nextUniqueMistralToolCallID(id, i, j, used)
					if doc.Set(fmt.Sprintf("messages.%d.tool_calls.%d.id", i, j), newID) == nil {
						modified = true
					}
				}
				seen[newID] = struct{}{}
				used[newID] = struct{}{}
				entries = append(entries, struct {
					origID string
					entry  pendingMistralToolCall
				}{
					origID: id,
					entry:  pendingMistralToolCall{newID: newID, name: tc.Get("function.name").String()},
				})
			}
			if len(dupIDs) == 0 {
				continue
			}
			pending = make(map[string][]pendingMistralToolCall, len(dupIDs))
			for _, item := range entries {
				if dupIDs[item.origID] {
					pending[item.origID] = append(pending[item.origID], item.entry)
				}
			}

		case "tool":
			if len(pending) == 0 {
				continue
			}
			tcID := msg.Get("tool_call_id").String()
			queue := pending[tcID]
			if len(queue) == 0 {
				continue
			}
			pick := 0
			if toolName := msg.Get("name").String(); toolName != "" {
				for k, candidate := range queue {
					if candidate.name == toolName {
						pick = k
						break
					}
				}
			}
			chosen := queue[pick]
			pending[tcID] = append(queue[:pick], queue[pick+1:]...)
			if chosen.newID != tcID {
				if doc.Set(fmt.Sprintf("messages.%d.tool_call_id", i), chosen.newID) == nil {
					modified = true
				}
			}

		default:
			pending = nil
		}
	}
	return modified
}

// NormalizeMistralToolCallIDs rewrites non-Mistral-shaped tool_calls[].id
// values (such as chatcmpl-tool-<hex> emitted by GLM models hosted on Mistral)
// into deterministic nine-character alphanumeric IDs so clients that enforce
// Mistral's ID format do not truncate distinct calls to the same string.
// Already-valid nine-character alphanumeric IDs are left unchanged.
func NormalizeMistralToolCallIDs(payload []byte) []byte {
	if len(payload) == 0 || !bytes.Contains(payload, toolCallsMarker) {
		return payload
	}
	choices := ojson.GetBytes(payload, "choices")
	if !choices.IsArray() {
		return payload
	}
	var doc *ojson.Doc
	for i, choice := range choices.Array() {
		for _, field := range []string{"delta", "message"} {
			tcs := choice.Get(field + ".tool_calls")
			if !tcs.IsArray() {
				continue
			}
			tcList := tcs.Array()
			seen := make(map[string]struct{}, len(tcList))
			for j, tc := range tcList {
				id := tc.Get("id").String()
				if id == "" {
					continue
				}
				newID := id
				if !isMistralToolCallID(id) {
					newID = hashMistralToolCallID(id, 0)
				}
				for counter := 1; ; counter++ {
					if _, exists := seen[newID]; !exists {
						break
					}
					newID = hashMistralToolCallID(id, counter)
				}
				seen[newID] = struct{}{}
				if newID == id {
					continue
				}
				if doc == nil {
					doc = ojson.NewDoc(payload)
				}
				path := "choices." + strconv.Itoa(i) + "." + field + ".tool_calls." + strconv.Itoa(j) + ".id"
				if err := doc.Set(path, newID); err != nil {
					return payload
				}
			}
		}
	}
	if doc == nil {
		return payload
	}
	return doc.Bytes()
}

func hasDuplicateMistralToolCallIDs(msgList []ojson.Result) bool {
	for _, msg := range msgList {
		if msg.Get("role").String() != "assistant" {
			continue
		}
		tcs := msg.Get("tool_calls")
		if !tcs.IsArray() {
			continue
		}
		tcList := tcs.Array()
		if len(tcList) < 2 {
			continue
		}
		seen := make(map[string]struct{}, len(tcList))
		for _, tc := range tcList {
			id := tc.Get("id").String()
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				return true
			}
			seen[id] = struct{}{}
		}
	}
	return false
}

func isMistralToolCallID(id string) bool {
	if len(id) != mistralToolCallIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

func nextUniqueMistralToolCallID(origID string, msgIdx, tcIdx int, used map[string]struct{}) string {
	seed := fmt.Sprintf("%d:%d:%s", msgIdx, tcIdx, origID)
	for counter := 0; ; counter++ {
		candidate := hashMistralToolCallID(seed, counter)
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}

func hashMistralToolCallID(seed string, counter int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", seed, counter)))
	n := binary.BigEndian.Uint64(sum[:8])
	var buf [mistralToolCallIDLen]byte
	for i := mistralToolCallIDLen - 1; i >= 0; i-- {
		buf[i] = mistralBase62Alphabet[n%uint64(len(mistralBase62Alphabet))]
		n /= uint64(len(mistralBase62Alphabet))
	}
	return string(buf[:])
}
