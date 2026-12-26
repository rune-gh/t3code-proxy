package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/interfaces"
	"github.com/rune-oai/t3code-proxy/internal/logging"
	"github.com/rune-oai/t3code-proxy/internal/logging/logtest"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	"github.com/rune-oai/t3code-proxy/sdk/api/handlers"
)

// However a request ends, its spool files must be closed and removed. Windows keeps a file that
// is still open when its removal is tried.
func TestRequestLogFilesAreGoneHoweverTheRequestEnds(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stream := func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		c.Writer.WriteHeaderNow()
		_, _ = c.Writer.WriteString("data: event\n\n")
	}
	upstreamFailure := func(c *gin.Context) {
		handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil).WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("upstream failed")})
	}
	ends := map[string]struct {
		end      func(c *gin.Context, cancel context.CancelFunc)
		wantLogs int // with request-log off, where only failures are logged
	}{
		"plain answer":     {func(c *gin.Context, _ context.CancelFunc) { c.String(http.StatusOK, "ok") }, 0},
		"stream":           {func(c *gin.Context, _ context.CancelFunc) { stream(c) }, 0},
		"client gone":      {func(c *gin.Context, cancel context.CancelFunc) { stream(c); cancel() }, 0},
		"client gone soon": {func(_ *gin.Context, cancel context.CancelFunc) { cancel() }, 0},
		"upstream error":   {func(c *gin.Context, _ context.CancelFunc) { upstreamFailure(c) }, 1},
		"panic":            {func(*gin.Context, context.CancelFunc) { panic("boom") }, 1},
		"panic in stream":  {func(c *gin.Context, _ context.CancelFunc) { stream(c); panic("boom") }, 1},
		"abort in stream":  {func(c *gin.Context, _ context.CancelFunc) { stream(c); panic(http.ErrAbortHandler) }, 0},
	}
	for name, tc := range ends {
		for _, mode := range []string{"full log", "errors only", "home"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				dir := t.TempDir()
				cfg := &config.Config{}
				cfg.RequestLog = mode != "errors only"
				logger := logging.NewFileRequestLogger(cfg.RequestLog, dir, "", 10)
				logger.SetHomeEnabled(mode == "home")
				router := gin.New()
				router.Use(gin.CustomRecovery(func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
				router.Use(RequestLoggingMiddleware(logger))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				router.POST("/v1/messages", func(c *gin.Context) {
					if _, errRead := c.GetRawData(); errRead != nil {
						t.Error(errRead)
					}
					call := context.WithValue(c.Request.Context(), "gin", c)
					helps.RecordAPIRequest(call, cfg, helps.UpstreamRequestLog{URL: "https://example.invalid", Method: http.MethodPost, Body: []byte("{}")})
					helps.AppendAPIResponseChunk(call, cfg, []byte("data: upstream"))
					helps.AppendAPIWebsocketResponse(call, cfg, []byte("{}"))
					tc.end(c, cancel)
				})
				body := `{"stream":true,"text":"` + strings.Repeat("x", 2<<20) + `"}` // large enough to spool with request-log off
				request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
				request.Header.Set("Content-Type", "application/json")
				func() {
					defer func() { _ = recover() }()
					router.ServeHTTP(httptest.NewRecorder(), request)
				}()
				logtest.RequireFinished(t, dir)
				logs, _ := filepath.Glob(filepath.Join(dir, "*.log"))
				want := map[string]int{"full log": 1, "errors only": tc.wantLogs, "home": 0}[mode]
				if len(logs) != want {
					t.Errorf("%d finished logs, want %d", len(logs), want)
				}
			})
		}
	}
}
