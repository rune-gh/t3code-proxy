package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/thinking"
)

// transientHoldSteps are the default holds after transient upstream errors in a row. A
// provider often answers again after a second, so the first hold is short. The steps before
// the last add up to transientErrorCooldown: while a provider stays down it is asked as often
// as with a fixed hold of that length plus twice, after 2 and 15 seconds.
var transientHoldSteps = [...]time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, transientErrorCooldown}

// A 404 that does not mention a model, and a 402 or 403 that gives no reason, are often a
// short outage or a blocked network, so their first holds are short too. A missing page is
// then asked for every five minutes; an account that stays refused goes back to the full hold.
const (
	refusalHold            = 30 * time.Minute
	unnamedNotFoundHoldMax = 5 * time.Minute
)

var (
	unnamedNotFoundHoldSteps = []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, time.Minute, unnamedNotFoundHoldMax}
	bareRefusalHoldSteps     = []time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, refusalHold}
)

// shortHoldSteps returns the steps that replace the full hold for this failure, or nil when
// it keeps that hold. A provider hint always wins.
func shortHoldSteps(err *Error, retryAfter *time.Duration, models ...string) []time.Duration {
	if retryAfter != nil && *retryAfter > 0 {
		return nil
	}
	switch statusCodeFromResult(err) {
	case 0:
		// The provider never answered, or its answer broke off: a reset stream, a GOAWAY, a
		// refusing proxy, a certificate error. That says nothing about the account.
		if err != nil && err.Code == "" && transientErrorCooldownSeconds.Load() == 0 {
			return transientHoldSteps[:]
		}
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		520, 521, 522, 523, 524, 525, 526, 529:
		if transientErrorCooldownSeconds.Load() == 0 {
			return transientHoldSteps[:]
		}
	case http.StatusNotFound:
		if isUnnamedNotFound(err, models...) {
			return unnamedNotFoundHoldSteps
		}
	case http.StatusPaymentRequired, http.StatusForbidden:
		if isBareRefusalError(err) {
			return bareRefusalHoldSteps
		}
	}
	return nil
}

// isUnnamedNotFound reports a 404 that says nothing about a model, so it may be the whole
// endpoint that is missing for a moment.
func isUnnamedNotFound(err *Error, models ...string) bool {
	if statusCodeFromResult(err) != http.StatusNotFound || isModelSupportResultError(err) {
		return false
	}
	text := strings.ToLower(err.Code + " " + err.Message)
	for _, model := range append(models, "model") {
		if model = strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(model).ModelName)); model != "" && strings.Contains(text, model) {
			return false
		}
	}
	return true
}

var htmlTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// isBareRefusalError reports a 402 or 403 whose body only repeats the status. Every other
// wording counts as a reason, including ones the hub has never seen, and keeps the full hold.
func isBareRefusalError(err *Error) bool {
	if !isBareRefusal(err.Code) {
		return false
	}
	message := strings.TrimSpace(err.Message)
	var body any
	if json.Unmarshal([]byte(message), &body) == nil {
		return onlyBareRefusals(body)
	}
	if title := htmlTitle.FindStringSubmatch(message); title != nil {
		message = title[1]
	}
	return isBareRefusal(message)
}

func onlyBareRefusals(value any) bool {
	switch typed := value.(type) {
	case string:
		return isBareRefusal(typed)
	case []any:
		return !slices.ContainsFunc(typed, func(item any) bool { return !onlyBareRefusals(item) })
	case map[string]any:
		for key, item := range typed {
			if key != "request_id" && !onlyBareRefusals(item) {
				return false
			}
		}
	}
	return true
}

func isBareRefusal(text string) bool {
	text = strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(text))
	switch strings.Trim(text, " .:!\t\r\n0123456789") {
	case "", "error", "forbidden", "payment required", "permission denied", "permission error",
		"request not allowed", "the caller does not have permission":
		return true
	default:
		return false
	}
}

// shortenHold replaces the full hold just written to s.NextRetryAfter with the current step.
// repeated means the provider was asked again after the last hold and failed again; errors of
// requests that were already running then do not count. Quiet time starts transient errors over,
// but only a success starts refusals over.
func (s *ModelState) shortenHold(now time.Time, repeated, refused bool, steps []time.Duration) {
	quiet := now.After(s.transientHoldUntil.Add(transientErrorCooldown))
	if s.transientHoldUntil.IsZero() || (quiet && !refused) {
		s.transientHoldStep = 0
	} else if repeated {
		s.transientHoldStep++
	}
	s.transientHoldStep = min(s.transientHoldStep, len(steps)-1)
	s.transientHoldUntil = s.NextRetryAfter
	s.NextRetryAfter = now.Add(steps[s.transientHoldStep])
}

// shortenSavedNotFoundHold limits a hold that an older version saved for 12 hours after a 404
// that does not mention a model to the longest one used now.
func shortenSavedNotFoundHold(record CooldownStateRecord) CooldownStateRecord {
	latest := func(next, updatedAt time.Time, err *Error, quota QuotaState) time.Time {
		if limit := updatedAt.Add(unnamedNotFoundHoldMax); !quota.Exceeded && next.After(limit) && isUnnamedNotFound(err, record.Model) {
			return limit
		}
		return next
	}
	if record.ForceCooldownUntil.IsZero() && record.CredentialRetryAfter.IsZero() {
		record.NextRetryAfter = latest(record.NextRetryAfter, record.UpdatedAt, record.LastError, record.Quota)
	}
	if own := record.IndependentState; own != nil && record.IndependentForceCooldownUntil.IsZero() {
		if next := latest(own.NextRetryAfter, own.UpdatedAt, own.LastError, own.Quota); !next.Equal(own.NextRetryAfter) {
			// The record itself lasts as long as the longer of its quota and this hold.
			own = own.cloneShallow()
			own.NextRetryAfter = next
			record.IndependentState = own
			record.NextRetryAfter = record.Quota.NextRecoverAt
			if next.After(record.NextRetryAfter) {
				record.NextRetryAfter = next
			}
		}
	}
	return record
}

func isRefusalStatus(statusCode int) bool {
	return statusCode == http.StatusPaymentRequired || statusCode == http.StatusForbidden || statusCode == http.StatusNotFound
}

type requestSentContextKey struct{}

// withRequestSent marks a request that an upstream may already have processed. The short
// steps let new requests through sooner; they must not add replays of a sent one, so its
// retries still see every transient hold at full length.
func withRequestSent(ctx context.Context, attempted map[string]struct{}, err error) context.Context {
	var rejected antigravityTargetRejectedError
	if len(attempted) == 0 || (errors.As(err, &rejected) && !hasUpstreamExecutionAttempt(err)) {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestSentContextKey{}, true)
}

func requestSent(ctx context.Context) bool {
	return ctx != nil && ctx.Value(requestSentContextKey{}) != nil
}

// fullTransientHold returns the end of the full-length hold, or zero when it is over.
func fullTransientHold(auth *Auth, model string, now time.Time) time.Time {
	if state := existingModelState(auth, model); state != nil && state.transientHoldUntil.After(now) {
		return state.transientHoldUntil
	}
	return time.Time{}
}

// skipHeldForSentRequest adds the accounts in a full-length transient hold to tried once
// this request has been sent somewhere.
func (m *Manager) skipHeldForSentRequest(ctx context.Context, model string, tried, attempted map[string]struct{}) {
	if len(attempted) > 1 || (len(attempted) == 0 && !requestSent(ctx)) {
		return
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth != nil && !fullTransientHold(auth, m.selectionModelForAuth(auth, model), now).IsZero() {
			tried[auth.ID] = struct{}{}
		}
	}
}
