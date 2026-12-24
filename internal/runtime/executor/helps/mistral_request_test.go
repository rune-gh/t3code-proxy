package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestIsMistralBaseURL(t *testing.T) {
	for baseURL, want := range map[string]bool{
		"https://api.mistral.ai/v1":         true,
		"https://API.Mistral.AI/v1/":        true,
		"https://codestral.mistral.ai/v1":   true,
		"https://mistral.ai":                true,
		"https://api.deepseek.com/v1":       false,
		"https://notmistral.ai/v1":          false,
		"https://mistral.ai.example.com/v1": false,
		"http://127.0.0.1:8317/v1":          false,
		"":                                  false,
		"::not a url":                       false,
	} {
		if got := IsMistralBaseURL(baseURL); got != want {
			t.Errorf("IsMistralBaseURL(%q) = %v, want %v", baseURL, got, want)
		}
	}
}

func TestStripMistralEchoedReasoningDoc(t *testing.T) {
	doc := ojson.NewDocString(`{"model":"zai-glm-5-3","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"hello","reasoning_content":"r1","reasoning":"r2","reasoning_details":[{"type":"text","text":"r3"}],"reasoning_text":"r4","reasoning_opaque":"r5","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"ok"},` +
		`{"role":"assistant","content":"done","reasoning_content":"r6"}]}`)

	if !StripMistralEchoedReasoningDoc(doc) {
		t.Fatal("expected the document to change")
	}
	out := doc.String()
	for _, idx := range []string{"1", "3"} {
		msg := ojson.GetBytes([]byte(out), "messages."+idx)
		for _, key := range mistralEchoedReasoningKeys {
			if msg.Get(key).Exists() {
				t.Fatalf("messages.%s.%s survived: %s", idx, key, out)
			}
		}
	}
	if got := ojson.GetBytes([]byte(out), "messages.1.content").String(); got != "hello" {
		t.Fatalf("content = %q, want hello: %s", got, out)
	}
	if got := ojson.GetBytes([]byte(out), "messages.1.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("tool_calls lost: %s", out)
	}
	if got := ojson.GetBytes([]byte(out), "messages.2.tool_call_id").String(); got != "call_1" {
		t.Fatalf("tool message changed: %s", out)
	}

	if StripMistralEchoedReasoningDoc(doc) {
		t.Fatal("second pass should find nothing to strip")
	}
	if StripMistralEchoedReasoningDoc(ojson.NewDocString(`{"input":"x"}`)) {
		t.Fatal("a document without messages should not change")
	}
	if StripMistralEchoedReasoningDoc(nil) {
		t.Fatal("nil document should not change")
	}
}

func TestDeduplicateMistralToolCallIDsDoc(t *testing.T) {
	doc := ojson.NewDocString(`{"model":"mistral-5-flash","messages":[` +
		`{"role":"user","content":"check both"},` +
		`{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"chatcmplt","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"a\"}"}},` +
		`{"id":"chatcmplt","type":"function","function":{"name":"read","arguments":"{\"path\":\"b\"}"}},` +
		`{"id":"unique123","type":"function","function":{"name":"grep","arguments":"{\"q\":\"c\"}"}}` +
		`]},` +
		`{"role":"tool","tool_call_id":"chatcmplt","name":"read","content":"content b"},` +
		`{"role":"tool","tool_call_id":"chatcmplt","name":"bash","content":"output a"},` +
		`{"role":"tool","tool_call_id":"unique123","name":"grep","content":"match c"},` +
		`{"role":"assistant","content":"next"},` +
		`{"role":"user","content":"again"},` +
		`{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"chatcmplt","type":"function","function":{"name":"ping","arguments":"{\"x\":\"1\"}"}},` +
		`{"id":"chatcmplt","type":"function","function":{"name":"ping","arguments":"{\"x\":\"2\"}"}}` +
		`]},` +
		`{"role":"tool","tool_call_id":"chatcmplt","content":"pong 1"},` +
		`{"role":"tool","tool_call_id":"chatcmplt","content":"pong 2"}]}`)

	if !DeduplicateMistralToolCallIDsDoc(doc) {
		t.Fatal("expected duplicate IDs to be rewritten")
	}
	out := doc.Bytes()
	id10 := ojson.GetBytes(out, "messages.1.tool_calls.0.id").String()
	id11 := ojson.GetBytes(out, "messages.1.tool_calls.1.id").String()
	id12 := ojson.GetBytes(out, "messages.1.tool_calls.2.id").String()
	if id10 != "chatcmplt" {
		t.Fatalf("first collided ID = %q, want chatcmplt", id10)
	}
	if !isMistralToolCallID(id11) || id11 == id10 || id11 == id12 {
		t.Fatalf("second collided ID = %q, want unique 9-char alphanumeric ID", id11)
	}
	if id12 != "unique123" {
		t.Fatalf("non-collided ID = %q, want unique123", id12)
	}
	// Reordered named tool results match by tool name.
	if got := ojson.GetBytes(out, "messages.2.tool_call_id").String(); got != id11 {
		t.Fatalf("read tool_call_id = %q, want %q", got, id11)
	}
	if got := ojson.GetBytes(out, "messages.3.tool_call_id").String(); got != id10 {
		t.Fatalf("bash tool_call_id = %q, want %q", got, id10)
	}
	if got := ojson.GetBytes(out, "messages.4.tool_call_id").String(); got != id12 {
		t.Fatalf("grep tool_call_id = %q, want %q", got, id12)
	}
	// Unnamed same-name tool results pair in order.
	id70 := ojson.GetBytes(out, "messages.7.tool_calls.0.id").String()
	id71 := ojson.GetBytes(out, "messages.7.tool_calls.1.id").String()
	if !isMistralToolCallID(id71) || id71 == id70 || id71 == id11 {
		t.Fatalf("second message collided ID = %q, want unique 9-char alphanumeric ID", id71)
	}
	if got := ojson.GetBytes(out, "messages.8.tool_call_id").String(); got != id70 {
		t.Fatalf("unnamed tool 0 = %q, want %q", got, id70)
	}
	if got := ojson.GetBytes(out, "messages.9.tool_call_id").String(); got != id71 {
		t.Fatalf("unnamed tool 1 = %q, want %q", got, id71)
	}
	if DeduplicateMistralToolCallIDsDoc(doc) {
		t.Fatal("second pass should find no duplicates")
	}
	if DeduplicateMistralToolCallIDsDoc(nil) {
		t.Fatal("nil document should not change")
	}
}

func TestNormalizeMistralToolCallIDs(t *testing.T) {
	raw := []byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[` +
		`{"id":"chatcmpl-tool-a3867cefc138e377","type":"function","function":{"name":"a","arguments":"{}"}},` +
		`{"id":"chatcmpl-tool-94b93aa9f8626da9","type":"function","function":{"name":"b","arguments":"{}"}},` +
		`{"id":"6LqG1gvV2","type":"function","function":{"name":"c","arguments":"{}"}}]}}]}`)

	out := NormalizeMistralToolCallIDs(raw)
	id0 := ojson.GetBytes(out, "choices.0.message.tool_calls.0.id").String()
	id1 := ojson.GetBytes(out, "choices.0.message.tool_calls.1.id").String()
	id2 := ojson.GetBytes(out, "choices.0.message.tool_calls.2.id").String()
	if !isMistralToolCallID(id0) || !isMistralToolCallID(id1) {
		t.Fatalf("normalized IDs not 9-char alphanumeric: %q, %q", id0, id1)
	}
	if id0 == id1 {
		t.Fatalf("distinct tool call IDs collided: %q", id0)
	}
	if id2 != "6LqG1gvV2" {
		t.Fatalf("already-valid Mistral ID changed: %q", id2)
	}
	// Deterministic across calls (important for streaming chunks and idempotency).
	if again := NormalizeMistralToolCallIDs(raw); string(again) != string(out) {
		t.Fatalf("normalization was not deterministic:\nfirst:  %s\nsecond: %s", out, again)
	}
	if idempotent := NormalizeMistralToolCallIDs(out); string(idempotent) != string(out) {
		t.Fatalf("normalization was not idempotent:\nfirst:  %s\nsecond: %s", out, idempotent)
	}

	// Non-tool_calls payload returns untouched.
	plain := []byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`)
	if got := NormalizeMistralToolCallIDs(plain); string(got) != string(plain) {
		t.Fatalf("plain payload changed: %s", got)
	}
	// Streaming delta chunk rewrites id consistently and leaves continuation chunks untouched.
	delta := []byte(`{"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"chatcmpl-tool-a3867cefc138e377","type":"function","function":{"name":"a","arguments":""}}]}}]}`)
	if got := ojson.GetBytes(NormalizeMistralToolCallIDs(delta), "choices.0.delta.tool_calls.0.id").String(); got != id0 {
		t.Fatalf("delta normalized ID = %q, want %q", got, id0)
	}
}
