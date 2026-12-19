package registry

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Account model discovery lists the models a Claude or xAI OAuth account
// reports through its provider's model list endpoint, before the community
// catalog has them. Results are kept per credential, so one account's models
// are never offered on another, and the catalog keeps precedence: a discovered
// model only adds an ID the catalog lacks and never edits a catalog entry.

// maxAccountModels caps the models one read may add.
const maxAccountModels = 32

// AccountModel is one model an account listed.
type AccountModel struct {
	ID                  string
	DisplayName         string
	Created             int64
	ContextLength       int
	MaxCompletionTokens int
	// Line is the Claude model line (fable, opus, sonnet, haiku, mythos).
	// Catalog models of the same line are the preferred metadata source.
	Line string
	// Thinking is what the upstream says about reasoning; nil keeps the sibling's.
	Thinking *AccountModelThinking
}

// AccountModelThinking describes reasoning support as an upstream reports it.
type AccountModelThinking struct {
	// Off means the model takes no reasoning settings.
	Off bool
	// Levels are the effort levels; empty keeps the sibling's unless NoLevels.
	Levels []string
	// NoLevels means the upstream says the model takes no effort level.
	NoLevels bool
	// Budget means Claude enabled thinking with a token budget instead of
	// adaptive thinking with effort levels.
	Budget bool
	// DisableType is the Claude thinking.type that turns thinking off; nil
	// keeps the sibling's. ZeroAllowed goes with it: false means thinking
	// cannot be turned off.
	DisableType *string
	ZeroAllowed bool
}

type accountModelsEntry struct {
	provider string
	identity string
	models   []AccountModel
}

var accountModels struct {
	sync.Mutex
	byAuth map[string]accountModelsEntry
	// antigravity holds, per credential, the IDs the account is entitled to that
	// the catalog lacks: listed ones map to "", unlisted ones to the reason.
	antigravity map[string]map[string]string
	announced   map[string]struct{}
}

// AccountModelDiscoveryEnabled reports whether the service should ask Claude
// and xAI accounts for their models. It is off in Home mode, where the control
// plane owns the catalog, and with --local-model, which pins the catalog to the
// embedded copy.
func AccountModelDiscoveryEnabled() bool {
	catalogRuntime.Lock()
	defer catalogRuntime.Unlock()
	if catalogRuntime.home {
		return false
	}
	source := effectiveCatalogSources(catalogRuntime.sources, catalogRuntime.local, catalogRuntime.home).Catalog
	return source != embeddedCatalogSource && source != "disabled"
}

func accountModelsCatalog(provider string) []*ModelInfo {
	switch provider {
	case "claude":
		return GetClaudeModels()
	case "xai":
		return GetXAIModels()
	case "antigravity":
		return GetAntigravityModels()
	}
	return nil
}

func modelIDSet(models []*ModelInfo) map[string]struct{} {
	ids := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			ids[strings.ToLower(strings.TrimSpace(model.ID))] = struct{}{}
		}
	}
	return ids
}

// SetAccountModels records the models a credential's account listed in a
// successful read, replacing what it listed before. Models the catalog already
// has are dropped, and at most maxAccountModels are kept. It reports whether
// the credential's discovered models changed.
func SetAccountModels(authID, provider, identity string, models []AccountModel) bool {
	catalog := modelIDSet(accountModelsCatalog(provider))
	seen := make(map[string]struct{}, len(models))
	kept := make([]AccountModel, 0, len(models))
	for _, model := range models {
		key := strings.ToLower(model.ID)
		if !IsAdoptableModelID(model.ID) {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if _, inCatalog := catalog[key]; !inCatalog {
			kept = append(kept, model)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].ID < kept[j].ID })
	if len(kept) > maxAccountModels {
		log.WithFields(log.Fields{"auth_id": authID, "provider": provider, "listed": len(kept)}).
			Warnf("account models: keeping the first %d models the catalog lacks", maxAccountModels)
		kept = kept[:maxAccountModels]
	}
	entry := accountModelsEntry{provider: provider, identity: identity, models: kept}

	accountModels.Lock()
	defer accountModels.Unlock()
	previous, existed := accountModels.byAuth[authID]
	if len(kept) == 0 {
		delete(accountModels.byAuth, authID)
	} else {
		if accountModels.byAuth == nil {
			accountModels.byAuth = make(map[string]accountModelsEntry)
		}
		accountModels.byAuth[authID] = entry
	}
	for _, model := range kept {
		announceAccountModelLocked(provider, model.ID)
	}
	if !existed {
		return len(kept) > 0
	}
	return !reflect.DeepEqual(previous, entry)
}

// announceAccountModelLocked logs the first time any account lists id for
// provider. The caller holds accountModels.
func announceAccountModelLocked(provider, id string) {
	key := provider + "/" + strings.ToLower(id)
	if _, done := accountModels.announced[key]; done {
		return
	}
	if accountModels.announced == nil {
		accountModels.announced = make(map[string]struct{})
	}
	accountModels.announced[key] = struct{}{}
	log.Infof("account models: listing %s for %s before the catalog has it (accounts: %d)", id, provider, accountModelCountLocked(provider, id))
}

func accountModelCountLocked(provider, id string) int {
	count := 0
	for _, entry := range accountModels.byAuth {
		if entry.provider == provider && slices.ContainsFunc(entry.models, func(m AccountModel) bool { return strings.EqualFold(m.ID, id) }) {
			count++
		}
	}
	if provider == "antigravity" {
		for _, ids := range accountModels.antigravity {
			if reason, ok := ids[strings.ToLower(id)]; ok && reason == "" {
				count++
			}
		}
	}
	return count
}

// AccountModelsIdentity returns the account identity a credential's discovered
// models belong to, and whether any are recorded.
func AccountModelsIdentity(authID string) (string, bool) {
	accountModels.Lock()
	defer accountModels.Unlock()
	entry, ok := accountModels.byAuth[authID]
	return entry.identity, ok
}

// ForgetAccountModels drops everything recorded for a credential and reports
// whether it had discovered models.
func ForgetAccountModels(authID string) bool {
	accountModels.Lock()
	defer accountModels.Unlock()
	_, had := accountModels.byAuth[authID]
	delete(accountModels.byAuth, authID)
	delete(accountModels.antigravity, authID)
	return had
}

// SetAntigravityAccountModels records the IDs an Antigravity account is
// entitled to that the catalog lacks: listed ones the hub serves anyway, and
// unlisted ones with the reason they are not served. Each unlisted ID is logged
// once.
func SetAntigravityAccountModels(authID string, listed []string, unlisted map[string]string) {
	ids := make(map[string]string, len(listed)+len(unlisted))
	for id, reason := range unlisted {
		ids[strings.ToLower(id)] = reason
	}
	for _, id := range listed {
		ids[strings.ToLower(id)] = ""
	}
	accountModels.Lock()
	defer accountModels.Unlock()
	if len(ids) == 0 {
		delete(accountModels.antigravity, authID)
		return
	}
	if accountModels.antigravity == nil {
		accountModels.antigravity = make(map[string]map[string]string)
	}
	accountModels.antigravity[authID] = ids
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if ids[id] == "" {
			announceAccountModelLocked("antigravity", id)
			continue
		}
		key := "antigravity-unlisted/" + id
		if _, done := accountModels.announced[key]; done {
			continue
		}
		if accountModels.announced == nil {
			accountModels.announced = make(map[string]struct{})
		}
		accountModels.announced[key] = struct{}{}
		log.Infof("account models: not listing %s for antigravity: %s", id, ids[id])
	}
}

// DiscoveredModel is one model accounts list that the catalog lacks. Listed
// means the hub serves it for at least one of those accounts; otherwise Reason
// says why not ("excluded" when the credential's model filters removed it).
type DiscoveredModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Accounts int    `json:"accounts"`
	Listed   bool   `json:"listed"`
	Reason   string `json:"reason,omitempty"`
}

// DiscoveredModels returns the models accounts list that the catalog does not
// have yet, and the models OpenAI-compatible upstreams list that their models
// lists do not declare (provider is the upstream name), ordered by provider
// and model.
func DiscoveredModels() []DiscoveredModel {
	catalogs := map[string]map[string]struct{}{}
	for _, provider := range []string{"claude", "xai", "antigravity"} {
		catalogs[provider] = modelIDSet(accountModelsCatalog(provider))
	}
	// reported is one account's listing; reason is set when it is unlisted by design.
	type reported struct{ authID, provider, model, reason string }
	var reports []reported
	accountModels.Lock()
	for authID, entry := range accountModels.byAuth {
		for _, model := range entry.models {
			reports = append(reports, reported{authID, entry.provider, model.ID, ""})
		}
	}
	for authID, ids := range accountModels.antigravity {
		for id, reason := range ids {
			reports = append(reports, reported{authID, "antigravity", id, reason})
		}
	}
	accountModels.Unlock()

	type key struct{ provider, model string }
	found := make(map[key]*DiscoveredModel)
	served := GetGlobalRegistry()
	for _, r := range reports {
		if _, inCatalog := catalogs[r.provider][strings.ToLower(r.model)]; inCatalog {
			continue
		}
		k := key{r.provider, strings.ToLower(r.model)}
		report := found[k]
		if report == nil {
			report = &DiscoveredModel{Provider: r.provider, Model: r.model}
			found[k] = report
		}
		report.Accounts++
		switch {
		case report.Listed:
		case r.reason == "" && served.clientServesModel(r.authID, r.model):
			report.Listed, report.Reason = true, ""
		case r.reason != "":
			report.Reason = r.reason
		case report.Reason == "":
			report.Reason = "excluded"
		}
	}
	out := make([]DiscoveredModel, 0, len(found))
	for _, report := range found {
		out = append(out, *report)
	}
	out = append(out, discoveredUpstreamModels(served)...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// clientServesModel reports whether the registry currently serves model for
// clientID, under its own name or a credential prefix ("team/model").
func (r *ModelRegistry) clientServesModel(clientID, model string) bool {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	for _, id := range r.clientModels[clientID] {
		id = strings.TrimSpace(id)
		if strings.EqualFold(id, model) || strings.EqualFold(lastPathSegment(id), model) {
			return true
		}
	}
	return false
}

// ResetAccountModels drops every discovered model. Tests use it to clean up.
func ResetAccountModels() {
	accountModels.Lock()
	defer accountModels.Unlock()
	accountModels.byAuth, accountModels.antigravity, accountModels.announced = nil, nil, nil
}

// WithAccountModels appends the models the credential's account listed that
// catalog lacks, built from their closest catalog sibling. Models recorded for
// another account identity are ignored. The input slice is never modified.
func WithAccountModels(authID, provider, identity string, catalog []*ModelInfo) []*ModelInfo {
	accountModels.Lock()
	entry, ok := accountModels.byAuth[authID]
	accountModels.Unlock()
	if !ok || entry.provider != provider || entry.identity != identity {
		return catalog
	}
	present := modelIDSet(catalog)
	out := make([]*ModelInfo, len(catalog), len(catalog)+len(entry.models))
	copy(out, catalog)
	for _, model := range entry.models {
		if _, exists := present[strings.ToLower(model.ID)]; !exists {
			out = append(out, accountModelInfo(provider, model, catalog))
		}
	}
	return out
}

// accountModelInfo builds the registry entry of a discovered model: a copy of
// its closest catalog sibling, so the hub treats it like its predecessor, with
// the upstream's own values on top. Without a sibling it uses upstream values only.
func accountModelInfo(provider string, model AccountModel, siblings []*ModelInfo) *ModelInfo {
	info := &ModelInfo{Object: "model", OwnedBy: provider, Type: provider}
	if provider == "claude" {
		info.OwnedBy = "anthropic"
	}
	if template := closestAccountModelSibling(model, siblings); template != nil {
		info = cloneModelInfo(template)
		switch {
		case info.Name == template.ID:
			info.Name = model.ID
		case strings.HasPrefix(info.Name, "models/"):
			info.Name = "models/" + model.ID
		default:
			info.Name = ""
		}
	}
	info.ID = model.ID
	info.Description = ""
	info.Version = ""
	info.MetadataModelID = ""
	info.UserDefined = false
	// The sibling's web search support says nothing about this model.
	info.SupportsWebSearch = false
	info.NativeCapabilities = nil
	if model.DisplayName != "" {
		info.DisplayName = model.DisplayName
	}
	if model.Created > 0 {
		info.Created = model.Created
	}
	if model.ContextLength > 0 {
		info.ContextLength = model.ContextLength
	}
	if model.MaxCompletionTokens > 0 {
		info.MaxCompletionTokens = model.MaxCompletionTokens
	}
	applyAccountModelThinking(info, model.Thinking)
	return info
}

func applyAccountModelThinking(info *ModelInfo, upstream *AccountModelThinking) {
	if upstream == nil {
		return
	}
	if upstream.Off {
		info.Thinking = nil
		return
	}
	thinking := ThinkingSupport{}
	if info.Thinking != nil {
		thinking = *info.Thinking
	}
	if len(upstream.Levels) > 0 {
		thinking.Levels = append([]string(nil), upstream.Levels...)
	}
	if upstream.Budget || upstream.NoLevels {
		// Claude sends adaptive thinking whenever levels are set, so a model
		// that only accepts a token budget, or takes no effort, must have none.
		thinking.Levels = nil
		if thinking.Max == 0 {
			thinking.Min, thinking.Max = 1024, max(info.MaxCompletionTokens-1, 1024)
		}
	}
	if upstream.DisableType != nil {
		thinking.DisableType = *upstream.DisableType
		thinking.ZeroAllowed = upstream.ZeroAllowed
	}
	info.Thinking = &thinking
}

// closestAccountModelSibling picks the chat model in candidates closest to
// model: the same Claude line first, then the longest shared name prefix, then
// the newest.
func closestAccountModelSibling(model AccountModel, candidates []*ModelInfo) *ModelInfo {
	name := lastPathSegment(model.ID)
	family := ModelFamily(model.ID)
	var best *ModelInfo
	bestLine, bestPrefix := false, 0
	for _, candidate := range candidates {
		if candidate == nil || candidate.ID == "" || strings.EqualFold(candidate.ID, model.ID) ||
			ModelFamily(candidate.ID) != family || !candidate.SupportsTextChat() {
			continue
		}
		prefix := commonPrefixLength(lastPathSegment(candidate.ID), name)
		if prefix == 0 {
			continue
		}
		sameLine := model.Line != "" && ClaudeModelLine(candidate.ID) == model.Line
		better := best == nil ||
			(sameLine && !bestLine) ||
			(sameLine == bestLine && prefix > bestPrefix) ||
			(sameLine == bestLine && prefix == bestPrefix && candidate.Created > best.Created)
		if better {
			best, bestLine, bestPrefix = candidate, sameLine, prefix
		}
	}
	return best
}

// ClaudeModelLine returns the line word of a Claude model ID: "opus" for
// claude-opus-5-5 and for claude-3-opus-20240229.
func ClaudeModelLine(id string) string {
	for _, word := range strings.Split(lastPathSegment(id), "-") {
		if word == "" || word == "claude" || strings.ContainsFunc(word, func(r rune) bool { return r < 'a' || r > 'z' }) {
			continue
		}
		return word
	}
	return ""
}

// accountModelLevelOrder ranks the effort levels upstream lists report.
var accountModelLevelOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// ParseClaudeAccountModels reads the body of Anthropic's GET /v1/models. It
// keeps active models that are not past their retirement date.
func ParseClaudeAccountModels(body []byte, now time.Time) ([]AccountModel, error) {
	root := ojson.ParseBytes(body)
	data := root.Get("data")
	if !ojson.ValidBytes(body) || !data.IsArray() {
		return nil, fmt.Errorf("decode Claude model list: no data array")
	}
	var models []AccountModel
	for _, entry := range data.Array() {
		if entry.Get("type").String() != "model" {
			continue
		}
		switch strings.ToLower(entry.Get("lifecycle").String()) {
		case "deprecated", "retired":
			continue
		}
		if retires := entry.Get("retires_at"); retires.String() != "" {
			if at, errParse := time.Parse(time.RFC3339, retires.String()); errParse == nil && !at.After(now) {
				continue
			}
		}
		id := strings.TrimSpace(entry.Get("id").String())
		model := AccountModel{
			ID:                  id,
			DisplayName:         strings.TrimSpace(entry.Get("display_name").String()),
			ContextLength:       int(entry.Get("max_input_tokens").Int()),
			MaxCompletionTokens: int(entry.Get("max_tokens").Int()),
			Line:                strings.ToLower(strings.TrimSpace(entry.Get("line").String())),
		}
		if model.Line == "" {
			model.Line = ClaudeModelLine(id)
		}
		if created, errParse := time.Parse(time.RFC3339, entry.Get("created_at").String()); errParse == nil {
			model.Created = created.Unix()
		}
		model.Thinking = claudeAccountModelThinking(entry.Get("capabilities"))
		models = append(models, model)
	}
	return models, nil
}

func claudeAccountModelThinking(capabilities ojson.Result) *AccountModelThinking {
	thinking := capabilities.Get("thinking")
	if !thinking.Get("supported").Exists() {
		return nil
	}
	if !thinking.Get("supported").Bool() {
		return &AccountModelThinking{Off: true}
	}
	out := &AccountModelThinking{}
	effort := capabilities.Get("effort.supported")
	out.NoLevels = effort.Exists() && !effort.Bool()
	if effort.Bool() {
		for _, level := range accountModelLevelOrder {
			if capabilities.Get("effort." + level + ".supported").Bool() {
				out.Levels = append(out.Levels, level)
			}
		}
	}
	types := thinking.Get("types")
	if !types.Exists() {
		return out
	}
	adaptive := types.Get("adaptive.supported").Bool()
	enabled := types.Get("enabled.supported").Bool()
	if adaptive && !enabled && out.NoLevels {
		// The executor sends adaptive thinking only with an effort level, and
		// this model takes neither a level nor a budget: leave its reasoning
		// to the upstream default instead of sending a request it rejects.
		return &AccountModelThinking{Off: true}
	}
	out.Budget = !adaptive && enabled
	// The upstream's thinking types are authoritative: a model that lists
	// neither off switch cannot turn thinking off, whatever its sibling does.
	disableType := ""
	disabled := types.Get("disabled.supported").Bool()
	betweenTools := types.Get("between_tools.supported").Bool()
	if !disabled && betweenTools {
		disableType = "between_tools"
	}
	out.DisableType = &disableType
	out.ZeroAllowed = disabled || betweenTools
	return out
}

// ParseXAIAccountModels reads the body of Grok's GET /v1/models on the CLI
// chat proxy, which lists only chat models.
func ParseXAIAccountModels(body []byte) ([]AccountModel, error) {
	data := ojson.ParseBytes(body).Get("data")
	if !ojson.ValidBytes(body) || !data.IsArray() {
		return nil, fmt.Errorf("decode xAI model list: no data array")
	}
	var models []AccountModel
	for _, entry := range data.Array() {
		model := AccountModel{
			ID:            strings.TrimSpace(entry.Get("id").String()),
			DisplayName:   strings.TrimSpace(entry.Get("name").String()),
			Created:       entry.Get("created").Int(),
			ContextLength: int(entry.Get("context_window").Int()),
		}
		if supported := entry.Get("supports_reasoning_effort"); supported.Exists() {
			model.Thinking = &AccountModelThinking{Off: !supported.Bool()}
			listed := make(map[string]bool)
			for _, effort := range entry.Get("reasoning_efforts").Array() {
				listed[strings.ToLower(effort.Get("id").String())] = true
			}
			for _, level := range accountModelLevelOrder {
				if listed[level] {
					model.Thinking.Levels = append(model.Thinking.Levels, level)
				}
			}
		}
		models = append(models, model)
	}
	return models, nil
}
