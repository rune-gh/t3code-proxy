package registry

import (
	"net/url"
	"strings"
)

// mistralThinkingRule maps a Mistral model name prefix to the reasoning_effort
// values Mistral's chat completions API accepts for it. A nil Levels means the
// model rejects reasoning_effort altogether ("reasoning_effort is not enabled
// for this model").
type mistralThinkingRule struct {
	prefix string
	levels []string
}

// mistralThinkingRules lists the reasoning levels Mistral reports for each model
// family, probed against the API on 2026-11-29. The first matching prefix wins,
// so more specific prefixes come first.
var mistralThinkingRules = []mistralThinkingRule{
	{prefix: "codestral"},
	{prefix: "ministral"},
	{prefix: "mistral-code"},
	{prefix: "mistral-large-2512"},
	{prefix: "mistral-large", levels: []string{"low", "medium", "high"}},
	{prefix: "magistral", levels: []string{"none", "high"}},
	{prefix: "mistral-small", levels: []string{"none", "high"}},
	{prefix: "mistral-medium", levels: []string{"none", "high"}},
	{prefix: "mistral-vibe-cli", levels: []string{"none", "high"}},
	{prefix: "zai-glm-5-2", levels: []string{"low", "medium", "high"}},
	{prefix: "glm-5-2", levels: []string{"low", "medium", "high"}},
	{prefix: "zai-glm", levels: []string{"low", "high", "max"}},
	{prefix: "deepseek-v4", levels: []string{"none", "low", "high", "xhigh", "max"}},
}

// MistralThinkingSupport returns the thinking capability Mistral's API has for
// modelName (any "<prefix>/" is ignored). known is false for a model the table
// does not cover; support is nil for a known model without reasoning.
func MistralThinkingSupport(modelName string) (support *ThinkingSupport, known bool) {
	name := lastPathSegment(strings.TrimSpace(modelName))
	if name == "" {
		return nil, false
	}
	for _, rule := range mistralThinkingRules {
		if !strings.HasPrefix(name, rule.prefix) {
			continue
		}
		if rule.levels == nil {
			return nil, true
		}
		return &ThinkingSupport{Levels: append([]string(nil), rule.levels...)}, true
	}
	return nil, false
}

// IsMistralBaseURL reports whether baseURL points at Mistral's API.
func IsMistralBaseURL(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "mistral.ai" || strings.HasSuffix(host, ".mistral.ai")
}

// OpenAICompatThinkingSupport returns the thinking capability of a configured
// OpenAI-compatible model that has no explicit thinking block: the real levels
// for a known Mistral model, else the generic low/medium/high default.
func OpenAICompatThinkingSupport(baseURL, modelName string) *ThinkingSupport {
	if IsMistralBaseURL(baseURL) {
		if support, known := MistralThinkingSupport(modelName); known {
			return support
		}
	}
	return &ThinkingSupport{Levels: []string{"low", "medium", "high"}}
}
