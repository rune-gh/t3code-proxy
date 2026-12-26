package executor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

// linkFixture is a downstream websocket session whose upstream connections can go silent: they
// stay open and accept bytes, but nothing is read or answered anymore.
type linkFixture struct {
	t     *testing.T
	exec  *CodexWebsocketsExecutor
	auth  *cliproxyauth.Auth
	dials atomic.Int32
	pings atomic.Int32
	// silentFrom is the first connection that never answers, counted from 1.
	silentFrom atomic.Int32
	unanswered atomic.Bool // creates are received but not answered
	creates    chan string
	silence    chan struct{}
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	f := &linkFixture{t: t, creates: make(chan string, 8), silence: make(chan struct{}, 1)}
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dial := f.dials.Add(1)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		if from := f.silentFrom.Load(); from > 0 && dial >= from {
			<-ended
			return
		}
		pong := conn.PingHandler()
		conn.SetPingHandler(func(data string) error {
			f.pings.Add(1)
			select {
			case <-f.silence:
				<-ended
			default:
			}
			return pong(data)
		})
		for {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			f.creates <- string(body)
			if f.unanswered.Load() {
				continue
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1"}}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[]}}`))
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(ended) })
	f.exec = NewCodexWebsocketsExecutor(&config.Config{})
	f.exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	t.Cleanup(func() { f.exec.CloseExecutionSession("link") })
	f.auth = &cliproxyauth.Auth{ID: "auth-a", Provider: "codex", Attributes: map[string]string{"api_key": "k", "base_url": server.URL}}
	return f
}

func (f *linkFixture) turn(continuation bool) error {
	f.t.Helper()
	ctx, payload := cliproxyexecutor.WithDownstreamWebsocket(context.Background()), `{"model":"gpt-5.4","input":[]}`
	if continuation {
		ctx, payload = cliproxyexecutor.WithRequiredUpstreamWebsocket(ctx), `{"model":"gpt-5.4","previous_response_id":"resp-1","input":[]}`
	}
	result, errExecute := f.exec.ExecuteStream(ctx, f.auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(payload)}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "link"},
	})
	if errExecute != nil {
		return errExecute
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			return chunk.Err
		}
	}
	return nil
}

// goSilent makes the connection dead from its next ping on, and old enough to need that ping.
func (f *linkFixture) goSilent() {
	f.silence <- struct{}{}
	f.age()
}

func (f *linkFixture) age() {
	sess := f.exec.getOrCreateSession("link")
	sess.connMu.Lock()
	defer sess.connMu.Unlock()
	sess.link.heard.Store(time.Now().Add(-time.Minute).UnixNano())
}

func TestCodexWebsocketDeadLinkAsksForFullInputInsteadOfHanging(t *testing.T) {
	f := newLinkFixture(t)
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatal(errTurn)
	}
	f.goSilent()
	start := time.Now()
	errTurn := f.turn(true)
	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if !errors.As(errTurn, &turnErr) || !turnErr.FullContextRequired {
		t.Fatalf("continuation on a dead link = %v, want the client to resend its full input", errTurn)
	}
	if took := time.Since(start); took > codexWebsocketMaxProbe {
		t.Fatalf("the dead link was found after %v", took)
	}
	// The resent create works, on a new connection.
	if errFull := f.turn(false); errFull != nil {
		t.Fatal(errFull)
	}
	if got := len(f.creates); got != 2 {
		t.Fatalf("creates received upstream = %d, want 2", got)
	}
}

func TestCodexWebsocketDeadLinkReconnectsForFullInput(t *testing.T) {
	f := newLinkFixture(t)
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatal(errTurn)
	}
	f.goSilent()
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatalf("full create on a dead link = %v, want a reconnect", errTurn)
	}
	if got := f.dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}
}

// With response steering one stream owns the connection for all turns, so its writer checks the link.
func TestCodexWebsocketDeadLinkEndsSteeringStreamUnsent(t *testing.T) {
	f := newLinkFixture(t)
	f.exec.cfg.Codex.ResponseSteering = true
	input := make(chan cliproxyexecutor.WebsocketInput, 1)
	ctx := cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), input)
	result, errExecute := f.exec.ExecuteStream(ctx, f.auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":[]}`)}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "link"},
	})
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	var errStream error
	for chunk := range result.Chunks {
		if errStream = chunk.Err; errStream == nil && strings.Contains(string(chunk.Payload), "response.completed") {
			f.goSilent()
			input <- cliproxyexecutor.WebsocketInput{Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"resp-1","input":[]}`)}
		}
	}
	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if !errors.As(errStream, &turnErr) || !turnErr.NotSent {
		t.Fatalf("steering stream on a dead link ended with %v, want a create that was not sent", errStream)
	}
	if got := len(f.creates); got != 1 {
		t.Fatalf("creates received upstream = %d, want 1", got)
	}
}

// A network that accepts the handshake and then passes nothing on must not receive a create.
func TestCodexWebsocketMuteConnectionIsUnavailable(t *testing.T) {
	f := newLinkFixture(t)
	f.silentFrom.Store(1)
	for range 2 {
		if errTurn := f.turn(false); !cliproxyexecutor.UpstreamWebsocketUnavailable(errTurn) {
			t.Fatalf("create = %v, want the turn to go over HTTP", errTurn)
		}
	}
	if got := f.dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1: the account stays on HTTP for a while", got)
	}
	f.exec.CloseAuthExecutionSessions(f.auth.ID)
	f.silentFrom.Store(0)
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatalf("create after the account was replaced = %v", errTurn)
	}
}

func TestCodexWebsocketIdlePingsSaveTheRoundTrip(t *testing.T) {
	f := newLinkFixture(t)
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatal(errTurn)
	}
	link := f.exec.getOrCreateSession("link").link
	if got := f.pings.Load(); got != 1 {
		t.Fatalf("pings before the first create = %d, want 1", got)
	}
	// No ping while the link was heard from recently.
	if errTurn := f.turn(true); errTurn != nil {
		t.Fatal(errTurn)
	}
	if got := f.pings.Load(); got != 1 {
		t.Fatalf("pings before a create on a fresh link = %d, want 1", got)
	}
	f.age()
	select {
	case <-link.done:
		t.Fatal("connection ended")
	case <-link.answered: // left over from the turn
	}
	select {
	case <-link.answered:
	case <-time.After(5 * codexWebsocketPingEvery):
		t.Fatal("no ping was sent between turns")
	}
	if !link.fresh() {
		t.Fatal("the idle ping did not keep the link fresh")
	}
}

func TestCodexWebsocketLinkFreshnessUsesWallClock(t *testing.T) {
	link := newCodexWebsocketLink(nil)
	for _, tc := range []struct {
		age   time.Duration
		fresh bool
	}{{0, true}, {time.Second, true}, {2 * time.Second, false}, {-time.Hour, false}} {
		link.heard.Store(time.Now().Add(-tc.age).UnixNano())
		if got := link.fresh(); got != tc.fresh {
			t.Errorf("fresh() %v after the last frame = %v, want %v", tc.age, got, tc.fresh)
		}
	}
}

// Windows has its own numbers for a reset connection. A read deadline is the hub's own and no loss.
func TestCodexWebsocketTurnTransportErrorRecognizesResets(t *testing.T) {
	for err, lost := range map[error]bool{
		syscall.ECONNRESET: true, syscall.Errno(10053): true, syscall.Errno(10054): true,
		os.ErrDeadlineExceeded: false,
	} {
		wrapped := &net.OpError{Op: "read", Net: "tcp", Err: err}
		if got := cliproxyexecutor.IsUpstreamWebsocketTurnError(codexWebsocketTurnTransportError(wrapped)); got != lost {
			t.Errorf("%v (%d): lost = %v, want %v", err, err, got, lost)
		}
	}
}

// The limit must be on only while a create may be undelivered: a longer outage during an answer is
// survived today.
func TestCodexWebsocketDeliveryLimitEndsWithTheFirstAnswer(t *testing.T) {
	f := newLinkFixture(t)
	if errTurn := f.turn(false); errTurn != nil {
		t.Fatal(errTurn)
	}
	link := f.exec.getOrCreateSession("link").link
	if link.limited.Load() {
		t.Fatal("the delivery limit stayed on after the answer")
	}
	raw, errRaw := link.conn.UnderlyingConn().(syscall.Conn).SyscallConn()
	if errRaw != nil {
		t.Fatal(errRaw)
	}
	errControl := raw.Control(func(fd uintptr) {
		for _, limit := range []time.Duration{codexWebsocketDeliveryLimit, 0} {
			if errLimit := setUndeliveredLimit(fd, limit); errLimit != nil {
				t.Errorf("setUndeliveredLimit(%v): %v", limit, errLimit)
			}
		}
	})
	if errControl != nil {
		t.Fatal(errControl)
	}
}

// A user who stops a turn closes the connection from the hub's side. That says nothing about the
// network and must not move the account to HTTP.
func TestCodexWebsocketStoppedTurnsAreNoLosses(t *testing.T) {
	f := newLinkFixture(t)
	f.unanswered.Store(true)
	for range 3 {
		ended := make(chan error, 1)
		go func() { ended <- f.turn(false) }()
		select {
		case <-f.creates:
		case errTurn := <-ended:
			t.Fatalf("the turn did not use the websocket: %v", errTurn)
		}
		f.exec.CloseExecutionSession("link")
		<-ended
	}
	if f.exec.failures.active(f.auth.ID) {
		t.Fatal("stopped turns moved the account to HTTP")
	}
}
