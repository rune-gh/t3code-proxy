package cliproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/modelconfig"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/internal/util"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	log "github.com/sirupsen/logrus"
)

// An OpenAI-compatible upstream with discover-models lists the chat models its
// GET {base-url}/models reports, so a model the provider ships reaches clients
// without anyone editing its models list. Reads share the account model
// discovery schedule (interval, jitter, backoff, Retry-After) and are fenced on
// a fingerprint of the upstream's configuration and reading credential. The
// registry keeps one list per upstream; see internal/registry/upstream_models.go.

// upstreamModelsStateKey keys an upstream's schedule in accountModelsState,
// apart from credential IDs.
func upstreamModelsStateKey(name string) string {
	return "upstream:" + strings.ToLower(strings.TrimSpace(name))
}

// upstreamModelsCompat returns the enabled upstream named name when it opts in
// to model discovery. Home mode owns provider configuration, so it never does.
func upstreamModelsCompat(cfg *config.Config, name string) *config.OpenAICompatibility {
	if cfg == nil || cfg.Home.Enabled {
		return nil
	}
	name = strings.TrimSpace(name)
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if strings.EqualFold(strings.TrimSpace(compat.Name), name) {
			if compat.Disabled || !compat.DiscoverModels || strings.TrimSpace(compat.BaseURL) == "" {
				return nil
			}
			return compat
		}
	}
	return nil
}

// upstreamModelsReader returns the credential an upstream's list is read with:
// the enabled credential of its first api-key-entries key, or its keyless
// credential when it has no keys.
func (s *Service) upstreamModelsReader(compat *config.OpenAICompatibility) *coreauth.Auth {
	if s == nil || s.coreManager == nil || compat == nil {
		return nil
	}
	base := strings.TrimSpace(compat.BaseURL)
	var candidates []*coreauth.Auth
	for _, a := range s.coreManager.List() {
		if a == nil || a.Disabled || a.Attributes == nil || a.AuthSourceKind() != coreauth.AuthSourceConfig ||
			!strings.EqualFold(strings.TrimSpace(a.Attributes["compat_name"]), strings.TrimSpace(compat.Name)) ||
			strings.TrimSpace(a.Attributes["base_url"]) != base {
			continue
		}
		candidates = append(candidates, a)
	}
	slices.SortFunc(candidates, func(a, b *coreauth.Auth) int { return strings.Compare(a.ID, b.ID) })
	keyed := false
	for _, entry := range compat.APIKeyEntries {
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		keyed = true
		for _, a := range candidates {
			if a.Attributes[coreauth.AttributeAPIKey] == key {
				return a
			}
		}
	}
	if keyed {
		return nil
	}
	for _, a := range candidates {
		if a.Attributes[coreauth.AttributeAPIKey] == "" {
			return a
		}
	}
	return nil
}

// upstreamModelsFingerprint names what a list read depends on: the upstream,
// its base URL and headers, the global proxy and the reading credential (whose
// ID covers its key, proxy and connection pool). It is hashed so header values
// are not kept around.
func upstreamModelsFingerprint(cfg *config.Config, compat *config.OpenAICompatibility, reader *coreauth.Auth) string {
	hash := sha256.New()
	write := func(value string) {
		hash.Write([]byte(value))
		hash.Write([]byte{0})
	}
	write(strings.ToLower(strings.TrimSpace(compat.Name)))
	write(strings.TrimSpace(compat.BaseURL))
	if cfg != nil {
		write(strings.TrimSpace(cfg.ProxyURL))
	}
	write(reader.ID)
	headers := make([]string, 0, len(compat.Headers))
	for key := range compat.Headers {
		headers = append(headers, key)
	}
	slices.Sort(headers)
	for _, key := range headers {
		write(key)
		write(compat.Headers[key])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// upstreamModelsCurrent returns the upstream's current fingerprint, or
// errAccountModelsGone when it no longer opts in or has no usable credential.
func (s *Service) upstreamModelsCurrent(cfg *config.Config, name string) (*config.OpenAICompatibility, *coreauth.Auth, string, error) {
	compat := upstreamModelsCompat(cfg, name)
	if compat == nil {
		return nil, nil, "", errAccountModelsGone
	}
	reader := s.upstreamModelsReader(compat)
	if reader == nil {
		return nil, nil, "", errAccountModelsGone
	}
	return compat, reader, upstreamModelsFingerprint(cfg, compat, reader), nil
}

// forgetUpstreamModels drops an upstream's list and read schedule.
func (s *Service) forgetUpstreamModels(name string) {
	registry.ForgetUpstreamModels(name)
	if s != nil {
		s.accountModels.forget(upstreamModelsStateKey(name))
	}
}

// refreshUpstreamModelsAsync reads the upstream's model list in the background
// when a read is due. It does nothing before the service runs.
func (s *Service) refreshUpstreamModelsAsync(name string) {
	if s == nil || s.coreManager == nil {
		return
	}
	if upstreamModelsCompat(s.currentConfig(), name) == nil {
		if registry.UpstreamModelsRecorded(name) {
			s.forgetUpstreamModels(name)
		}
		return
	}
	lifetime := s.serviceLifetime()
	if lifetime == nil || lifetime.Err() != nil {
		return
	}
	key := upstreamModelsStateKey(name)
	if !s.accountModels.claim(key) {
		return
	}
	go func() {
		slot := s.accountModels.slot(key)
		select {
		case slot <- struct{}{}:
		case <-lifetime.Done():
			s.accountModels.finish(key, nil, true)
			return
		}
		errRefresh := s.refreshUpstreamModels(lifetime, name)
		<-slot
		stale := errors.Is(errRefresh, errAccountModelsStale)
		forget := stale || errors.Is(errRefresh, errAccountModelsGone)
		if errRefresh != nil && !forget && lifetime.Err() == nil {
			log.WithError(errRefresh).WithField("upstream", name).Warn("upstream models: read failed")
		}
		s.accountModels.finish(key, errRefresh, forget)
		if upstreamModelsCompat(s.currentConfig(), name) == nil {
			s.accountModels.forget(key)
		} else if stale {
			// Read again for the new configuration instead of at the next sweep.
			s.refreshUpstreamModelsAsync(name)
		}
	}()
}

// refreshUpstreamModels reads one upstream's model list, records it, and
// re-registers the upstream's credentials when the list changed. A failed read
// keeps the last good list. The list is recorded only while the upstream's
// configuration and reading credential still match the ones it was read with.
func (s *Service) refreshUpstreamModels(ctx context.Context, name string) error {
	cfg := s.currentConfig()
	compat, reader, fingerprint, errCurrent := s.upstreamModelsCurrent(cfg, name)
	if errCurrent != nil {
		registry.ForgetUpstreamModels(name)
		return errCurrent
	}
	baseURL := strings.TrimRight(strings.TrimSpace(compat.BaseURL), "/")
	source := accountModelSource{
		request: func(ctx context.Context, _ *config.Config, _ *coreauth.Auth) (*http.Request, error) {
			req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
			if errReq != nil {
				return nil, errReq
			}
			req.Header.Set("Accept", "application/json")
			return req, nil
		},
	}
	body, errRead := s.readAccountModels(ctx, reader, source)
	var models []registry.UpstreamModel
	if errRead == nil {
		models, errRead = registry.ParseOpenAICompatModels(body, time.Now())
	}
	// The configuration can be reloaded while the list is read. Check before
	// recording or backing off, so a list read for an old base URL, key or
	// header set is never recorded and a changed upstream reads at once.
	if errFence := s.upstreamModelsFence(name, fingerprint); errFence != nil {
		return errFence
	}
	if errRead != nil {
		return errRead
	}
	providerKey := util.OpenAICompatibleProviderKey(compat.Name)
	changed := registry.SetUpstreamModels(compat.Name, providerKey, fingerprint, models)
	if errFence := s.upstreamModelsFence(name, fingerprint); errFence != nil {
		return errFence
	}
	if changed {
		for _, a := range s.coreManager.List() {
			if a != nil && !a.Disabled && a.Attributes != nil && strings.EqualFold(strings.TrimSpace(a.Attributes["compat_name"]), strings.TrimSpace(compat.Name)) {
				s.refreshModelRegistrationForAuth(a)
			}
		}
	}
	return nil
}

// upstreamModelsFence drops the upstream's list and reports why when its
// configuration or reading credential no longer matches fingerprint.
func (s *Service) upstreamModelsFence(name, fingerprint string) error {
	_, _, current, errCurrent := s.upstreamModelsCurrent(s.currentConfig(), name)
	if errCurrent != nil {
		registry.ForgetUpstreamModels(name)
		return errCurrent
	}
	if current != fingerprint {
		registry.ForgetUpstreamModels(name)
		return errAccountModelsStale
	}
	return nil
}

// refreshUpstreamModelsDue schedules a read for every upstream that opts in
// and drops the lists of upstreams that no longer do.
func (s *Service) refreshUpstreamModelsDue() {
	if s == nil {
		return
	}
	cfg := s.currentConfig()
	for _, name := range registry.UpstreamModelNames() {
		if upstreamModelsCompat(cfg, name) == nil {
			s.forgetUpstreamModels(name)
		}
	}
	if cfg == nil {
		return
	}
	for i := range cfg.OpenAICompatibility {
		if compat := &cfg.OpenAICompatibility[i]; compat.DiscoverModels && !compat.Disabled {
			s.refreshUpstreamModelsAsync(compat.Name)
		}
	}
}

// withUpstreamModels appends the models the upstream listed that its models
// list does not declare, built as if they were configured, and schedules a
// read when one is due. models is the configured list and is not modified.
func (s *Service) withUpstreamModels(cfg *config.Config, compat *config.OpenAICompatibility, models []*ModelInfo) []*ModelInfo {
	if s == nil || compat == nil {
		return models
	}
	if !compat.DiscoverModels || upstreamModelsCompat(cfg, compat.Name) == nil {
		if registry.UpstreamModelsRecorded(compat.Name) {
			s.forgetUpstreamModels(compat.Name)
		}
		return models
	}
	s.refreshUpstreamModelsAsync(compat.Name)
	_, _, fingerprint, errCurrent := s.upstreamModelsCurrent(cfg, compat.Name)
	if errCurrent != nil {
		return models
	}
	declared := make([]string, 0, 2*len(compat.Models))
	for _, model := range compat.Models {
		declared = append(declared, model.Name, model.Alias)
	}
	discovered := registry.UndeclaredUpstreamModels(compat.Name, fingerprint, declared)
	if len(discovered) == 0 {
		return models
	}
	return append(slices.Clone(models), buildUpstreamModels(compat, discovered)...)
}

// buildUpstreamModels builds discovered models the way a models list entry
// with alias = name = the upstream ID would be built. The upstream's reasoning
// efforts, when it lists them, replace the built-in defaults.
func buildUpstreamModels(compat *config.OpenAICompatibility, discovered []registry.UpstreamModel) []*ModelInfo {
	entries := make([]config.OpenAICompatibilityModel, 0, len(discovered))
	for _, model := range discovered {
		modalities := []string{"text"}
		if model.Vision {
			modalities = append(modalities, "image")
		}
		entries = append(entries, config.OpenAICompatibilityModel{
			Name:             model.ID,
			Alias:            model.ID,
			DisplayName:      model.DisplayName,
			MaxContextLength: model.ContextLength,
			InputModalities:  modalities,
		})
	}
	infos := buildOpenAICompatibilityConfigModels(&config.OpenAICompatibility{Name: compat.Name, BaseURL: compat.BaseURL, Models: entries})
	byID := make(map[string]registry.UpstreamModel, len(discovered))
	for _, model := range discovered {
		byID[model.ID] = model
	}
	for _, info := range infos {
		if model, ok := byID[info.ID]; ok && model.ThinkingKnown {
			info.Thinking = modelconfig.NormalizeThinkingSupport(model.Thinking)
		}
	}
	return infos
}
