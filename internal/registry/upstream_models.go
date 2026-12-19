package registry

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Upstream model discovery lists the chat models an OpenAI-compatible upstream
// with discover-models reports through GET {base-url}/models. One list is kept
// per upstream entry (the caller's key), because every key of an entry reaches
// the same models; entries that share a name are kept apart.
// Configured models keep precedence: a discovered model only adds an ID the
// upstream's models list does not declare.

// maxUpstreamModels caps the models one read may record.
const maxUpstreamModels = 256

// UpstreamModel is one chat model an upstream listed.
type UpstreamModel struct {
	ID          string
	DisplayName string
	// ContextLength is the upstream's context window; 0 when it does not say.
	ContextLength int
	// Vision means the model takes image input.
	Vision bool
	// ThinkingKnown means the upstream said whether the model reasons; Thinking
	// is then its reasoning support, nil for none.
	ThinkingKnown bool
	Thinking      *ThinkingSupport
}

type upstreamModelsEntry struct {
	// name is the upstream's configured name. Several entries can share it;
	// each is recorded under its own key.
	name string
	// fingerprint names the upstream configuration and credentials the list
	// was read with. A list is only used while the upstream still matches it.
	fingerprint string
	models      []UpstreamModel
	// declared holds the lower-cased names and aliases the upstream's models
	// list declared at its last registration.
	declared map[string]struct{}
	// clients are the upstream credentials the list was registered for.
	clients map[string]struct{}
}

var upstreamModels struct {
	sync.Mutex
	byKey     map[string]*upstreamModelsEntry
	announced map[string]struct{}
}

// SetUpstreamModels records the chat models the upstream entry key (named
// name) listed in a successful read under fingerprint, replacing its previous
// list. It reports whether the recorded list changed.
func SetUpstreamModels(key, name, fingerprint string, models []UpstreamModel) bool {
	seen := make(map[string]struct{}, len(models))
	kept := make([]UpstreamModel, 0, len(models))
	for _, model := range models {
		id := strings.ToLower(model.ID)
		if !IsAdoptableModelID(model.ID) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		kept = append(kept, model)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].ID < kept[j].ID })
	if len(kept) > maxUpstreamModels {
		log.WithFields(log.Fields{"upstream": name, "listed": len(kept)}).
			Warnf("upstream models: keeping the first %d models", maxUpstreamModels)
		kept = kept[:maxUpstreamModels]
	}

	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	previous := upstreamModels.byKey[key]
	if upstreamModels.byKey == nil {
		upstreamModels.byKey = make(map[string]*upstreamModelsEntry)
	}
	entry := &upstreamModelsEntry{name: strings.TrimSpace(name), fingerprint: fingerprint, models: kept}
	if previous != nil {
		entry.declared, entry.clients = previous.declared, previous.clients
	}
	upstreamModels.byKey[key] = entry
	if previous == nil {
		return true
	}
	return previous.fingerprint != fingerprint || previous.name != entry.name || !slices.EqualFunc(previous.models, kept, upstreamModelEqual)
}

func upstreamModelEqual(a, b UpstreamModel) bool {
	if a.ID != b.ID || a.DisplayName != b.DisplayName || a.ContextLength != b.ContextLength ||
		a.Vision != b.Vision || a.ThinkingKnown != b.ThinkingKnown || (a.Thinking == nil) != (b.Thinking == nil) {
		return false
	}
	if a.Thinking == nil {
		return true
	}
	return a.Thinking.ZeroAllowed == b.Thinking.ZeroAllowed && slices.Equal(a.Thinking.Levels, b.Thinking.Levels)
}

// UndeclaredUpstreamModels returns the models the upstream entry key listed
// under fingerprint that declared (its configured model names and aliases)
// lacks, and remembers declared and clientID for the discovered-models report.
// It logs each model the first time the hub lists it for the upstream's name.
// A list read under another fingerprint is ignored.
func UndeclaredUpstreamModels(key, fingerprint string, declared []string, clientID string) []UpstreamModel {
	declaredSet := make(map[string]struct{}, len(declared))
	for _, id := range declared {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			declaredSet[id] = struct{}{}
		}
	}
	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	entry := upstreamModels.byKey[key]
	if entry == nil || entry.fingerprint != fingerprint {
		return nil
	}
	entry.declared = declaredSet
	if clientID != "" {
		if entry.clients == nil {
			entry.clients = make(map[string]struct{})
		}
		entry.clients[clientID] = struct{}{}
	}
	var out []UpstreamModel
	for _, model := range entry.models {
		if _, ok := declaredSet[strings.ToLower(model.ID)]; ok {
			continue
		}
		out = append(out, model)
		announceKey := strings.ToLower(entry.name) + "/" + strings.ToLower(model.ID)
		if _, done := upstreamModels.announced[announceKey]; done {
			continue
		}
		if upstreamModels.announced == nil {
			upstreamModels.announced = make(map[string]struct{})
		}
		upstreamModels.announced[announceKey] = struct{}{}
		log.Infof("upstream models: listing %s for %s, which its models list does not declare", model.ID, entry.name)
	}
	return out
}

// UpstreamModelsRecorded reports whether a list is recorded for the upstream entry key.
func UpstreamModelsRecorded(key string) bool {
	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	_, ok := upstreamModels.byKey[key]
	return ok
}

// UpstreamModelKeys returns the upstream entries with a recorded list.
func UpstreamModelKeys() []string {
	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	keys := make([]string, 0, len(upstreamModels.byKey))
	for key := range upstreamModels.byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ForgetUpstreamModels drops the upstream entry's recorded list and reports
// whether it had one.
func ForgetUpstreamModels(key string) bool {
	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	_, had := upstreamModels.byKey[key]
	delete(upstreamModels.byKey, key)
	return had
}

// ResetUpstreamModels drops every upstream list. Tests use it to clean up.
func ResetUpstreamModels() {
	upstreamModels.Lock()
	defer upstreamModels.Unlock()
	upstreamModels.byKey, upstreamModels.announced = nil, nil
}

// discoveredUpstreamModels reports the models upstreams list that their models
// lists do not declare, one row per upstream name and model. Accounts counts
// the registered credentials of the entries that list it.
func discoveredUpstreamModels(served *ModelRegistry) []DiscoveredModel {
	type pending struct {
		name    string
		ids     []string
		clients []string
	}
	var entries []pending
	upstreamModels.Lock()
	for _, entry := range upstreamModels.byKey {
		p := pending{name: entry.name}
		for _, model := range entry.models {
			if _, ok := entry.declared[strings.ToLower(model.ID)]; !ok {
				p.ids = append(p.ids, model.ID)
			}
		}
		for clientID := range entry.clients {
			p.clients = append(p.clients, clientID)
		}
		entries = append(entries, p)
	}
	upstreamModels.Unlock()

	type rowKey struct{ name, model string }
	rows := make(map[rowKey]*DiscoveredModel)
	var order []rowKey
	for _, entry := range entries {
		var clients []string
		for _, clientID := range entry.clients {
			if served.clientRegistered(clientID) {
				clients = append(clients, clientID)
			}
		}
		for _, id := range entry.ids {
			k := rowKey{strings.ToLower(entry.name), strings.ToLower(id)}
			row := rows[k]
			if row == nil {
				row = &DiscoveredModel{Provider: entry.name, Model: id, Reason: "excluded"}
				rows[k] = row
				order = append(order, k)
			}
			row.Accounts += len(clients)
			if row.Listed {
				continue
			}
			for _, clientID := range clients {
				if served.clientServesModel(clientID, id) {
					row.Listed, row.Reason = true, ""
					break
				}
			}
		}
	}
	out := make([]DiscoveredModel, 0, len(order))
	for _, k := range order {
		out = append(out, *rows[k])
	}
	return out
}

// clientRegistered reports whether the registry holds models for clientID.
func (r *ModelRegistry) clientRegistered(clientID string) bool {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	_, ok := r.clientModels[clientID]
	return ok
}

// ParseOpenAICompatModels reads the body of an OpenAI-compatible GET /models.
// It keeps chat models: an entry whose capabilities say completion_chat is
// false is dropped, as is one whose deprecation date has passed. Mistral's
// list carries the canonical model in name, the context window in
// max_context_length, image input in capabilities.vision and the accepted
// reasoning efforts in reasoning_efforts.
func ParseOpenAICompatModels(body []byte, now time.Time) ([]UpstreamModel, error) {
	data := ojson.ParseBytes(body).Get("data")
	if !ojson.ValidBytes(body) || !data.IsArray() {
		return nil, fmt.Errorf("decode model list: no data array")
	}
	var models []UpstreamModel
	for _, entry := range data.Array() {
		id := strings.TrimSpace(entry.Get("id").String())
		if id == "" {
			continue
		}
		capabilities := entry.Get("capabilities")
		if chat := capabilities.Get("completion_chat"); chat.Exists() && !chat.Bool() {
			continue
		}
		if upstreamModelDeprecated(entry.Get("deprecation").String(), now) {
			continue
		}
		model := UpstreamModel{ID: id, DisplayName: strings.TrimSpace(entry.Get("name").String()), Vision: capabilities.Get("vision").Bool()}
		if model.DisplayName == "" {
			model.DisplayName = id
		}
		for _, field := range []string{"max_context_length", "context_length", "context_window"} {
			if length := entry.Get(field).Int(); length > 0 {
				model.ContextLength = int(length)
				break
			}
		}
		var levels []string
		for _, effort := range entry.Get("reasoning_efforts").Array() {
			if level := strings.ToLower(strings.TrimSpace(effort.String())); level != "" && !slices.Contains(levels, level) {
				levels = append(levels, level)
			}
		}
		switch reasoning := capabilities.Get("reasoning"); {
		case len(levels) > 0:
			model.ThinkingKnown = true
			model.Thinking = &ThinkingSupport{Levels: levels, ZeroAllowed: slices.Contains(levels, "none")}
		case reasoning.Exists() && !reasoning.Bool():
			model.ThinkingKnown = true
		}
		models = append(models, model)
	}
	return models, nil
}

// upstreamModelDeprecated reports whether raw is a deprecation date that has
// passed. A date in the future or one it cannot read keeps the model.
func upstreamModelDeprecated(raw string, now time.Time) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if at, errParse := time.Parse(layout, raw); errParse == nil {
			return !at.After(now)
		}
	}
	return false
}
