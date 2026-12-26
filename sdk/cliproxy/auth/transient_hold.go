package auth

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// transientHoldSteps are the default holds after transient upstream errors in a row. A
// provider often answers again after a second, so the first hold is short. The steps before
// the last add up to transientErrorCooldown: while a provider stays down it is asked as often
// as with a fixed hold of that length plus twice, after 2 and 15 seconds.
var transientHoldSteps = [...]time.Duration{2 * time.Second, 13 * time.Second, 45 * time.Second, transientErrorCooldown}

func usesTransientHoldSteps(result Result) bool {
	if transientErrorCooldownSeconds.Load() != 0 || (result.RetryAfter != nil && *result.RetryAfter > 0) {
		return false
	}
	switch statusCodeFromResult(result.Error) {
	case 0:
		// The provider never answered, or its answer broke off: a reset stream, a GOAWAY, a
		// refusing proxy, a certificate error. That says nothing about the account.
		return result.Error != nil && result.Error.Code == ""
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		520, 521, 522, 523, 524, 525, 526, 529:
		return true
	default:
		return false
	}
}

// shortenTransientHold replaces the full hold just written to s.NextRetryAfter with the
// current step. repeated means the provider was asked again after the last hold and failed
// again; errors of requests that were already running then do not count.
func (s *ModelState) shortenTransientHold(now time.Time, repeated bool) {
	if now.After(s.transientHoldUntil.Add(transientErrorCooldown)) {
		s.transientHoldStep = 0
	} else if repeated {
		s.transientHoldStep = min(s.transientHoldStep+1, len(transientHoldSteps)-1)
	}
	s.transientHoldUntil = s.NextRetryAfter
	s.NextRetryAfter = now.Add(transientHoldSteps[s.transientHoldStep])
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
