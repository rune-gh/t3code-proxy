package executor

import (
	"testing"

	"github.com/gorilla/websocket"
)

// Upstream heartbeats renew the read deadline only while a turn is in flight;
// a completed-idle session must stay subject to the bounded idle cleanup.
func TestCodexWebsocketSessionHasActiveTurnTracksInFlightResponse(t *testing.T) {
	sess := &codexWebsocketSession{}
	conn := &websocket.Conn{}
	other := &websocket.Conn{}

	if sess.hasActiveTurn(conn) {
		t.Fatal("hasActiveTurn() = true before activation, want false")
	}

	ch := sess.activate(conn)
	if ch == nil {
		t.Fatal("activate() returned nil channel")
	}
	if !sess.hasActiveTurn(conn) {
		t.Fatal("hasActiveTurn() = false after activation, want true")
	}
	if sess.hasActiveTurn(other) {
		t.Fatal("hasActiveTurn(other conn) = true, want false")
	}

	sess.activeMu.Lock()
	sess.activeResponseID = "resp-1"
	sess.activeResponseTerminal = true
	sess.activeMu.Unlock()
	if sess.hasActiveTurn(conn) {
		t.Fatal("hasActiveTurn() = true after terminal response, want false")
	}

	sess.activeMu.Lock()
	sess.activeResponseTerminal = false
	sess.activeMu.Unlock()
	sess.clearActive(conn, ch)
	if sess.hasActiveTurn(conn) {
		t.Fatal("hasActiveTurn() = true after clearActive, want false")
	}

	var nilSess *codexWebsocketSession
	if nilSess.hasActiveTurn(conn) {
		t.Fatal("nil session hasActiveTurn() = true, want false")
	}
}

func TestExtendCodexWebsocketReadDeadlineToleratesMissingConn(t *testing.T) {
	extendCodexWebsocketReadDeadline(nil)
	extendCodexWebsocketReadDeadline(&websocket.Conn{})
}
