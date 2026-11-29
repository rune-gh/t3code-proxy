package executor

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

func TestClaudeExecutorManagerPrematureEOFKeepsCredentialWithoutReplay(t *testing.T) {
	const model = "claude-sonnet-4-5"
	const start = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_partial\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"
	const delta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
	const stop = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, failure := range []string{"message_start", "message_delta", "gzip-trailer", "gzip-header", "incomplete-json"} {
		for _, rule := range []string{"none", "miss", "continue-and-cooldown"} {
			for _, mode := range []string{"nonstream", "stream-claude", "stream-openai"} {
				t.Run(failure+"/rule="+rule+"/"+mode, func(t *testing.T) {
					var truncated atomic.Bool
					var hits atomic.Int32
					accounts := make(chan string, 16)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						hits.Add(1)
						accounts <- r.Header.Get("Authorization")
						w.Header().Set("Content-Type", "text/event-stream")
						payload := []byte(start)
						if failure != "message_start" || !truncated.Load() {
							payload = append(payload, delta...)
						}
						if !truncated.Load() {
							payload = append(payload, stop...)
						} else if failure == "incomplete-json" {
							payload = append(payload, `data: {"type":"content_block_delta","delta":{"text":"unfinished`...)
						}
						if failure == "gzip-trailer" || failure == "gzip-header" {
							var compressed bytes.Buffer
							writer := gzip.NewWriter(&compressed)
							_, _ = writer.Write(payload)
							_ = writer.Close()
							payload = compressed.Bytes()
							if truncated.Load() {
								if failure == "gzip-header" {
									payload = payload[:5]
								} else {
									payload = payload[:len(payload)-5]
								}
							}
							w.Header().Set("Content-Encoding", "gzip")
						}
						_, _ = w.Write(payload)
						w.(http.Flusher).Flush()
					}))
					t.Cleanup(server.Close)
					t.Cleanup(helps.ResetProxyTransports)
					cfg := &config.Config{}
					if rule != "none" {
						pattern := ".+"
						if rule == "miss" {
							pattern = "never-match-this-upstream-error"
						}
						cfg.OAuthRequestScopedErrors = map[string][]config.RequestScopedErrorRule{
							"claude": {{Status: http.StatusBadGateway, MatchRegexr: []string{pattern}, Action: cliproxyauth.RequestScopedActionContinueAndCooldown}},
						}
					}

					selector := cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.RoundRobinSelector{})
					t.Cleanup(selector.Stop)
					manager := cliproxyauth.NewManager(nil, selector, nil)
					manager.SetConfig(cfg)
					manager.SetRetryConfig(3, 0, 0)
					manager.RegisterExecutor(NewClaudeExecutor(cfg))
					for _, name := range []string{"one.json", "two.json"} {
						id := t.Name() + "/" + name
						auth := &cliproxyauth.Auth{
							ID: id, FileName: name, Provider: "claude", ProxyURL: "direct",
							Metadata:   map[string]any{"access_token": "sk-ant-oat-test-" + name, "refresh_token": "refresh-" + name, "account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
							Attributes: map[string]string{"base_url": server.URL},
						}
						if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
							t.Fatal(errRegister)
						}
						registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
					}
					payload := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
					opts := cliproxyexecutor.Options{
						SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatOpenAI,
						OriginalRequest: payload, Headers: http.Header{"X-Claude-Code-Session-Id": []string{t.Name()}},
					}
					if mode == "stream-claude" {
						opts.ResponseFormat = sdktranslator.FormatClaude
					}
					request := cliproxyexecutor.Request{Model: model, Payload: payload}
					run := func() error {
						if mode == "nonstream" {
							_, errExecute := manager.Execute(t.Context(), []string{"claude"}, request, opts)
							return errExecute
						}
						result, errStream := manager.ExecuteStream(t.Context(), []string{"claude"}, request, opts)
						if errStream != nil {
							return errStream
						}
						var chunkErr error
						var sawPayload bool
						for chunk := range result.Chunks {
							if len(chunk.Payload) > 0 {
								sawPayload = true
							}
							if chunk.Err != nil {
								chunkErr = chunk.Err
							}
						}
						if !sawPayload && !(failure == "gzip-header" && truncated.Load()) {
							t.Fatal("stream did not deliver accepted message_start")
						}
						return chunkErr
					}
					if errWarm := run(); errWarm != nil {
						t.Fatal(errWarm)
					}
					firstAccount := <-accounts
					if firstAccount == "" {
						t.Fatal("request did not carry the selected OAuth credential")
					}
					truncated.Store(true)
					errPartial := run()
					var truncErr cliproxyexecutor.StreamTruncatedError
					if !errors.As(errPartial, &truncErr) || !truncErr.IsStreamTruncated() {
						t.Fatalf("error = %T (%v), want typed stream truncation", errPartial, errPartial)
					}
					if (failure == "gzip-header" || failure == "gzip-trailer") && mode == "nonstream" && !errors.Is(errPartial, io.ErrUnexpectedEOF) {
						t.Fatalf("decoder cause lost: %v", errPartial)
					}
					if hits.Load() != 2 {
						t.Fatalf("requests = %d, want 2 including warm-up", hits.Load())
					}
					for _, name := range []string{"one.json", "two.json"} {
						auth, _ := manager.GetByID(t.Name() + "/" + name)
						if auth.Unavailable || auth.Quota.Exceeded || !auth.NextRetryAfter.IsZero() {
							t.Fatalf("credential %s cooled after accepted partial response: %s", name, auth.StatusMessage)
						}
						for _, state := range auth.ModelStates {
							if state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero() {
								t.Fatalf("model cooled after accepted partial response: %+v", state)
							}
						}
					}
					truncated.Store(false)
					if errNext := run(); errNext != nil {
						t.Fatal(errNext)
					}
					if hits.Load() != 3 || <-accounts != firstAccount || <-accounts != firstAccount {
						t.Fatal("accepted partial response replayed or rebound the session")
					}
				})
			}
		}
	}
}

func TestClaudeExecutorPreservesExplicitVendorErrors(t *testing.T) {
	for _, failure := range []string{"http-status", "sse-error", "sse-error-gzip-cutoff"} {
		for _, mode := range []string{"nonstream", "stream-claude", "stream-openai"} {
			t.Run(failure+"/"+mode, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if failure == "http-status" {
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"explicit vendor rejection"}}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					payload := []byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"explicit vendor rejection\"}}\n\n")
					if failure == "sse-error-gzip-cutoff" {
						var compressed bytes.Buffer
						writer := gzip.NewWriter(&compressed)
						_, _ = writer.Write(payload)
						_ = writer.Close()
						payload = compressed.Bytes()[:compressed.Len()-5]
						w.Header().Set("Content-Encoding", "gzip")
					}
					_, _ = w.Write(payload)
				}))
				t.Cleanup(server.Close)
				t.Cleanup(helps.ResetProxyTransports)
				executor := NewClaudeExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}, ProxyURL: "direct"}
				payload := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
				request := cliproxyexecutor.Request{Model: "claude-sonnet-4-5", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatOpenAI, OriginalRequest: payload}
				if mode == "stream-claude" {
					opts.ResponseFormat = sdktranslator.FormatClaude
				}
				var responseErr error
				if mode == "nonstream" {
					_, responseErr = executor.Execute(t.Context(), auth, request, opts)
				} else {
					var result *cliproxyexecutor.StreamResult
					result, responseErr = executor.ExecuteStream(t.Context(), auth, request, opts)
					if responseErr == nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								responseErr = chunk.Err
							}
						}
					}
				}
				if responseErr == nil || !strings.Contains(responseErr.Error(), "explicit vendor rejection") {
					t.Fatalf("vendor error lost: %v", responseErr)
				}
				var truncated cliproxyexecutor.StreamTruncatedError
				if errors.As(responseErr, &truncated) && truncated.IsStreamTruncated() {
					t.Fatalf("vendor error classified as response interruption: %v", responseErr)
				}
				var status interface{ StatusCode() int }
				want := http.StatusBadGateway
				if failure == "http-status" {
					want = http.StatusTooManyRequests
				}
				if !errors.As(responseErr, &status) || status.StatusCode() != want {
					t.Fatalf("vendor status lost: %v", responseErr)
				}
			})
		}
	}
}
