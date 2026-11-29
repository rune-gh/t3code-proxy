package registry

import (
	"slices"
	"testing"
)

func TestMistralThinkingSupport(t *testing.T) {
	tests := []struct {
		model  string
		known  bool
		levels []string // nil: the model takes no reasoning_effort
	}{
		{model: "zai-glm-5-3-flash", known: true, levels: []string{"low", "high", "max"}},
		{model: "vibe/zai-glm-5-3-flash", known: true, levels: []string{"low", "high", "max"}},
		{model: "zai-glm-latest", known: true, levels: []string{"low", "high", "max"}},
		{model: "zai-glm-5-2", known: true, levels: []string{"low", "medium", "high"}},
		{model: "glm-5-2", known: true, levels: []string{"low", "medium", "high"}},
		{model: "magistral-small-latest", known: true, levels: []string{"none", "high"}},
		{model: "mistral-small-2603", known: true, levels: []string{"none", "high"}},
		{model: "mistral-medium-3.5", known: true, levels: []string{"none", "high"}},
		{model: "mistral-vibe-cli-fast", known: true, levels: []string{"none", "high"}},
		{model: "mistral-large-4", known: true, levels: []string{"low", "medium", "high"}},
		{model: "mistral-large-latest", known: true, levels: []string{"low", "medium", "high"}},
		{model: "deepseek-v4-1-flash-1017", known: true, levels: []string{"none", "low", "high", "xhigh", "max"}},
		{model: "mistral-large-2512", known: true},
		{model: "codestral-2508", known: true},
		{model: "mistral-code-latest", known: true},
		{model: "ministral-8b-latest", known: true},
		{model: "voxtral-small-latest"},
		{model: ""},
	}
	for _, tc := range tests {
		support, known := MistralThinkingSupport(tc.model)
		if known != tc.known {
			t.Fatalf("%q: known = %v, want %v", tc.model, known, tc.known)
		}
		var got []string
		if support != nil {
			got = support.Levels
		}
		if !slices.Equal(got, tc.levels) {
			t.Fatalf("%q: levels = %v, want %v", tc.model, got, tc.levels)
		}
	}
}

func TestOpenAICompatThinkingSupport(t *testing.T) {
	if got := OpenAICompatThinkingSupport("https://api.mistral.ai/v1", "zai-glm-5-3-flash"); got == nil || !slices.Equal(got.Levels, []string{"low", "high", "max"}) {
		t.Fatalf("mistral GLM support = %+v, want low/high/max", got)
	}
	if got := OpenAICompatThinkingSupport("https://api.mistral.ai/v1", "codestral-2508"); got != nil {
		t.Fatalf("mistral codestral support = %+v, want nil", got)
	}
	defaultLevels := []string{"low", "medium", "high"}
	if got := OpenAICompatThinkingSupport("https://api.mistral.ai/v1", "voxtral-small-latest"); got == nil || !slices.Equal(got.Levels, defaultLevels) {
		t.Fatalf("unknown mistral model support = %+v, want the default", got)
	}
	// The table only describes Mistral's API; other hosts keep the default.
	if got := OpenAICompatThinkingSupport("https://example.com/v1", "zai-glm-5-3-flash"); got == nil || !slices.Equal(got.Levels, defaultLevels) {
		t.Fatalf("non-mistral support = %+v, want the default", got)
	}
}
