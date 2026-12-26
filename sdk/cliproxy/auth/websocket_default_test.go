package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

// recordingStreamExecutor answers every stream at once.
type recordingStreamExecutor struct{ schedulerTestExecutor }

func (recordingStreamExecutor) Identifier() string { return "codex" }

func (recordingStreamExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("{}")}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Headers: http.Header{}, Chunks: chunks}, nil
}

// Logins use a websocket by default only with session affinity. There, a login with websockets: true
// must not go first: it would take all WebSocket clients from logins on the default and set to false.
func TestSessionAffinityIgnoresTheWebsocketsSetting(t *testing.T) {
	const model = "websocket-default-model"
	for name, fallback := range map[string]Selector{
		"round robin": &RoundRobinSelector{}, "weighted round robin": &WeightedRoundRobinSelector{}, "soonest reset": &SoonestResetFirstSelector{},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewManager(nil, NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: fallback}), nil)
			m.RegisterExecutor(recordingStreamExecutor{})
			for id, setting := range map[string]string{"on": "true", "unset": "", "off": "false"} {
				auth := &Auth{ID: "websocket-default-" + id, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"websockets": setting}, Metadata: map[string]any{"type": "codex", "access_token": "t"}}
				if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			}
			ctx := cliproxyexecutor.WithDefaultUpstreamWebsocket(cliproxyexecutor.WithDownstreamWebsocket(context.Background()))
			picked := map[string]int{}
			for conversation := range 9 {
				result, errStream := m.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{
					Stream:   true,
					Headers:  http.Header{"Session_id": {fmt.Sprintf("00000000-0000-4000-8000-%012d", conversation)}},
					Metadata: map[string]any{cliproxyexecutor.SelectedAuthCallbackMetadataKey: func(id string) { picked[id]++ }},
				})
				if errStream != nil {
					t.Fatal(errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			}
			if len(picked) != 3 {
				t.Errorf("9 conversations went to %v, want all 3 logins", picked)
			}
		})
	}
}

func TestUsesUpstreamWebsocket(t *testing.T) {
	login := func(attributes map[string]string, metadata map[string]any) *Auth {
		return &Auth{Provider: "codex", Attributes: attributes, Metadata: metadata}
	}
	for name, tc := range map[string]struct {
		auth               *Auth
		explicit, defaults bool // without and with the default for the request
	}{
		"ChatGPT login":        {login(nil, map[string]any{"access_token": "t"}), false, true},
		"set to true":          {login(nil, map[string]any{"websockets": true}), true, true},
		"set to false":         {login(nil, map[string]any{"websockets": false}), false, false},
		"set to false as text": {login(map[string]string{"websockets": "false"}, nil), false, false},
		"API key":              {login(map[string]string{"api_key": "k"}, nil), false, false},
		"custom endpoint":      {login(map[string]string{"base_url": "https://gateway.example"}, nil), false, false},
		"SIWC":                 {login(nil, map[string]any{"use_siwc": true}), false, false},
		"other provider":       {&Auth{Provider: "xai"}, false, false},
		"none":                 {nil, false, false},
	} {
		if got := UsesUpstreamWebsocket(context.Background(), tc.auth); got != tc.explicit {
			t.Errorf("%s: UsesUpstreamWebsocket() = %v, want %v", name, got, tc.explicit)
		}
		if got := UsesUpstreamWebsocket(cliproxyexecutor.WithDefaultUpstreamWebsocket(context.Background()), tc.auth); got != tc.defaults {
			t.Errorf("%s: UsesUpstreamWebsocket() with the default = %v, want %v", name, got, tc.defaults)
		}
	}
}

func TestUsesWebsocketForHTTPClients(t *testing.T) {
	for name, tc := range map[string]struct {
		attributes map[string]string
		metadata   map[string]any
		want       bool
	}{
		"not set":                  {nil, map[string]any{"access_token": "t"}, false},
		"on":                       {nil, map[string]any{"websockets_http_clients": true}, true},
		"on as text":               {nil, map[string]any{"websockets_http_clients": "true"}, true},
		"off":                      {nil, map[string]any{"websockets_http_clients": false}, false},
		"websockets off":           {nil, map[string]any{"websockets_http_clients": true, "websockets": false}, false},
		"websockets on":            {nil, map[string]any{"websockets_http_clients": true, "websockets": true}, true},
		"websockets on, not opted": {nil, map[string]any{"websockets": true}, false},
		"API key":                  {map[string]string{"api_key": "k"}, map[string]any{"websockets_http_clients": true}, false},
		"custom endpoint":          {map[string]string{"base_url": "https://gateway.example"}, map[string]any{"websockets_http_clients": true}, false},
		"SIWC":                     {nil, map[string]any{"websockets_http_clients": true, "use_siwc": true}, false},
	} {
		if got := UsesWebsocketForHTTPClients(&Auth{Provider: "codex", Attributes: tc.attributes, Metadata: tc.metadata}); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
