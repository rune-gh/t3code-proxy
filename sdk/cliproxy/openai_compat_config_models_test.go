package cliproxy

import (
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
)

func TestBuildOpenAICompatibilityConfigModels_InputModalities(t *testing.T) {
	compat := &config.OpenAICompatibility{
		Name: "mimo",
		Models: []config.OpenAICompatibilityModel{
			{
				Name:            "upstream-vision",
				Alias:           "mimo-v2.5-pro",
				DisplayName:     "Mimo Vision",
				InputModalities: []string{"TEXT", "image", "image"},
			},
			{
				Name:  "upstream-image",
				Alias: "compat-image",
				Image: true,
			},
		},
	}

	models := buildOpenAICompatibilityConfigModels(compat)
	if len(models) != 2 {
		t.Fatalf("model count = %d, want 2", len(models))
	}

	var vision *ModelInfo
	var imageModel *ModelInfo
	for _, model := range models {
		if model == nil {
			continue
		}
		switch model.ID {
		case "mimo-v2.5-pro":
			vision = model
		case "compat-image":
			imageModel = model
		}
	}
	if vision == nil {
		t.Fatal("expected vision model")
	}
	if vision.DisplayName != "Mimo Vision" {
		t.Fatalf("DisplayName = %q, want Mimo Vision", vision.DisplayName)
	}
	if got := joinModalities(vision.SupportedInputModalities); got != "text,image" {
		t.Fatalf("SupportedInputModalities = %q, want text,image", got)
	}
	if imageModel == nil {
		t.Fatal("expected image model")
	}
	if imageModel.DisplayName != "compat-image" {
		t.Fatalf("image DisplayName = %q, want compat-image", imageModel.DisplayName)
	}
	if imageModel.Type != registry.OpenAIImageModelType {
		t.Fatalf("image model type = %q, want %q", imageModel.Type, registry.OpenAIImageModelType)
	}
	if len(imageModel.SupportedInputModalities) != 0 {
		t.Fatalf("image model input modalities = %+v, want none", imageModel.SupportedInputModalities)
	}
}

func joinModalities(modalities []string) string {
	if len(modalities) == 0 {
		return ""
	}
	out := modalities[0]
	for i := 1; i < len(modalities); i++ {
		out += "," + modalities[i]
	}
	return out
}

func TestBuildOpenAICompatibilityConfigModels_MistralThinkingLevels(t *testing.T) {
	compat := &config.OpenAICompatibility{
		Name:    "mistral-vibe",
		Prefix:  "vibe",
		BaseURL: "https://api.mistral.ai/v1",
		Models: []config.OpenAICompatibilityModel{
			{Name: "zai-glm-5-3-flash", Alias: "zai-glm-5-3-flash"},
			{Name: "magistral-small-latest", Alias: "magistral-small-latest"},
			{Name: "codestral-2508", Alias: "codestral-2508"},
			{Name: "mistral-medium-3-5", Alias: "mistral-medium-3-5", Thinking: &registry.ThinkingSupport{Levels: []string{"high"}}},
		},
	}
	want := map[string]string{
		"zai-glm-5-3-flash":      "low,high,max",
		"magistral-small-latest": "none,high",
		"codestral-2508":         "",
		"mistral-medium-3-5":     "high", // an explicit thinking block wins
	}
	for _, model := range buildOpenAICompatibilityConfigModels(compat) {
		expected, ok := want[model.ID]
		if !ok {
			t.Fatalf("unexpected model %q", model.ID)
		}
		got := ""
		if model.Thinking != nil {
			got = joinModalities(model.Thinking.Levels)
		}
		if got != expected {
			t.Fatalf("%s levels = %q, want %q", model.ID, got, expected)
		}
		if model.ID == "magistral-small-latest" && !model.Thinking.ZeroAllowed {
			t.Fatalf("magistral-small-latest must allow turning reasoning off")
		}
		delete(want, model.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing models: %v", want)
	}
}
