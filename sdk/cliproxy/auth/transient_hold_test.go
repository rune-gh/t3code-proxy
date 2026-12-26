package auth

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	"golang.org/x/net/http2"
)

const transientHoldModel = "transient-hold-model"

// errStreamReset is what a request returns when the provider resets its HTTP/2 stream.
var errStreamReset error = http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal, Cause: errors.New("received from peer")}

type upstreamCall struct {
	auth string
	at   time.Duration
}

// flakyUpstream records every request that reaches the provider. fail decides the answer.
type flakyUpstream struct {
	schedulerTestExecutor
	start   time.Time
	latency time.Duration
	fail    func(auth string, at time.Duration) error
	mu      sync.Mutex
	calls   []upstreamCall
}

func (u *flakyUpstream) answer(ctx context.Context, auth *Auth) error {
	u.mu.Lock()
	at := time.Since(u.start)
	u.calls = append(u.calls, upstreamCall{auth.ID, at})
	errAnswer := u.fail(auth.ID, at)
	u.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if u.latency > 0 {
		advanceClock(u.latency)
	}
	return errAnswer
}

func (u *flakyUpstream) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{}`)}, u.answer(ctx, auth)
}

func (u *flakyUpstream) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return u.Execute(ctx, auth, req, opts)
}

func (u *flakyUpstream) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if errAnswer := u.answer(ctx, auth); errAnswer != nil {
		return nil, errAnswer
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(`{}`)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

// advanceClock waits on the virtual clock. Call it only inside synctest.Test.
func advanceClock(d time.Duration) { <-time.After(d) }

func setTransientCooldownForTest(t *testing.T, seconds int) {
	t.Helper()
	previous := transientErrorCooldownSeconds.Load()
	SetTransientErrorCooldownSeconds(seconds)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(previous) })
}

// newTransientHoldManager uses the retry settings config.example.yaml ships.
func newTransientHoldManager(t *testing.T, accounts int, upstream *flakyUpstream) *Manager {
	t.Helper()
	upstream.provider = "gemini"
	upstream.start = time.Now()
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetRetryConfig(3, 30*time.Second, 0)
	m.RegisterExecutor(upstream)
	for i := range accounts {
		id := fmt.Sprintf("transient-hold-%d", i)
		registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: transientHoldModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, errRegister := m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "gemini"}); errRegister != nil {
			t.Fatalf("Register: %v", errRegister)
		}
	}
	return m
}

var transientHoldRequests = map[string]func(m *Manager) error{
	"execute": func(m *Manager) error {
		_, err := m.Execute(context.Background(), []string{"gemini"}, cliproxyexecutor.Request{Model: transientHoldModel}, cliproxyexecutor.Options{})
		return err
	},
	"count": func(m *Manager) error {
		_, err := m.ExecuteCount(context.Background(), []string{"gemini"}, cliproxyexecutor.Request{Model: transientHoldModel}, cliproxyexecutor.Options{})
		return err
	},
	"stream": func(m *Manager) error {
		result, err := m.ExecuteStream(context.Background(), []string{"gemini"}, cliproxyexecutor.Request{Model: transientHoldModel}, cliproxyexecutor.Options{})
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	},
}

func TestOneTransientErrorDoesNotLockOutTheOnlyAccount(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	for name, send := range transientHoldRequests {
		for _, status := range []int{408, 500, 502, 503, 504, 520, 529} {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					upstream := &flakyUpstream{}
					upstream.fail = func(string, time.Duration) error {
						if len(upstream.calls) == 1 {
							return &Error{HTTPStatus: status, Message: "try again"}
						}
						return nil
					}
					m := newTransientHoldManager(t, 1, upstream)
					if errSend := send(m); statusCodeFromError(errSend) != status {
						t.Fatalf("first request = %v, want HTTP %d", errSend, status)
					}
					if len(upstream.calls) != 1 || time.Since(upstream.start) != 0 {
						t.Fatalf("the failed request was sent %d times and took %v, want once and no wait", len(upstream.calls), time.Since(upstream.start))
					}
					advanceClock(transientHoldSteps[0])
					if errSend := send(m); errSend != nil {
						t.Fatalf("request after the first hold = %v", errSend)
					}
				})
			})
		}
	}
}

func TestNewRequestWaitsForAShortTransientHold(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	synctest.Test(t, func(t *testing.T) {
		upstream := &flakyUpstream{}
		upstream.fail = func(string, time.Duration) error {
			if len(upstream.calls) == 1 {
				return &Error{HTTPStatus: 500, Message: "try again"}
			}
			return nil
		}
		m := newTransientHoldManager(t, 1, upstream)
		send := transientHoldRequests["execute"]
		if send(m) == nil {
			t.Fatal("first request succeeded")
		}
		if errSend := send(m); errSend != nil {
			t.Fatalf("request during the hold = %v", errSend)
		}
		if waited := time.Since(upstream.start); waited < transientHoldSteps[0] || waited > transientHoldSteps[0]*5/4 {
			t.Fatalf("request during the hold waited %v", waited)
		}
	})
}

// holdAfterFailure reports the hold one more failure starts, with ExecutionSeq as given.
func holdAfterFailure(m *Manager, seq uint64, result Result) time.Duration {
	result.AuthID, result.Provider, result.Model, result.ExecutionSeq = "transient-hold-0", "gemini", transientHoldModel, seq
	m.MarkResult(context.Background(), result)
	auth, _ := m.GetByID(result.AuthID)
	next := auth.ModelStates[transientHoldModel].NextRetryAfter
	if next.IsZero() {
		return 0
	}
	return time.Until(next)
}

func TestTransientHoldGrowsWhileErrorsRepeat(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	synctest.Test(t, func(t *testing.T) {
		m := newTransientHoldManager(t, 1, &flakyUpstream{})
		failure := Result{Error: &Error{HTTPStatus: 503}}
		var holds []time.Duration
		for range 5 {
			early := m.nextExecutionSeq()
			hold := holdAfterFailure(m, m.nextExecutionSeq(), failure)
			holds = append(holds, hold)
			advanceClock(hold + time.Millisecond)
			// A request that was already running when the hold began is the same incident.
			if again := holdAfterFailure(m, early, failure); again != hold {
				t.Fatalf("late error of an old request changed the hold from %v to %v", hold, again)
			}
			advanceClock(hold + time.Millisecond)
		}
		if want := []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, time.Minute, time.Minute}; !slices.Equal(holds, want) {
			t.Fatalf("holds = %v, want %v", holds, want)
		}
		if m.MarkResult(context.Background(), Result{AuthID: "transient-hold-0", Provider: "gemini", Model: transientHoldModel, Success: true, ExecutionSeq: m.nextExecutionSeq()}); holdAfterFailure(m, m.nextExecutionSeq(), failure) != 2*time.Second {
			t.Fatal("a success did not reset the hold")
		}
		advanceClock(3 * time.Second)
		if hold := holdAfterFailure(m, m.nextExecutionSeq(), failure); hold != 13*time.Second {
			t.Fatalf("second hold = %v", hold)
		}
		advanceClock(3 * time.Minute)
		if hold := holdAfterFailure(m, m.nextExecutionSeq(), failure); hold != 2*time.Second {
			t.Fatalf("hold after three quiet minutes = %v, want a new incident", hold)
		}
	})
	if steps := transientHoldSteps; steps[0]+steps[1]+steps[2] != transientErrorCooldown || steps[3] != transientErrorCooldown {
		t.Fatalf("steps %v recover later than one full hold", steps)
	}
}

func TestOtherHoldsKeepTheirLength(t *testing.T) {
	withQuotaCooldownEnabled(t)
	hint := 7 * time.Second
	for _, testCase := range []struct {
		name    string
		seconds int
		result  Result
		want    time.Duration
	}{
		{"fixed", 60, Result{Error: &Error{HTTPStatus: 503}}, time.Minute},
		{"fixed short", 5, Result{Error: &Error{HTTPStatus: 503}}, 5 * time.Second},
		{"off", -1, Result{Error: &Error{HTTPStatus: 503}}, 0},
		{"provider hint", 0, Result{Error: &Error{HTTPStatus: 503}, RetryAfter: &hint}, hint},
		{"forced", 0, Result{Error: &Error{HTTPStatus: 503, Code: ErrorCodeForceCooldown}}, time.Minute},
		{"no status, fixed", 60, Result{Error: &Error{Message: "stream error"}}, time.Minute},
		{"no status, off", -1, Result{Error: &Error{Message: "stream error"}}, 0},
		{"no status, classified", 0, Result{Error: &Error{Code: "some_code", Message: "refused"}}, time.Minute},
		{"no error", 0, Result{}, time.Minute},
		{"401", 0, Result{Error: &Error{HTTPStatus: 401}}, 30 * time.Minute},
		{"403 with a reason", 0, Result{Error: &Error{HTTPStatus: 403, Message: "account disabled"}}, 30 * time.Minute},
		{"429", 0, Result{Error: &Error{HTTPStatus: 429}}, time.Second},
		{"429 with hint", 0, Result{Error: &Error{HTTPStatus: 429}, RetryAfter: &hint}, minQuotaCooldownFloor},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			setTransientCooldownForTest(t, testCase.seconds)
			synctest.Test(t, func(t *testing.T) {
				m := newTransientHoldManager(t, 1, &flakyUpstream{})
				if hold := holdAfterFailure(m, m.nextExecutionSeq(), testCase.result); hold != testCase.want {
					t.Fatalf("hold = %v, want %v", hold, testCase.want)
				}
			})
		})
	}
}

// Some accounts failed a while ago and all of them fail now. The first send of a request may
// use an account whose short hold is over. After that the request may already have been
// processed, so every further send needs an account whose last error is a full hold old.
func TestSentRequestWaitsForTheFullTransientHold(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	random := rand.New(rand.NewPCG(1, 2))
	for trial := range 150 {
		const begin = time.Minute
		lastError := make(map[string]time.Duration)
		var failures []upstreamCall
		accounts := 1 + random.IntN(3)
		for i := range accounts {
			if at := time.Duration(random.IntN(70)) * time.Second; at < begin { // otherwise it never failed
				failures = append(failures, upstreamCall{fmt.Sprintf("transient-hold-%d", i), at})
			}
		}
		slices.SortFunc(failures, func(a, b upstreamCall) int { return int(a.at - b.at) })
		latency := time.Duration(random.IntN(4)) * 4 * time.Second
		maxCredentials := random.IntN(3)
		errDown := error(&Error{HTTPStatus: 503, Message: "down"})
		if trial%2 == 1 {
			errDown = errStreamReset
		}
		for name, send := range transientHoldRequests {
			synctest.Test(t, func(t *testing.T) {
				upstream := &flakyUpstream{latency: latency}
				upstream.fail = func(string, time.Duration) error { return errDown }
				m := newTransientHoldManager(t, accounts, upstream)
				m.SetRetryConfig(3, 30*time.Second, maxCredentials)
				for _, failure := range failures {
					advanceClock(failure.at - time.Since(upstream.start))
					m.MarkResult(context.Background(), Result{AuthID: failure.auth, Provider: "gemini", Model: transientHoldModel, Error: resultErrorFromError(errDown), ExecutionSeq: m.nextExecutionSeq()})
					lastError[failure.auth] = failure.at
				}
				advanceClock(begin - time.Since(upstream.start))
				if send(m) == nil {
					t.Fatal("request succeeded")
				}
				for i, call := range upstream.calls {
					if at, failed := lastError[call.auth]; i > 0 && failed && call.at < at+transientErrorCooldown {
						t.Fatalf("trial %d %s, earlier errors %v, latency %v, max credentials %d: sent again to an account that failed %v before: %v", trial, name, failures, latency, maxCredentials, call.at-at, upstream.calls)
					}
					lastError[call.auth] = call.at + latency
				}
			})
			clear(lastError)
		}
	}
}

func TestChangingTheTransientCooldownDropsTheFullHold(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, seconds := range []int{5, -1} {
		setTransientCooldownForTest(t, 0)
		synctest.Test(t, func(t *testing.T) {
			m := newTransientHoldManager(t, 1, &flakyUpstream{})
			failure := Result{Error: &Error{HTTPStatus: 503}}
			holdAfterFailure(m, m.nextExecutionSeq(), failure)
			advanceClock(3 * time.Second)
			SetTransientErrorCooldownSeconds(seconds)
			holdAfterFailure(m, m.nextExecutionSeq(), failure)
			auth, _ := m.GetByID("transient-hold-0")
			if full := fullTransientHold(auth, transientHoldModel, time.Now()); !full.IsZero() {
				t.Fatalf("cooldown %d: a sent request still sees a hold until %v", seconds, full)
			}
		})
	}
}

func TestSentAntigravityRequestStillSeesTheFullTransientHold(t *testing.T) {
	now := time.Now()
	auth := &Auth{ID: "a", Provider: "antigravity", ModelStates: map[string]*ModelState{"target": {
		Unavailable: true, NextRetryAfter: now.Add(-time.Second), transientHoldUntil: now.Add(50 * time.Second),
	}}}
	ctx := context.Background()
	if errTarget := CheckAntigravityTargetModel(ctx, auth, "target", now, false); errTarget != nil {
		t.Fatalf("new request = %v", errTarget)
	}
	attempted := map[string]struct{}{"a": {}}
	local := RejectAntigravityTarget(&Error{HTTPStatus: http.StatusTooManyRequests})
	if errTarget := CheckAntigravityTargetModel(withRequestSent(ctx, attempted, local), auth, "target", now, false); errTarget != nil {
		t.Fatalf("request the hub rejected itself = %v", errTarget)
	}
	if errTarget := CheckAntigravityTargetModel(withRequestSent(ctx, attempted, &Error{HTTPStatus: 500}), auth, "target", now, false); errTarget == nil {
		t.Fatal("a sent request was admitted again before the full hold ended")
	}
}

// Fifty clients ask again every five seconds while the provider is down for ten minutes.
func TestTransientOutageStaysBounded(t *testing.T) {
	withQuotaCooldownEnabled(t)
	const clients, outage = 50, 10 * time.Minute
	for _, testCase := range []struct {
		accounts int
		down     error
	}{{1, &Error{HTTPStatus: 503, Message: "down"}}, {2, &Error{HTTPStatus: 503, Message: "down"}}, {1, &Error{Message: "stream error"}}} {
		sends := func(seconds int) (count int) {
			setTransientCooldownForTest(t, seconds)
			synctest.Test(t, func(t *testing.T) {
				upstream := &flakyUpstream{latency: 10 * time.Second}
				upstream.fail = func(string, time.Duration) error { return testCase.down }
				m := newTransientHoldManager(t, testCase.accounts, upstream)
				var running sync.WaitGroup
				for client := range clients {
					running.Go(func() {
						advanceClock(time.Duration(client) * 5 * time.Second / clients)
						for time.Since(upstream.start) < outage {
							if transientHoldRequests["execute"](m) == nil {
								t.Error("request succeeded")
							}
							advanceClock(5 * time.Second)
						}
					})
				}
				running.Wait()
				count = len(upstream.calls)
			})
			return count
		}
		fixed, short := sends(60), sends(0)
		t.Logf("%v, %d accounts: %d upstream requests, %d with a fixed hold", testCase.down, testCase.accounts, short, fixed)
		if short > fixed*3/2 {
			t.Fatal("the short steps let too many requests through")
		}
	}
}
