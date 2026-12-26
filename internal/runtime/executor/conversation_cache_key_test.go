package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	cliproxysession "github.com/rune-oai/t3code-proxy/sdk/cliproxy/session"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

type cacheKeyExecutor interface {
	Execute(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

type cacheKeyUpstream struct {
	name, provider, baseURL, model string
	build                          func(*config.Config) cacheKeyExecutor
}

var (
	mistralUpstream = cacheKeyUpstream{"mistral", "mistral", "https://api.mistral.ai/v1", "mistral-medium-3.5", func(cfg *config.Config) cacheKeyExecutor {
		return NewOpenAICompatExecutor("mistral", cfg)
	}}
	kimiUpstream = cacheKeyUpstream{"kimi", "kimi", "https://api.kimi.com/coding", "kimi-k3", func(cfg *config.Config) cacheKeyExecutor {
		return NewKimiExecutor(cfg)
	}}
	xaiUpstream = cacheKeyUpstream{"xai", "xai", "https://api.x.ai/v1", "grok-4.7", func(cfg *config.Config) cacheKeyExecutor {
		return NewXAIExecutor(cfg)
	}}
)

// cacheKeyCall is one client request as it arrives at the hub.
type cacheKeyCall struct {
	format  sdktranslator.Format
	headers map[string]string
	extra   string // extra top-level JSON fields, each followed by a comma
	text    string
	caller  string // hub API key
	account string
}

func (c cacheKeyCall) payload(model string) []byte {
	text := c.text
	if text == "" {
		text = "hello"
	}
	if c.format == sdktranslator.FormatOpenAIResponse {
		return []byte(`{"model":"` + model + `",` + c.extra + `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}]}`)
	}
	return []byte(`{"model":"` + model + `",` + c.extra + `"max_tokens":64,"messages":[{"role":"user","content":"` + text + `"}]}`)
}

type sentRequest struct {
	key, conversationHeader string
	raw                     string
}

type captureTransport struct{ sent []sentRequest }

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, errRead := io.ReadAll(req.Body)
	if errRead != nil {
		return nil, errRead
	}
	c.sent = append(c.sent, sentRequest{
		key:                ojson.GetBytes(body, "prompt_cache_key").String(),
		conversationHeader: req.Header.Get("X-Grok-Conv-Id"),
		raw:                string(body),
	})
	return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"captured"}}`)), Request: req}, nil
}

// send runs the call through a fresh executor, as after a restart, and returns what the provider received.
func (u cacheKeyUpstream) send(t *testing.T, cfg *config.Config, call cacheKeyCall, stream bool) sentRequest {
	t.Helper()
	headers := http.Header{}
	for name, value := range call.headers {
		headers.Set(name, value)
	}
	if call.account == "" {
		call.account = "account-1"
	}
	auth := &cliproxyauth.Auth{
		ID:         call.account,
		Provider:   u.provider,
		Attributes: map[string]string{"base_url": u.baseURL, "api_key": "token-" + call.account, "compat_name": u.provider, "provider_key": u.provider},
		Metadata:   map[string]any{"access_token": "token-" + call.account, "email": call.account + "@example.invalid"},
	}
	req, opts := cliproxysession.Enrich(
		cliproxyexecutor.Request{Model: u.model, Payload: call.payload(u.model)},
		cliproxyexecutor.Options{SourceFormat: call.format, Headers: headers, Stream: stream, Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: cliproxysession.CallerScope("hub-key-" + call.caller),
		}},
	)
	transport := &captureTransport{}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := u.build(cfg)
	if stream {
		if result, errStream := exec.ExecuteStream(ctx, auth, req, opts); errStream == nil {
			for range result.Chunks {
			}
		}
	} else {
		_, _ = exec.Execute(ctx, auth, req, opts)
	}
	if len(transport.sent) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(transport.sent))
	}
	return transport.sent[0]
}

func bothTransports(t *testing.T, run func(t *testing.T, stream bool)) {
	for name, stream := range map[string]bool{"non-stream": false, "stream": true} {
		t.Run(name, func(t *testing.T) { run(t, stream) })
	}
}

func TestConversationCacheKeyReachesEveryProviderThatNeedsIt(t *testing.T) {
	t.Parallel()

	const sessionA, sessionB = "0a0a0a0a-1111-4111-8111-00000000000a", "0b0b0b0b-1111-4111-8111-00000000000b"
	chat, claude, responses := sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse
	for _, row := range []struct {
		client   string
		header   string
		format   sdktranslator.Format
		upstream cacheKeyUpstream
	}{
		{"opencode", "X-Session-Affinity", chat, mistralUpstream},
		{"vibe", "X-Affinity", chat, mistralUpstream},
		{"claude-code", "X-Claude-Code-Session-Id", claude, mistralUpstream},
		{"codex-without-own-key", "Session_id", responses, mistralUpstream},
		{"grok-build", "X-Grok-Conv-Id", responses, mistralUpstream},
		{"opencode", "X-Session-Affinity", chat, xaiUpstream},
		{"claude-code", "X-Claude-Code-Session-Id", claude, xaiUpstream},
		{"opencode", "X-Session-Affinity", chat, kimiUpstream},
		{"codex-without-own-key", "Session_id", responses, kimiUpstream},
	} {
		t.Run(row.client+" to "+row.upstream.name, func(t *testing.T) {
			bothTransports(t, func(t *testing.T, stream bool) {
				call := func(change func(*cacheKeyCall)) sentRequest {
					c := cacheKeyCall{format: row.format, headers: map[string]string{row.header: sessionA}, caller: "1"}
					if change != nil {
						change(&c)
					}
					return row.upstream.send(t, &config.Config{}, c, stream)
				}
				first := call(nil)
				if _, errParse := uuid.Parse(first.key); errParse != nil {
					t.Fatalf("prompt_cache_key = %q, want an opaque UUID; body=%s", first.key, first.raw)
				}
				if first.key == sessionA {
					t.Fatal("prompt_cache_key is the raw client session ID")
				}
				if row.upstream.name == "xai" && first.conversationHeader != first.key {
					t.Fatalf("x-grok-conv-id = %q, want %q", first.conversationHeader, first.key)
				}
				same := map[string]func(*cacheKeyCall){
					"another account":       func(c *cacheKeyCall) { c.account = "account-2" },
					"after compaction":      func(c *cacheKeyCall) { c.text = "Summary of the earlier conversation" },
					"after another restart": nil,
				}
				for name, change := range same {
					if got := call(change).key; got != first.key {
						t.Errorf("%s: key changed from %q to %q", name, first.key, got)
					}
				}
				other := map[string]func(*cacheKeyCall){
					"another conversation": func(c *cacheKeyCall) { c.headers[row.header] = sessionB },
					"another hub API key":  func(c *cacheKeyCall) { c.caller = "2" },
				}
				if row.client == "claude-code" {
					other["sub-agent 1"] = func(c *cacheKeyCall) { c.headers["X-Claude-Code-Agent-Id"] = "agent-1" }
					other["sub-agent 2"] = func(c *cacheKeyCall) { c.headers["X-Claude-Code-Agent-Id"] = "agent-2" }
				}
				seen := map[string]string{first.key: "the conversation"}
				for name, change := range other {
					got := call(change).key
					if got == "" || seen[got] != "" {
						t.Errorf("%s: key %q is empty or shared with %s", name, got, seen[got])
					}
					seen[got] = name
				}
			})
		})
	}
}

func TestConversationCacheKeyKeepsTheClientsOwnKey(t *testing.T) {
	t.Parallel()

	for _, upstream := range []cacheKeyUpstream{mistralUpstream, kimiUpstream, xaiUpstream} {
		for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
			t.Run(upstream.name+" "+format.String(), func(t *testing.T) {
				bothTransports(t, func(t *testing.T, stream bool) {
					got := upstream.send(t, &config.Config{}, cacheKeyCall{format: format, headers: map[string]string{"X-Session-Affinity": "session"}, extra: `"prompt_cache_key":"client-key",`}, stream)
					if got.key != "client-key" {
						t.Fatalf("prompt_cache_key = %q, want client-key; body=%s", got.key, got.raw)
					}
				})
			})
		}
	}
}

func TestGrokBuildConversationHeaderPassesThroughUnchanged(t *testing.T) {
	t.Parallel()

	bothTransports(t, func(t *testing.T, stream bool) {
		call := cacheKeyCall{format: sdktranslator.FormatOpenAIResponse, headers: map[string]string{"X-Grok-Conv-Id": "grok-conversation"}}
		if got := xaiUpstream.send(t, &config.Config{}, call, stream); got.conversationHeader != "grok-conversation" || got.key != "" {
			t.Fatalf("header=%q body key=%q, want the client's header alone", got.conversationHeader, got.key)
		}
		call.extra = `"prompt_cache_key":"grok-side-call",`
		if got := xaiUpstream.send(t, &config.Config{}, call, stream); got.conversationHeader != "grok-conversation" || got.key != "grok-side-call" {
			t.Fatalf("header=%q body key=%q, want both client values", got.conversationHeader, got.key)
		}
	})
}

func TestConversationCacheKeyIgnoresIdentitiesThatAreNotConversations(t *testing.T) {
	t.Parallel()

	for name, call := range map[string]cacheKeyCall{
		"request ID header": {format: sdktranslator.FormatOpenAI, headers: map[string]string{"X-Client-Request-Id": "request-1"}},
		"person":            {format: sdktranslator.FormatOpenAI, extra: `"metadata":{"user_id":"person-1"},`},
	} {
		for _, upstream := range []cacheKeyUpstream{mistralUpstream, kimiUpstream, xaiUpstream} {
			t.Run(name+" to "+upstream.name, func(t *testing.T) {
				if got := upstream.send(t, &config.Config{}, call, false); got.key != "" || got.conversationHeader != "" {
					t.Fatalf("key=%q header=%q, want none", got.key, got.conversationHeader)
				}
			})
		}
	}
}

func TestPromptCacheKeyDefaultsAndOptOut(t *testing.T) {
	t.Parallel()

	custom := func(upstream cacheKeyUpstream) cacheKeyUpstream {
		upstream.baseURL = "https://gateway.example.invalid/v1"
		return upstream
	}
	for name, test := range map[string]struct {
		upstream cacheKeyUpstream
		option   *bool
		want     bool
	}{
		"mistral unset":          {mistralUpstream, nil, true},
		"mistral false":          {mistralUpstream, new(false), false},
		"mistral true":           {mistralUpstream, new(true), true},
		"other compatible unset": {custom(mistralUpstream), nil, false},
		"other compatible true":  {custom(mistralUpstream), new(true), true},
		"kimi":                   {kimiUpstream, nil, true},
		"kimi custom base URL":   {custom(kimiUpstream), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			bothTransports(t, func(t *testing.T, stream bool) {
				cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "mistral", SupportPromptCacheKey: test.option}}}
				got := test.upstream.send(t, cfg, cacheKeyCall{format: sdktranslator.FormatOpenAI, headers: map[string]string{"X-Session-Affinity": "session"}}, stream)
				if (got.key != "") != test.want {
					t.Fatalf("prompt_cache_key = %q, want present=%t", got.key, test.want)
				}
			})
		})
	}
}

func cacheKeyRules(remove bool) *config.Config {
	models := []config.PayloadModelRule{{Name: "*"}}
	if remove {
		return &config.Config{Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{Models: models, Params: []string{"prompt_cache_key"}}}}}
	}
	return &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"prompt_cache_key": "from-rule"}}}}}
}

func TestPayloadRulesHaveTheLastWordOnTheCacheKey(t *testing.T) {
	t.Parallel()

	for _, upstream := range []cacheKeyUpstream{mistralUpstream, kimiUpstream, xaiUpstream} {
		for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
			for ruleName, want := range map[string]string{"override": "from-rule", "remove": ""} {
				t.Run(upstream.name+" "+format.String()+" "+ruleName, func(t *testing.T) {
					bothTransports(t, func(t *testing.T, stream bool) {
						got := upstream.send(t, cacheKeyRules(want == ""), cacheKeyCall{format: format, headers: map[string]string{"X-Session-Affinity": "session"}}, stream)
						if got.key != want || got.conversationHeader != map[bool]string{true: want}[upstream.name == "xai"] {
							t.Fatalf("key=%q header=%q, want %q", got.key, got.conversationHeader, want)
						}
					})
				})
			}
		}
	}
}

func TestXAIWebsocketCacheKeyFollowsClientAndPayloadRules(t *testing.T) {
	t.Parallel()

	type handshake struct {
		header string
		body   []byte
	}
	for name, test := range map[string]struct {
		cfg     *config.Config
		payload string
		want    string // "" for none, "hub" for a derived key
	}{
		"derived":      {&config.Config{}, ``, "hub"},
		"client's own": {&config.Config{}, `"prompt_cache_key":"client-key",`, "client-key"},
		"override":     {cacheKeyRules(false), ``, "from-rule"},
		"remove":       {cacheKeyRules(true), ``, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan handshake, 1)
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := upgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Errorf("upgrade: %v", errUpgrade)
					return
				}
				defer func() { _ = conn.Close() }()
				_, body, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Errorf("read: %v", errRead)
					return
				}
				seen <- handshake{r.Header.Get("X-Grok-Conv-Id"), bytes.Clone(body)}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`))
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{ID: "xai-auth", Provider: "xai", Attributes: map[string]string{"base_url": server.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "token"}}
			req, opts := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "grok-4.7", Payload: []byte(`{"model":"grok-4.7",` + test.payload + `"input":[{"type":"message","role":"user","content":"hello"}]}`)},
				cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true, Headers: http.Header{"Session_id": {"codex-session"}}, Metadata: map[string]any{
					cliproxyexecutor.ExecutionSessionMetadataKey: "socket-" + name,
				}},
			)
			result, errStream := NewXAIWebsocketsExecutor(test.cfg).ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, req, opts)
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}
			for range result.Chunks {
			}
			got := <-seen
			key := ojson.GetBytes(got.body, "prompt_cache_key").String()
			if got.header != key {
				t.Fatalf("x-grok-conv-id = %q, want the body key %q", got.header, key)
			}
			if test.want == "hub" {
				if _, errParse := uuid.Parse(key); errParse != nil || strings.HasPrefix(key, "socket-") {
					t.Fatalf("prompt_cache_key = %q, want a key derived from the session, not the socket", key)
				}
			} else if key != test.want {
				t.Fatalf("prompt_cache_key = %q, want %q", key, test.want)
			}
		})
	}
}
