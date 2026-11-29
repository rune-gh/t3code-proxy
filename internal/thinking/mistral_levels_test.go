package thinking_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/internal/modelconfig"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/internal/thinking"
	_ "github.com/rune-oai/t3code-proxy/internal/thinking/provider/openai"
)

// Mistral models carry their real reasoning levels, so "none" reaches a model
// that can turn reasoning off and the field is dropped for one that takes none.
func TestApplyThinkingMistralLevels(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string // "" means reasoning_effort is removed
	}{
		{model: "magistral-small-latest", effort: "none", want: "none"},
		{model: "mistral-small-2603", effort: "high", want: "high"},
		{model: "zai-glm-5-3-flash", effort: "max", want: "max"},
		{model: "zai-glm-5-3-flash", effort: "low", want: "low"},
		{model: "codestral-2508", effort: "high", want: ""},
	}
	for _, tc := range tests {
		support := registry.OpenAICompatThinkingSupport("https://api.mistral.ai/v1", tc.model)
		info := modelconfig.ResolveModelInfo(tc.model, "openai-compatibility", support)
		body := []byte(`{"model":"` + tc.model + `","reasoning_effort":"` + tc.effort + `"}`)
		out, err := thinking.ApplyThinkingWithModelInfo(body, body, tc.model, "openai", "openai", "mistral", info)
		if err != nil {
			t.Fatalf("%s/%s: error = %v", tc.model, tc.effort, err)
		}
		got := ojson.GetBytes(out, "reasoning_effort")
		if tc.want == "" {
			if got.Exists() {
				t.Fatalf("%s/%s: reasoning_effort = %q, want it removed; body=%s", tc.model, tc.effort, got.String(), out)
			}
			continue
		}
		if got.String() != tc.want {
			t.Fatalf("%s/%s: reasoning_effort = %q, want %q; body=%s", tc.model, tc.effort, got.String(), tc.want, out)
		}
	}
}
