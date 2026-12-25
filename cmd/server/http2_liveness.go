package main

import (
	"net/http"
	"time"
)

// An HTTP/2 connection carries every request to one host, so one that the network
// dropped silently blocks all of them, and every retry, until the operating system
// gives up (about 16 minutes on Linux). After http2PingAfterSilence without a single
// frame the hub sends a PING, and it closes the connection when the answer takes
// longer than http2PingAnswerWithin. An upstream that is still thinking answers PINGs,
// so neither value limits how long it may stay silent.
const (
	http2PingAfterSilence = 15 * time.Second

	// The PING queues behind request bytes already in the socket buffer. On a slow
	// uplink, to a server that sends no frames during an upload, that takes a while:
	// measured healthy uploads were cut with 15s here at 1 Mbit/s, with 30s at
	// 0.5 Mbit/s and with 45s at 0.125 Mbit/s, and none with 60s.
	http2PingAnswerWithin = 60 * time.Second
)

// init runs before anything dials or clones http.DefaultTransport: the transport reads
// this once, on first use, and clones inherit it. It lives in the hub binary because the
// binary owns its process defaults; the SDK packages must not change them for programs
// that embed them.
func init() {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		enableHTTP2LivenessPings(transport)
	}
}

func enableHTTP2LivenessPings(transport *http.Transport) {
	if transport.HTTP2 == nil {
		transport.HTTP2 = &http.HTTP2Config{}
	}
	transport.HTTP2.SendPingTimeout = http2PingAfterSilence
	transport.HTTP2.PingTimeout = http2PingAnswerWithin
}
