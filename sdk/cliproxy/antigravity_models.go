package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/misc"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	sdkauth "github.com/rune-oai/t3code-proxy/sdk/auth"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityModelBaseURLDaily     = sdkauth.AntigravityModelBaseURLDaily
	antigravityModelsPath            = sdkauth.AntigravityModelsPath
	antigravityPersistedHintsMetaKey = sdkauth.AntigravityPersistedHintsMetaKey
	// antigravityCapabilityCacheTTL is how long an account's model list is
	// trusted before it is read again; each read spreads it by ±20%.
	antigravityCapabilityCacheTTL = 30 * time.Minute
	// antigravityRetentionWindow keeps failure histories and inactive catalogs.
	// It is separate from the refresh TTL so retry backoff keeps its memory.
	antigravityRetentionWindow     = 6 * time.Hour
	antigravityCapabilityRetryBase = time.Minute
	antigravityCapabilityRetryMax  = 30 * time.Minute
	antigravityRefreshScanInterval = time.Minute
)

type antigravityProbeStatus = sdkauth.AntigravityProbeStatus

const (
	antigravityProbeStatusSuccess        = sdkauth.AntigravityProbeStatusSuccess
	antigravityProbeStatusAuthError      = sdkauth.AntigravityProbeStatusAuthError
	antigravityProbeStatusTransientError = sdkauth.AntigravityProbeStatusTransientError
)

type antigravityCapabilityCacheEntry struct {
	hints             antigravityModelCapabilityHints
	expiresAt         time.Time
	lastUsed          time.Time
	probeRevision     uint64
	appliedRevision   uint64
	appliedEpoch      uint64
	persistedRevision uint64
	pending           bool
}

// Keep attempt history beyond nextRetry; deleting it at retry time would turn
// exponential backoff back into a fixed interval. Inactive histories expire with
// the same retention horizon as inactive successful catalogs.
type antigravityFailureState struct {
	failures    uint8
	lastFailure time.Time
	nextRetry   time.Time
}

func nextAntigravityFailure(previous antigravityFailureState, now time.Time, randomInt64N func(int64) int64) antigravityFailureState {
	if now.Sub(previous.lastFailure) > antigravityRetentionWindow {
		previous.failures = 0
	}
	// Five failures reach the capped window: 2, 4, 8, 16, 30 minutes.
	failures := min(previous.failures, 4) + 1
	window := min(2*antigravityCapabilityRetryBase<<(failures-1), antigravityCapabilityRetryMax)
	// Equal jitter retains a minimum delay, including at the cap (15-30 minutes).
	half := window / 2
	delay := half + time.Duration(randomInt64N(int64(half)+1))
	return antigravityFailureState{failures: failures, lastFailure: now, nextRetry: now.Add(delay)}
}

// antigravityCapabilityExpiry returns when a catalog read at now goes stale:
// the TTL spread by ±20%, so accounts do not refresh in lockstep.
func antigravityCapabilityExpiry(now time.Time) time.Time {
	spread := int64(antigravityCapabilityCacheTTL * 2 / 5)
	return now.Add(antigravityCapabilityCacheTTL*4/5 + time.Duration(antigravityTTLRandom(spread+1)))
}

var (
	antigravityNowFunc          = time.Now
	antigravityTTLRandom        = rand.Int64N
	antigravityModelUserAgent   = misc.AntigravityUserAgent
	antigravityCapabilityMu     sync.RWMutex
	antigravityCapabilityCache  = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache = make(map[string]antigravityFailureState)
	antigravityCapabilityGroup  singleflight.Group
	antigravityProbeSequence    atomic.Uint64
	antigravityProbeSlots       = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)
)

type antigravityModelCapabilityHints struct {
	WebSearchModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs          map[string]struct{}
	thinkingGroups    map[string]map[string]int
	thinkingWebSearch map[string]bool
	revision          uint64
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	groups := maps.Clone(h.thinkingGroups)
	for group, levels := range groups {
		groups[group] = maps.Clone(levels)
	}
	return antigravityModelCapabilityHints{
		WebSearchModelIDs: maps.Clone(h.WebSearchModelIDs),
		ModelIDs:          maps.Clone(h.ModelIDs),
		thinkingGroups:    groups,
		thinkingWebSearch: maps.Clone(h.thinkingWebSearch),
		revision:          h.revision,
	}
}

// antigravityCapabilityKey isolates catalogs by account, project, route and client
// fingerprint. Token rotation alone does not invalidate a successful catalog.
func (s *Service) antigravityCapabilityKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityCapabilityKeyForRoute(auth, antigravityModelBaseURLs(auth)[0], s.antigravityModelFetchProxyURL(auth), antigravityModelUserAgent())
}

func antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoint, proxy, userAgent string) string {
	project, _ := auth.Metadata["project_id"].(string)
	identity := auth.ID
	if identity == "" {
		token, _ := auth.Metadata["access_token"].(string)
		identity = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	}
	return fmt.Sprintf("%q/%d/%q/%q/%q/%q", identity, auth.RegistrationEpoch, project, endpoint, proxy, userAgent)
}

func (s *Service) cachedAntigravityHints(auth *coreauth.Auth) antigravityModelCapabilityHints {
	if auth == nil {
		return antigravityModelCapabilityHints{}
	}
	endpoint := antigravityModelBaseURLs(auth)[0]
	key := antigravityCapabilityKeyForRoute(auth, endpoint, s.antigravityModelFetchProxyURL(auth), antigravityModelUserAgent())
	return s.cachedAntigravityHintsForKey(auth, endpoint, key)
}

func (s *Service) cachedAntigravityHintsForKey(auth *coreauth.Auth, endpoint, key string) antigravityModelCapabilityHints {
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	antigravityCapabilityMu.RUnlock()
	if entry.hints.ModelIDs != nil {
		return entry.hints.clone()
	}
	persisted, ok := s.persistedAntigravityHintsForAuth(auth, endpoint)
	if !ok {
		return entry.hints.clone()
	}
	antigravityCapabilityMu.Lock()
	entry = seedAntigravityCapabilityCacheLocked(key, persisted)
	hints := entry.hints.clone()
	antigravityCapabilityMu.Unlock()
	if hints.ModelIDs != nil {
		coreauth.StoreAntigravityThinkingGroups(auth, hints.thinkingGroups, hints.thinkingWebSearch)
	}
	return hints
}

func seedAntigravityCapabilityCacheLocked(cacheKey string, persisted antigravityModelCapabilityHints) antigravityCapabilityCacheEntry {
	entry := antigravityCapabilityCache[cacheKey]
	if entry.hints.ModelIDs != nil {
		return entry
	}
	seeded := persisted.clone()
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	entry.persistedRevision = seeded.revision
	entry.lastUsed = antigravityNowFunc()
	antigravityCapabilityCache[cacheKey] = entry
	return entry
}

func (s *Service) persistedAntigravityHintsForAuth(auth *coreauth.Auth, endpoint string) (antigravityModelCapabilityHints, bool) {
	if auth == nil {
		return antigravityModelCapabilityHints{}, false
	}
	var current *coreauth.Auth
	if s != nil && s.coreManager != nil && auth.ID != "" {
		var exists bool
		current, exists = s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || current.Disabled || current.RegistrationEpoch != auth.RegistrationEpoch {
			return antigravityModelCapabilityHints{}, false
		}
	}
	project, _ := auth.Metadata["project_id"].(string)
	if hints, ok := parsePersistedAntigravityCapabilityHints(auth.Metadata, project, endpoint); ok {
		return hints, true
	}
	if current != nil {
		return parsePersistedAntigravityCapabilityHints(current.Metadata, project, endpoint)
	}
	return antigravityModelCapabilityHints{}, false
}

func (s *Service) persistAntigravityCapabilityHints(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) bool {
	if s == nil || s.coreManager == nil || auth == nil || auth.ID == "" || expectedKey == "" || hints.ModelIDs == nil || hints.revision == 0 {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	stale := entry.hints.ModelIDs == nil || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return false
	}
	project, _ := auth.Metadata["project_id"].(string)
	value := buildPersistedAntigravityCapabilityHintsValue(project, endpoint, hints)
	persisted, preempted := s.coreManager.PersistMetadataEntry(ctx, auth.ID, auth.RegistrationEpoch, antigravityPersistedHintsMetaKey, value, func(existing *coreauth.Auth) bool {
		if existing == nil || existing.Disabled || existing.Provider != auth.Provider || existing.RegistrationEpoch != auth.RegistrationEpoch || s.antigravityCapabilityKey(existing) != expectedKey {
			return false
		}
		antigravityCapabilityMu.RLock()
		currentEntry := antigravityCapabilityCache[expectedKey]
		valid := currentEntry.hints.ModelIDs != nil && currentEntry.hints.revision == hints.revision && currentEntry.persistedRevision < hints.revision
		antigravityCapabilityMu.RUnlock()
		return valid
	})
	if !persisted {
		return preempted
	}
	antigravityCapabilityMu.Lock()
	current := antigravityCapabilityCache[expectedKey]
	if current.hints.revision == hints.revision && current.persistedRevision < hints.revision {
		current.persistedRevision = hints.revision
		antigravityCapabilityCache[expectedKey] = current
	}
	antigravityCapabilityMu.Unlock()
	return false
}

func buildPersistedAntigravityCapabilityHintsValue(project, endpoint string, hints antigravityModelCapabilityHints) map[string]any {
	return sdkauth.BuildPersistedAntigravityCapabilityHints(project, endpoint, sdkauth.AntigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		ThinkingGroups:    hints.thinkingGroups,
		ThinkingWebSearch: hints.thinkingWebSearch,
	})
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		thinkingGroups:    hints.ThinkingGroups,
		thinkingWebSearch: hints.ThinkingWebSearch,
	}, true
}

func (s *Service) fetchAntigravityModelCapabilityHintsForAuth(ctx context.Context, auth *coreauth.Auth) antigravityModelCapabilityHints {
	_, hints := s.fetchAntigravityModelCapabilityHints(ctx, auth)
	return hints
}

// Return the key captured with the HTTP User-Agent so publication cannot label a
// result with a version resolved before or after the actual probe snapshot.
func (s *Service) fetchAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth) (string, antigravityModelCapabilityHints) {
	if auth == nil || auth.Metadata == nil || s.antigravityHomeEnabled() {
		return "", antigravityModelCapabilityHints{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	baseURLs, proxyURL := antigravityModelBaseURLs(auth), s.antigravityModelFetchProxyURL(auth)
	userAgent := antigravityModelUserAgent()
	cacheKey := antigravityCapabilityKeyForRoute(auth, baseURLs[0], proxyURL, userAgent)
	accessToken, _ := auth.Metadata["access_token"].(string)
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" || ctx.Err() != nil {
		return cacheKey, s.cachedAntigravityHintsForKey(auth, baseURLs[0], cacheKey)
	}
	failureKey := cacheKey + fmt.Sprintf("/%x", sha256.Sum256([]byte(accessToken)))
	lookup := func() (antigravityModelCapabilityHints, bool) {
		persisted, hasPersisted := s.persistedAntigravityHintsForAuth(auth, baseURLs[0])
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		entry, exists := antigravityCapabilityCache[cacheKey]
		if entry.hints.ModelIDs == nil && hasPersisted {
			entry = seedAntigravityCapabilityCacheLocked(cacheKey, persisted)
			exists = true
		}
		now := antigravityNowFunc()
		if exists {
			entry.lastUsed = now
			antigravityCapabilityCache[cacheKey] = entry
		}
		return entry.hints.clone(), now.Before(entry.expiresAt) || now.Before(antigravityAuthFailureCache[failureKey].nextRetry)
	}
	if hints, cached := lookup(); cached {
		if hints.ModelIDs != nil && len(hints.thinkingGroups) > 0 {
			coreauth.StoreAntigravityThinkingGroups(auth, hints.thinkingGroups, hints.thinkingWebSearch)
		}
		return cacheKey, hints
	}
	// The initiating caller owns the shared HTTP operation. Followers may cancel
	// their own wait without canceling that operation or blocking a refresh worker.
	resultCh := antigravityCapabilityGroup.DoChan(failureKey, func() (any, error) {
		if hints, cached := lookup(); cached {
			return hints, nil
		}
		ctx, finish, active := s.beginAntigravityAccountProbe(ctx, auth, cacheKey, failureKey, accessToken)
		if !active {
			return s.cachedAntigravityHintsForKey(auth, baseURLs[0], cacheKey), nil
		}
		defer finish()
		revision := antigravityProbeSequence.Add(1)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[cacheKey]
		entry.probeRevision, entry.lastUsed, entry.pending = revision, antigravityNowFunc(), true
		antigravityCapabilityCache[cacheKey] = entry
		antigravityCapabilityMu.Unlock()
		defer func() {
			antigravityCapabilityMu.Lock()
			current := antigravityCapabilityCache[cacheKey]
			if current.probeRevision == revision {
				current.pending = false
				antigravityCapabilityCache[cacheKey] = current
			}
			antigravityCapabilityMu.Unlock()
		}()
		select {
		case antigravityProbeSlots <- struct{}{}:
		case <-ctx.Done():
			hints, _ := lookup()
			return hints, nil
		}
		defer func() { <-antigravityProbeSlots }()
		hints, status := s.probeAntigravityModelCapabilityHints(ctx, auth, baseURLs, proxyURL, accessToken, userAgent)
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		current := antigravityCapabilityCache[cacheKey]
		if ctx.Err() != nil || current.probeRevision != revision {
			return current.hints.clone(), nil
		}
		now := antigravityNowFunc()
		for key, other := range antigravityCapabilityCache {
			if key != cacheKey && !other.pending && now.Sub(other.lastUsed) > antigravityRetentionWindow {
				delete(antigravityCapabilityCache, key)
			}
		}
		for key, failure := range antigravityAuthFailureCache {
			if now.Sub(failure.lastFailure) > antigravityRetentionWindow {
				delete(antigravityAuthFailureCache, key)
			}
		}
		if status == antigravityProbeStatusSuccess && hints.ModelIDs != nil {
			if current.hints.ModelIDs != nil && antigravityHintsEqual(current.hints, hints) {
				// Same entitlements: keep the published revision, so nothing is
				// persisted or republished.
				hints = current.hints.clone()
			} else {
				hints.revision = revision
			}
			current.hints, current.expiresAt, current.lastUsed = hints.clone(), antigravityCapabilityExpiry(now), now
			antigravityCapabilityCache[cacheKey] = current
			delete(antigravityAuthFailureCache, failureKey)
			return hints, nil
		}
		// Missing models (including legacy capability-only responses) are not a
		// successful catalog. Preserve last success and increase the jittered backoff.
		antigravityAuthFailureCache[failureKey] = nextAntigravityFailure(antigravityAuthFailureCache[failureKey], now, rand.Int64N)
		retained := current.hints.clone()
		if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
			retained.WebSearchModelIDs = hints.WebSearchModelIDs
		}
		return retained, nil
	})
	select {
	case <-ctx.Done():
		hints, _ := lookup()
		return cacheKey, hints
	case result := <-resultCh:
		if result.Err != nil || result.Val == nil {
			hints, _ := lookup()
			return cacheKey, hints
		}
		hints := result.Val.(antigravityModelCapabilityHints).clone()
		if hints.ModelIDs != nil && len(hints.thinkingGroups) > 0 {
			coreauth.StoreAntigravityThinkingGroups(auth, hints.thinkingGroups, hints.thinkingWebSearch)
		}
		return cacheKey, hints
	}
}

func (s *Service) probeAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth, baseURLs []string, proxyURL, accessToken, userAgent string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	project := ""
	if auth != nil && auth.Metadata != nil {
		project, _ = auth.Metadata["project_id"].(string)
	}
	hints, status := sdkauth.FetchAntigravityAvailableModels(ctx, sdkauth.AntigravityModelProbeRequest{
		BaseURLs:    baseURLs,
		ProxyURL:    proxyURL,
		AccessToken: accessToken,
		ProjectID:   project,
		UserAgent:   userAgent,
	})
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		thinkingGroups:    hints.ThinkingGroups,
		thinkingWebSearch: hints.ThinkingWebSearch,
	}, status
}

func (s *Service) antigravityModelFetchProxyURL(auth *coreauth.Auth) string {
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if s != nil {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		if s.cfg != nil {
			return strings.TrimSpace(s.cfg.ProxyURL)
		}
	}
	return ""
}

func antigravityModelBaseURLs(auth *coreauth.Auth) []string {
	if auth != nil && auth.Attributes != nil {
		if raw := strings.TrimSpace(auth.Attributes["base_urls"]); raw != "" {
			parts := strings.Split(raw, ",")
			urls := make([]string, 0, len(parts))
			for _, p := range parts {
				if trimmed := strings.TrimRight(strings.TrimSpace(p), "/"); trimmed != "" {
					urls = append(urls, trimmed)
				}
			}
			if len(urls) > 0 {
				return urls
			}
		}
	}
	if baseURL := resolveAntigravityModelBaseURL(auth); baseURL != "" {
		return []string{baseURL}
	}
	return []string{antigravityModelBaseURLDaily}
}

func resolveAntigravityModelBaseURL(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if value := strings.TrimSpace(auth.Attributes["base_url"]); value != "" {
			return strings.TrimRight(value, "/")
		}
	}
	if auth.Metadata != nil {
		if value, ok := auth.Metadata["base_url"].(string); ok {
			value = strings.TrimSpace(value)
			if value != "" {
				return strings.TrimRight(value, "/")
			}
		}
	}
	return ""
}

func parseAntigravityModelCapabilityHints(body []byte) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParseAntigravityModelCapabilityHints(body)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		thinkingGroups:    hints.ThinkingGroups,
		thinkingWebSearch: hints.ThinkingWebSearch,
	}, true
}

func applyAntigravityFetchedModelCapabilities(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if len(models) == 0 || len(hints.WebSearchModelIDs) == 0 {
		return models
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := normalizeAntigravityFetchedModelID(model.ID)
		if _, ok := hints.WebSearchModelIDs[modelID]; ok {
			model.SupportsWebSearch = true
		}
	}
	return models
}

func normalizeAntigravityFetchedModelID(modelID string) string {
	return sdkauth.NormalizeAntigravityModelID(modelID)
}

// WaitAntigravityProbes waits for any in-flight asynchronous Antigravity capability probes to complete.
func (s *Service) WaitAntigravityProbes() {
	if s == nil {
		return
	}
	s.antigravityProbeWg.Wait()
}

// Native Antigravity reconciliation belongs to fenced registry publication,
// whether from cache or a network refresh. Cache availability alone is not enough.
func (s *Service) reconcileRegisteredModelStates(ctx context.Context, auth *coreauth.Auth) {
	if auth == nil || s.coreManager == nil {
		return
	}
	if strings.EqualFold(auth.Provider, "antigravity") && !s.antigravityHomeEnabled() {
		return
	}
	s.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
}

func (s *Service) antigravityHomeEnabled() bool {
	if s == nil {
		return false
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg != nil && s.cfg.Home.Enabled
}

func filterAntigravityModels(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model != nil {
			if _, ok := hints.ModelIDs[normalizeAntigravityFetchedModelID(model.ID)]; ok {
				filtered = append(filtered, model)
			}
		}
	}
	return filtered
}

// antigravityLevelOrder ranks the effort suffixes Antigravity groups declare.
var antigravityLevelOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// appendUncataloguedAntigravityGroups lists the thinking groups an account is
// entitled to but the catalog does not cover yet, such as a model Google
// released after the catalog's last update. Each group becomes one model named
// after its highest level, like catalog entries (gemini-4-hydrogen-xhigh), and
// copies the closest catalog sibling's limits. Requests then reach every level
// through the group, as they do for catalogued models.
func appendUncataloguedAntigravityGroups(models, catalog []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if len(hints.thinkingGroups) == 0 {
		return models
	}
	covered := make(map[string]struct{}, len(catalog))
	for _, model := range catalog {
		if model == nil {
			continue
		}
		id := normalizeAntigravityFetchedModelID(model.ID)
		covered[id] = struct{}{}
		if dash := strings.LastIndexByte(id, '-'); dash > 0 {
			covered[id[:dash]] = struct{}{}
		}
	}
	groups := make([]string, 0, len(hints.thinkingGroups))
	for group := range hints.thinkingGroups {
		if _, ok := covered[normalizeAntigravityFetchedModelID(group)]; !ok {
			groups = append(groups, group)
		}
	}
	sort.Strings(groups)
	for _, group := range groups {
		var levels []string
		for _, level := range antigravityLevelOrder {
			if hints.thinkingGroups[group][level] > 0 {
				levels = append(levels, level)
			}
		}
		if len(levels) == 0 {
			continue
		}
		top := levels[len(levels)-1]
		id := group + "-" + top
		if _, entitled := hints.ModelIDs[normalizeAntigravityFetchedModelID(id)]; !entitled {
			continue
		}
		info := registry.AdoptedModelInfo(id, "antigravity")
		info.Name = id
		info.OwnedBy, info.Type, info.UserDefined = "antigravity", "antigravity", false
		info.DisplayName = antigravityGroupDisplayName(group)
		info.Description = info.DisplayName + " (" + antigravityGroupDisplayName(top) + ")"
		info.MaxCompletionTokens = hints.thinkingGroups[group][top]
		thinkingSupport := registry.ThinkingSupport{}
		if info.Thinking != nil {
			thinkingSupport = *info.Thinking
		}
		thinkingSupport.Levels = levels
		info.Thinking = &thinkingSupport
		// The sibling's web search support says nothing about this model.
		info.SupportsWebSearch = hints.thinkingWebSearch[id]
		info.NativeCapabilities = nil
		models = append(models, info)
	}
	return models
}

// recordUncataloguedAntigravityModels reports the entitled IDs the catalog
// lacks: the thinking groups listed anyway, and the IDs left unlisted because
// no thinking group covers them. Google marks internal IDs (tiered, sonar,
// orchestrator, tab_*) as recommended too, so those stay unlisted.
// It runs after a fenced publication of hints, so it reports what was published.
func recordUncataloguedAntigravityModels(authID string, hints antigravityModelCapabilityHints) {
	catalog := registry.GetAntigravityModels()
	catalogued := filterAntigravityModels(catalog, hints)
	appended := appendUncataloguedAntigravityGroups(catalogued, catalog, hints)[len(catalogued):]
	listed := make([]string, 0, len(appended))
	for _, model := range appended {
		listed = append(listed, model.ID)
	}
	known := make(map[string]struct{}, len(catalog))
	for _, model := range catalog {
		if model != nil {
			known[normalizeAntigravityFetchedModelID(model.ID)] = struct{}{}
		}
	}
	for group, levels := range hints.thinkingGroups {
		group = normalizeAntigravityFetchedModelID(group)
		known[group] = struct{}{}
		for level := range levels {
			known[group+"-"+level] = struct{}{}
		}
	}
	unlisted := make(map[string]string)
	for id := range hints.ModelIDs {
		if _, ok := known[id]; !ok {
			unlisted[id] = "entitled, but in no thinking group and not in the catalog"
		}
	}
	registry.SetAntigravityAccountModels(authID, listed, unlisted)
}

// antigravityGroupDisplayName turns "gemini-helium" into "Gemini Helium".
func antigravityGroupDisplayName(id string) string {
	words := strings.Split(id, "-")
	for i, word := range words {
		if word != "" {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}

func (s *Service) antigravityModelsForHints(auth *coreauth.Auth, hints antigravityModelCapabilityHints) []*ModelInfo {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	return s.antigravityModelsForHintsWithConfig(auth, hints, cfg)
}

func (s *Service) antigravityModelsForHintsWithConfig(auth *coreauth.Auth, hints antigravityModelCapabilityHints, cfg *config.Config) []*ModelInfo {
	if cfg == nil {
		cfg = &config.Config{}
	}
	catalog := registry.GetAntigravityModels()
	models := filterAntigravityModels(catalog, hints)
	models = appendUncataloguedAntigravityGroups(models, catalog, hints)
	models = applyAntigravityFetchedModelCapabilities(models, hints)
	excluded := coreauth.AntigravityExcludedModels(auth, cfg)
	models = applyExcludedModels(models, excluded)
	models = s.appendAdoptedModels("antigravity", auth.Prefix, models, excluded)
	models = applyOAuthModelAliasForAuth(cfg, "antigravity", auth.AuthKind(), auth.Attributes, models)
	models = s.appendPluginModels("antigravity", models, excluded)
	models = applyOAuthSettingsForAuth(cfg, "antigravity", auth.AuthKind(), models)
	// These models reach the registry through ReplaceClientModels, not
	// registerResolvedModelsForAuthFenced, so they need the login's reservation here.
	return withReservation(applyModelPrefixes(models, auth.Prefix, cfg.ForceModelPrefix), auth.ReservedClient())
}

func (s *Service) asyncProbeAntigravityCapabilities(ctx context.Context, auth *coreauth.Auth, providerKey string) {
	s.queueAntigravityModelRefresh(ctx, auth, providerKey)
}

func (s *Service) probeAndRegisterAntigravityModels(ctx context.Context, auth *coreauth.Auth, providerKey string, expectedEpoch, expectedRegEpoch uint64) (string, antigravityModelCapabilityHints) {
	expectedKey, hints := s.fetchAntigravityModelCapabilityHints(ctx, auth)
	if antigravityHintsPublished(auth.ID, expectedKey, hints) {
		return expectedKey, hints
	}
	s.applyAntigravityModelHints(ctx, auth, providerKey, hints, expectedKey, expectedEpoch, expectedRegEpoch)
	return expectedKey, hints
}

// antigravityHintsEqual reports whether two catalogs list the same models,
// thinking groups and web search support.
func antigravityHintsEqual(a, b antigravityModelCapabilityHints) bool {
	return maps.Equal(a.ModelIDs, b.ModelIDs) && maps.Equal(a.WebSearchModelIDs, b.WebSearchModelIDs) &&
		maps.Equal(a.thinkingWebSearch, b.thinkingWebSearch) &&
		maps.EqualFunc(a.thinkingGroups, b.thinkingGroups, func(x, y map[string]int) bool { return maps.Equal(x, y) })
}

// antigravityHintsPublished reports whether hints are the catalog already
// published for the account's current registration, so a probe that found no
// change can skip republishing (which would reset the registration epoch).
func antigravityHintsPublished(authID, key string, hints antigravityModelCapabilityHints) bool {
	if hints.ModelIDs == nil || hints.revision == 0 {
		return false
	}
	epoch := GlobalModelRegistry().ClientRegistrationEpoch(authID)
	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()
	entry := antigravityCapabilityCache[key]
	return entry.hints.revision == hints.revision && entry.appliedRevision == hints.revision &&
		entry.appliedEpoch == epoch && antigravityHintsEqual(entry.hints, hints)
}

// Request results change Generation, not these registration inputs. Compare the
// actual model settings so exclusions and account aliases cannot be replayed stale.
func antigravityAuthModelSettingsEqual(a, b *coreauth.Auth) bool {
	return a != nil && b != nil && a.Provider == b.Provider && a.Prefix == b.Prefix &&
		a.RegistrationEpoch == b.RegistrationEpoch && a.Disabled == b.Disabled &&
		(a.Status == coreauth.StatusDisabled) == (b.Status == coreauth.StatusDisabled) &&
		a.AuthKind() == b.AuthKind() && maps.Equal(a.Attributes, b.Attributes)
}

func (s *Service) applyAntigravityModelHints(ctx context.Context, auth *coreauth.Auth, providerKey string, hints antigravityModelCapabilityHints, expectedKey string, expectedEpoch, expectedRegEpoch uint64) {
	if ctx.Err() != nil || s.antigravityHomeEnabled() || s.antigravityCapabilityKey(auth) != expectedKey {
		return
	}
	if hints.ModelIDs == nil && len(hints.WebSearchModelIDs) == 0 {
		return
	}
	if s.coreManager != nil {
		current, exists := s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || current.Disabled || current.Provider != auth.Provider || current.RegistrationEpoch != expectedEpoch || !antigravityAuthModelSettingsEqual(current, auth) || s.antigravityCapabilityKey(current) != expectedKey {
			return
		}
	}
	var updated bool
	if hints.ModelIDs != nil {
		// Keep the config snapshot stable through publication. Registry CAS must
		// remain strict: an epoch from another publisher may use newer auth settings.
		s.cfgMu.RLock()
		models := s.antigravityModelsForHintsWithConfig(auth, hints, s.cfg)
		// Fence the cache-to-registry publication as well as the network result.
		// A newer successful catalog must never be replaced by an older caller.
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[expectedKey]
		if entry.hints.revision != hints.revision {
			antigravityCapabilityMu.Unlock()
			s.cfgMu.RUnlock()
			return
		}
		reg := registry.GetGlobalRegistry()
		var appliedEpoch uint64
		appliedEpoch, updated = reg.ReplaceClientModels(auth.ID, providerKey, expectedRegEpoch, models)
		if updated {
			entry.appliedRevision = hints.revision
			entry.appliedEpoch = appliedEpoch
			antigravityCapabilityCache[expectedKey] = entry
			coreauth.StoreAntigravityThinkingGroups(auth, hints.thinkingGroups, hints.thinkingWebSearch)
			recordUncataloguedAntigravityModels(auth.ID, hints)
		}
		antigravityCapabilityMu.Unlock()
		s.cfgMu.RUnlock()
		// A removal that ran since the fence check has already forgotten the
		// credential; do not leave its report behind. The manager is read
		// outside the locks above.
		if updated && s.coreManager != nil {
			if _, exists := s.coreManager.GetByID(auth.ID); !exists {
				registry.ForgetAccountModels(auth.ID)
			}
		}
	} else {
		// Older capability-only responses cannot revoke model entitlements.
		aliasMap := s.buildAntigravityReverseAliasMap(auth)
		updated = GlobalModelRegistry().ApplyClientModelCapabilities(auth.ID, expectedRegEpoch, func(id string, info *ModelInfo) {
			if _, ok := hints.WebSearchModelIDs[resolveAntigravityUpstreamModelID(id, auth.Prefix, aliasMap)]; ok {
				info.SupportsWebSearch = true
			}
		})
	}
	if updated && s.coreManager != nil {
		s.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
		s.coreManager.RefreshSchedulerEntry(auth.ID)
	}
}

// refreshAntigravityModels schedules account refreshes without waiting for the batch.
// One unfinished request must not block other accounts' retry or expiry deadlines.
// Network concurrency remains bounded by antigravityProbeSlots.
func (s *Service) refreshAntigravityModels(ctx context.Context) {
	if s == nil || s.coreManager == nil || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A version change also invalidates connected probes. Cancel them before
	// queuing successors so a stalled old request cannot hold its account worker.
	s.cancelStaleAntigravityProbes("")
	s.refreshAntigravityAccounts(ctx, s.coreManager.List())
}

func (s *Service) refreshAntigravityAccounts(ctx context.Context, auths []*coreauth.Auth) {
	for _, auth := range auths {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		snapshot := auth.Clone()
		key := s.antigravityCapabilityKey(snapshot)
		token, _ := snapshot.Metadata["access_token"].(string)
		failureKey := key + fmt.Sprintf("/%x", sha256.Sum256([]byte(strings.TrimSpace(token))))
		epoch := GlobalModelRegistry().ClientRegistrationEpoch(snapshot.ID)
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		registered := entry.appliedRevision == entry.hints.revision && entry.appliedEpoch == epoch
		persisted := s.coreManager == nil || entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		fresh := (antigravityNowFunc().Before(entry.expiresAt) && registered && persisted) || antigravityNowFunc().Before(antigravityAuthFailureCache[failureKey].nextRetry)
		antigravityCapabilityMu.RUnlock()
		if fresh {
			continue
		}
		s.scheduleAntigravityModelRefresh(ctx, snapshot)
	}
}

func (s *Service) scheduleAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth) {
	s.queueAntigravityModelRefresh(ctx, auth, "antigravity")
}

// antigravityRefreshSchedule holds each account's next model read, so that a
// wake or a due retry touches its own accounts. With thousands of accounts there
// are thousands of both, and copying the pool for each is quadratic.
type antigravityRefreshSchedule struct {
	service   *Service
	deadlines map[string]time.Time
	// nextScan bounds how long accounts or config changes that bypass a wake
	// stay undiscovered.
	nextScan time.Time
}

func (s *Service) newAntigravityRefreshSchedule() *antigravityRefreshSchedule {
	schedule := &antigravityRefreshSchedule{service: s, deadlines: make(map[string]time.Time)}
	schedule.nextScan = antigravityNowFunc().Add(antigravityRefreshScanInterval)
	if s.coreManager != nil {
		schedule.update(s.coreManager.List())
	}
	return schedule
}

// update preserves retry jitter in actual scheduling, rather than rounding every
// account's deadline up to the same minute tick.
func (r *antigravityRefreshSchedule) update(auths []*coreauth.Auth) {
	now := antigravityNowFunc()
	home := r.service.antigravityHomeEnabled()
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if due, scheduled := r.deadlines[auth.ID]; scheduled && !due.After(now) {
			continue // A wake must not postpone a retry that is already due.
		}
		delete(r.deadlines, auth.ID)
		if home || auth.Disabled || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		key := r.service.antigravityCapabilityKey(auth)
		token, _ := auth.Metadata["access_token"].(string)
		failureKey := key + fmt.Sprintf("/%x", sha256.Sum256([]byte(strings.TrimSpace(token))))
		antigravityCapabilityMu.RLock()
		retry := antigravityAuthFailureCache[failureKey].nextRetry
		expiry := antigravityCapabilityCache[key].expiresAt
		antigravityCapabilityMu.RUnlock()
		for _, deadline := range []time.Time{retry, expiry} {
			if next, scheduled := r.deadlines[auth.ID]; deadline.After(now) && (!scheduled || deadline.Before(next)) {
				r.deadlines[auth.ID] = deadline
			}
		}
	}
}

// wake takes in the accounts signalled since the last call.
func (r *antigravityRefreshSchedule) wake() {
	changed := r.service.takeAntigravityRefreshChanges()
	if r.service.coreManager == nil {
		return
	}
	if _, all := changed[""]; all {
		r.update(r.service.coreManager.List())
		return
	}
	r.update(r.accounts(changed))
}

// refresh reads the accounts that are due, or scans the pool when that is due.
func (r *antigravityRefreshSchedule) refresh(ctx context.Context) {
	now := antigravityNowFunc()
	scan := !now.Before(r.nextScan)
	if scan {
		r.nextScan = now.Add(antigravityRefreshScanInterval)
	}
	if r.service.coreManager == nil {
		return
	}
	if scan {
		r.service.refreshAntigravityModels(ctx)
		clear(r.deadlines)
		r.update(r.service.coreManager.List())
		return
	}
	due := make(map[string]struct{})
	for id, deadline := range r.deadlines {
		if !deadline.After(now) {
			due[id] = struct{}{}
			delete(r.deadlines, id)
		}
	}
	auths := r.accounts(due)
	if !r.service.antigravityHomeEnabled() {
		r.service.refreshAntigravityAccounts(ctx, auths)
	}
	r.update(auths)
}

func (r *antigravityRefreshSchedule) accounts(ids map[string]struct{}) []*coreauth.Auth {
	auths := make([]*coreauth.Auth, 0, len(ids))
	for id := range ids {
		if auth, ok := r.service.coreManager.GetByID(id); ok {
			auths = append(auths, auth)
		}
	}
	return auths
}

func (r *antigravityRefreshSchedule) delay() time.Duration {
	next := r.nextScan
	for _, deadline := range r.deadlines {
		if deadline.Before(next) {
			next = deadline
		}
	}
	return max(0, next.Sub(antigravityNowFunc()))
}

func (s *Service) runAntigravityModelRefresh(ctx context.Context) {
	wake := s.antigravityModelRefreshWake()
	schedule := s.newAntigravityRefreshSchedule()
	timer := time.NewTimer(schedule.delay())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			schedule.wake()
		case <-timer.C:
			schedule.refresh(ctx)
		}
		timer.Reset(schedule.delay())
	}
}

func (s *Service) buildAntigravityReverseAliasMap(auth *coreauth.Auth) map[string]string {
	if auth == nil {
		return nil
	}
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	channel := coreauth.OAuthModelAliasChannel(auth.Provider, auth.AuthKind())
	aliases := oauthModelAliasesForAuth(cfg, channel, auth.Attributes)
	if len(aliases) == 0 {
		return nil
	}
	aliasMap := make(map[string]string, len(aliases))
	for _, entry := range aliases {
		aliasName := strings.ToLower(strings.TrimSpace(entry.Alias))
		upstreamName := strings.ToLower(strings.TrimSpace(entry.Name))
		if aliasName != "" && upstreamName != "" {
			aliasMap[aliasName] = upstreamName
		}
	}
	return aliasMap
}

func resolveAntigravityUpstreamModelID(modelID string, prefix string, aliasMap map[string]string) string {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	prefix = strings.ToLower(strings.Trim(strings.TrimSpace(prefix), "/"))
	unprefixed := modelID
	if prefix != "" && strings.HasPrefix(modelID, prefix+"/") {
		unprefixed = modelID[len(prefix)+1:]
	}
	if len(aliasMap) > 0 {
		if upstream, ok := aliasMap[unprefixed]; ok && upstream != "" {
			return upstream
		}
	}
	return unprefixed
}
