package executor

import (
	"bytes"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/klauspost/compress/zstd"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	codexCompressedPathPrefix = "/backend-api/codex/responses"
	// codexCompressionPause is how long an endpoint that refused zstd gets plain requests.
	codexCompressionPause = time.Hour
	// codexMaxErrorBody bounds how much of a 400 is read to find out what it is about.
	codexMaxErrorBody = 64 << 10
)

var codexCompressionNow = time.Now

// codexRequestEncoders reuses encoders: a new one with default settings allocates 32 MB. The 1 MB
// window compresses real conversations as well as the default 8 MB one.
var codexRequestEncoders = sync.Pool{New: func() any {
	encoder, errNewWriter := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20), zstd.WithLowerEncoderMem(true))
	if errNewWriter != nil {
		log.Errorf("codex executor: create request encoder: %v", errNewWriter)
		return (*zstd.Encoder)(nil)
	}
	return encoder
}}

// codexCompressionRefusals remembers endpoints that refused a compressed request and then accepted
// the same one uncompressed. It belongs to one executor, so a config reload starts afresh. It only
// ever holds the few paths under codexCompressedPathPrefix.
type codexCompressionRefusals struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (r *codexCompressionRefusals) active(path string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return codexCompressionNow().Before(r.until[path])
}

func (r *codexCompressionRefusals) add(path string, status int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.until == nil {
		r.until = make(map[string]time.Time)
	}
	r.until[path] = codexCompressionNow().Add(codexCompressionPause)
	log.Warnf("codex executor: ChatGPT refused a zstd-compressed request to %s (status %d) but accepted it uncompressed; sending uncompressed for %v. To stop trying, set upstream.codex.upstream-request-compression: false", path, status, codexCompressionPause)
}

// compressRequest returns the body to put on the wire: zstd for ChatGPT logins on the default
// endpoint, body itself otherwise.
func (e *CodexExecutor) compressRequest(url string, body []byte, auth *cliproxyauth.Auth, useSIWC func() bool) []byte {
	if e.cfg == nil || !e.cfg.Codex.RequestCompressionEnabled() || auth == nil || codexAuthUsesAPIKey(auth) ||
		len(body) < e.cfg.Codex.RequestCompressionMinBytes() || useSIWC() {
		return body
	}
	parsedURL, errParse := neturl.Parse(url)
	if errParse != nil || !strings.EqualFold(parsedURL.Hostname(), "chatgpt.com") ||
		!strings.HasPrefix(parsedURL.Path, codexCompressedPathPrefix) || e.compressionRefused.active(parsedURL.Path) {
		return body
	}
	encoder, _ := codexRequestEncoders.Get().(*zstd.Encoder)
	if encoder == nil {
		return body
	}
	defer codexRequestEncoders.Put(encoder)
	if codexBodyIsDense(encoder, body) {
		return body
	}
	compressed := encoder.EncodeAll(body, make([]byte, 0, len(body)/2))
	if len(compressed) >= len(body) {
		return body
	}
	return compressed
}

// codexBodyIsDense samples a large body for content that hardly shrinks, which is base64 images.
// Compressing those takes longer than the few bytes it saves.
func codexBodyIsDense(encoder *zstd.Encoder, body []byte) bool {
	const samples, sampleSize = 16, 4 << 10
	if len(body) < 4*samples*sampleSize {
		return false
	}
	compressed := 0
	buffer := make([]byte, 0, 2*sampleSize)
	for i := range samples {
		start := i * (len(body) - sampleSize) / (samples - 1)
		compressed += len(encoder.EncodeAll(body[start:start+sampleSize], buffer))
	}
	return compressed > samples*sampleSize*3/4
}

// codexRefusalMayBeEncoding reports whether a rejected compressed request deserves an uncompressed
// try. A 400 that names something inside the request proves the provider could read it.
func codexRefusalMayBeEncoding(resp *http.Response, requestBody []byte) bool {
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	head, errRead := io.ReadAll(io.LimitReader(resp.Body, codexMaxErrorBody))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	if errRead != nil {
		return true
	}
	if _, _, known := codexStatusErrorClassification(resp.StatusCode, head); known {
		return false
	}
	param := ojson.GetBytes(head, "error.param").String()
	if end := strings.IndexAny(param, ".["); end >= 0 {
		param = param[:end]
	}
	return param == "" || !ojson.GetBytesNoCopy(requestBody, param).Exists()
}
