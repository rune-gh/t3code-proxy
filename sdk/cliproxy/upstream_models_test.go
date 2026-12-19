package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

const (
	upstreamTestProvider = "openai-compatible-mistral-vibe"
	upstreamTestAuthID   = "mistral-vibe-key-1"
	upstreamTestKey      = "0:mistral-vibe"
	// upstreamListFull lists a model the config declares (with another name),
	// a new chat model, a new alias and a non-chat model.
	upstreamListFull = `{"object":"list","data":[
{"id":"mistral-medium-latest","name":"mistral-medium-latest","max_context_length":262144,"reasoning_efforts":["none","high"],"capabilities":{"completion_chat":true,"vision":true,"reasoning":true}},
{"id":"mistral-5-flash","name":"mistral-5-flash","max_context_length":1048576,"reasoning_efforts":["low","high","max"],"capabilities":{"completion_chat":true,"vision":true,"reasoning":true}},
{"id":"mistral-5-0-flash","name":"mistral-5-flash","max_context_length":1048576,"reasoning_efforts":["low","high","max"],"capabilities":{"completion_chat":true,"vision":true,"reasoning":true}},
{"id":"mistral-embed","name":"mistral-embed-2312","max_context_length":8192,"capabilities":{"completion_chat":false,"embedding":true}}
]}`
	upstreamListShort = `{"object":"list","data":[
{"id":"mistral-5-flash","name":"mistral-5-flash","max_context_length":1048576,"reasoning_efforts":["low","high","max"],"capabilities":{"completion_chat":true,"vision":true,"reasoning":true}}
]}`
)

func upstreamTestConfig(forcePrefix bool) *config.Config {
	cfg := &config.Config{}
	cfg.ForceModelPrefix = forcePrefix
	cfg.OpenAICompatibility = []config.OpenAICompatibility{{
		Name:           "mistral-vibe",
		Prefix:         "vibe",
		BaseURL:        "https://api.mistral.ai/v1",
		DiscoverModels: true,
		APIKeyEntries:  []config.OpenAICompatibilityAPIKey{{APIKey: "test-key"}},
		Models: []config.OpenAICompatibilityModel{{
			Name:        "mistral-medium-latest",
			Alias:       "mistral-medium-latest",
			DisplayName: "Configured Medium",
			Thinking:    &registry.ThinkingSupport{Levels: []string{"high"}},
		}},
	}}
	return cfg
}

func upstreamTestAuth() *coreauth.Auth {
	return &coreauth.Auth{
		ID:       upstreamTestAuthID,
		Provider: upstreamTestProvider,
		Label:    "mistral-vibe",
		Prefix:   "vibe",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source":          "config:mistral-vibe[test]",
			"base_url":        "https://api.mistral.ai/v1",
			"compat_name":     "mistral-vibe",
			"provider_key":    upstreamTestProvider,
			"config_index":    "0",
			"api_key":         "test-key",
			"discover_models": "true",
		},
	}
}

func newUpstreamModelsTestService(t *testing.T, cfg *config.Config) (*Service, *accountModelsExecutor) {
	t.Helper()
	return newUpstreamModelsTestServiceWithAuth(t, cfg, upstreamTestAuth())
}

func newUpstreamModelsTestServiceWithAuth(t *testing.T, cfg *config.Config, auth *coreauth.Auth) (*Service, *accountModelsExecutor) {
	t.Helper()
	registry.ResetUpstreamModels()
	exec := &accountModelsExecutor{provider: upstreamTestProvider}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	svc := &Service{cfg: cfg, coreManager: manager}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register: %v", err)
	}
	svc.registerModelsForAuth(context.Background(), auth)
	t.Cleanup(func() {
		registry.ResetUpstreamModels()
		GlobalModelRegistry().UnregisterClient(upstreamTestAuthID)
	})
	return svc, exec
}

// readUpstreamModels runs one read through the fake executor, bound again
// because re-registration binds the real OpenAI-compatible executor.
func readUpstreamModels(svc *Service, exec *accountModelsExecutor) error {
	svc.coreManager.RegisterExecutor(exec)
	return svc.refreshUpstreamModels(context.Background(), upstreamTestKey)
}

// reregisterUpstreamTestAuth registers the manager's copy of the test
// credential again, as a config reload does.
func reregisterUpstreamTestAuth(t *testing.T, svc *Service) {
	t.Helper()
	current, ok := svc.coreManager.GetByID(upstreamTestAuthID)
	if !ok {
		t.Fatal("test credential missing")
	}
	svc.registerModelsForAuth(context.Background(), current)
}

func registeredModel(authID, id string) *ModelInfo {
	for _, model := range GlobalModelRegistry().GetModelsForClient(authID) {
		if model != nil && model.ID == id {
			return model
		}
	}
	return nil
}

func TestUpstreamModelsRegisterUndeclaredChatModelsBehindTheForcedPrefix(t *testing.T) {
	svc, exec := newUpstreamModelsTestService(t, upstreamTestConfig(true))
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListFull})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(exec.reqs) != 1 || exec.reqs[0].URL.String() != "https://api.mistral.ai/v1/models" {
		t.Fatalf("requests = %v, want one GET of the upstream's /models", exec.reqs)
	}

	ids := registeredModelIDs(upstreamTestAuthID)
	for _, want := range []string{"vibe/mistral-medium-latest", "vibe/mistral-5-flash", "vibe/mistral-5-0-flash"} {
		if !ids[want] {
			t.Fatalf("registered %v, want %s", ids, want)
		}
	}
	for _, unwanted := range []string{"mistral-5-flash", "vibe/mistral-embed", "mistral-embed"} {
		if ids[unwanted] {
			t.Fatalf("registered %v, must not list %s (forced prefix, non-chat)", ids, unwanted)
		}
	}

	configured := registeredModel(upstreamTestAuthID, "vibe/mistral-medium-latest")
	if configured.DisplayName != "Configured Medium" || configured.Thinking == nil || !slices.Equal(configured.Thinking.Levels, []string{"high"}) {
		t.Fatalf("configured entry = %+v thinking %+v, want the config's display name and thinking", configured, configured.Thinking)
	}
	alias := registeredModel(upstreamTestAuthID, "vibe/mistral-5-0-flash")
	if alias.DisplayName != "mistral-5-flash" || alias.ContextLength != 1048576 ||
		!slices.Equal(alias.SupportedInputModalities, []string{"text", "image"}) ||
		alias.Thinking == nil || !slices.Equal(alias.Thinking.Levels, []string{"low", "high", "max"}) {
		t.Fatalf("discovered alias = %+v thinking %+v", alias, alias.Thinking)
	}

	var reported []string
	for _, model := range registry.DiscoveredModels() {
		if model.Provider == "mistral-vibe" {
			if !model.Listed || model.Accounts != 1 {
				t.Fatalf("report %+v, want listed on the upstream's one credential", model)
			}
			reported = append(reported, model.Model)
		}
	}
	if !slices.Equal(reported, []string{"mistral-5-0-flash", "mistral-5-flash"}) {
		t.Fatalf("reported %v, want only the models the config does not declare", reported)
	}
}

func TestUpstreamModelsWithoutForcedPrefixListBothNames(t *testing.T) {
	svc, exec := newUpstreamModelsTestService(t, upstreamTestConfig(false))
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListShort})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}
	if ids := registeredModelIDs(upstreamTestAuthID); !ids["mistral-5-flash"] || !ids["vibe/mistral-5-flash"] || !ids["mistral-medium-latest"] {
		t.Fatalf("registered %v, want discovered and configured models under both names", ids)
	}
}

func TestUpstreamModelsKeepTheUpstreamReservation(t *testing.T) {
	cfg := upstreamTestConfig(true)
	cfg.OpenAICompatibility[0].ReservedFor = registry.ReservedForOpenCode
	auth := upstreamTestAuth()
	auth.Attributes[coreauth.AttributeReservedFor] = registry.ReservedForOpenCode
	svc, exec := newUpstreamModelsTestServiceWithAuth(t, cfg, auth)
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListShort})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, id := range []string{"vibe/mistral-5-flash", "vibe/mistral-medium-latest"} {
		if model := registeredModel(upstreamTestAuthID, id); model == nil || model.ReservedFor != registry.ReservedForOpenCode {
			t.Fatalf("%s = %+v, want it reserved for OpenCode like the upstream", id, model)
		}
	}
}

func TestUpstreamModelsFailedReadKeepsTheLastListAndRemovalsApply(t *testing.T) {
	svc, exec := newUpstreamModelsTestService(t, upstreamTestConfig(true))
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListFull})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}

	exec.set(http.StatusTooManyRequests, nil)
	errRead := readUpstreamModels(svc, exec)
	var httpErr *accountModelsHTTPError
	if !errors.As(errRead, &httpErr) || httpErr.status != http.StatusTooManyRequests {
		t.Fatalf("read error = %v, want HTTP 429", errRead)
	}
	reregisterUpstreamTestAuth(t, svc)
	if ids := registeredModelIDs(upstreamTestAuthID); !ids["vibe/mistral-5-0-flash"] {
		t.Fatalf("a failed read must keep the last list: %v", ids)
	}

	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListShort})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}
	ids := registeredModelIDs(upstreamTestAuthID)
	if ids["vibe/mistral-5-0-flash"] || !ids["vibe/mistral-5-flash"] || !ids["vibe/mistral-medium-latest"] {
		t.Fatalf("registered %v: a model the upstream dropped must go, configured ones stay", ids)
	}
}

func TestUpstreamModelsReadFencedByConfigReload(t *testing.T) {
	svc, exec := newUpstreamModelsTestService(t, upstreamTestConfig(true))
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListFull})
	reloaded := upstreamTestConfig(true)
	reloaded.OpenAICompatibility[0].Headers = map[string]string{"X-Upstream-Tier": "pro"}
	exec.during = func() {
		svc.cfgMu.Lock()
		svc.cfg = reloaded
		svc.cfgMu.Unlock()
	}
	if err := readUpstreamModels(svc, exec); !errors.Is(err, errAccountModelsStale) {
		t.Fatalf("read error = %v, want the stale-read fence", err)
	}
	if registry.UpstreamModelsRecorded(upstreamTestKey) {
		t.Fatal("a list read under the old configuration must not be recorded")
	}
	reregisterUpstreamTestAuth(t, svc)
	if ids := registeredModelIDs(upstreamTestAuthID); ids["vibe/mistral-5-flash"] {
		t.Fatalf("registered %v, must not list models from the fenced read", ids)
	}

	exec.during = nil
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read under the new configuration: %v", err)
	}
	if ids := registeredModelIDs(upstreamTestAuthID); !ids["vibe/mistral-5-flash"] {
		t.Fatalf("registered %v, want the list read under the new configuration", ids)
	}
}

func TestUpstreamModelsDropWhenDiscoveryIsTurnedOff(t *testing.T) {
	svc, exec := newUpstreamModelsTestService(t, upstreamTestConfig(true))
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListFull})
	if err := readUpstreamModels(svc, exec); err != nil {
		t.Fatalf("read: %v", err)
	}
	off := upstreamTestConfig(true)
	off.OpenAICompatibility[0].DiscoverModels = false
	svc.cfgMu.Lock()
	svc.cfg = off
	svc.cfgMu.Unlock()
	reregisterUpstreamTestAuth(t, svc)
	ids := registeredModelIDs(upstreamTestAuthID)
	if ids["vibe/mistral-5-flash"] || !ids["vibe/mistral-medium-latest"] {
		t.Fatalf("registered %v, want only configured models once discovery is off", ids)
	}
	if registry.UpstreamModelsRecorded(upstreamTestKey) {
		t.Fatal("turning discovery off must drop the upstream's list")
	}
}

// sameNameAuth is a credential of the openai-compatibility entry at index,
// all of which are named "mistral".
func sameNameAuth(id, index, key string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:       id,
		Provider: "openai-compatible-mistral",
		Label:    "mistral",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source":       "config:mistral[" + id + "]",
			"base_url":     "https://api.mistral.ai/v1",
			"compat_name":  "mistral",
			"provider_key": "openai-compatible-mistral",
			"config_index": index,
			"api_key":      key,
		},
	}
}

func TestUpstreamModelsSameNamedEntriesKeepTheirOwnLists(t *testing.T) {
	registry.ResetUpstreamModels()
	cfg := &config.Config{}
	cfg.OpenAICompatibility = []config.OpenAICompatibility{
		{Name: "mistral", BaseURL: "https://api.mistral.ai/v1", DiscoverModels: true,
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "key-a"}}},
		{Name: "mistral", BaseURL: "https://api.mistral.ai/v1",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "key-b"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "mistral-medium-latest", Alias: "mistral-medium-latest"}}},
	}
	a, b := sameNameAuth("mistral-a", "0", "key-a"), sameNameAuth("mistral-b", "1", "key-b")
	exec := &accountModelsExecutor{provider: "openai-compatible-mistral"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	svc := &Service{cfg: cfg, coreManager: manager}
	for _, auth := range []*coreauth.Auth{a, b} {
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", auth.ID, err)
		}
	}
	t.Cleanup(func() {
		registry.ResetUpstreamModels()
		GlobalModelRegistry().UnregisterClient(a.ID)
		GlobalModelRegistry().UnregisterClient(b.ID)
	})
	exec.set(http.StatusOK, map[string]string{a.ID: upstreamListShort})
	svc.coreManager.RegisterExecutor(exec)
	if err := svc.refreshUpstreamModels(context.Background(), "0:mistral"); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(exec.reqs) != 1 {
		t.Fatalf("requests = %d, want one read with the opted-in entry's key", len(exec.reqs))
	}

	// Registering the entry without discovery, as every config reload does,
	// must leave the other entry's list alone.
	for range 2 {
		for _, id := range []string{b.ID, a.ID} {
			current, _ := manager.GetByID(id)
			svc.registerModelsForAuth(context.Background(), current)
		}
	}
	if !registry.UpstreamModelsRecorded("0:mistral") {
		t.Fatal("registering the same-named entry without discovery dropped the opted-in entry's list")
	}
	if ids := registeredModelIDs(a.ID); !ids["mistral-5-flash"] {
		t.Fatalf("opted-in entry registered %v, want its discovered model", ids)
	}
	if ids := registeredModelIDs(b.ID); ids["mistral-5-flash"] || !ids["mistral-medium-latest"] {
		t.Fatalf("entry without discovery registered %v, want only its configured model", ids)
	}
	var rows []registry.DiscoveredModel
	for _, model := range registry.DiscoveredModels() {
		if model.Provider == "mistral" {
			rows = append(rows, model)
		}
	}
	if len(rows) != 1 || rows[0].Model != "mistral-5-flash" || rows[0].Accounts != 1 || !rows[0].Listed {
		t.Fatalf("report %+v, want mistral-5-flash once, listed on the opted-in entry's one key", rows)
	}
}

func upstreamTwoKeyService(t *testing.T) (*Service, *accountModelsExecutor, *coreauth.Auth, *coreauth.Auth) {
	t.Helper()
	cfg := upstreamTestConfig(true)
	cfg.OpenAICompatibility[0].APIKeyEntries = []config.OpenAICompatibilityAPIKey{{APIKey: "revoked-key"}, {APIKey: "test-key"}}
	first := upstreamTestAuth()
	first.ID = "mistral-vibe-key-0"
	first.Attributes["api_key"] = "revoked-key"
	second := upstreamTestAuth()
	svc, exec := newUpstreamModelsTestServiceWithAuth(t, cfg, second)
	if _, err := svc.coreManager.Register(context.Background(), first); err != nil {
		t.Fatalf("register: %v", err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(first.ID) })
	return svc, exec, first, second
}

func TestUpstreamModelsReadFallsBackFromARefusedKey(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		svc, exec, first, second := upstreamTwoKeyService(t)
		exec.set(http.StatusOK, map[string]string{second.ID: upstreamListShort})
		exec.statuses = map[string]int{first.ID: status}
		if err := readUpstreamModels(svc, exec); err != nil {
			t.Fatalf("HTTP %d on the first key: read error %v, want the second key to read the list", status, err)
		}
		if len(exec.reqs) != 2 {
			t.Fatalf("HTTP %d: requests = %d, want the refused key then the next", status, len(exec.reqs))
		}
		if ids := registeredModelIDs(second.ID); !ids["vibe/mistral-5-flash"] {
			t.Fatalf("HTTP %d: registered %v, want the list read with the second key", status, ids)
		}
	}
}

func TestUpstreamModelsReadDoesNotFallBackOnOtherErrors(t *testing.T) {
	svc, exec, first, _ := upstreamTwoKeyService(t)
	exec.set(http.StatusOK, map[string]string{upstreamTestAuthID: upstreamListShort})
	exec.statuses = map[string]int{first.ID: http.StatusTooManyRequests}
	errRead := readUpstreamModels(svc, exec)
	var httpErr *accountModelsHTTPError
	if !errors.As(errRead, &httpErr) || httpErr.status != http.StatusTooManyRequests {
		t.Fatalf("read error = %v, want the first key's 429 so the read backs off", errRead)
	}
	if len(exec.reqs) != 1 {
		t.Fatalf("requests = %d, want no fallback after a non-auth failure", len(exec.reqs))
	}
}
