package cliproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/modelconfig"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	log "github.com/sirupsen/logrus"
)

// An OpenAI-compatible upstream with discover-models lists the chat models its
// GET {base-url}/models reports, so a model the provider ships reaches clients
// without anyone editing its models list. Reads share the account model
// discovery schedule (interval, jitter, backoff, Retry-After) and are fenced on
// a fingerprint of the upstream's configuration and credentials. The registry
// keeps one list per upstream entry; see internal/registry/upstream_models.go.

// upstreamModelsKey names one upstream entry: its position in
// openai-compatibility and its name. Entries that share a name keep their own
// list and schedule, and a reordered or renamed entry starts afresh.
func upstreamModelsKey(index int, name string) string {
	return strconv.Itoa(index) + ":" + strings.ToLower(strings.TrimSpace(name))
}

// upstreamModelsStateKey keys an upstream's schedule in accountModelsState,
// apart from credential IDs.
func upstreamModelsStateKey(key string) string { return "upstream:" + key }

// upstreamModelsCompat returns the enabled upstream entry key names when it
// opts in to model discovery, and its index. Home mode owns provider
// configuration, so it never does.
func upstreamModelsCompat(cfg *config.Config, key string) (*config.OpenAICompatibility, int) {
	if cfg == nil || cfg.Home.Enabled {
		return nil, -1
	}
	for i := range cfg.OpenAICompatibility {
		compat := &cfg.OpenAICompatibility[i]
		if upstreamModelsKey(i, compat.Name) != key {
			continue
		}
		if compat.Disabled || !compat.DiscoverModels || strings.TrimSpace(compat.BaseURL) == "" {
			return nil, -1
		}
		return compat, i
	}
	return nil, -1
}

// upstreamModelsIndex returns compat's position in cfg, or -1 when compat is
// not one of cfg's entries.
func upstreamModelsIndex(cfg *config.Config, compat *config.OpenAICompatibility) int {
	if cfg == nil || compat == nil {
		return -1
	}
	for i := range cfg.OpenAICompatibility {
		if &cfg.OpenAICompatibility[i] == compat {
			return i
		}
	}
	return -1
}

// upstreamModelsAuth reports whether a belongs to the upstream entry at index.
func upstreamModelsAuth(a *coreauth.Auth, compat *config.OpenAICompatibility, index int) bool {
	return a != nil && a.Attributes != nil && a.AuthSourceKind() == coreauth.AuthSourceConfig &&
		a.Attributes[coreauth.AttributeConfigIndex] == strconv.Itoa(index) &&
		strings.EqualFold(strings.TrimSpace(a.Attributes["compat_name"]), strings.TrimSpace(compat.Name))
}

// upstreamModelsReaders returns the credentials an upstream entry's list can be
// read with, in api-key-entries order: the enabled credential of each key, or
// its keyless credential when it has no keys.
func (s *Service) upstreamModelsReaders(compat *config.OpenAICompatibility, index int) []*coreauth.Auth {
	if s == nil || s.coreManager == nil || compat == nil {
		return nil
	}
	base := strings.TrimSpace(compat.BaseURL)
	var candidates []*coreauth.Auth
	for _, a := range s.coreManager.List() {
		if a == nil || a.Disabled || !upstreamModelsAuth(a, compat, index) || strings.TrimSpace(a.Attributes["base_url"]) != base {
			continue
		}
		candidates = append(candidates, a)
	}
	slices.SortFunc(candidates, func(a, b *coreauth.Auth) int { return strings.Compare(a.ID, b.ID) })
	var readers []*coreauth.Auth
	keyed := false
	for _, entry := range compat.APIKeyEntries {
		key := strings.TrimSpace(entry.APIKey)
		if key == "" {
			continue
		}
		keyed = true
		for _, a := range candidates {
			if a.Attributes[coreauth.AttributeAPIKey] == key && !slices.Contains(readers, a) {
				readers = append(readers, a)
				break
			}
		}
	}
	if keyed {
		return readers
	}
	for _, a := range candidates {
		if a.Attributes[coreauth.AttributeAPIKey] == "" {
			return []*coreauth.Auth{a}
		}
	}
	return nil
}

// upstreamModelsFingerprint names what a list read depends on: the upstream,
// its base URL and headers, the global proxy and the credentials it can read
// with (whose IDs cover their key, proxy and connection pool). It is hashed so
// header values are not kept around.
func upstreamModelsFingerprint(cfg *config.Config, compat *config.OpenAICompatibility, readers []*coreauth.Auth) string {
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
	for _, reader := range readers {
		write(reader.ID)
	}
	write("")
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

// upstreamModelsCurrent returns the upstream entry, its readers and its
// current fingerprint, or errAccountModelsGone when it no longer opts in or
// has no usable credential.
func (s *Service) upstreamModelsCurrent(cfg *config.Config, key string) (*config.OpenAICompatibility, int, []*coreauth.Auth, string, error) {
	compat, index := upstreamModelsCompat(cfg, key)
	if compat == nil {
		return nil, -1, nil, "", errAccountModelsGone
	}
	readers := s.upstreamModelsReaders(compat, index)
	if len(readers) == 0 {
		return nil, -1, nil, "", errAccountModelsGone
	}
	return compat, index, readers, upstreamModelsFingerprint(cfg, compat, readers), nil
}

// forgetUpstreamModels drops an upstream entry's list and read schedule.
func (s *Service) forgetUpstreamModels(key string) {
	registry.ForgetUpstreamModels(key)
	if s != nil {
		s.accountModels.forget(upstreamModelsStateKey(key))
	}
}

// refreshUpstreamModelsAsync reads the upstream entry's model list in the
// background when a read is due. It does nothing before the service runs.
func (s *Service) refreshUpstreamModelsAsync(key string) {
	if s == nil || s.coreManager == nil {
		return
	}
	if compat, _ := upstreamModelsCompat(s.currentConfig(), key); compat == nil {
		if registry.UpstreamModelsRecorded(key) {
			s.forgetUpstreamModels(key)
		}
		return
	}
	lifetime := s.serviceLifetime()
	if lifetime == nil || lifetime.Err() != nil {
		return
	}
	stateKey := upstreamModelsStateKey(key)
	if !s.accountModels.claim(stateKey) {
		return
	}
	go func() {
		slot := s.accountModels.slot(stateKey)
		select {
		case slot <- struct{}{}:
		case <-lifetime.Done():
			s.accountModels.finish(stateKey, nil, true)
			return
		}
		errRefresh := s.refreshUpstreamModels(lifetime, key)
		<-slot
		stale := errors.Is(errRefresh, errAccountModelsStale)
		forget := stale || errors.Is(errRefresh, errAccountModelsGone)
		if errRefresh != nil && !forget && lifetime.Err() == nil {
			log.WithError(errRefresh).WithField("upstream", key).Warn("upstream models: read failed")
		}
		s.accountModels.finish(stateKey, errRefresh, forget)
		if compat, _ := upstreamModelsCompat(s.currentConfig(), key); compat == nil {
			s.accountModels.forget(stateKey)
		} else if stale {
			// Read again for the new configuration instead of at the next sweep.
			s.refreshUpstreamModelsAsync(key)
		}
	}()
}

// upstreamModelsAuthRejected reports whether a read failed because the
// upstream refused the credential, so another key may still work.
func upstreamModelsAuthRejected(errRead error) bool {
	var httpErr *accountModelsHTTPError
	return errors.As(errRead, &httpErr) && (httpErr.status == http.StatusUnauthorized || httpErr.status == http.StatusForbidden)
}

// refreshUpstreamModels reads one upstream entry's model list, records it,
// and re-registers the entry's credentials when the list changed. A key the
// upstream refuses (401, 403) hands the read to the entry's next key; any
// other failure ends the read. A failed read keeps the last good list. The
// list is recorded only while the entry's configuration and credentials still
// match the ones it was read with.
func (s *Service) refreshUpstreamModels(ctx context.Context, key string) error {
	cfg := s.currentConfig()
	compat, index, readers, fingerprint, errCurrent := s.upstreamModelsCurrent(cfg, key)
	if errCurrent != nil {
		registry.ForgetUpstreamModels(key)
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
	var body []byte
	var errRead error
	for i, reader := range readers {
		body, errRead = s.readAccountModels(ctx, reader, source)
		if !upstreamModelsAuthRejected(errRead) || i == len(readers)-1 {
			break
		}
		log.WithError(errRead).WithFields(log.Fields{"upstream": compat.Name, "auth_id": reader.ID}).
			Debug("upstream models: key refused, reading with the next key")
	}
	var models []registry.UpstreamModel
	if errRead == nil {
		models, errRead = registry.ParseOpenAICompatModels(body, time.Now())
	}
	// The configuration can be reloaded while the list is read. Check before
	// recording or backing off, so a list read for an old base URL, key or
	// header set is never recorded and a changed upstream reads at once.
	if errFence := s.upstreamModelsFence(key, fingerprint); errFence != nil {
		return errFence
	}
	if errRead != nil {
		return errRead
	}
	changed := registry.SetUpstreamModels(key, compat.Name, fingerprint, models)
	if errFence := s.upstreamModelsFence(key, fingerprint); errFence != nil {
		return errFence
	}
	if changed {
		for _, a := range s.coreManager.List() {
			if a != nil && !a.Disabled && upstreamModelsAuth(a, compat, index) {
				s.refreshModelRegistrationForAuth(a)
			}
		}
	}
	return nil
}

// upstreamModelsFence drops the upstream entry's list and reports why when
// its configuration or credentials no longer match fingerprint.
func (s *Service) upstreamModelsFence(key, fingerprint string) error {
	_, _, _, current, errCurrent := s.upstreamModelsCurrent(s.currentConfig(), key)
	if errCurrent != nil {
		registry.ForgetUpstreamModels(key)
		return errCurrent
	}
	if current != fingerprint {
		registry.ForgetUpstreamModels(key)
		return errAccountModelsStale
	}
	return nil
}

// refreshUpstreamModelsDue schedules a read for every upstream entry that opts
// in and drops the lists of entries that no longer do.
func (s *Service) refreshUpstreamModelsDue() {
	if s == nil {
		return
	}
	cfg := s.currentConfig()
	for _, key := range registry.UpstreamModelKeys() {
		if compat, _ := upstreamModelsCompat(cfg, key); compat == nil {
			s.forgetUpstreamModels(key)
		}
	}
	if cfg == nil {
		return
	}
	for i := range cfg.OpenAICompatibility {
		if compat := &cfg.OpenAICompatibility[i]; compat.DiscoverModels && !compat.Disabled {
			s.refreshUpstreamModelsAsync(upstreamModelsKey(i, compat.Name))
		}
	}
}

// withUpstreamModels appends the models the upstream entry listed that its
// models list does not declare, built as if they were configured, and
// schedules a read when one is due. compat must be one of cfg's entries;
// models is the configured list and is not modified. clientID is the
// credential being registered, recorded for the discovered-models report.
func (s *Service) withUpstreamModels(cfg *config.Config, compat *config.OpenAICompatibility, models []*ModelInfo, clientID string) []*ModelInfo {
	index := upstreamModelsIndex(cfg, compat)
	if s == nil || index < 0 {
		return models
	}
	key := upstreamModelsKey(index, compat.Name)
	if opted, _ := upstreamModelsCompat(cfg, key); opted == nil {
		// Only this entry's own list is dropped: a same-named entry that opts
		// in keeps its list under its own key.
		if registry.UpstreamModelsRecorded(key) {
			s.forgetUpstreamModels(key)
		}
		return models
	}
	s.refreshUpstreamModelsAsync(key)
	_, _, _, fingerprint, errCurrent := s.upstreamModelsCurrent(cfg, key)
	if errCurrent != nil {
		return models
	}
	declared := make([]string, 0, 2*len(compat.Models))
	for _, model := range compat.Models {
		declared = append(declared, model.Name, model.Alias)
	}
	discovered := registry.UndeclaredUpstreamModels(key, fingerprint, declared, clientID)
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
