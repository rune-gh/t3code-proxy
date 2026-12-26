package auth

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	quickHold    = 2 * time.Second
	longHold     = 30 * time.Minute
	longNotFound = 12 * time.Hour
)

func TestRefusalBodiesDecideTheFirstHold(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	hint := 7 * time.Second
	for _, testCase := range []struct {
		name    string
		status  int
		code    string
		message string
		hint    *time.Duration
		want    time.Duration
	}{
		// The body only repeats the status.
		{"blank 404", 404, "", "", nil, quickHold},
		{"Codex 404", 404, "", `{"detail":"Not Found"}`, nil, quickHold},
		{"Antigravity 404", 404, "", `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`, nil, quickHold},
		{"HTML 404", 404, "", "<html><title>404 Not Found</title></html>", nil, quickHold},
		{"typed 404", 404, "not_found", `{"error":{"type":"not_found_error","message":"Not Found"}}`, nil, quickHold},
		{"blank 403", 403, "", "", nil, quickHold},
		{"Claude 403", 403, "", `{"error":{"type":"forbidden","message":"Request not allowed"}}`, nil, quickHold},
		{"typed Claude 403", 403, "", `{"type":"error","error":{"type":"permission_error","message":"Forbidden"},"request_id":"req_abc"}`, nil, quickHold},
		{"Google 403", 403, "", `{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED"}}`, nil, quickHold},
		{"HTML 403", 403, "", "<html><head><title>403 Forbidden</title></head><body>nginx</body></html>", nil, quickHold},
		{"blank 402", 402, "", "", nil, quickHold},
		{"plain 402", 402, "", `{"error":{"message":"Payment Required","code":402}}`, nil, quickHold},

		// The body names the model.
		{"model code", 404, "", `{"error":{"code":"model_not_found","message":"Not Found"}}`, nil, longNotFound},
		{"Claude model", 404, "", `{"type":"error","error":{"type":"not_found_error","message":"model: claude-missing"}}`, nil, longNotFound},
		{"Gemini model", 404, "", `{"error":{"code":404,"message":"models/gemini-missing is not found for API version v1beta","status":"NOT_FOUND"}}`, nil, longNotFound},
		{"only the ID", 404, "", `{"detail":"` + transientHoldModel + ` not found"}`, nil, longNotFound},

		// The body gives a reason.
		{"xAI account", 403, "", `{"code":"permission_denied","error":"model access is not allowed for this account"}`, nil, longHold},
		{"xAI blocked", 403, "", `{"code":"permission-denied","error":"Request blocked."}`, nil, longHold},
		{"Claude organization", 403, "", `{"type":"error","error":{"type":"permission_error","message":"Your organization has disabled Claude subscription access for Claude Code"}}`, nil, longHold},
		{"Claude scope", 403, "", `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement"}}`, nil, longHold},
		{"OpenAI country", 403, "", `{"error":{"code":"unsupported_country_region_territory","message":"Country, region, or territory not supported","type":"request_forbidden"}}`, nil, longHold},
		{"OpenAI deactivated", 403, "", `{"error":{"code":"account_deactivated","message":"Forbidden"}}`, nil, longHold},
		{"Codex workspace", 402, "", `{"detail":{"code":"deactivated_workspace"}}`, nil, longHold},
		{"Google verification", 403, "", `{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED","details":[{"reason":"VALIDATION_REQUIRED"}]}}`, nil, longHold},
		{"Devin", 403, "", "devin upstream error (permission_denied): your team has no access", nil, longHold},
		{"DeepSeek balance", 402, "", `{"error":{"message":"Insufficient Balance","type":"unknown_error","code":"invalid_request_error"}}`, nil, longHold},
		{"OpenRouter credits", 402, "", `{"error":{"code":402,"message":"Insufficient credits. Add more using https://openrouter.ai/settings/credits"}}`, nil, longHold},
		{"Mistral limit", 402, "", `{"object":"error","message":"You have reached your monthly limit","type":"billing"}`, nil, longHold},
		{"reason in the code", 403, "account_disabled", "", nil, longHold},
		{"unknown wording", 403, "", "computer says no", nil, longHold},
		{"block page", 403, "", "<html><title>Access denied by your network</title></html>", nil, longHold},

		// Rules of their own.
		{"401", 401, "", "", nil, longHold},
		{"Meta 404 hint", 404, "", `{"error":{"message":"Not Found"}}`, &hint, hint},
		{"forced", 403, ErrorCodeForceCooldown, "", nil, longHold},
		{"forced 404", 404, ErrorCodeForceCooldown, "", nil, longNotFound},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newTransientHoldManager(t, 1, &flakyUpstream{})
				failure := Result{RetryAfter: testCase.hint, Error: &Error{HTTPStatus: testCase.status, Code: testCase.code, Message: testCase.message}}
				if hold := holdAfterFailure(m, m.nextExecutionSeq(), failure); hold != testCase.want {
					t.Fatalf("hold = %v, want %v", hold, testCase.want)
				}
			})
		})
	}
}

func TestRefusalHoldSteps(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, testCase := range []struct {
		status int
		want   []time.Duration
	}{
		{404, []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, time.Minute, 5 * time.Minute, 5 * time.Minute}},
		{403, []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, longHold, longHold, longHold}},
		{402, []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, longHold, longHold, longHold}},
	} {
		// The setting for transient errors has no say here.
		for _, seconds := range []int{0, 60, -1} {
			t.Run(fmt.Sprintf("%d setting %d", testCase.status, seconds), func(t *testing.T) {
				setTransientCooldownForTest(t, seconds)
				synctest.Test(t, func(t *testing.T) {
					m := newTransientHoldManager(t, 1, &flakyUpstream{})
					failure := Result{Error: &Error{HTTPStatus: testCase.status}}
					var holds []time.Duration
					for range testCase.want {
						running := []uint64{m.nextExecutionSeq(), m.nextExecutionSeq(), m.nextExecutionSeq()}
						hold := holdAfterFailure(m, m.nextExecutionSeq(), failure)
						for _, seq := range running { // sent before the hold, so the same step
							if again := holdAfterFailure(m, seq, failure); again != hold {
								t.Fatalf("a request that was already running changed the hold from %v to %v", hold, again)
							}
						}
						holds = append(holds, hold)
						advanceClock(hold + time.Hour) // quiet time does not start over
					}
					if !slices.Equal(holds, testCase.want) {
						t.Fatalf("holds = %v, want %v", holds, testCase.want)
					}
					m.MarkResult(context.Background(), Result{AuthID: "transient-hold-0", Provider: "gemini", Model: transientHoldModel, Success: true, ExecutionSeq: m.nextExecutionSeq()})
					if hold := holdAfterFailure(m, m.nextExecutionSeq(), failure); hold != quickHold {
						t.Fatalf("hold after a success = %v", hold)
					}
				})
			})
		}
	}
}

func TestDisabledCoolingHasNoRefusalHold(t *testing.T) {
	withQuotaCooldownEnabled(t)
	quotaCooldownDisabled.Store(true)
	synctest.Test(t, func(t *testing.T) {
		m := newTransientHoldManager(t, 1, &flakyUpstream{})
		for _, status := range []int{402, 403, 404} {
			if hold := holdAfterFailure(m, m.nextExecutionSeq(), Result{Error: &Error{HTTPStatus: status}}); hold != 0 {
				t.Fatalf("%d: hold = %v", status, hold)
			}
		}
	})
}

func TestOneUnexplainedRefusalDoesNotLockOutThePool(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	for name, send := range transientHoldRequests {
		for _, status := range []int{402, 403, 404} {
			for _, accounts := range []int{1, 8} {
				if name == "count" && status == 404 {
					continue // a 404 for the count endpoint never holds an account
				}
				t.Run(fmt.Sprintf("%s %d %d", name, status, accounts), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						upstream := &flakyUpstream{}
						upstream.fail = func(_ string, at time.Duration) error {
							if at < time.Second {
								return &Error{HTTPStatus: status}
							}
							return nil
						}
						m := newTransientHoldManager(t, accounts, upstream)
						if errSend := send(m); statusCodeFromError(errSend) != status {
							t.Fatalf("first request = %v, want HTTP %d", errSend, status)
						}
						if len(upstream.calls) != accounts || time.Since(upstream.start) != 0 {
							t.Fatalf("the refused request made %d calls and took %v", len(upstream.calls), time.Since(upstream.start))
						}
						advanceClock(quickHold)
						if errSend := send(m); errSend != nil {
							t.Fatalf("request after the first hold = %v", errSend)
						}
					})
				})
			}
		}
	}
}

// After a request has reached one account, its next send must not use an account whose short
// hold is over but whose full hold is not.
func TestSentRequestSkipsRefusedAccounts(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	random := rand.New(rand.NewPCG(3, 4))
	for trial := range 60 {
		status := []int{402, 403, 404}[trial%3]
		accounts := 2 + random.IntN(4)
		wait := time.Duration(2+random.IntN(600)) * time.Second
		for name, send := range transientHoldRequests {
			if name == "count" && status == 404 {
				continue
			}
			synctest.Test(t, func(t *testing.T) {
				upstream := &flakyUpstream{}
				upstream.fail = func(string, time.Duration) error { return &Error{HTTPStatus: status} }
				m := newTransientHoldManager(t, accounts, upstream)
				_ = send(m)
				advanceClock(wait)
				before := len(upstream.calls)
				_ = send(m)
				if calls := len(upstream.calls) - before; calls != 1 {
					t.Fatalf("%s %d: %d calls for one request %v after all %d accounts were refused", name, status, calls, wait, accounts)
				}
			})
		}
	}
}

// One request a second while the whole provider answers 404 for 40 minutes.
func TestNotFoundOutageStaysBounded(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	const outage = 40 * time.Minute
	for _, accounts := range []int{1, 8} {
		synctest.Test(t, func(t *testing.T) {
			upstream := &flakyUpstream{}
			upstream.fail = func(_ string, at time.Duration) error {
				if at < outage {
					return &Error{HTTPStatus: 404, Message: `{"detail":"Not Found"}`}
				}
				return nil
			}
			m := newTransientHoldManager(t, accounts, upstream)
			perMinute := make([]int, int(outage/time.Minute))
			for at := time.Duration(0); at < outage; at += time.Second {
				advanceClock(at - time.Since(upstream.start))
				before := len(upstream.calls)
				if transientHoldRequests["execute"](m) == nil {
					t.Fatal("request succeeded during the outage")
				}
				calls := len(upstream.calls) - before
				if at > 0 && calls > 1 {
					t.Fatalf("%d accounts: one request made %d calls after %v", accounts, calls, at)
				}
				perMinute[int(at/time.Minute)] += calls
			}
			advanceClock(outage - time.Since(upstream.start))
			for transientHoldRequests["execute"](m) != nil {
				advanceClock(time.Second)
			}
			back := time.Since(upstream.start) - outage
			t.Logf("%d accounts: %d calls, per minute %v, back after %v", accounts, len(upstream.calls)-1, perMinute, back)
			if back > unnamedNotFoundHoldMax {
				t.Fatalf("%d accounts: back after %v", accounts, back)
			}
		})
	}
}

func TestSavedTwelveHourHoldDoesNotSurviveTheUpdate(t *testing.T) {
	withQuotaCooldownEnabled(t)
	now := time.Now()
	notFound := &Error{HTTPStatus: 404, Message: `{"detail":"Not Found"}`}
	named := &Error{HTTPStatus: 404, Message: `{"error":{"message":"model: missing"}}`}
	saved := func(model string, err *Error, age, left time.Duration) CooldownStateRecord {
		return CooldownStateRecord{Provider: "gemini", AuthID: "saved-hold", Model: model, NextRetryAfter: now.Add(left), LastError: err, UpdatedAt: now.Add(-age), ForceCooldownEvaluated: true}
	}
	quota := saved("wrapped", nil, time.Hour, 11*time.Hour)
	quota.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(2 * time.Hour)}
	quota.CredentialQuotaPropagated = true
	quota.IndependentState = &ModelState{Unavailable: true, Status: StatusError, NextRetryAfter: now.Add(11 * time.Hour), LastError: notFound, UpdatedAt: now.Add(-time.Hour)}
	for _, testCase := range []struct {
		name   string
		record CooldownStateRecord
		want   time.Duration
	}{
		{"old 404", saved("m", notFound, time.Hour, 11*time.Hour), 0},
		{"fresh 404", saved("m", notFound, time.Minute, 11*time.Hour), 4 * time.Minute},
		{"short 404", saved("m", notFound, time.Second, time.Second), time.Second},
		{"404 for the model", saved("m", named, time.Hour, 11*time.Hour), 11 * time.Hour},
		{"403", saved("m", &Error{HTTPStatus: 403}, time.Minute, 29*time.Minute), 29 * time.Minute},
		{"404 below a quota", quota, 2 * time.Hour},
		{"whole account", saved("", notFound, time.Hour, 11*time.Hour), 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			if _, errRegister := m.Register(WithSkipPersist(context.Background()), &Auth{ID: "saved-hold", Provider: "gemini"}); errRegister != nil {
				t.Fatalf("Register: %v", errRegister)
			}
			m.mu.Lock()
			restored := m.restoreCooldownRecordLocked(testCase.record, now)
			next := m.auths["saved-hold"].NextRetryAfter
			if state := m.auths["saved-hold"].ModelStates[testCase.record.Model]; state != nil {
				next = state.NextRetryAfter
			}
			m.mu.Unlock()
			if restored != (testCase.want > 0) || (restored && !next.Equal(now.Add(testCase.want))) {
				t.Fatalf("restored = %v, next try in %v, want %v", restored, next.Sub(now), testCase.want)
			}
		})
	}
}

func TestRefusalHoldIsLoggedOnce(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	hook := setupTestLoggerHook(t)
	lines := func() (found []string) {
		for _, entry := range hook.AllEntries() {
			if strings.HasPrefix(entry.Message, "account on hold:") {
				found = append(found, entry.Message)
			}
		}
		return found
	}
	synctest.Test(t, func(t *testing.T) {
		m := newTransientHoldManager(t, 1, &flakyUpstream{})
		failure := Result{Error: &Error{HTTPStatus: 402, Message: "secret body of someone@example.invalid"}}
		running := m.nextExecutionSeq()
		holdAfterFailure(m, m.nextExecutionSeq(), failure)
		holdAfterFailure(m, running, failure)
		for range 5 {
			_ = transientHoldRequests["execute"](m)
		}
		want := fmt.Sprintf("account on hold: provider=gemini model=%s status=402 next_try=%s", transientHoldModel, time.Now().Add(longHold).Format(time.RFC3339))
		if got := lines(); !slices.Equal(got, []string{want}) {
			t.Fatalf("log = %q, want one line %q", got, want)
		}
		advanceClock(longHold + time.Second)
		holdAfterFailure(m, m.nextExecutionSeq(), failure)
		holdAfterFailure(m, m.nextExecutionSeq(), Result{Error: &Error{HTTPStatus: 503}})
		if got := lines(); len(got) != 2 {
			t.Fatalf("log after the second hold = %q", got)
		}
	})
}
