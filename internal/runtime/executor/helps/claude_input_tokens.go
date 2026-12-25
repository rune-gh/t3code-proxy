package helps

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
	"github.com/tiktoken-go/tokenizer"

	"github.com/rune-oai/t3code-proxy/internal/util"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

var sharedClaudeTokenCounter = sync.OnceValues(func() (*claudeTokenCounter, error) {
	enc, err := tokenizer.Get(tokenizer.O200kBase)
	if err != nil {
		return nil, fmt.Errorf("initialize O200kBase tokenizer: %w", err)
	}
	return newClaudeTokenCounter(enc), nil
})

// ClaudeInputTokenState tracks the one-time input token update for a translated Claude stream.
type ClaudeInputTokenState struct {
	upstreamFormat sdktranslator.Format
	responseFormat sdktranslator.Format
	handled        bool
	counted        <-chan claudeInputTokenCount
	stop           context.CancelFunc
}

type claudeInputTokenCount struct {
	tokens int64
	err    error
}

// NewClaudeInputTokenState creates request-scoped state for translated Claude input token usage
// and starts counting in the background, so that the count overlaps the wait for the upstream.
// Create it before sending the upstream request and defer StopOnError. The count reads
// originalRequest, which must not change, until it finishes, is stopped or ctx ends.
func NewClaudeInputTokenState(ctx context.Context, sourceFormat, upstreamFormat, responseFormat sdktranslator.Format, originalRequest []byte) *ClaudeInputTokenState {
	state := &ClaudeInputTokenState{upstreamFormat: upstreamFormat, responseFormat: responseFormat}
	if sourceFormat != sdktranslator.FormatClaude ||
		upstreamFormat == sdktranslator.FormatClaude ||
		responseFormat != sdktranslator.FormatClaude {
		state.handled = true
		return state
	}
	state.start(ctx, func(ctx context.Context) (int64, error) {
		return CountClaudeInputTokens(ctx, originalRequest)
	})
	return state
}

func (state *ClaudeInputTokenState) start(ctx context.Context, count func(context.Context) (int64, error)) {
	ctx, stop := context.WithCancel(ctx)
	counted := make(chan claudeInputTokenCount, 1)
	state.counted, state.stop = counted, stop
	go func() {
		defer stop()
		var result claudeInputTokenCount
		defer func() {
			// Outside a request handler, a panic would end the whole process.
			if recovered := recover(); recovered != nil {
				result = claudeInputTokenCount{err: fmt.Errorf("count Claude input tokens: panic: %v", recovered)}
			}
			counted <- result
		}()
		result.tokens, result.err = count(ctx)
	}()
}

// StopOnError stops the count when *err is set, so that a failed attempt does not keep counting
// next to the attempt that replaces it.
func (state *ClaudeInputTokenState) StopOnError(err *error) {
	if *err != nil && state.stop != nil {
		state.stop()
	}
}

// TranslateStreamWithClaudeInputTokens translates a stream chunk and estimates Claude message_start input usage once.
func TranslateStreamWithClaudeInputTokens(
	ctx context.Context,
	upstreamFormat, responseFormat sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
	state *ClaudeInputTokenState,
) [][]byte {
	chunks := sdktranslator.TranslateStream(
		ctx,
		upstreamFormat,
		responseFormat,
		model,
		originalRequestRawJSON,
		requestRawJSON,
		rawJSON,
		param,
	)
	if param != nil && ApplyPatchTranslationError(*param) != nil {
		return chunks
	}
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		for i, chunk := range chunks {
			chunks[i] = EnsureResponsesUsageDetails(chunk)
		}
	}
	if state == nil {
		return chunks
	}
	return state.apply(ctx, chunks)
}

// CountClaudeInputTokens estimates tokens for a Claude request with the O200kBase tokenizer.
func CountClaudeInputTokens(ctx context.Context, payload []byte) (int64, error) {
	counter, err := sharedClaudeTokenCounter()
	if err != nil {
		return 0, err
	}
	segments, err := collectClaudeInputTokenSegments(payload)
	if err != nil {
		return 0, fmt.Errorf("count Claude input tokens: %w", err)
	}
	count, err := counter.count(ctx, segments)
	if err != nil {
		return 0, fmt.Errorf("count Claude input tokens: %w", err)
	}
	return count, nil
}

func collectClaudeInputTokenSegments(payload []byte) ([]string, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, nil
	}
	if !ojson.ValidBytes(payload) {
		return nil, fmt.Errorf("invalid Claude request JSON")
	}

	root := util.ParseGJSONBytesNoCopy(payload)
	segments := make([]string, 0, 32)
	collectClaudeSystemTokenSegments(root.Get("system"), &segments)
	collectClaudeMessageTokenSegments(root.Get("messages"), &segments)
	collectClaudeToolTokenSegments(root.Get("tools"), &segments)
	collectClaudeToolChoiceTokenSegments(root.Get("tool_choice"), &segments)
	return segments, nil
}

func collectClaudeSystemTokenSegments(system ojson.Result, segments *[]string) {
	if system.Type == ojson.String {
		appendClaudeTokenString(segments, system.String())
		return
	}
	if !system.IsArray() {
		return
	}
	system.ForEach(func(_, part ojson.Result) bool {
		if part.Type == ojson.String {
			appendClaudeTokenString(segments, part.String())
		} else if part.Get("type").String() == "text" {
			appendClaudeTokenString(segments, part.Get("text").String())
		}
		return true
	})
}

func collectClaudeMessageTokenSegments(messages ojson.Result, segments *[]string) {
	if !messages.IsArray() {
		return
	}
	messages.ForEach(func(_, message ojson.Result) bool {
		appendClaudeTokenString(segments, message.Get("role").String())
		collectClaudeContentTokenSegments(message.Get("content"), segments)
		return true
	})
}

func collectClaudeContentTokenSegments(content ojson.Result, segments *[]string) {
	if !content.Exists() {
		return
	}
	if content.Type == ojson.String {
		appendClaudeTokenString(segments, content.String())
		return
	}
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			collectClaudeContentTokenSegments(part, segments)
			return true
		})
		return
	}
	if !content.IsObject() {
		return
	}

	switch content.Get("type").String() {
	case "text":
		appendClaudeTokenString(segments, content.Get("text").String())
	case "thinking":
		appendClaudeTokenString(segments, content.Get("thinking").String())
	case "document":
		collectClaudeDocumentTokenSegments(content, segments)
	case "tool_use", "server_tool_use", "mcp_tool_use":
		appendClaudeTokenString(segments, content.Get("id").String())
		appendClaudeTokenString(segments, content.Get("name").String())
		appendClaudeTokenJSON(segments, content.Get("input"))
	case "tool_result", "mcp_tool_result", "web_search_tool_result", "web_fetch_tool_result", "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result":
		appendClaudeTokenString(segments, content.Get("tool_use_id").String())
		appendClaudeTokenString(segments, content.Get("tool_call_id").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_search_result", "search_result":
		if source := content.Get("source"); source.Type == ojson.String {
			appendClaudeTokenString(segments, source.String())
		}
		appendClaudeTokenString(segments, content.Get("title").String())
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("page_age").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_fetch_result":
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("retrieved_at").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "code_execution_result", "bash_code_execution_result", "text_editor_code_execution_result":
		appendClaudeTokenString(segments, content.Get("stdout").String())
		appendClaudeTokenString(segments, content.Get("stderr").String())
		appendClaudeTokenString(segments, content.Get("return_code").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
		collectClaudeContentTokenSegments(content.Get("output"), segments)
	case "tool_reference":
		appendClaudeTokenString(segments, content.Get("tool_name").String())
	case "image", "input_audio", "audio", "video", "redacted_thinking":
		return
	case "":
		appendClaudeTokenJSON(segments, content)
	default:
		appendClaudeTokenString(segments, content.Get("text").String())
	}
}

func collectClaudeDocumentTokenSegments(document ojson.Result, segments *[]string) {
	source := document.Get("source")
	if source.Get("type").String() != "text" {
		return
	}
	appendClaudeTokenString(segments, document.Get("title").String())
	appendClaudeTokenString(segments, document.Get("context").String())
	appendClaudeTokenString(segments, source.Get("data").String())
	appendClaudeTokenString(segments, source.Get("content").String())
}

func collectClaudeToolTokenSegments(tools ojson.Result, segments *[]string) {
	if !tools.IsArray() {
		return
	}
	tools.ForEach(func(_, tool ojson.Result) bool {
		appendClaudeTokenString(segments, tool.Get("type").String())
		appendClaudeTokenString(segments, tool.Get("name").String())
		appendClaudeTokenString(segments, tool.Get("description").String())
		appendClaudeTokenJSON(segments, tool.Get("input_schema"))
		return true
	})
}

func collectClaudeToolChoiceTokenSegments(toolChoice ojson.Result, segments *[]string) {
	if !toolChoice.Exists() {
		return
	}
	if toolChoice.Type == ojson.String {
		appendClaudeTokenString(segments, toolChoice.String())
		return
	}
	appendClaudeTokenString(segments, toolChoice.Get("type").String())
	appendClaudeTokenString(segments, toolChoice.Get("name").String())
}

func appendClaudeTokenString(segments *[]string, value string) {
	if segments == nil {
		return
	}
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		*segments = append(*segments, trimmed)
	}
}

func appendClaudeTokenJSON(segments *[]string, value ojson.Result) {
	if !value.Exists() {
		return
	}
	if value.Type == ojson.String {
		appendClaudeTokenString(segments, value.String())
		return
	}
	raw := strings.TrimSpace(value.Raw)
	if raw == "" {
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err == nil {
		appendClaudeTokenString(segments, compact.String())
		return
	}
	appendClaudeTokenString(segments, raw)
}

func (state *ClaudeInputTokenState) apply(ctx context.Context, chunks [][]byte) [][]byte {
	if state == nil || state.handled {
		return chunks
	}
	for i := range chunks {
		updated, found := state.applyChunk(ctx, chunks[i])
		if !found {
			continue
		}
		state.handled = true
		state.stop()
		chunks[i] = updated
		break
	}
	return chunks
}

func (state *ClaudeInputTokenState) applyChunk(ctx context.Context, chunk []byte) ([]byte, bool) {
	for lineStart := 0; lineStart < len(chunk); {
		lineEnd := bytes.IndexByte(chunk[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(chunk)
		} else {
			lineEnd += lineStart
		}

		contentEnd := lineEnd
		if contentEnd > lineStart && chunk[contentEnd-1] == '\r' {
			contentEnd--
		}
		line := chunk[lineStart:contentEnd]
		trimmedLeft := bytes.TrimLeft(line, " \t")
		if bytes.HasPrefix(trimmedLeft, []byte("data:")) {
			payloadOffset := len(line) - len(trimmedLeft) + len("data:")
			for payloadOffset < len(line) && (line[payloadOffset] == ' ' || line[payloadOffset] == '\t') {
				payloadOffset++
			}
			payloadEnd := len(line)
			for payloadEnd > payloadOffset && (line[payloadEnd-1] == ' ' || line[payloadEnd-1] == '\t') {
				payloadEnd--
			}
			payload := line[payloadOffset:payloadEnd]
			if ojson.GetBytesNoCopy(payload, "type").String() == "message_start" {
				inputTokens := ojson.GetBytesNoCopy(payload, "message.usage.input_tokens")
				if inputTokens.Exists() && inputTokens.Int() != 0 {
					return chunk, true
				}
				count, err := state.estimate(ctx)
				if err != nil {
					state.logEstimateError(ctx, err)
					return chunk, true
				}
				if count == 0 {
					return chunk, true
				}
				updatedPayload, errSet := ojson.SetBytes(payload, "message.usage.input_tokens", count)
				if errSet != nil {
					state.logEstimateError(ctx, fmt.Errorf("set message_start usage: %w", errSet))
					return chunk, true
				}
				payloadStart := lineStart + payloadOffset
				payloadStop := lineStart + payloadEnd
				updated := make([]byte, 0, len(chunk)+len(updatedPayload)-len(payload))
				updated = append(updated, chunk[:payloadStart]...)
				updated = append(updated, updatedPayload...)
				updated = append(updated, chunk[payloadStop:]...)
				return updated, true
			}
		}

		if lineEnd == len(chunk) {
			break
		}
		lineStart = lineEnd + 1
	}
	return chunk, false
}

func (state *ClaudeInputTokenState) estimate(ctx context.Context) (int64, error) {
	select {
	case counted := <-state.counted:
		return counted.tokens, counted.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (state *ClaudeInputTokenState) logEstimateError(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return // The client is gone.
	}
	LogWithRequestID(ctx).WithFields(log.Fields{
		"upstream_format": state.upstreamFormat.String(),
		"response_format": state.responseFormat.String(),
	}).WithError(err).Warn("failed to estimate Claude input tokens")
}
