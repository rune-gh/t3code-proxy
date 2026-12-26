package executor

import (
	"bytes"
	"context"
	"crypto/rand"

	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

const codexCompressionURL = "https://chatgpt.com/backend-api/codex/responses"

// codexCompressionUpstream answers through answer and records how each request arrived.
type codexCompressionUpstream struct {
	t         *testing.T
	encodings []string
	answer    func(encoding string) (*http.Response, error)
}

func codexAnswer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// send runs one request through the executor's own compression and retry code.
func (u *codexCompressionUpstream) send(executor *CodexExecutor, url string) (*http.Response, error) {
	u.t.Helper()
	req, body, errCache := executor.cacheHelper(u.t.Context(), sdktranslator.FormatOpenAIResponse, url, cliproxyexecutor.Request{}, codexCompressionPayload(), codexCompressionAuth())
	if errCache != nil {
		u.t.Fatal(errCache)
	}
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		encoding := r.Header.Get("Content-Encoding")
		u.encodings = append(u.encodings, encoding)
		wire := readCodexCompressionBody(u.t, r.Body)
		if encoding == "zstd" {
			wire = decodeCodexRequest(u.t, wire)
		}
		if !bytes.Equal(wire, body) {
			u.t.Error("the provider did not get the final payload")
		}
		return u.answer(encoding)
	})}
	return executor.doCodexRequest(client, req, body, func(*http.Request) {}, nil)
}

func (u *codexCompressionUpstream) want(when string, encodings ...string) {
	u.t.Helper()
	if strings.Join(u.encodings, ",") != strings.Join(encodings, ",") {
		u.t.Fatalf("%s: sent %q, want %q", when, u.encodings, encodings)
	}
	u.encodings = nil
}

func decodeCodexRequest(t *testing.T, wire []byte) []byte {
	t.Helper()
	decoder, errDecoder := zstd.NewReader(nil)
	if errDecoder != nil {
		t.Fatal(errDecoder)
	}
	defer decoder.Close()
	plain, errDecode := decoder.DecodeAll(wire, nil)
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	return plain
}

func TestCodexCompressionRemembersAProvenRefusal(t *testing.T) {
	now := time.Now()
	codexCompressionNow = func() time.Time { return now }
	t.Cleanup(func() { codexCompressionNow = time.Now })
	for _, status := range []int{http.StatusBadRequest, http.StatusUnsupportedMediaType} {
		upstream := &codexCompressionUpstream{t: t, answer: func(encoding string) (*http.Response, error) {
			if encoding == "zstd" {
				return codexAnswer(status, `{"detail":"Unsupported"}`), nil
			}
			return codexAnswer(http.StatusOK, "{}"), nil
		}}
		executor := NewCodexExecutor(&config.Config{})
		send := func(executor *CodexExecutor, url string) {
			t.Helper()
			if resp, errSend := upstream.send(executor, url); errSend != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("response %v, error %v", resp, errSend)
			}
		}
		send(executor, codexCompressionURL)
		upstream.want("first request", "zstd", "")
		for range 3 {
			send(executor, codexCompressionURL)
		}
		upstream.want("while remembered", "", "", "")
		send(executor, codexCompressionURL+"/compact")
		upstream.want("another endpoint", "zstd", "")
		send(NewCodexExecutor(&config.Config{}), codexCompressionURL)
		upstream.want("after a config reload", "zstd", "")
		now = now.Add(codexCompressionPause + time.Second)
		send(executor, codexCompressionURL)
		upstream.want("after the pause", "zstd", "")
	}
}

// A 400 about the request itself is sent once, reaches the caller unchanged, and proves nothing
// against compression.
func TestCodexCompressionIgnoresOtherBadRequests(t *testing.T) {
	for name, tt := range map[string]struct {
		body  string
		sends int
	}{
		"names a field":           {`{"error":{"type":"invalid_request_error","param":"input[0].content","message":"Invalid value"}}`, 1},
		"context too long":        {`{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long"}}`, 1},
		"stale reasoning":         {`{"error":{"code":"invalid_encrypted_content","message":"could not be verified"}}`, 1},
		"names no known field":    {`{"error":{"param":"content-encoding","message":"Unsupported"}}`, 2},
		"says nothing":            {`{"detail":"Bad Request"}`, 2},
		"not JSON":                {`<html>400</html>`, 2},
		"long, says nothing":      {strings.Repeat("x", codexMaxErrorBody*2), 2},
		"long, but names a field": {`{"error":{"param":"input","message":"` + strings.Repeat("y", codexMaxErrorBody*2) + `"}}`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			upstream := &codexCompressionUpstream{t: t, answer: func(string) (*http.Response, error) { return codexAnswer(http.StatusBadRequest, tt.body), nil }}
			executor := NewCodexExecutor(&config.Config{})
			for range 2 { // the second request shows that the first changed nothing
				resp, errSend := upstream.send(executor, codexCompressionURL)
				if errSend != nil {
					t.Fatal(errSend)
				}
				if got := readCodexCompressionBody(t, resp.Body); resp.StatusCode != http.StatusBadRequest || string(got) != tt.body {
					t.Fatalf("status %d with %d bytes, want the provider's own 400 with %d", resp.StatusCode, len(got), len(tt.body))
				}
				upstream.want("request", []string{"zstd", ""}[:tt.sends]...)
			}
		})
	}
}

// Only a 400 or 415, which say the request was not accepted, may be followed by a second one.
func TestCodexCompressionNeverRepeatsAStartedRequest(t *testing.T) {
	broken := func() *http.Response {
		resp := codexAnswer(http.StatusOK, "")
		resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("data: {\"type\":\"response.created\"}\n\n"), errReader{}))
		return resp
	}
	for name, answer := range map[string]func(string) (*http.Response, error){
		"connection lost after sending": func(string) (*http.Response, error) { return nil, errors.New("connection reset") },
		"stream breaks off":             func(string) (*http.Response, error) { return broken(), nil },
		"401":                           func(string) (*http.Response, error) { return codexAnswer(401, "{}"), nil },
		"413":                           func(string) (*http.Response, error) { return codexAnswer(413, "{}"), nil },
		"429":                           func(string) (*http.Response, error) { return codexAnswer(429, "{}"), nil },
		"500":                           func(string) (*http.Response, error) { return codexAnswer(500, "{}"), nil },
		"503":                           func(string) (*http.Response, error) { return codexAnswer(503, "{}"), nil },
	} {
		t.Run(name, func(t *testing.T) {
			upstream := &codexCompressionUpstream{t: t, answer: answer}
			executor := NewCodexExecutor(&config.Config{})
			for range 2 {
				if resp, errSend := upstream.send(executor, codexCompressionURL); errSend == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
				}
				upstream.want("request", "zstd")
			}
		})
	}
	t.Run("plain retry fails too", func(t *testing.T) {
		upstream := &codexCompressionUpstream{t: t, answer: func(encoding string) (*http.Response, error) {
			if encoding == "zstd" {
				return codexAnswer(http.StatusUnsupportedMediaType, ""), nil
			}
			return codexAnswer(http.StatusInternalServerError, ""), nil
		}}
		executor := NewCodexExecutor(&config.Config{})
		for range 2 {
			if resp, errSend := upstream.send(executor, codexCompressionURL); errSend != nil || resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("response %v, error %v", resp, errSend)
			}
			upstream.want("request", "zstd", "")
		}
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestCodexCompressionReusesEncoders(t *testing.T) {
	executor, auth := NewCodexExecutor(&config.Config{}), codexCompressionAuth()
	body := []byte(`{"input":"` + strings.Repeat("a line of tool output, 0123456789\\n", 2000) + `"}`)
	noSIWC := func() bool { return false }
	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() {
			for range 20 {
				if wire := executor.compressRequest(codexCompressionURL, body, auth, noSIWC); len(wire) >= len(body) || !bytes.Equal(decodeCodexRequest(t, wire), body) {
					t.Error("concurrent requests mixed up their bodies")
				}
			}
		})
	}
	wait.Wait()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const requests = 50
	for range requests {
		executor.compressRequest(codexCompressionURL, body, auth, noSIWC)
	}
	runtime.ReadMemStats(&after)
	// A new default encoder allocates 32 MB each time. The race detector empties pools at random.
	if perRequest := (after.TotalAlloc - before.TotalAlloc) / requests; perRequest > 8<<20 {
		t.Fatalf("%d KB allocated per request for a %d KB body", perRequest>>10, len(body)>>10)
	}
}

func TestCodexCompressionSkipsImageHeavyBodies(t *testing.T) {
	random := make([]byte, 900<<10)
	if _, errRead := rand.Read(random); errRead != nil {
		t.Fatal(errRead)
	}
	image := base64.StdEncoding.EncodeToString(random)
	text := strings.Repeat("func handle(ctx context.Context) error { return nil } // tool output\\n", 8000)
	executor := NewCodexExecutor(&config.Config{})
	for name, tt := range map[string]struct {
		input      string
		compressed bool
	}{
		"images":                 {input: image},
		"mostly images":          {input: text[:100<<10] + image},
		"text with one image":    {input: text + image[:300<<10] + text, compressed: true},
		"small image, not worth": {input: image[:4<<10]},
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"input":"` + tt.input + `"}`)
			wire := executor.compressRequest(codexCompressionURL, body, codexCompressionAuth(), func() bool { return false })
			if got := !bytes.Equal(wire, body); got != tt.compressed {
				t.Fatalf("compressed = %v (%d of %d bytes), want %v", got, len(wire), len(body), tt.compressed)
			}
		})
	}
}

// The request log, the trace archive and payload rules work on the finished JSON. Compression comes
// after all of them, so what they record is the same with it on and off.
func TestCodexCompressionIsInvisibleToTheRequestLog(t *testing.T) {
	logged := map[bool]string{}
	for _, enabled := range []bool{true, false} {
		var wire []byte
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			wire = readCodexCompressionBody(t, r.Body)
			if got := r.Header.Get("Content-Encoding") == "zstd"; got != enabled {
				t.Errorf("compressed = %v, want %v", got, enabled)
			}
			if enabled {
				wire = decodeCodexRequest(t, wire)
			}
			return codexAnswer(http.StatusOK, "data: "+codexCompletedEventBody+"\n\n"), nil
		})
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx := context.WithValue(context.WithValue(t.Context(), "cliproxy.roundtripper", transport), "gin", ginCtx)
		cfg := &config.Config{}
		cfg.RequestLog = true
		cfg.Codex.UpstreamRequestCompression = &enabled
		cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"audit.-1": "once"}}}
		result, errStream := NewCodexExecutor(cfg).ExecuteStream(ctx, codexCompressionAuth(),
			cliproxyexecutor.Request{Model: "gpt-5.4", Payload: codexCompressionPayload()},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true})
		if errStream != nil {
			t.Fatal(errStream)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		record, _ := ginCtx.Get("API_REQUEST")
		text, _ := record.([]byte)
		_, body, found := strings.Cut(string(text), "Body:\n")
		if !found || strings.TrimSpace(body) != string(wire) || !strings.Contains(body, `"audit":["once"]`) {
			t.Fatalf("compression %v: the log does not hold what the provider read:\n%.300s", enabled, text)
		}
		logged[enabled] = body
	}
	if logged[true] != logged[false] {
		t.Fatal("the logged request depends on compression")
	}
}
