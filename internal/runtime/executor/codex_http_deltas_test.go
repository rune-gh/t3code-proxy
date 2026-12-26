package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

type deltaItem = map[string]any

// deltaProvider is a mock of the provider. It keeps the state of each connection like the real one and
// checks that every turn it runs has the conversation and settings of the full request.
type deltaProvider struct {
	t      *testing.T
	server *httptest.Server
	full   sync.Map // turn number -> the request as the client side made it
	answer func(turn string) []deltaItem
	// event, when set, handles a create that would run. It returns true when it answered or closed.
	event func(conn *websocket.Conn, turn string) bool

	mu       sync.Mutex
	runs     map[string]int // generations per turn
	deltas   int            // turns that uploaded less than the conversation and had no warmup
	warmups  int
	posts    int
	sockets  atomic.Int32
	dials    atomic.Int32
	mismatch int
}

func newDeltaProvider(t *testing.T) *deltaProvider {
	t.Helper()
	p := &deltaProvider{t: t, runs: map[string]int{}, answer: func(string) []deltaItem { return []deltaItem{deltaMessage("assistant", "output_text", "ok")} }}
	p.server = httptest.NewServer(p)
	t.Cleanup(p.server.Close)
	return p
}

func deltaMessage(role, kind, text string) deltaItem {
	return deltaItem{"type": "message", "role": role, "content": []any{deltaItem{"type": kind, "text": text}}}
}

func deltaJSON(v any) string {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		panic(errMarshal)
	}
	return string(raw)
}

// deltaVisible is what the model gets to see of an item. It is written apart from the code under
// test on purpose: it names the fields that count instead of removing the ones that do not.
func deltaVisible(item deltaItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v|%v|%v|", item["type"], item["role"], item["phase"])
	if parts, ok := item["content"].([]any); ok && item["type"] == "message" {
		for _, part := range parts {
			fmt.Fprintf(&b, "%v:%q,", part.(deltaItem)["type"], part.(deltaItem)["text"])
		}
	}
	for _, key := range []string{"encrypted_content", "name", "namespace", "call_id", "arguments", "input", "output"} {
		fmt.Fprintf(&b, "|%q", fmt.Sprint(item[key]))
	}
	return b.String()
}

func (p *deltaProvider) fail(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mismatch++; p.mismatch <= 5 {
		p.t.Errorf(format, args...)
	}
}

// check compares what the provider would run with the full request of that turn.
func (p *deltaProvider) check(message deltaItem, conversation []any) string {
	turn := fmt.Sprint(message["client_metadata"].(deltaItem)["turn"])
	stored, ok := p.full.Load(turn)
	if !ok {
		p.fail("turn %s is unknown", turn)
		return turn
	}
	var full deltaItem
	if errUnmarshal := json.Unmarshal(stored.([]byte), &full); errUnmarshal != nil {
		p.fail("turn %s: %v", turn, errUnmarshal)
		return turn
	}
	want := full["input"].([]any)
	same := len(want) == len(conversation)
	for i := 0; same && i < len(want); i++ {
		same = deltaVisible(want[i].(deltaItem)) == deltaVisible(conversation[i].(deltaItem))
	}
	if !same {
		p.fail("turn %s: the provider has\n%s\nbut the request was\n%s", turn, deltaJSON(conversation), deltaJSON(want))
	}
	for _, settings := range []deltaItem{message, full} {
		for _, key := range []string{"type", "input", "previous_response_id", "generate"} {
			delete(settings, key)
		}
	}
	if !reflect.DeepEqual(message, full) {
		p.fail("turn %s: settings %s, want %s", turn, deltaJSON(message), deltaJSON(full))
	}
	return turn
}

func (p *deltaProvider) run(turn string, output []deltaItem, id string, send func(string)) {
	send(`{"type":"response.created","response":{"id":"` + id + `"}}`)
	for i, item := range output {
		send(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, deltaJSON(item)))
	}
	send(`{"type":"response.completed","response":{"id":"` + id + `","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
}

func (p *deltaProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		body, _ := io.ReadAll(r.Body)
		var message deltaItem
		if errUnmarshal := json.Unmarshal(body, &message); errUnmarshal != nil {
			p.fail("HTTP body: %v", errUnmarshal)
			return
		}
		turn := p.check(message, message["input"].([]any))
		p.mu.Lock()
		p.runs[turn]++
		p.posts++
		p.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		p.run(turn, p.answer(turn), "resp-http-"+turn, func(event string) { _, _ = io.WriteString(w, "data: "+event+"\n\n") })
		return
	}
	p.dials.Add(1)
	conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if errUpgrade != nil {
		return
	}
	p.sockets.Add(1)
	defer p.sockets.Add(-1)
	defer func() { _ = conn.Close() }()
	held := map[string][]any{}
	send := func(event string) { _ = conn.WriteMessage(websocket.TextMessage, []byte(event)) }
	for count := 0; ; count++ {
		_, body, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		var message deltaItem
		if errUnmarshal := json.Unmarshal(body, &message); errUnmarshal != nil {
			p.fail("message: %v", errUnmarshal)
			return
		}
		conversation := message["input"].([]any)
		parent, chained := message["previous_response_id"].(string)
		if chained {
			before, ok := held[parent]
			if !ok {
				p.fail("unknown parent %q", parent)
				return
			}
			conversation = append(append([]any(nil), before...), conversation...)
		}
		id := fmt.Sprintf("resp-%d-%p", count, conn)
		held = map[string][]any{} // only the latest response of a connection can be continued
		if message["generate"] == false {
			p.check(message, conversation)
			p.mu.Lock()
			p.warmups++
			p.mu.Unlock()
			held[id] = conversation
			send(`{"type":"response.completed","response":{"id":"` + id + `","output":[]}}`)
			continue
		}
		sent := len(message["input"].([]any))
		turn := p.check(message, conversation)
		if p.event != nil && p.event(conn, turn) {
			continue
		}
		p.mu.Lock()
		p.runs[turn]++
		if chained && sent > 0 {
			p.deltas++
		}
		p.mu.Unlock()
		output := p.answer(turn)
		p.run(turn, output, id, send)
		for _, item := range output {
			var own deltaItem
			_ = json.Unmarshal([]byte(deltaJSON(item)), &own)
			conversation = append(conversation, own)
		}
		held[id] = conversation
	}
}

// deltaClient sends requests through the transport like CodexExecutor.ExecuteStream does.
type deltaClient struct {
	p      *deltaProvider
	exec   *CodexExecutor
	auth   *cliproxyauth.Auth
	next   *atomic.Int64
	close  func()
	header http.Header // of the last answer, for tests without parallel requests
}

func newDeltaClient(p *deltaProvider, login string) *deltaClient {
	auto := NewCodexAutoExecutor(&config.Config{})
	auto.wsExec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	closeAll := func() { auto.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID) }
	p.t.Cleanup(closeAll)
	return &deltaClient{p: p, close: closeAll, exec: auto.httpExec, next: &atomic.Int64{}, auth: &cliproxyauth.Auth{
		ID: login, Provider: "codex", Metadata: map[string]any{"access_token": "token", "websockets_http_clients": true},
	}}
}

// send returns the events of the answer, the HTTP status, and the error the executor would see.
func (c *deltaClient) send(ctx context.Context, settings deltaItem, input []any) (events []deltaItem, status int, turn string, err error) {
	turn = fmt.Sprint(c.next.Add(1))
	request := deltaItem{"client_metadata": deltaItem{"turn": turn}, "input": input}
	for key, value := range settings {
		request[key] = value
	}
	body := []byte(deltaJSON(request))
	c.p.full.Store(turn, body)
	client := c.exec.withDeltas(ctx, &http.Client{Transport: c.p.server.Client().Transport}, c.auth, "token", "gpt-test", c.p.server.URL+"/responses", false, body, cliproxyexecutor.Options{})
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, c.p.server.URL+"/responses", strings.NewReader(string(body)))
	if errRequest != nil {
		return nil, 0, turn, errRequest
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, 0, turn, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	if c.header != nil {
		c.header = resp.Header
	}
	raw, errRead := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(raw), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var event deltaItem
			if errUnmarshal := json.Unmarshal([]byte(data), &event); errUnmarshal != nil {
				return events, resp.StatusCode, turn, errUnmarshal
			}
			events = append(events, event)
		}
	}
	return events, resp.StatusCode, turn, errRead
}

func deltaOutput(events []deltaItem) (items []any) {
	for _, event := range events {
		if event["type"] == "response.output_item.done" {
			items = append(items, event["item"])
		}
	}
	return items
}

func deltaSettings(cacheKey string) deltaItem {
	return deltaItem{
		"model": "gpt-test", "store": false, "stream": true, "service_tier": "priority", "prompt_cache_key": cacheKey,
		"include": []any{"reasoning.encrypted_content"}, "reasoning": deltaItem{"effort": "high"},
		"tools": []any{deltaItem{"type": "function", "name": "shell"}},
	}
}

// deltaAnswer invents what a model may answer.
func deltaAnswer(r *rand.Rand) []deltaItem {
	text := func() string { return fmt.Sprintf("text %d <é\u2028\"\\ \n>", r.Int63()) }
	var out []deltaItem
	if r.Intn(4) > 0 {
		out = append(out, deltaItem{"type": "reasoning", "id": fmt.Sprintf("rs_%d", r.Int63()), "content": nil, "encrypted_content": fmt.Sprintf("enc-%d", r.Int63()), "summary": []any{deltaItem{"type": "summary_text", "text": text()}}})
	}
	if r.Intn(2) == 0 {
		message := deltaMessage("assistant", "output_text", text())
		message["id"], message["status"] = fmt.Sprintf("msg_%d", r.Int63()), "completed"
		message["phase"] = []string{"commentary", "final_answer"}[r.Intn(2)]
		part := message["content"].([]any)[0].(deltaItem)
		part["annotations"], part["logprobs"] = []any{}, []any{}
		if r.Intn(8) == 0 {
			part["annotations"] = []any{deltaItem{"type": "url_citation", "url": "https://example.com"}}
		}
		out = append(out, message)
	}
	for range r.Intn(3) {
		call := deltaItem{"type": "function_call", "id": fmt.Sprintf("fc_%d", r.Int63()), "status": "completed", "name": "shell", "call_id": fmt.Sprintf("call_%d", r.Int63()), "arguments": fmt.Sprintf(`{"n":%d}`, r.Int63())}
		if r.Intn(4) == 0 {
			call = deltaItem{"type": "custom_tool_call", "id": fmt.Sprintf("ctc_%d", r.Int63()), "status": "completed", "name": "exec", "namespace": "functions", "call_id": fmt.Sprintf("call_%d", r.Int63()), "input": text()}
		}
		out = append(out, call)
	}
	if r.Intn(30) == 0 {
		out = append(out, deltaItem{"type": "web_search_call", "id": "ws_1", "status": "completed"})
	}
	if len(out) == 0 {
		out = append(out, deltaMessage("assistant", "output_text", text()))
	}
	return out
}

// deltaEcho returns an answer the way a client sends it back. Each style loses what the translator of
// one real client loses.
func deltaEcho(style int, items []any) (echo []any) {
	for _, item := range items {
		var own deltaItem
		_ = json.Unmarshal([]byte(deltaJSON(item)), &own)
		if style > 0 { // OpenCode and Claude Code
			delete(own, "id")
			delete(own, "status")
			if parts, ok := own["content"].([]any); ok {
				for _, part := range parts {
					for _, key := range []string{"annotations", "logprobs"} {
						if list, okList := part.(deltaItem)[key].([]any); okList && len(list) == 0 {
							delete(part.(deltaItem), key)
						}
					}
				}
			}
		}
		if style > 1 { // Claude Code
			if own["type"] == "reasoning" {
				own["summary"] = []any{}
				delete(own, "content")
			}
			if own["phase"] == "final_answer" {
				delete(own, "phase")
			}
		}
		echo = append(echo, own)
	}
	return echo
}

// Over thousands of generated histories, what the provider holds plus what the hub uploads must be the
// full request, or the full request must go out. The mock provider checks every turn it is asked to run.
func TestCodexHTTPDeltasEqualTheFullRequest(t *testing.T) {
	const workers = 8
	histories := 2000
	if raceEnabled {
		histories = 200
	}
	p := newDeltaProvider(t)
	answers := sync.Map{}
	p.answer = func(turn string) []deltaItem {
		output, _ := answers.LoadOrStore(turn, deltaAnswer(rand.New(rand.NewSource(int64(len(turn))*1e9+time.Now().UnixNano()))))
		return output.([]deltaItem)
	}
	p.event = func(conn *websocket.Conn, turn string) bool {
		switch rand.Intn(60) {
		case 0:
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached"}}`))
			return true
		case 1:
			p.mu.Lock()
			p.runs[turn]++ // it runs, but nobody hears of it
			p.mu.Unlock()
			_ = conn.UnderlyingConn().Close()
			return true
		}
		return false
	}
	numbers := &atomic.Int64{}
	var turns, lost atomic.Int64
	var group sync.WaitGroup
	for worker := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			r := rand.New(rand.NewSource(int64(worker) + 1))
			for history := range histories / workers {
				client := newDeltaClient(p, "login") // with connections of its own, or the limit would apply
				client.exec.deltas.failures, client.next = nil, numbers
				style := r.Intn(3)
				settings := deltaSettings(fmt.Sprintf("conversation-%d-%d", worker, history))
				if r.Intn(10) == 0 {
					settings["prompt_cache_key"] = "shared" // sub-agents and Chat Completions clients
				}
				input := []any{deltaMessage("user", "input_text", fmt.Sprint("start ", r.Int63()))}
				for range 4 + r.Intn(3) {
					request := append([]any(nil), input...)
					switch r.Intn(14) {
					case 0: // edited earlier item
						request[r.Intn(len(request))] = deltaMessage("user", "input_text", fmt.Sprint("edited ", r.Int63()))
					case 1: // compaction
						request = []any{deltaMessage("user", "input_text", fmt.Sprint("summary ", r.Int63()))}
					case 2: // changed settings
						settings["tools"] = []any{deltaItem{"type": "function", "name": fmt.Sprint("shell", r.Intn(3))}}
					case 3:
						settings["reasoning"] = deltaItem{"effort": []string{"low", "high"}[r.Intn(2)]}
					case 4: // two items change places
						if len(request) > 1 {
							i := r.Intn(len(request) - 1)
							request[i], request[i+1] = request[i+1], request[i]
						}
					case 5: // reasoning is dropped
						kept := request[:0:0]
						for _, item := range request {
							if item.(deltaItem)["type"] != "reasoning" {
								kept = append(kept, item)
							}
						}
						if len(kept) > 0 {
							request = kept
						}
					case 6: // rewound
						request = request[:1+r.Intn(len(request))]
					}
					input = request
					copies := 1 + r.Intn(12)/11 // sometimes the same request twice at once
					results := make(chan []any, copies)
					for range copies {
						go func() {
							events, status, _, errSend := client.send(context.Background(), settings, request)
							turns.Add(1)
							if errSend != nil || status != http.StatusOK {
								lost.Add(1)
								results <- nil
								return
							}
							results <- deltaOutput(events)
						}()
					}
					var output []any
					for range copies {
						if one := <-results; one != nil {
							output = one
						}
					}
					if output != nil {
						input = append(append([]any(nil), input...), deltaEcho(style, output)...)
					}
					for range 1 + r.Intn(2) {
						input = append(input, deltaItem{"type": "function_call_output", "call_id": fmt.Sprint("call_", r.Int63()), "output": fmt.Sprint(r.Int63())})
					}
				}
				client.close()
			}
		}()
	}
	group.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	for turn, runs := range p.runs {
		if runs > 1 {
			t.Fatalf("turn %s ran %d times", turn, runs)
		}
	}
	total := int(turns.Load())
	t.Logf("%d turns: %d as deltas, %d warmups, %d over HTTP, %d lost", total, p.deltas, p.warmups, p.posts, lost.Load())
	if p.deltas < total/6 || lost.Load() == 0 {
		t.Fatalf("the test did not cover enough: %d of %d turns were deltas, %d were lost", p.deltas, total, lost.Load())
	}
}

func deltaLostError(err error) bool {
	var truncated cliproxyexecutor.StreamTruncatedError
	return errors.As(err, &truncated) && truncated.IsStreamTruncated()
}

// The hub may treat two forms of an item as the same only when the model cannot tell them apart.
func TestCodexDeltaMeaning(t *testing.T) {
	const reasoning = `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"content":null,"encrypted_content":"e"}`
	const message = `{"id":"m","type":"message","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"t"}]}`
	const call = `{"type":"function_call","name":"f","call_id":"c","arguments":"{\"a\":1}"}`
	for name, tc := range map[string]struct {
		held, echo string
		same       bool
	}{
		"key order, id and status":     {message, `{"content":[{"text":"t","type":"output_text","logprobs":[],"annotations":[]}],"phase":"final_answer","role":"assistant","type":"message"}`, true},
		"empty lists":                  {message, `{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"t"}]}`, true},
		"reasoning summary":            {reasoning, `{"type":"reasoning","summary":[],"encrypted_content":"e"}`, true},
		"escapes":                      {`{"type":"message","content":"\u00e9"}`, `{"type":"message","content":"é"}`, true},
		"other reasoning":              {reasoning, `{"type":"reasoning","summary":[],"encrypted_content":"f"}`, false},
		"reasoning without content":    {`{"type":"reasoning","summary":[{"text":"a"}]}`, `{"type":"reasoning","summary":[]}`, false},
		"readable reasoning":           {reasoning, `{"type":"reasoning","summary":[],"content":[{"text":"x"}],"encrypted_content":"e"}`, false},
		"phase":                        {message, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"t"}]}`, false},
		"text":                         {message, strings.Replace(message, `"t"}`, `"t "}`, 1), false},
		"citations":                    {strings.Replace(message, `"annotations":[]`, `"annotations":[{"url":"u"}]`, 1), message, false},
		"arguments with other spacing": {call, strings.Replace(call, `:1}`, `: 1}`, 1), false},
		"call id":                      {call, strings.Replace(call, `"c"`, `"d"`, 1), false},
		"numbers":                      {`{"type":"x","n":1}`, `{"type":"x","n":1.0}`, false},
		"large numbers":                {`{"type":"x","n":9007199254740993}`, `{"type":"x","n":9007199254740992}`, false},
		"invalid Unicode":              {`{"type":"x","t":"\ud800"}`, `{"type":"x","t":"\ud801"}`, false},
	} {
		if same := codexDeltaMeaning(tc.held) == codexDeltaMeaning(tc.echo); same != tc.same {
			t.Errorf("%s: same = %v, want %v", name, same, tc.same)
		}
	}
}

// converse sends one conversation of the given length and returns its items.
func (c *deltaClient) converse(t *testing.T, settings deltaItem, requests int) []any {
	t.Helper()
	input := []any{deltaMessage("user", "input_text", "start")}
	for i := range requests {
		events, status, _, errSend := c.send(context.Background(), settings, input)
		if errSend != nil || status != http.StatusOK {
			t.Errorf("request %d: status %d, %v", i+1, status, errSend)
			return input
		}
		input = append(append([]any(nil), input...), append(deltaOutput(events), deltaMessage("user", "input_text", fmt.Sprint("next ", i)))...)
	}
	return input
}

func (p *deltaProvider) counts() (posts, warmups, deltas, dials int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.posts, p.warmups, p.deltas, int(p.dials.Load())
}

// Over HTTP the provider reports quota in response headers, over a WebSocket in an event.
func TestCodexHTTPDeltasReportQuotaAsHeaders(t *testing.T) {
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	p.event = func(conn *websocket.Conn, _ string) bool {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":41,"window_minutes":300,"reset_at":1900000000}}}`))
		return false
	}
	client.header = http.Header{}
	client.converse(t, deltaSettings("a"), 2)
	if got := client.header.Get("X-Codex-Primary-Used-Percent"); got != "41" {
		t.Fatalf("used percent = %q in %v, want 41", got, client.header)
	}
}

func TestCodexHTTPDeltasStartWithTheSecondRequest(t *testing.T) {
	p := newDeltaProvider(t)
	newDeltaClient(p, "login").converse(t, deltaSettings("a"), 1)
	if posts, _, _, dials := p.counts(); posts != 1 || dials != 0 {
		t.Fatalf("a single question: %d HTTP requests, %d connections, want 1 and 0", posts, dials)
	}
	newDeltaClient(p, "login").converse(t, deltaSettings("b"), 6)
	if posts, warmups, deltas, dials := p.counts(); posts != 2 || warmups != 1 || deltas != 4 || dials != 1 {
		t.Fatalf("6 requests: %d over HTTP, %d warmups, %d deltas, %d connections, want 1 more, 1, 4 and 1", posts, warmups, deltas, dials)
	}
}

// The official client continues only while every setting stays the same, so the hub does too.
func TestCodexHTTPDeltasChangedSettingsSendEverything(t *testing.T) {
	changes := deltaItem{
		"model": "other", "service_tier": "default", "reasoning": deltaItem{"effort": "low"}, "prompt_cache_key": "other",
		"tools": []any{}, "instructions": "other", "text": deltaItem{"verbosity": "low"}, "include": []any{},
	}
	for key, value := range changes {
		p := newDeltaProvider(t)
		client := newDeltaClient(p, "login")
		input := client.converse(t, deltaSettings("a"), 4)
		settings := deltaSettings("a")
		settings[key] = value
		_, _, before, _ := p.counts()
		if _, status, _, errSend := client.send(context.Background(), settings, input); errSend != nil || status != http.StatusOK {
			t.Fatalf("%s: status %d, %v", key, status, errSend)
		}
		if _, _, after, _ := p.counts(); after != before {
			t.Errorf("%s changed, and the turn was still sent as a delta", key)
		}
	}
}

// A client that never sends its history back as the provider knows it must not pay for warmups forever.
func TestCodexHTTPDeltasGiveUpOnClientsThatNeverMatch(t *testing.T) {
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	for i := range 12 {
		input := []any{deltaMessage("user", "input_text", fmt.Sprint("another start ", i)), deltaMessage("user", "input_text", "go on")}
		if _, status, _, errSend := client.send(context.Background(), deltaSettings("a"), input); errSend != nil || status != http.StatusOK {
			t.Fatalf("status %d, %v", status, errSend)
		}
	}
	if posts, warmups, _, _ := p.counts(); warmups != codexDeltaMaxWarmups || posts != 12-codexDeltaMaxWarmups {
		t.Fatalf("%d warmups and %d HTTP requests, want %d and %d", warmups, posts, codexDeltaMaxWarmups, 12-codexDeltaMaxWarmups)
	}
}

// What happens to a turn that did not start, may have started, or was refused.
func TestCodexHTTPDeltasFailures(t *testing.T) {
	refuse := func(status int) func(*websocket.Conn) {
		return func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"error","status":%d,"error":{"type":"server_error","message":"m"}}`, status)))
		}
	}
	cut := func(conn *websocket.Conn) { _ = conn.UnderlyingConn().Close() }
	for name, tc := range map[string]struct {
		event      func(*websocket.Conn)
		status     int
		lost       bool
		posts      int // of the failed turn
		dropBefore bool
	}{
		"quota":                {event: refuse(429), status: 200, posts: 1},
		"parent unknown":       {event: refuse(400), status: 200, posts: 1},
		"provider error":       {event: refuse(500), status: 500},
		"cut before an answer": {event: cut, lost: true},
		"cut during an answer": {event: func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r"}}`))
			cut(conn)
		}, status: 200, lost: true},
		"cut between turns": {dropBefore: true, status: 200},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			client := newDeltaClient(p, "login")
			input := client.converse(t, deltaSettings("a"), 3)
			var sess *codexWebsocketSession
			for _, sess = range client.exec.deltas.store.sessions {
			}
			if tc.dropBefore {
				_ = sess.conn.UnderlyingConn().Close()
				<-sess.link.done
			}
			failed := false
			p.event = func(conn *websocket.Conn, _ string) bool {
				if tc.event == nil || failed {
					return false
				}
				failed = true
				tc.event(conn)
				return true
			}
			before, _, _, _ := p.counts()
			_, status, _, errSend := client.send(context.Background(), deltaSettings("a"), input)
			after, _, _, _ := p.counts()
			if status != tc.status || deltaLostError(errSend) != tc.lost || after-before != tc.posts {
				t.Fatalf("status %d, error %v, %d HTTP requests, want status %d, lost %v, %d requests", status, errSend, after-before, tc.status, tc.lost, tc.posts)
			}
			// The conversation goes on.
			if _, status, _, errNext := client.send(context.Background(), deltaSettings("a"), input); errNext != nil || status != http.StatusOK {
				t.Fatalf("next request: status %d, %v", status, errNext)
			}
		})
	}
}

// A proxy that answers pings and drops everything else must not hold a turn back for long, and only once.
func TestCodexHTTPDeltasUnansweredWarmupUsesHTTP(t *testing.T) {
	previous := codexWebsocketPrewarmTimeout
	codexWebsocketPrewarmTimeout = 100 * time.Millisecond
	t.Cleanup(func() { codexWebsocketPrewarmTimeout = previous })
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	inner := p.server.Config.Handler
	p.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			inner.ServeHTTP(w, r)
			return
		}
		p.dials.Add(1)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
		}
	})
	client.converse(t, deltaSettings("a"), 5)
	if posts, _, _, dials := p.counts(); posts != 5 || dials != 1 {
		t.Fatalf("%d HTTP requests and %d connections, want 5 and 1", posts, dials)
	}
}

func TestCodexHTTPDeltasLimitConnections(t *testing.T) {
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	for i := range codexDeltaPerLogin + 4 {
		client.converse(t, deltaSettings(fmt.Sprint("conversation-", i)), 3)
	}
	if open := p.sockets.Load(); open != codexDeltaPerLogin {
		t.Fatalf("%d connections to one login, want %d", open, codexDeltaPerLogin)
	}
	other := *client
	other.auth = &cliproxyauth.Auth{ID: "other", Provider: "codex", Metadata: client.auth.Metadata}
	other.converse(t, deltaSettings("a"), 3)
	if open := p.sockets.Load(); open != codexDeltaPerLogin+1 {
		t.Fatalf("%d connections, want one more for another login", open)
	}
	// A quiet conversation that has no connection has none to give up.
	store := client.exec.deltas.store
	store.mu.Lock()
	for _, sess := range store.sessions {
		if sess.delta.login == "login" && sess.conn == nil {
			sess.delta.used.Add(-int64(2 * codexDeltaMinQuiet))
		}
	}
	store.mu.Unlock()
	client.converse(t, deltaSettings("full"), 3)
	if open := p.sockets.Load(); open != codexDeltaPerLogin+1 {
		t.Fatalf("%d connections, want still %d", open, codexDeltaPerLogin+1)
	}
	// A conversation that has been quiet for a while gives its connection up.
	store.mu.Lock()
	for _, sess := range store.sessions {
		if sess.delta.login == "login" && sess.conn != nil {
			sess.delta.used.Add(-int64(2 * codexDeltaMinQuiet))
			break
		}
	}
	store.mu.Unlock()
	_, before, _, _ := p.counts()
	client.converse(t, deltaSettings("late"), 3)
	if _, after, _, _ := p.counts(); after != before+1 {
		t.Fatal("a quiet conversation did not make room")
	}
	// Forgotten conversations leave no connection and no memory behind.
	store.mu.Lock()
	for _, sess := range store.sessions {
		sess.delta.used.Add(-int64(2 * codexDeltaForget))
	}
	store.mu.Unlock()
	client.converse(t, deltaSettings("last"), 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.sessions) != 1 {
		t.Fatalf("%d conversations remembered, want 1", len(store.sessions))
	}
}

// Conversations that open at the same moment count for the limit too.
func TestCodexHTTPDeltasLimitHoldsForSimultaneousOpens(t *testing.T) {
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	var group sync.WaitGroup
	for i := range 2 * codexDeltaPerLogin {
		group.Add(1)
		go func() {
			defer group.Done()
			client.converse(t, deltaSettings(fmt.Sprint("conversation-", i)), 4)
		}()
	}
	group.Wait()
	if dials := p.dials.Load(); dials > codexDeltaPerLogin {
		t.Fatalf("%d connections to one login, want at most %d", dials, codexDeltaPerLogin)
	}
}

// A client that goes away ends the turn at the provider, as closing an HTTP request does.
func TestCodexHTTPDeltasClientGoneClosesTheConnection(t *testing.T) {
	p := newDeltaProvider(t)
	client := newDeltaClient(p, "login")
	input := client.converse(t, deltaSettings("a"), 3)
	started, ended := make(chan struct{}), make(chan struct{})
	p.event = func(conn *websocket.Conn, _ string) bool {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r"}}`))
		close(started)
		_, _, _ = conn.ReadMessage()
		close(ended)
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	if _, _, _, errSend := client.send(ctx, deltaSettings("a"), input); !errors.Is(errSend, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", errSend)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the provider still runs the turn")
	}
}

// Through the manager and the real executor: a turn that was lost after it had been sent must not run
// again, on this login or another one, whatever the client's format shows of the first events.
func TestCodexHTTPDeltasManagerNeverRepeatsALostTurn(t *testing.T) {
	for _, format := range []struct{ name, body, echo string }{
		{"openai-response", `{"model":"%s","stream":true,"prompt_cache_key":"k","input":[%s]}`, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`},
		{"openai", `{"model":"%s","stream":true,"prompt_cache_key":"k","messages":[%s]}`, `{"role":"assistant","content":"ok"}`},
		{"claude", `{"model":"%s","stream":true,"max_tokens":100,"metadata":{"user_id":"{\"session_id\":\"11111111-1111-4111-8111-111111111111\"}"},"messages":[%s]}`, `{"role":"assistant","content":"ok"}`},
	} {
		t.Run(format.name, func(t *testing.T) {
			var sent, posts, dials atomic.Int32
			var last atomic.Value
			var cut atomic.Bool
			const rateLimits = `{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":41,"window_minutes":300,"reset_at":1900000000}}}`
			answer := func(send func(string)) {
				send(`{"type":"response.created","response":{"id":"r"}}`)
				send(`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"ok"}`)
				send(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}}`)
				send(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					posts.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					answer(func(event string) { _, _ = io.WriteString(w, "data: "+event+"\n\n") })
					return
				}
				dials.Add(1)
				conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				for {
					_, body, errRead := conn.ReadMessage()
					if errRead != nil {
						return
					}
					send := func(event string) { _ = conn.WriteMessage(websocket.TextMessage, []byte(event)) }
					if strings.Contains(string(body), `"generate":false`) {
						send(`{"type":"response.completed","response":{"id":"w","output":[]}}`)
						continue
					}
					sent.Add(1)
					last.Store(string(body))
					if cut.Load() {
						send(`{"type":"response.created","response":{"id":"r"}}`)
						return
					}
					send(rateLimits)
					answer(send)
				}
			}))
			t.Cleanup(upstream.Close)
			previous := codexDefaultBaseURL
			codexDefaultBaseURL = upstream.URL
			t.Cleanup(func() { codexDefaultBaseURL = previous })

			cfg := &config.Config{RequestRetry: 3}
			cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"service_tier": "rule"}}}
			manager := cliproxyauth.NewManager(nil, cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.RoundRobinSelector{}), nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(3, time.Second, 0)
			executor := NewCodexAutoExecutor(cfg)
			executor.wsExec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			t.Cleanup(func() { executor.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID) })
			manager.RegisterExecutor(executor)
			model := "deltas-" + format.name
			for _, login := range []string{"a", "b"} {
				id := model + "-" + login
				if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{ID: id, Provider: "codex", Status: cliproxyauth.StatusActive, Metadata: map[string]any{
					"type": "codex", "access_token": "token", "account_id": login, "websockets_http_clients": true,
				}}); errRegister != nil {
					t.Fatal(errRegister)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			items := []string{`{"role":"user","content":"start"}`}
			request := func() error {
				payload := []byte(fmt.Sprintf(format.body, model, strings.Join(items, ",")))
				result, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model, Payload: payload}, cliproxyexecutor.Options{
					Stream: true, OriginalRequest: payload, SourceFormat: sdktranslator.FromString(format.name), ResponseFormat: sdktranslator.FromString(format.name),
					Headers: http.Header{"X-Session-Id": {"22222222-2222-4222-8222-222222222222"}},
				})
				if errStream != nil {
					return errStream
				}
				var errChunk error
				for chunk := range result.Chunks {
					if strings.Contains(string(chunk.Payload), "rate_limits") {
						t.Error("the client got a quota event that HTTP does not have")
					}
					if chunk.Err != nil {
						errChunk = chunk.Err
					}
				}
				return errChunk
			}
			for i := range 4 {
				if errRequest := request(); errRequest != nil {
					t.Fatal(errRequest)
				}
				items = append(items, format.echo, fmt.Sprintf(`{"role":"user","content":"next %d"}`, i))
			}
			if posts.Load() != 1 || sent.Load() != 3 || dials.Load() != 1 {
				t.Fatalf("%d HTTP requests, %d turns over %d connections, want 1, 3 and 1", posts.Load(), sent.Load(), dials.Load())
			}
			if body := last.Load().(string); strings.Count(body, `"service_tier":"rule"`) != 1 || !strings.Contains(body, `"store":false`) || strings.Contains(body, "start") || !strings.Contains(body, "next 2") {
				t.Fatalf("the delta lost a setting or repeats old items: %s", body)
			}
			cut.Store(true)
			if errRequest := request(); errRequest == nil {
				t.Fatalf("a lost turn ended without an error: %d HTTP requests, %d turns", posts.Load(), sent.Load())
			}
			if posts.Load() != 1 || sent.Load() != 4 {
				t.Fatalf("the lost turn was repeated: %d HTTP requests, %d turns", posts.Load(), sent.Load())
			}
			for _, auth := range manager.List() {
				if auth.Unavailable {
					t.Errorf("a lost connection made %s unavailable", auth.ID)
				}
			}
		})
	}
}
