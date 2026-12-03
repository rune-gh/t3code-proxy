package quotahistory

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// Fixtures are real Qoder answers for a personal Ultra account with the user ID replaced.
const (
	qoderUsageFixture    = `{"displayMode":"qoder","qoderUsage":{"userId":"fixture-user","userType":"personal_ultra","usageType":"credits","totalUsagePercentage":0.01,"isQuotaExceeded":false,"expiresAt":1798819200000,"refreshAt":1798819200000,"upgradeUrl":"https://qoder.com/pricing?client=qoder","userQuota":{"total":20000,"used":5000,"remaining":15000,"percentage":25,"unit":"credits"},"addOnQuota":{"total":300,"used":72,"remaining":228,"percentage":0.24,"unit":"credits","detailUrl":"https://qoder.com/account/usage"},"isPlanQuotaProrated":false}}`
	qoderQuotaFixture    = `{"userId":"fixture-user","userType":"personal_ultra","usageType":"credits","totalUsagePercentage":0.01,"isQuotaExceeded":false,"expiresAt":1798819200000,"upgradeUrl":"https://qoder.com/pricing?client=qoder","outerProviders":[],"userQuota":{"total":20000.0,"used":0.0,"remaining":20000.0,"percentage":0.0,"unit":"credits"},"addOnQuota":{"total":300.0,"used":72.0,"remaining":228.0,"percentage":0.24,"unit":"credits","detailUrl":"https://qoder.com/account/usage"},"isPlanQuotaProrated":false}`
	qoderPlanFixture     = `{"user_type":"personal_ultra","plan_tier_name":"Ultra","is_personal_version":true,"is_paid_plan":true,"is_highest_tier":true,"start_date":1796132146968,"end_date":1798819200000}`
	qoderExchangeFixture = `{"token":"fixture-session","created_at":"2026-12-03T00:04:55Z","expires_at":"2026-12-04T00:04:55Z","expires_in":86400000,"refresh_token":"fixture-refresh","refresh_token_expires_at":"2026-12-05T00:04:55Z","refresh_token_expires_in":172800000}`
)

func TestParseQoderUsage(t *testing.T) {
	reset := int64(1798819200000) // 2027-01-01T16:00:00Z
	windows, userType, err := parseQoderUsage([]byte(qoderUsageFixture))
	want := map[string]Window{
		// December 1 to January 1 is 31 days.
		"monthly": {UsedPercent: 25, ResetsAt: &reset, PeriodHours: 744, Label: "Plan credits"},
		"add_on":  {UsedPercent: 24, Label: "Add-on credits"},
	}
	if err != nil || userType != "personal_ultra" || !reflect.DeepEqual(windows, want) {
		t.Fatalf("usage = %+v, %q, %v, want %+v", windows, userType, err, want)
	}
	// The bare quota answer has no refreshAt; the plan expiry is the refresh.
	windows, _, err = parseQoderUsage([]byte(qoderQuotaFixture))
	if err != nil || windows["monthly"].UsedPercent != 0 || windows["monthly"].ResetsAt == nil || *windows["monthly"].ResetsAt != reset || windows["add_on"].UsedPercent != 24 {
		t.Fatalf("quota = %+v, %v", windows, err)
	}
	windows, _, err = parseQoderUsage([]byte(`{"userQuota":{"total":2000,"remaining":500}}`))
	if err != nil || windows["monthly"].UsedPercent != 75 {
		t.Errorf("remaining only: %+v, %v", windows, err)
	}
	windows, _, err = parseQoderUsage([]byte(`{"user_quota":{"total":"2000","used":"1500"},"expires_at":1798819200}`))
	if err != nil || windows["monthly"].UsedPercent != 75 {
		t.Errorf("snake case: %+v, %v", windows, err)
	}
	if windows["monthly"].ResetsAt == nil || *windows["monthly"].ResetsAt != reset {
		t.Errorf("second timestamps must be read as such: %+v", windows["monthly"])
	}
	for _, body := range []string{
		`{}`, `null`, `[]`, `not json`, `{"userQuota":`,
		`{"userQuota":{"total":0,"used":0}}`,
		`{"userQuota":{"used":10}}`,
		`{"userQuota":{"total":100}}`,
		`{"displayMode":"enterprise","enterpriseUsage":{"detailUrl":"https://example.invalid"}}`,
		`{"displayMode":"qoder","qoderUsage":null}`,
	} {
		if _, _, errParse := parseQoderUsage([]byte(body)); !errors.Is(errParse, errEmptyPayload) {
			t.Errorf("invalid payload %s: %v", body, errParse)
		}
	}
	if windows, _, _ := parseQoderUsage([]byte(`{"userQuota":{"total":100,"used":150}}`)); windows["monthly"].UsedPercent != 100 {
		t.Errorf("overuse must clamp: %+v", windows)
	}
}

func TestParseQoderPlanAndSession(t *testing.T) {
	if plan := parseQoderPlan([]byte(qoderPlanFixture)); plan != "Ultra" {
		t.Fatalf("plan = %q", plan)
	}
	for _, body := range []string{`{}`, `null`, `{"plan_tier_name":7}`} {
		if plan := parseQoderPlan([]byte(body)); plan != "" {
			t.Errorf("plan %s = %q", body, plan)
		}
	}
	if plan := qoderPlanFromUserType("personal_pro"); plan != "pro" {
		t.Errorf("user type plan = %q", plan)
	}
	now := time.Date(2026, 12, 3, 0, 4, 55, 0, time.UTC)
	session, ok := parseQoderSession([]byte(qoderExchangeFixture), now)
	if !ok || session.token != "fixture-session" || !session.expires.Equal(now.Add(24*time.Hour-qoderSessionMargin)) {
		t.Fatalf("session = %+v, %v", session, ok)
	}
	session, ok = parseQoderSession([]byte(`{"access_token":"fixture-session"}`), now)
	if !ok || !session.expires.Equal(now.Add(qoderSessionLifetime-qoderSessionMargin)) {
		t.Fatalf("session without expiry = %+v, %v", session, ok)
	}
	for _, body := range []string{`{}`, `{"token":""}`, `{"token":12}`, `oops`} {
		if _, ok := parseQoderSession([]byte(body), now); ok {
			t.Errorf("session %s accepted", body)
		}
	}
}

// qoderUpstream answers like api.qoder.sh and records the calls.
type qoderUpstream struct {
	t            *testing.T
	now          func() time.Time
	calls        map[string]int
	exchanges    atomic.Int64
	sessionToken string
	usage        string
	usageStatus  int
	// rejectSession makes the next usage read refuse the session token.
	rejectSession bool
}

func (u *qoderUpstream) do(_ context.Context, auth *coreauth.Auth, method, url string, header map[string]string, data []byte) (int, []byte, error) {
	u.calls[url]++
	if header["X-Qoder-Region"] != "2" {
		u.t.Errorf("%s without the region header", url)
	}
	if url == QoderTokenExchangeURL {
		if method != "POST" || string(data) != `{"personal_token":"$TOKEN$"}` || header["Authorization"] != "" {
			u.t.Errorf("exchange = %s %s %v", method, data, header)
		}
		n := u.exchanges.Add(1)
		u.sessionToken = "fixture-session-" + string(rune('0'+n))
		// Sessions last a day from the recorder's clock.
		expires := u.now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		return 200, []byte(`{"token":"` + u.sessionToken + `","expires_at":"` + expires + `"}`), nil
	}
	if method != "GET" || len(data) != 0 || header["Authorization"] != "Bearer "+u.sessionToken {
		u.t.Errorf("read %s = %s %v", url, method, header)
		return 401, nil, nil
	}
	switch url {
	case QoderUsageURL:
		if u.rejectSession {
			u.rejectSession = false
			return 401, nil, nil
		}
		return u.usageStatus, []byte(u.usage), nil
	case QoderQuotaURL:
		return 200, []byte(qoderQuotaFixture), nil
	case QoderPlanURL:
		return 200, []byte(qoderPlanFixture), nil
	}
	u.t.Errorf("unexpected URL %q", url)
	return 404, nil, nil
}

func TestRecorderQoderAccount(t *testing.T) {
	now := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	auths := []*coreauth.Auth{{ID: "qoder-fixture.json", Provider: "qoder", Label: "Qoder", Metadata: map[string]any{"type": "qoder", "personal_access_token": "fixture-pat", "email": "qoder@example.invalid"}}}
	up := &qoderUpstream{t: t, calls: map[string]int{}, usage: qoderUsageFixture, usageStatus: 200}
	r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return auths }, DoRequest: up.do})
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	r.now = func() time.Time { return time.Unix(0, clock.Load()) }
	up.now = r.now
	r.startupDelay = time.Hour
	if err := r.Apply(enabledSettings(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	for _, providers := range []string{"", "qoder"} {
		r.providers.Store(providers)
		now = now.Add(time.Minute)
		clock.Store(now.UnixNano())
		if n := r.poll(context.Background(), r.store, 0, nil); n != 1 {
			t.Fatalf("allowlist %q: %d samples", providers, n)
		}
	}
	// One exchange serves both polls; the plan is read once per profileTTL.
	if up.exchanges.Load() != 1 || up.calls[QoderUsageURL] != 2 || up.calls[QoderPlanURL] != 1 || up.calls[QoderQuotaURL] != 0 {
		t.Fatalf("calls = %v, exchanges %d", up.calls, up.exchanges.Load())
	}
	history, err := r.History(0, 0)
	if err != nil || len(history.Accounts) != 1 || len(history.Samples) != 2 {
		t.Fatalf("history = %+v, %v", history, err)
	}
	account := history.Accounts[0]
	if account.Provider != "qoder" || account.Plan != "Ultra" || account.Weight != 10 || account.Label != "qoder@example.invalid" {
		t.Fatalf("account = %+v", account)
	}
	sample := history.Samples[1]
	if sample.Error != "" || sample.Windows["monthly"].UsedPercent != 25 || sample.Windows["add_on"].UsedPercent != 24 {
		t.Fatalf("sample = %+v", sample)
	}
	// Qoder is not routed through the hub, so its readings never steer routing.
	if plan := coreauth.PlanOf(auths[0]); plan != "" {
		t.Fatalf("routing learned plan %q", plan)
	}

	// A refused session is exchanged again once.
	up.rejectSession = true
	if rec := r.sample(context.Background(), auths[0]); rec.Error != "" || up.exchanges.Load() != 2 {
		t.Fatalf("after refused session = %+v, exchanges %d", rec, up.exchanges.Load())
	}
	// An expired session is renewed before it is used.
	now = now.Add(24 * time.Hour)
	clock.Store(now.UnixNano())
	if rec := r.sample(context.Background(), auths[0]); rec.Error != "" || up.exchanges.Load() != 3 {
		t.Fatalf("after expiry = %+v, exchanges %d", rec, up.exchanges.Load())
	}
	// An organization's usage view falls back to the quota endpoint.
	up.usage = `{"displayMode":"enterprise","enterpriseUsage":{"detailUrl":"https://example.invalid","openMode":"externalBrowser"}}`
	if rec := r.sample(context.Background(), auths[0]); rec.Error != "" || up.calls[QoderQuotaURL] != 1 || rec.Windows["monthly"].UsedPercent != 0 {
		t.Fatalf("fallback = %+v, calls %v", rec, up.calls)
	}
	// Errors stay bounded to the status code.
	up.usageStatus = 500
	up.usage = `{"error":"fixture-secret"}`
	if rec := r.sample(context.Background(), auths[0]); rec.Error != "HTTP 500" {
		t.Fatalf("error = %q", rec.Error)
	}
	r.providers.Store("codex")
	if n := r.poll(context.Background(), r.store, 0, nil); n != 0 {
		t.Fatal("an allowlist excluding Qoder must skip its accounts")
	}
}
