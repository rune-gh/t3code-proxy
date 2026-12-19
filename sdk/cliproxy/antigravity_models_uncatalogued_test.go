package cliproxy

import (
	"slices"
	"testing"

	sdkauth "github.com/rune-oai/t3code-proxy/sdk/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

// A model Google releases before the catalog lists it (Gemini Helium on
// 2026-12-18) must still appear for accounts entitled to it. The body mirrors
// a real fetchAvailableModels response for that release.
func TestAntigravityListsEntitledGroupMissingFromCatalog(t *testing.T) {
	body := []byte(`{
		"models": {
			"gemini-helium-low": {"maxOutputTokens": 262144},
			"gemini-helium-medium": {"maxOutputTokens": 262144},
			"gemini-helium-high": {"maxOutputTokens": 262144},
			"gemini-helium-xhigh": {"maxOutputTokens": 262144},
			"gemini-helium-tiered-high": {"maxOutputTokens": 262144},
			"gemini-4-hydrogen-low": {"maxOutputTokens": 262144},
			"gemini-4-hydrogen-xhigh": {"maxOutputTokens": 262144},
			"gemini-4-hydrogen-sonar": {"maxOutputTokens": 262144}
		},
		"groupedModels": {
			"gemini-helium": {"supportedThinkingLevels": [
				{"thinkingSuffix": "low"}, {"thinkingSuffix": "medium"},
				{"thinkingSuffix": "high"}, {"thinkingSuffix": "xhigh"}]},
			"gemini-4-hydrogen": {"supportedThinkingLevels": [
				{"thinkingSuffix": "low"}, {"thinkingSuffix": "xhigh"}]}
		}
	}`)
	parsed, ok := sdkauth.ParseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("parse failed")
	}
	hints := antigravityModelCapabilityHints{ModelIDs: parsed.ModelIDs, thinkingGroups: parsed.ThinkingGroups}
	svc := &Service{cfg: &config.Config{}}
	models := svc.antigravityModelsForHints(antigravityTestAuth("helium", "http://127.0.0.1:1"), hints)

	var ids []string
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	slices.Sort(ids)
	if want := []string{"gemini-4-hydrogen-xhigh", "gemini-helium-xhigh"}; !slices.Equal(ids, want) {
		t.Fatalf("models = %v, want %v", ids, want)
	}
	helium := models[slices.IndexFunc(models, func(m *ModelInfo) bool { return m.ID == "gemini-helium-xhigh" })]
	if helium.DisplayName != "Gemini Helium" || helium.MaxCompletionTokens != 262144 || helium.ContextLength == 0 {
		t.Fatalf("helium = %+v", helium)
	}
	if helium.Thinking == nil || !slices.Equal(helium.Thinking.Levels, []string{"low", "medium", "high", "xhigh"}) {
		t.Fatalf("helium thinking = %+v", helium.Thinking)
	}
	if helium.SupportsWebSearch || helium.NativeCapabilities != nil {
		t.Fatal("helium inherited web search from a sibling")
	}

	// Exclusions still apply to the listed model.
	svc.cfg.OAuthExcludedModels = map[string][]string{"antigravity": {"gemini-helium-*"}}
	for _, model := range svc.antigravityModelsForHints(antigravityTestAuth("helium", "http://127.0.0.1:1"), hints) {
		if model.ID == "gemini-helium-xhigh" {
			t.Fatal("excluded model listed")
		}
	}
}
