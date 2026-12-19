package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	log "github.com/sirupsen/logrus"
)

// Claude and xAI OAuth credentials list the models their account can use, so
// models a provider ships before the community catalog lists them (Claude
// Mythos on one account only, a new Grok) still reach clients. The registry
// keeps the lists per credential; see internal/registry/account_models.go.

const (
	// accountModelsInterval is how often a credential's list is re-read after a
	// successful read, spread by ±20% per read.
	accountModelsInterval = 60 * time.Minute
	// accountModelsRetryBase doubles per consecutive failure up to accountModelsRetryMax.
	accountModelsRetryBase = 5 * time.Minute
	accountModelsRetryMax  = 60 * time.Minute
	// accountModelsSweepInterval is how often due credentials are looked for.
	accountModelsSweepInterval = 5 * time.Minute
	// accountModelsReadTimeout bounds one background list read, which holds its
	// provider's only read slot. It is a reviewed exception to the post-connect
	// timeout rule (see the repolint "network timeouts" policy).
	accountModelsReadTimeout = time.Minute
	accountModelsMaxBytes    = 4 << 20
)

// accountModelSource reads one provider's model list.
type accountModelSource struct {
	// eligible reports whether the credential's requests reach the endpoint
	// whose model list request reads.
	eligible func(*coreauth.Auth) bool
	request  func(context.Context, *config.Config, *coreauth.Auth) (*http.Request, error)
	parse    func([]byte, time.Time) ([]registry.AccountModel, error)
	identity func(*coreauth.Auth) string
}

var accountModelSources = map[string]accountModelSource{
	"claude": {
		eligible: executor.ClaudeUsesAnthropicAPI,
		request:  executor.NewClaudeModelListRequest,
		parse:    registry.ParseClaudeAccountModels,
		// The login stores the email and organization; the account UUID can be
		// filled in later by the first request, which must not read as another
		// account. Without an email the account UUID names the account.
		identity: func(a *coreauth.Auth) string {
			account := firstMetadataString(a, "email", "account_uuid")
			if org := firstMetadataString(a, "organization_uuid"); org != "" {
				return account + "/" + org
			}
			return account
		},
	},
	"xai": {
		eligible: executor.XAIUsesCLIChatProxy,
		request: func(ctx context.Context, _ *config.Config, a *coreauth.Auth) (*http.Request, error) {
			return executor.NewXAIModelListRequest(ctx, a)
		},
		parse: func(body []byte, _ time.Time) ([]registry.AccountModel, error) {
			return registry.ParseXAIAccountModels(body)
		},
		identity: func(a *coreauth.Auth) string {
			return firstMetadataString(a, "sub", "email")
		},
	},
}

func firstMetadataString(a *coreauth.Auth, keys ...string) string {
	for _, key := range keys {
		if value, _ := a.Metadata[key].(string); strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// accountModelsEligible reports whether a credential lists its models: an
// enabled Claude or xAI OAuth login whose requests reach the endpoint the list
// is read from (api.anthropic.com, the Grok CLI chat proxy).
func accountModelsEligible(a *coreauth.Auth) bool {
	if a == nil || a.ID == "" || a.Disabled || a.AuthKind() != coreauth.AuthKindOAuth {
		return false
	}
	source, ok := accountModelSources[accountModelsProvider(a)]
	return ok && source.eligible(a)
}

func accountModelsProvider(a *coreauth.Auth) string {
	return strings.ToLower(strings.TrimSpace(a.Provider))
}

// accountModelsIdentity names the account a credential is signed in to.
func accountModelsIdentity(a *coreauth.Auth) string {
	if source, ok := accountModelSources[accountModelsProvider(a)]; ok {
		return source.identity(a)
	}
	return ""
}

// accountModelsState schedules list reads per credential and allows one read
// per provider at a time.
type accountModelsState struct {
	mu       sync.Mutex
	inFlight map[string]struct{}
	next     map[string]time.Time
	failures map[string]int
	// identity is the account each credential's last successful read was for.
	identity map[string]string
	slots    map[string]chan struct{}
	now      func() time.Time
	random   func(int64) int64
}

// forget drops authID's schedule and recorded identity, so its next claim
// succeeds at once. A read in flight keeps running and is fenced when it ends.
func (st *accountModelsState) forget(authID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.forgetLocked(authID)
}

func (st *accountModelsState) forgetLocked(authID string) {
	delete(st.next, authID)
	delete(st.failures, authID)
	delete(st.identity, authID)
}

// recordIdentity notes the account authID's successful read was for.
func (st *accountModelsState) recordIdentity(authID, identity string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.identity == nil {
		st.identity = make(map[string]string)
	}
	st.identity[authID] = identity
}

// identityChanged reports whether authID's last successful read was for
// another account than identity.
func (st *accountModelsState) identityChanged(authID, identity string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	recorded, ok := st.identity[authID]
	return ok && recorded != identity
}

func (st *accountModelsState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// claim reserves a read for authID unless one is running or not yet due.
func (st *accountModelsState) claim(authID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, running := st.inFlight[authID]; running {
		return false
	}
	if due, ok := st.next[authID]; ok && st.clock().Before(due) {
		return false
	}
	if st.inFlight == nil {
		st.inFlight = make(map[string]struct{})
	}
	st.inFlight[authID] = struct{}{}
	return true
}

// slot returns the channel that serializes provider's reads.
func (st *accountModelsState) slot(provider string) chan struct{} {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.slots == nil {
		st.slots = make(map[string]chan struct{})
	}
	if st.slots[provider] == nil {
		st.slots[provider] = make(chan struct{}, 1)
	}
	return st.slots[provider]
}

// finish releases authID and schedules its next read: the interval with
// jitter after a success, an exponential backoff (at least Retry-After, at
// most accountModelsRetryMax) after a failure. forget drops its schedule.
func (st *accountModelsState) finish(authID string, errRead error, forget bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.inFlight, authID)
	if forget {
		st.forgetLocked(authID)
		return
	}
	if st.next == nil {
		st.next = make(map[string]time.Time)
	}
	if st.failures == nil {
		st.failures = make(map[string]int)
	}
	random := st.random
	if random == nil {
		random = rand.Int64N
	}
	var wait time.Duration
	if errRead == nil {
		delete(st.failures, authID)
		spread := int64(accountModelsInterval * 2 / 5)
		wait = accountModelsInterval*4/5 + time.Duration(random(spread+1))
	} else {
		st.failures[authID]++
		wait = min(accountModelsRetryBase<<min(st.failures[authID]-1, 4), accountModelsRetryMax)
		var httpErr *accountModelsHTTPError
		if errors.As(errRead, &httpErr) && httpErr.retryAfter > wait {
			wait = min(httpErr.retryAfter, accountModelsRetryMax)
		}
	}
	st.next[authID] = st.clock().Add(wait)
}

// accountModelsHTTPError reports a non-2xx list response by status only: the
// body can echo account details.
type accountModelsHTTPError struct {
	status     int
	retryAfter time.Duration
}

func (e *accountModelsHTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if seconds, errAtoi := strconv.Atoi(raw); errAtoi == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, errParse := http.ParseTime(raw); errParse == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

var (
	errAccountModelsGone = errors.New("account models: credential no longer eligible")
	// errAccountModelsStale means the credential was signed in to another
	// account or registered again while its list was read, so the list may not
	// be the current login's.
	errAccountModelsStale = errors.New("account models: credential changed accounts during the read")
)

// forgetAccountModels drops a credential's discovered models and its read
// schedule, on removal, disable or an account change.
func (s *Service) forgetAccountModels(authID string) {
	registry.ForgetAccountModels(authID)
	if s != nil {
		s.accountModels.forget(authID)
	}
}

// refreshAccountModelsAsync reads the credential's model list in the
// background when a read is due. It does nothing before the service runs.
func (s *Service) refreshAccountModelsAsync(a *coreauth.Auth) {
	if s == nil || s.coreManager == nil {
		return
	}
	if !accountModelsEligible(a) {
		// An enabled login that stopped qualifying (custom base URL, using_api)
		// no longer reaches the endpoint its list came from.
		if a != nil && !a.Disabled {
			if _, hasList := registry.AccountModelsIdentity(a.ID); hasList {
				s.forgetAccountModels(a.ID)
			}
		}
		return
	}
	if !registry.AccountModelDiscoveryEnabled() {
		return
	}
	lifetime := s.serviceLifetime()
	if lifetime == nil || lifetime.Err() != nil {
		return
	}
	authID, provider := a.ID, accountModelsProvider(a)
	if !s.accountModels.claim(authID) {
		return
	}
	go func() {
		slot := s.accountModels.slot(provider)
		select {
		case slot <- struct{}{}:
		case <-lifetime.Done():
			s.accountModels.finish(authID, nil, true)
			return
		}
		errRefresh := s.refreshAccountModels(lifetime, authID)
		<-slot
		stale := errors.Is(errRefresh, errAccountModelsStale)
		forget := stale || errors.Is(errRefresh, errAccountModelsGone)
		if errRefresh != nil && !forget && lifetime.Err() == nil {
			log.WithError(errRefresh).WithFields(log.Fields{"auth_id": authID, "provider": provider}).Warn("account models: read failed")
		}
		s.accountModels.finish(authID, errRefresh, forget)
		// A removal or disable that ran during the read forgot authID before
		// finish scheduled it again; removal drops the credential before it
		// forgets, so this check sees it.
		latest, ok := s.coreManager.GetByID(authID)
		if !ok || !accountModelsEligible(latest) {
			s.accountModels.forget(authID)
		} else if stale {
			// Read the new account's list now instead of at the next sweep.
			s.refreshAccountModelsAsync(latest)
		}
	}()
}

// refreshAccountModels reads one credential's model list, records it, and
// re-registers the credential when its discovered models changed. A failed
// read keeps the last good list. The list is recorded only while the
// credential is still eligible, registered under the same epoch and signed in
// to the account that was read.
func (s *Service) refreshAccountModels(ctx context.Context, authID string) error {
	auth, ok := s.coreManager.GetByID(authID)
	if !ok || !accountModelsEligible(auth) {
		registry.ForgetAccountModels(authID)
		return errAccountModelsGone
	}
	source := accountModelSources[accountModelsProvider(auth)]
	identity := source.identity(auth)
	if previous, recorded := registry.AccountModelsIdentity(authID); recorded && previous != identity {
		// Signed in to another account: the old list is not this account's.
		// Registration already ignores it (WithAccountModels checks identity).
		registry.ForgetAccountModels(authID)
	}
	body, errRead := s.readAccountModels(ctx, auth, source)
	var models []registry.AccountModel
	if errRead == nil {
		models, errRead = source.parse(body, time.Now())
	}
	// The credential can be removed, disabled, replaced or signed in elsewhere
	// while the list is read. Check before recording or backing off, and again
	// after recording, so a removal that ran in between cannot leave the list
	// behind and a replaced login reads at once instead of after a backoff.
	if _, errCurrent := s.currentAccountModelsAuth(auth); errCurrent != nil {
		registry.ForgetAccountModels(authID)
		return errCurrent
	}
	if errRead != nil {
		return errRead
	}
	changed := registry.SetAccountModels(authID, accountModelsProvider(auth), identity, models)
	latest, errCurrent := s.currentAccountModelsAuth(auth)
	if errCurrent != nil {
		registry.ForgetAccountModels(authID)
		return errCurrent
	}
	s.accountModels.recordIdentity(authID, identity)
	if changed {
		s.refreshModelRegistrationForAuth(latest)
	}
	return nil
}

// currentAccountModelsAuth returns the credential when it is still eligible,
// on the same provider and registration epoch, and signed in to the account
// read was.
func (s *Service) currentAccountModelsAuth(read *coreauth.Auth) (*coreauth.Auth, error) {
	latest, ok := s.coreManager.GetByID(read.ID)
	if !ok || !accountModelsEligible(latest) || accountModelsProvider(latest) != accountModelsProvider(read) {
		return nil, errAccountModelsGone
	}
	if latest.RegistrationEpoch != read.RegistrationEpoch || accountModelsIdentity(latest) != accountModelsIdentity(read) {
		return nil, errAccountModelsStale
	}
	return latest, nil
}

func (s *Service) readAccountModels(ctx context.Context, auth *coreauth.Auth, source accountModelSource) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, accountModelsReadTimeout)
	defer cancel()
	req, errReq := source.request(ctx, s.currentConfig(), auth)
	if errReq != nil {
		return nil, errReq
	}
	resp, errDo := s.coreManager.HttpRequest(ctx, auth, req)
	if errDo != nil {
		return nil, errDo
	}
	closeBody := func(body io.Closer) {
		if errClose := body.Close(); errClose != nil {
			log.WithError(errClose).Debug("account models: close response body")
		}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		closeBody(resp.Body)
		return nil, &accountModelsHTTPError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	// The decoder owns resp.Body from here and closes it with itself.
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		return nil, errDecode
	}
	defer closeBody(decoded)
	body, errBody := io.ReadAll(io.LimitReader(decoded, accountModelsMaxBytes+1))
	if errBody != nil {
		return nil, errBody
	}
	if len(body) > accountModelsMaxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", accountModelsMaxBytes)
	}
	return body, nil
}

// startAccountModelsRefresher re-reads due Claude and xAI credentials' model
// lists, and due discover-models upstreams' lists, until ctx ends.
func (s *Service) startAccountModelsRefresher(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(accountModelsSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, auth := range s.coreManager.List() {
					s.refreshAccountModelsAsync(auth)
				}
				s.refreshUpstreamModelsDue()
			}
		}
	}()
}

// withAccountModels appends the models an eligible credential's account listed
// that models lacks, and schedules a read of its list when one is due.
func (s *Service) withAccountModels(a *coreauth.Auth, provider string, models []*ModelInfo) []*ModelInfo {
	if !accountModelsEligible(a) {
		return models
	}
	identity := accountModelsIdentity(a)
	recorded, hasList := registry.AccountModelsIdentity(a.ID)
	if (hasList && recorded != identity) || s.accountModels.identityChanged(a.ID, identity) {
		// Signed in to another account: drop the old account's list and read
		// the new one now instead of when the old schedule comes due.
		s.forgetAccountModels(a.ID)
	}
	s.refreshAccountModelsAsync(a)
	return registry.WithAccountModels(a.ID, provider, identity, models)
}
