package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

const openCodeGoTestURL = "https://opencode.ai/inference/go/openai/v1"

type openCodeRoundTrip func(*http.Request) (*http.Response, error)

func (f openCodeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// openCodeSessionTestHeaders sends one request and returns the headers that reached the upstream.
func openCodeSessionTestHeaders(t *testing.T, baseURL string, stream bool, conversation string, attrs map[string]string) http.Header {
	t.Helper()
	var sent http.Header
	transport := openCodeRoundTrip(func(r *http.Request) (*http.Response, error) {
		sent = r.Header.Clone()
		body, contentType := `{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`, "application/json"
		if stream {
			body = "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
			contentType = "text/event-stream"
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewBufferString(body)), Request: r}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{ID: "go", Provider: "openai-compatibility-go", Attributes: map[string]string{"base_url": baseURL, "api_key": "k"}}
	for key, value := range attrs {
		auth.Attributes[key] = value
	}
	payload := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)
	req := cliproxyexecutor.Request{Model: "glm-5.3", Payload: payload}
	opts := cliproxyexecutor.Options{Stream: stream, Headers: http.Header{}, SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}
	if conversation != "" {
		opts.Metadata = map[string]any{cliproxyexecutor.CanonicalSessionIDMetadataKey: "header:" + conversation}
	}
	executor := NewOpenAICompatExecutor("openai-compatibility-go", &config.Config{})
	if !stream {
		if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
			t.Fatal(err)
		}
		return sent
	}
	result, err := executor.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	return sent
}

func TestOpenAICompatNamesTheConversationForOpenCode(t *testing.T) {
	session := func(headers http.Header) string { return headers.Get(helps.OpenCodeSessionHeader) }
	for _, stream := range []bool{false, true} {
		first := openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "chat-one", nil)
		if session(first) == "" || session(first) == "chat-one" {
			t.Fatalf("stream=%v: session = %q, want an opaque ID", stream, session(first))
		}
		if got := first.Get("User-Agent"); got != openAICompatDefaultUserAgent {
			t.Fatalf("stream=%v: User-Agent = %q, want the hub's own", stream, got)
		}
		if again := openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "chat-one", nil); session(again) != session(first) {
			t.Fatalf("stream=%v: session changed within a conversation", stream)
		}
		if other := openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "chat-two", nil); session(other) == session(first) {
			t.Fatalf("stream=%v: two conversations share a session", stream)
		}

		unnamed := openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "", nil)
		if session(unnamed) == "" || session(unnamed) == session(openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "", nil)) {
			t.Fatalf("stream=%v: requests without a conversation need an ID each, got %q", stream, session(unnamed))
		}

		configured := openCodeSessionTestHeaders(t, openCodeGoTestURL, stream, "chat-one", map[string]string{"header:X-Opencode-Session": "mine"})
		if session(configured) != "mine" {
			t.Fatalf("stream=%v: session = %q, want the configured header", stream, session(configured))
		}

		for _, other := range []string{"https://api.example.com/v1", "https://opencode.ai.example.com/v1", "https://notopencode.ai/v1"} {
			if got := session(openCodeSessionTestHeaders(t, other, stream, "chat-one", nil)); got != "" {
				t.Fatalf("stream=%v: %s got session %q", stream, other, got)
			}
		}
	}
}
