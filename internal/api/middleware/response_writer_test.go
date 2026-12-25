package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rune-oai/t3code-proxy/internal/clienterror"
	"github.com/rune-oai/t3code-proxy/internal/interfaces"
	"github.com/rune-oai/t3code-proxy/internal/logging"
)

func TestExtractRequestBodyPrefersOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{
		requestInfo: &RequestInfo{Body: []byte("original-body")},
	}

	body := wrapper.extractRequestBody(c)
	if string(body) != "original-body" {
		t.Fatalf("request body = %q, want %q", string(body), "original-body")
	}

	c.Set(requestBodyOverrideContextKey, []byte("override-body"))
	body = wrapper.extractRequestBody(c)
	if string(body) != "override-body" {
		t.Fatalf("request body = %q, want %q", string(body), "override-body")
	}
}

func TestExtractRequestBodySupportsStringOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{body: &bytes.Buffer{}}
	c.Set(requestBodyOverrideContextKey, "override-as-string")

	body := wrapper.extractRequestBody(c)
	if string(body) != "override-as-string" {
		t.Fatalf("request body = %q, want %q", string(body), "override-as-string")
	}
}

func TestExtractResponseBodyPrefersOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{body: &bytes.Buffer{}}
	wrapper.body.WriteString("original-response")

	body := wrapper.extractResponseBody(c)
	if string(body) != "original-response" {
		t.Fatalf("response body = %q, want %q", string(body), "original-response")
	}

	c.Set(responseBodyOverrideContextKey, []byte("override-response"))
	body = wrapper.extractResponseBody(c)
	if string(body) != "override-response" {
		t.Fatalf("response body = %q, want %q", string(body), "override-response")
	}

	body[0] = 'X'
	if got := wrapper.extractResponseBody(c); string(got) != "override-response" {
		t.Fatalf("response override should be cloned, got %q", string(got))
	}
}

func TestExtractResponseBodySupportsStringOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{}
	c.Set(responseBodyOverrideContextKey, "override-response-as-string")

	body := wrapper.extractResponseBody(c)
	if string(body) != "override-response-as-string" {
		t.Fatalf("response body = %q, want %q", string(body), "override-response-as-string")
	}
}

func TestExtractBodyOverrideClonesBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	override := []byte("body-override")
	c.Set(requestBodyOverrideContextKey, override)

	body := extractBodyOverride(c, requestBodyOverrideContextKey)
	if !bytes.Equal(body, override) {
		t.Fatalf("body override = %q, want %q", string(body), string(override))
	}

	body[0] = 'X'
	if !bytes.Equal(override, []byte("body-override")) {
		t.Fatalf("override mutated: %q", string(override))
	}
}

func TestExtractWebsocketTimelineUsesOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{}
	if got := wrapper.extractWebsocketTimeline(c); got != nil {
		t.Fatalf("expected nil websocket timeline, got %q", string(got))
	}

	c.Set(websocketTimelineOverrideContextKey, []byte("timeline"))
	body := wrapper.extractWebsocketTimeline(c)
	if string(body) != "timeline" {
		t.Fatalf("websocket timeline = %q, want %q", string(body), "timeline")
	}
}

func TestFinalizeStreamingWritesAPIWebsocketTimeline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	streamWriter := &testStreamingLogWriter{}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         &testRequestLogger{enabled: true},
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			Headers:   map[string][]string{"Content-Type": {"application/json"}},
			RequestID: "req-1",
			Timestamp: time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC),
		},
		isStreaming:  true,
		streamWriter: streamWriter,
	}

	c.Set("API_WEBSOCKET_TIMELINE", []byte("Timestamp: 2026-04-01T12:00:00Z\nEvent: api.websocket.request\n{}"))

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if string(streamWriter.apiWebsocketTimeline) != "Timestamp: 2026-04-01T12:00:00Z\nEvent: api.websocket.request\n{}" {
		t.Fatalf("stream writer websocket timeline = %q", string(streamWriter.apiWebsocketTimeline))
	}
	if !streamWriter.closed {
		t.Fatal("expected stream writer to be closed")
	}
}

type testRequestLogger struct {
	enabled bool
}

func (l *testRequestLogger) LogRequest(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, []byte, []byte, []byte, []*interfaces.ErrorMessage, string, time.Time, time.Time) error {
	return nil
}

func (l *testRequestLogger) LogStreamingRequest(string, string, map[string][]string, []byte, string) (logging.StreamingLogWriter, error) {
	return &testStreamingLogWriter{}, nil
}

func (l *testRequestLogger) IsEnabled() bool {
	return l.enabled
}

type testStreamingLogWriter struct {
	apiWebsocketTimeline []byte
	apiResponseErrors    []*interfaces.ErrorMessage
	closed               bool
}

func (w *testStreamingLogWriter) WriteChunkAsync([]byte) {}

func (w *testStreamingLogWriter) WriteStatus(int, map[string][]string) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIRequest([]byte) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIResponse([]byte) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIWebsocketTimeline(apiWebsocketTimeline []byte) error {
	w.apiWebsocketTimeline = bytes.Clone(apiWebsocketTimeline)
	return nil
}

func (w *testStreamingLogWriter) WriteAPIResponseErrors(errors []*interfaces.ErrorMessage) error {
	w.apiResponseErrors = append([]*interfaces.ErrorMessage(nil), errors...)
	return nil
}

func (w *testStreamingLogWriter) SetFirstChunkTimestamp(time.Time) {}

func (w *testStreamingLogWriter) Close() error {
	w.closed = true
	return nil
}

func TestHasActionableError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name       string
		statusCode int
		ctx        context.Context
		apiErrors  []*interfaces.ErrorMessage
		want       bool
	}{
		{
			name:       "200 ok without errors",
			statusCode: http.StatusOK,
			want:       false,
		},
		{
			name:       "499 client closed request",
			statusCode: clienterror.StatusClientClosedRequest,
			want:       false,
		},
		{
			name:       "499 with context canceled api error",
			statusCode: clienterror.StatusClientClosedRequest,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: clienterror.StatusClientClosedRequest, Error: context.Canceled}},
			want:       false,
		},
		{
			name:       "200 with canceled context",
			statusCode: http.StatusOK,
			ctx:        canceledCtx,
			want:       false,
		},
		{
			name:       "0 with canceled context",
			statusCode: 0,
			ctx:        canceledCtx,
			want:       false,
		},
		{
			name:       "400 bad request",
			statusCode: http.StatusBadRequest,
			want:       true,
		},
		{
			name:       "429 rate limit",
			statusCode: http.StatusTooManyRequests,
			want:       true,
		},
		{
			name:       "500 internal server error",
			statusCode: http.StatusInternalServerError,
			want:       true,
		},
		{
			name:       "503 with canceled context",
			statusCode: http.StatusServiceUnavailable,
			ctx:        canceledCtx,
			want:       true,
		},
		{
			name:       "200 with actionable upstream api error",
			statusCode: http.StatusOK,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: http.StatusBadGateway, Error: errors.New("upstream failed")}},
			want:       true,
		},
		{
			name:       "200 with non-actionable cancellation api error",
			statusCode: http.StatusOK,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: 0, Error: fmt.Errorf("read: %w", context.Canceled)}},
			want:       false,
		},
		{
			name:       "404 unrouted without api errors",
			statusCode: http.StatusNotFound,
			want:       false,
		},
		{
			name:       "404 with actionable upstream api error",
			statusCode: http.StatusNotFound,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: http.StatusNotFound, Error: errors.New("upstream 404")}},
			want:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			if tc.ctx != nil {
				req = req.WithContext(tc.ctx)
			}
			c.Request = req

			got := hasActionableError(c, tc.statusCode, tc.apiErrors)
			if got != tc.want {
				t.Fatalf("hasActionableError(status=%d, errors=%v) = %t, want %t", tc.statusCode, tc.apiErrors, got, tc.want)
			}
		})
	}
}

type recordingRequestLogger struct {
	loggedCalls     []int
	apiResponses    [][]byte
	responseHeaders map[string][]string
	enabled         bool
}

func (l *recordingRequestLogger) LogRequest(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	l.loggedCalls = append(l.loggedCalls, statusCode)
	l.apiResponses = append(l.apiResponses, bytes.Clone(apiResponse))
	return nil
}

func (l *recordingRequestLogger) LogStreamingRequest(string, string, map[string][]string, []byte, string) (logging.StreamingLogWriter, error) {
	return &testStreamingLogWriter{}, nil
}

func (l *recordingRequestLogger) IsEnabled() bool {
	return l.enabled
}

func (l *recordingRequestLogger) LogRequestWithOptions(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, force bool, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	if force || l.enabled {
		l.loggedCalls = append(l.loggedCalls, statusCode)
		l.apiResponses = append(l.apiResponses, bytes.Clone(apiResponse))
		l.responseHeaders = responseHeaders
	}
	return nil
}

type stubDeferredAPIResponse struct {
	section []byte
	renders int
}

func (s *stubDeferredAPIResponse) HasPayload() bool {
	return s != nil && len(s.section) > 0
}

func (s *stubDeferredAPIResponse) RenderAPIResponse() []byte {
	if s == nil {
		return nil
	}
	s.renders++
	return s.section
}

func TestFinalizeForceLogUsesDeferredAPIResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("error log uses deferred upstream response instead of fallback proxy error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		stub := &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\nTimestamp: 2026-11-11T00:45:05Z\n\nStatus: 502\n\nBody:\nupstream-error-body\n"),
		}
		c.Set(logging.DeferredAPIResponseContextKey, stub)
		c.Set("API_RESPONSE", []byte(`{"error":{"message":"proxy synthesized error"}}`))

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusBadGateway,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.apiResponses) != 1 {
			t.Fatalf("logged apiResponses = %d, want 1", len(logger.apiResponses))
		}
		got := string(logger.apiResponses[0])
		if !strings.Contains(got, "upstream-error-body") {
			t.Fatalf("logged API response missing upstream body:\n%s", got)
		}
		if strings.Contains(got, "proxy synthesized error") {
			t.Fatalf("logged API response should not include proxy synthesized fallback JSON:\n%s", got)
		}
	})

	t.Run("local error without upstream attempt preserves fallback API_RESPONSE", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(logging.DeferredAPIResponseContextKey, &stubDeferredAPIResponse{})
		c.Set("API_RESPONSE", []byte(`{"error":{"message":"local cooldown"}}`))

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusTooManyRequests,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.apiResponses) != 1 || !strings.Contains(string(logger.apiResponses[0]), "local cooldown") {
			t.Fatalf("logged API response = %q, want fallback local error", logger.apiResponses)
		}
	})

	t.Run("successful request neither logs nor renders deferred response", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		stub := &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\n\nBody:\nupstream-ok\n"),
		}
		c.Set(logging.DeferredAPIResponseContextKey, stub)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusOK,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.loggedCalls) != 0 || stub.renders != 0 {
			t.Fatalf("loggedCalls=%d renders=%d, want 0 and 0", len(logger.loggedCalls), stub.renders)
		}
	})
}

func TestFinalizeExcludes499FromForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     clienterror.StatusClientClosedRequest,
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			RequestID: "req-499",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 0 {
		t.Fatalf("expected 0 logged calls for 499 cancellation, got %d: %v", len(logger.loggedCalls), logger.loggedCalls)
	}
}

func TestFinalizeIncludes500InForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     http.StatusInternalServerError,
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			RequestID: "req-500",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusInternalServerError {
		t.Fatalf("expected 1 logged call for 500 status, got: %v", logger.loggedCalls)
	}
}

func TestFinalizeExcludesUnrouted404FromForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     http.StatusNotFound,
		requestInfo: &RequestInfo{
			URL:       "/v1/files",
			Method:    "POST",
			RequestID: "req-404",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 0 {
		t.Fatalf("expected 0 logged calls for unrouted 404, got %d: %v", len(logger.loggedCalls), logger.loggedCalls)
	}
}

func TestFinalizeLogsUnrouted404WhenUpstreamEvidenceOrPanicExists(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("deferred api request recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)
		c.Set(logging.DeferredAPIRequestContextKey, []logging.DeferredAPIRequest{
			func() []byte { return []byte("=== API REQUEST 1 ===\n") },
		})

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when deferred API request exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("deferred api response recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)
		c.Set(logging.DeferredAPIResponseContextKey, &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\n"),
		})

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when deferred API response exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("file body source with payload recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

		source, errSource := logging.NewFileBodySourceInDir(t.TempDir(), "api-request")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() { _ = source.Cleanup() }()
		part, errPart := source.CreatePart("req")
		if errPart != nil {
			t.Fatalf("CreatePart: %v", errPart)
		}
		if _, errWrite := part.WriteString("upstream request payload"); errWrite != nil {
			t.Fatalf("WriteString: %v", errWrite)
		}
		if errClose := part.Close(); errClose != nil {
			t.Fatalf("Close: %v", errClose)
		}
		c.Set(logging.APIRequestSourceContextKey, source)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when file body source payload exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("panicked handler on 404 still logs", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			panicked:       true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when panicked=true, got: %v", logger.loggedCalls)
		}
	})
}

// headerCommitWriter adds a header while committing, like the trace and body-tracking writers.
type headerCommitWriter struct {
	gin.ResponseWriter
}

func (w *headerCommitWriter) Write(data []byte) (int, error) {
	if !w.Written() {
		w.Header().Set("X-Commit", "inner")
	}
	return w.ResponseWriter.Write(data)
}

func TestErrorLogKeepsResponseHeadersAcrossCommitOrders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name    string
		handler func(c *gin.Context)
		want    map[string]string
	}{
		{
			name: "implicit commit by first write",
			handler: func(c *gin.Context) {
				c.Header("X-Early", "a")
				_, _ = c.Writer.Write([]byte("one"))
				_, _ = c.Writer.WriteString("two")
			},
			want: map[string]string{"X-Early": "a", "X-Commit": "inner"},
		},
		{
			name: "header added after explicit status",
			handler: func(c *gin.Context) {
				c.Header("X-Early", "a")
				c.Writer.WriteHeader(http.StatusOK)
				c.Header("X-Early", "b")
				c.Header("X-Staged", "c")
				_, _ = c.Writer.WriteString("one")
			},
			want: map[string]string{"X-Early": "b", "X-Staged": "c"},
		},
		{
			name: "flush before first write",
			handler: func(c *gin.Context) {
				c.Header("X-Early", "a")
				c.Writer.Flush()
				_, _ = c.Writer.Write([]byte("one"))
			},
			want: map[string]string{"X-Early": "a"},
		},
		{
			name: "informational response before final headers",
			handler: func(c *gin.Context) {
				c.Header("Link", "</a>")
				c.Writer.WriteHeader(http.StatusEarlyHints)
				c.Writer.WriteHeaderNow()
				c.Header("X-Final", "b")
				_, _ = c.Writer.Write([]byte("one"))
			},
			want: map[string]string{"Link": "</a>", "X-Final": "b"},
		},
		{
			name: "trailer set after the body",
			handler: func(c *gin.Context) {
				c.Header("Trailer", "X-Trailer")
				_, _ = c.Writer.Write([]byte("one"))
				_, _ = c.Writer.Write([]byte("two"))
				c.Header("X-Trailer", "sum")
			},
			want: map[string]string{"Trailer": "X-Trailer", "X-Trailer": "sum"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger := &recordingRequestLogger{}
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Writer = &headerCommitWriter{ResponseWriter: c.Writer} })
			router.Use(RequestLoggingMiddleware(logger))
			router.POST("/v1/messages", func(c *gin.Context) {
				c.Set("API_RESPONSE_ERROR", []*interfaces.ErrorMessage{{StatusCode: http.StatusBadGateway, Error: errors.New("upstream failed")}})
				tc.handler(c)
			})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil))

			if len(logger.loggedCalls) != 1 {
				t.Fatalf("logged calls = %v, want one error log", logger.loggedCalls)
			}
			for key, want := range tc.want {
				if got := http.Header(logger.responseHeaders).Get(key); got != want {
					t.Errorf("logged header %s = %q, want %q (all: %v)", key, got, want, logger.responseHeaders)
				}
			}
		})
	}
}

type discardHTTPWriter struct{ header http.Header }

func (w *discardHTTPWriter) Header() http.Header               { return w.header }
func (w *discardHTTPWriter) WriteHeader(int)                   {}
func (w *discardHTTPWriter) Write(p []byte) (int, error)       { return len(p), nil }
func (w *discardHTTPWriter) WriteString(s string) (int, error) { return len(s), nil }

func TestStreamWritesAfterCommitDoNotCopyHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(&discardHTTPWriter{header: http.Header{}})
	wrapper := NewResponseWriterWrapper(c.Writer, &recordingRequestLogger{}, &RequestInfo{})
	wrapper.logOnErrorOnly = true
	wrapper.ginContext = c
	wrapper.Header().Set("Content-Type", "text/event-stream")
	wrapper.WriteHeader(http.StatusOK)

	chunk := []byte("data: {}\n\n")
	_, _ = wrapper.Write(chunk)
	if allocs := testing.AllocsPerRun(100, func() {
		_, _ = wrapper.Write(chunk)
		_, _ = wrapper.WriteString("data: {}\n\n")
	}); allocs != 0 {
		t.Fatalf("allocations per committed write pair = %v, want 0", allocs)
	}
}
