package quotahistory

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// Qoder accounts are read with a personal access token, the same way Qoder CLI
// reads them when QODER_PERSONAL_ACCESS_TOKEN is set: the token is exchanged
// for a short-lived session token, which then reads the credit usage. Neither
// request spends credits. Qoder is not routed through the hub; its readings are
// recorded for the panel only.
const (
	QoderTokenExchangeURL = "https://api.qoder.sh/api/v1/jobToken/exchange"
	// QoderUsageURL is what Qoder CLI's /usage shows; it names the credit refresh time.
	QoderUsageURL = "https://api.qoder.sh/sash/api/v2/me/usage"
	// QoderQuotaURL reports the same credits without the refresh time.
	QoderQuotaURL = "https://api.qoder.sh/api/v2/quota/usage"
	QoderPlanURL  = "https://api.qoder.sh/api/v2/user/plan"

	// qoderSessionLifetime is used when the exchange does not say when the
	// session token expires; qoderSessionMargin renews one before it does.
	qoderSessionLifetime = time.Hour
	qoderSessionMargin   = 10 * time.Minute
)

type qoderSession struct {
	token   string
	expires time.Time
}

func qoderHeaders() map[string]string {
	// Region 2 is the global (non-China) Qoder service, as Qoder CLI sends it.
	return map[string]string{"Accept": "application/json", "Content-Type": "application/json", "X-Qoder-Region": "2"}
}

func (r *Recorder) fetchQoder(ctx context.Context, auth *coreauth.Auth) (map[string]Window, string, error) {
	body, err := r.qoderGet(ctx, auth, QoderUsageURL)
	if err != nil {
		return nil, "", err
	}
	windows, userType, errParse := parseQoderUsage(body)
	if errParse != nil {
		// The quota endpoint carries the credits when the usage view has none,
		// such as an organization's usage shown as a web page.
		if body, err = r.qoderGet(ctx, auth, QoderQuotaURL); err != nil {
			return nil, "", err
		}
		if windows, userType, errParse = parseQoderUsage(body); errParse != nil {
			return nil, "", errParse
		}
	}
	plan := r.cachedPlan(auth, func() string {
		body, errPlan := r.qoderGet(ctx, auth, QoderPlanURL)
		if errPlan != nil {
			return ""
		}
		return parseQoderPlan(body)
	})
	if plan == "" {
		plan = qoderPlanFromUserType(userType)
	}
	return windows, plan, nil
}

// qoderGet sends one GET with the account's session token. A cached session
// that is refused is replaced once, since Qoder may end it before it expires.
func (r *Recorder) qoderGet(ctx context.Context, auth *coreauth.Auth, url string) ([]byte, error) {
	token, cached, err := r.qoderSession(ctx, auth)
	if err != nil {
		return nil, err
	}
	headers := qoderHeaders()
	headers["Authorization"] = "Bearer " + token
	body, err := r.get(ctx, auth, url, headers)
	if err == nil || !cached || (err.Error() != "HTTP 401" && err.Error() != "HTTP 403") {
		return body, err
	}
	r.forgetQoderSession(auth.ID)
	if token, _, err = r.qoderSession(ctx, auth); err != nil {
		return nil, err
	}
	headers["Authorization"] = "Bearer " + token
	return r.get(ctx, auth, url, headers)
}

// qoderSession returns a live session token for the account, exchanging its
// personal access token ("$TOKEN$", filled in by the transport) when none is
// cached. cached reports whether the token came from the cache.
func (r *Recorder) qoderSession(ctx context.Context, auth *coreauth.Auth) (token string, cached bool, err error) {
	r.plansMu.Lock()
	session, ok := r.qoderSessions[auth.ID]
	r.plansMu.Unlock()
	if ok && r.now().Before(session.expires) {
		return session.token, true, nil
	}
	body, err := r.request(ctx, auth, "POST", QoderTokenExchangeURL, qoderHeaders(), []byte(`{"personal_token":"$TOKEN$"}`))
	if err != nil {
		return "", false, err
	}
	session, ok = parseQoderSession(body, r.now())
	if !ok {
		return "", false, errors.New("qoder token exchange returned no token")
	}
	r.plansMu.Lock()
	r.qoderSessions[auth.ID] = session
	r.plansMu.Unlock()
	return session.token, false, nil
}

func (r *Recorder) forgetQoderSession(authID string) {
	r.plansMu.Lock()
	delete(r.qoderSessions, authID)
	r.plansMu.Unlock()
}

// parseQoderSession reads the token exchange answer. The session is kept until
// shortly before it expires.
func parseQoderSession(body []byte, now time.Time) (qoderSession, bool) {
	root, err := usageRoot(body)
	if err != nil {
		return qoderSession{}, false
	}
	token := firstString(root.Get("token"), root.Get("access_token"), root.Get("device_token"))
	if token == "" {
		return qoderSession{}, false
	}
	expires := now.Add(qoderSessionLifetime)
	if at := resetMs(firstExisting(root.Get("expires_at"), root.Get("expiresAt"))); at != nil {
		expires = time.UnixMilli(*at)
	}
	if expires.Sub(now) > 2*qoderSessionMargin {
		expires = expires.Add(-qoderSessionMargin)
	}
	return qoderSession{token: token, expires: expires}, true
}

// parseQoderUsage maps a Qoder credit usage answer to windows: "monthly" for
// the plan's credits, which refresh at the plan cycle, and "add_on" for bought
// credits, which do not renew. It accepts the usage view
// ({"displayMode":"qoder","qoderUsage":{...}}) and the bare quota object.
// Credit fractions are computed from used and total; the reported percentages
// are rounded.
func parseQoderUsage(body []byte) (map[string]Window, string, error) {
	root, err := usageRoot(body)
	if err != nil {
		return nil, "", err
	}
	usage := root
	if nested := firstExisting(root.Get("qoderUsage"), root.Get("qoder_usage")); nested.Exists() {
		usage = nested
	} else if mode := firstString(root.Get("displayMode")); mode != "" && mode != "qoder" {
		// An organization's usage is shown on a web page, without credit figures.
		return nil, "", errEmptyPayload
	}
	if !usage.IsObject() {
		return nil, "", errEmptyPayload
	}
	windows := make(map[string]Window)
	if window, ok := qoderCredits(firstExisting(usage.Get("userQuota"), usage.Get("user_quota"))); ok {
		window.Label = "Plan credits"
		window.ResetsAt = resetMs(firstExisting(usage.Get("refreshAt"), usage.Get("refresh_at"), usage.Get("expiresAt"), usage.Get("expires_at")))
		if window.ResetsAt != nil {
			// The plan cycle is a calendar month ending at the refresh time.
			reset := time.UnixMilli(*window.ResetsAt).UTC()
			window.PeriodHours = reset.Sub(reset.AddDate(0, -1, 0)).Hours()
		}
		windows["monthly"] = window
	}
	if window, ok := qoderCredits(firstExisting(usage.Get("addOnQuota"), usage.Get("add_on_quota"))); ok {
		window.Label = "Add-on credits"
		windows["add_on"] = window
	}
	if len(windows) == 0 {
		return nil, "", errEmptyPayload
	}
	return windows, firstString(usage.Get("userType"), usage.Get("user_type")), nil
}

// qoderCredits reads one credit allowance ({"total","used","remaining"}).
// An allowance of no credits is not a window.
func qoderCredits(raw ojson.Result) (Window, bool) {
	total, hasTotal := number(raw.Get("total"))
	if !raw.IsObject() || !hasTotal || total <= 0 {
		return Window{}, false
	}
	used, hasUsed := number(raw.Get("used"))
	if !hasUsed {
		remaining, hasRemaining := number(raw.Get("remaining"))
		if !hasRemaining {
			return Window{}, false
		}
		used = total - remaining
	}
	return Window{UsedPercent: clampedPercent(used / total * 100)}, true
}

// parseQoderPlan names the plan tier ("Pro", "Ultra").
func parseQoderPlan(body []byte) string {
	root, err := usageRoot(body)
	if err != nil {
		return ""
	}
	return firstString(root.Get("plan_tier_name"), root.Get("planTierName"))
}

// qoderPlanFromUserType turns a user type ("personal_ultra") into a plan name
// ("ultra") when the plan endpoint has not named one.
func qoderPlanFromUserType(userType string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(userType)), "personal_")
}
