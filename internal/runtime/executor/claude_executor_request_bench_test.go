package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

type claudeOAuthRemapBenchmarkBody struct {
	Model      string                             `json:"model"`
	Tools      []claudeOAuthRemapBenchmarkTool    `json:"tools"`
	ToolChoice claudeOAuthRemapBenchmarkChoice    `json:"tool_choice"`
	Messages   []claudeOAuthRemapBenchmarkMessage `json:"messages"`
	Padding    string                             `json:"padding"`
}

type claudeOAuthRemapBenchmarkTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type claudeOAuthRemapBenchmarkChoice struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type claudeOAuthRemapBenchmarkMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

func BenchmarkRemapOAuthToolNames(b *testing.B) {
	benchmarks := []struct {
		name       string
		targetSize int
		references int
	}{
		{name: "4KiB_8Refs", targetSize: 4 << 10, references: 8},
		{name: "64KiB_100Refs", targetSize: 64 << 10, references: 100},
		{name: "256KiB_500Refs", targetSize: 256 << 10, references: 500},
	}

	for _, benchmark := range benchmarks {
		b.Run(benchmark.name, func(b *testing.B) {
			body := buildClaudeOAuthRemapBenchmarkBody(b, benchmark.targetSize, benchmark.references)
			options := claudeMCPAliasOptions{secret: "benchmark-caller"}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				remapped, reverseMap := remapOAuthToolNamesWithOptions(body, options)
				if len(remapped) == 0 || len(reverseMap) == 0 {
					b.Fatal("remap returned empty output")
				}
			}
		})
	}
}

func buildClaudeOAuthRemapBenchmarkBody(tb testing.TB, targetSize, references int) []byte {
	tb.Helper()

	const toolCount = 20
	tools := make([]claudeOAuthRemapBenchmarkTool, 0, toolCount)
	for i := range toolCount {
		tools = append(tools, claudeOAuthRemapBenchmarkTool{
			Name:        fmt.Sprintf("benchmark_tool_%02d", i),
			Description: "Benchmark tool with a stable representative schema.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}},
		})
	}

	content := make([]any, 0, references)
	for i := range references {
		name := tools[i%len(tools)].Name
		switch i % 3 {
		case 0:
			content = append(content, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%04d", i), "name": name, "input": map[string]any{"value": i}})
		case 1:
			content = append(content, map[string]any{"type": "tool_reference", "tool_name": name})
		default:
			content = append(content, map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("toolu_%04d", i), "content": []any{map[string]any{"type": "tool_reference", "tool_name": name}}})
		}
	}

	request := claudeOAuthRemapBenchmarkBody{
		Model:      "claude-opus-5",
		Tools:      tools,
		ToolChoice: claudeOAuthRemapBenchmarkChoice{Type: "tool", Name: tools[0].Name},
		Messages:   []claudeOAuthRemapBenchmarkMessage{{Role: "assistant", Content: content}},
	}
	body, errMarshal := json.Marshal(request)
	if errMarshal != nil {
		tb.Fatalf("marshal benchmark request: %v", errMarshal)
	}
	if remaining := targetSize - len(body); remaining > 0 {
		request.Padding = strings.Repeat("x", remaining)
		body, errMarshal = json.Marshal(request)
		if errMarshal != nil {
			tb.Fatalf("marshal padded benchmark request: %v", errMarshal)
		}
	}
	return body
}

// BenchmarkClaudeExecuteLargeBody runs a whole non-streaming request against a
// fake transport. B/op divided by the body size is the number of times the
// request path copies the body.
func BenchmarkClaudeExecuteLargeBody(b *testing.B) {
	for _, client := range []struct {
		name    string
		apiKey  string
		headers http.Header
	}{
		{name: "CloakedOAuth", apiKey: "sk-ant-oat-benchmark"},
		{name: "NativeOAuth", apiKey: "sk-ant-oat-benchmark", headers: claudeNativeHelperHeaders(claudeCodeBeta+","+claudeNativeHelperCoreBetas, "gzip")},
		{name: "APIKey", apiKey: "key-benchmark"},
	} {
		for _, size := range []int{1 << 20, 3 << 20} {
			b.Run(fmt.Sprintf("%s/%dMiB", client.name, size>>20), func(b *testing.B) {
				body := buildClaudeHistoryBenchmarkBody(b, size)
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if _, errRead := io.Copy(io.Discard, req.Body); errRead != nil {
						return nil, errRead
					}
					return claudeThreadTestResponse(req, http.StatusOK, "application/json", claudeThreadTestMessage("msg_benchmark")), nil
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
				executor := NewClaudeExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{ID: "benchmark", Attributes: map[string]string{"api_key": client.apiKey}, Metadata: claudeOAuthTestMetadata()}
				req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: body}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body, Headers: client.headers}
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
						b.Fatal(errExecute)
					}
				}
			})
		}
	}
}

// buildClaudeHistoryBenchmarkBody builds an agent conversation of about
// targetSize bytes: tool calls, tool results, thinking and a caller system prompt.
func buildClaudeHistoryBenchmarkBody(tb testing.TB, targetSize int) []byte {
	tb.Helper()

	tools := make([]any, 0, 20)
	for i := range 20 {
		tools = append(tools, map[string]any{
			"name":         fmt.Sprintf("benchmark_tool_%02d", i),
			"description":  "Benchmark tool with a stable representative schema.",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}},
		})
	}
	result := strings.Repeat("line of \"tool\" output\n", 350)
	messages := []any{map[string]any{"role": "user", "content": "start the task"}}
	for i := 0; i*(len(result)*7/6+800) < targetSize; i++ {
		id := fmt.Sprintf("toolu_%06d", i)
		messages = append(messages,
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "consider the next step", "signature": preservedThinkingTestSignature},
				map[string]any{"type": "tool_use", "id": id, "name": fmt.Sprintf("benchmark_tool_%02d", i%20), "input": map[string]any{"value": "x"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": id, "content": []any{map[string]any{"type": "text", "text": result}}},
			}},
		)
	}
	body, errMarshal := json.Marshal(map[string]any{
		"model":      "claude-opus-5",
		"max_tokens": 4096,
		"thinking":   map[string]any{"type": "adaptive"},
		"system":     []any{map[string]any{"type": "text", "text": "Follow the project rules."}},
		"metadata":   map[string]any{"user_id": claudeNativeHelperUserID},
		"tools":      tools,
		"messages":   messages,
	})
	if errMarshal != nil {
		tb.Fatalf("marshal benchmark request: %v", errMarshal)
	}
	return body
}
