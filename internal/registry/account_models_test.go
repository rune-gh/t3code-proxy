package registry

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// claudeAccountModelsBody follows a live GET api.anthropic.com/v1/models
// answer: a catalogued model, two new ones, one that only takes a thinking
// budget, and entries the parser must skip.
const claudeAccountModelsBody = `{"data":[
{"type":"model","id":"claude-fable-5-2","display_name":"Claude Fable 5.2","created_at":"2026-11-09T18:30:00Z","line":"fable","max_input_tokens":1000000,"max_tokens":128000,"capabilities":{"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":true},"max":{"supported":true}},"image_input":{"supported":true},"thinking":{"supported":true,"types":{"enabled":{"supported":false},"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":false}}}},"lifecycle":"active","deprecated_at":null,"retires_at":null},
{"type":"model","id":"claude-fable-6","display_name":"Claude Fable 6","created_at":"2026-12-17T18:30:00Z","line":"fable","max_input_tokens":2000000,"max_tokens":256000,"capabilities":{"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":true},"max":{"supported":true}},"thinking":{"supported":true,"types":{"enabled":{"supported":false},"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":false}}}},"lifecycle":"active","retires_at":null},
{"type":"model","id":"claude-mythos-6","display_name":"Claude Mythos 6","created_at":"2026-12-18T18:30:00Z","line":"mythos","max_input_tokens":500000,"max_tokens":64000,"capabilities":{"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":false},"max":{"supported":false}},"thinking":{"supported":true,"types":{"enabled":{"supported":false},"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":true}}}},"lifecycle":"active","retires_at":"2027-06-01T00:00:00Z"},
{"type":"model","id":"claude-opus-budget-7","display_name":"Claude Opus Budget 7","created_at":"2026-12-01T00:00:00Z","line":"opus","max_input_tokens":200000,"max_tokens":64000,"capabilities":{"effort":{"supported":false},"thinking":{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":false},"disabled":{"supported":true},"between_tools":{"supported":false}}}},"lifecycle":"active"},
{"type":"model","id":"claude-opus-4-1-20250805","lifecycle":"deprecated","deprecated_at":"2026-10-01T00:00:00Z"},
{"type":"model","id":"claude-sonnet-old","lifecycle":"retired"},
{"type":"model","id":"claude-haiku-sunset","lifecycle":"active","retires_at":"2026-12-01T00:00:00Z"},
{"type":"alias","id":"claude-latest"}
],"has_more":false,"first_id":"claude-fable-5-2","last_id":"claude-latest"}`

// xaiAccountModelsBody follows a live GET cli-chat-proxy.grok.com/v1/models answer.
const xaiAccountModelsBody = `{"data":[
{"id":"grok-4.7","object":"model","owned_by":"xAI","name":"Grok 4.7","context_window":256000,"context_windows":[256000,500000],"reasoning_effort":"high","supports_reasoning_effort":true,"reasoning_efforts":[{"id":"xhigh"},{"id":"high","default":true},{"id":"medium"},{"id":"low"}]},
{"id":"grok-5","object":"model","owned_by":"xAI","name":"Grok 5","context_window":1000000,"supports_reasoning_effort":true,"reasoning_efforts":[{"id":"max"},{"id":"high","default":true},{"id":"low"}]},
{"id":"grok-build-0.2","object":"model","owned_by":"xAI","name":"Grok Build 0.2","context_window":256000,"supports_reasoning_effort":false},
{"id":"grok-4.7-build-fast","object":"model","owned_by":"xAI","name":"Grok 4.7 Fast","context_window":500000,"supports_reasoning_effort":true,"reasoning_efforts":[{"id":"low"},{"id":"high"}]}
]}`

var accountModelsNow = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

func accountModelIDs(models []AccountModel) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func TestParseClaudeAccountModelsFilters(t *testing.T) {
	models, err := ParseClaudeAccountModels([]byte(claudeAccountModelsBody), accountModelsNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"claude-fable-5-2", "claude-fable-6", "claude-mythos-6", "claude-opus-budget-7"}
	if got := accountModelIDs(models); !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v (deprecated, retired, past retires_at and non-model entries skipped)", got, want)
	}
	mythos := models[2]
	if mythos.Line != "mythos" || mythos.ContextLength != 500000 || mythos.MaxCompletionTokens != 64000 ||
		mythos.Created != time.Date(2026, 12, 18, 18, 30, 0, 0, time.UTC).Unix() {
		t.Fatalf("mythos = %+v", mythos)
	}
	if th := mythos.Thinking; th == nil || th.Budget || !slices.Equal(th.Levels, []string{"low", "medium", "high"}) ||
		th.DisableType == nil || *th.DisableType != "between_tools" || !th.ZeroAllowed {
		t.Fatalf("mythos thinking = %+v", mythos.Thinking)
	}
	if th := models[3].Thinking; th == nil || !th.Budget || len(th.Levels) != 0 || th.DisableType == nil || *th.DisableType != "" {
		t.Fatalf("budget model thinking = %+v", models[3].Thinking)
	}
	if _, errParse := ParseClaudeAccountModels([]byte(`{"error":{"type":"authentication_error"}}`), accountModelsNow); errParse == nil {
		t.Fatal("a body without data must fail, so the last good list is kept")
	}

	// Upstream capabilities override the sibling's thinking. claude-sonnet-5-5,
	// the sibling here, takes levels and turns thinking off with between_tools.
	const types = `"types":{"enabled":{"supported":%s},"adaptive":{"supported":%s},"disabled":{"supported":%s},"between_tools":{"supported":false}}`
	for _, tc := range []struct {
		name, effort, types string
		check               func(*ThinkingSupport) bool
	}{
		{
			name:   "no off switch listed: thinking cannot be turned off",
			effort: `{"supported":true,"low":{"supported":true},"high":{"supported":true}}`,
			types:  fmt.Sprintf(types, "false", "true", "false"),
			check: func(th *ThinkingSupport) bool {
				return th != nil && th.DisableType == "" && !th.ZeroAllowed && slices.Equal(th.Levels, []string{"low", "high"})
			},
		},
		{
			name:   "effort unsupported: no levels, so a budget is sent",
			effort: `{"supported":false}`,
			types:  fmt.Sprintf(types, "true", "true", "true"),
			check: func(th *ThinkingSupport) bool {
				return th != nil && len(th.Levels) == 0 && th.Max > 0 && th.DisableType == "" && th.ZeroAllowed
			},
		},
		{
			name:   "adaptive only without effort: the executor cannot express it",
			effort: `{"supported":false}`,
			types:  fmt.Sprintf(types, "false", "true", "true"),
			check:  func(th *ThinkingSupport) bool { return th == nil },
		},
	} {
		body := `{"data":[{"type":"model","id":"claude-sonnet-5-9","line":"sonnet","max_tokens":64000,"capabilities":{"effort":` +
			tc.effort + `,"thinking":{"supported":true,` + tc.types + `}}}]}`
		parsed, errParse := ParseClaudeAccountModels([]byte(body), accountModelsNow)
		if errParse != nil || len(parsed) != 1 {
			t.Fatalf("%s: parse = %v, %v", tc.name, parsed, errParse)
		}
		if info := accountModelInfo("claude", parsed[0], GetClaudeModels()); !tc.check(info.Thinking) {
			t.Fatalf("%s: thinking = %+v", tc.name, info.Thinking)
		}
	}
}

func TestParseXAIAccountModels(t *testing.T) {
	models, err := ParseXAIAccountModels([]byte(xaiAccountModelsBody))
	if err != nil {
		t.Fatal(err)
	}
	if got := accountModelIDs(models); !slices.Equal(got, []string{"grok-4.7", "grok-5", "grok-build-0.2", "grok-4.7-build-fast"}) {
		t.Fatalf("ids = %v, want every entry", got)
	}
	grok5 := models[1]
	if grok5.DisplayName != "Grok 5" || grok5.ContextLength != 1000000 || grok5.Thinking == nil ||
		!slices.Equal(grok5.Thinking.Levels, []string{"low", "high", "max"}) {
		t.Fatalf("grok-5 = %+v thinking %+v", grok5, grok5.Thinking)
	}
	if th := models[2].Thinking; th == nil || !th.Off {
		t.Fatalf("a model without reasoning effort must turn thinking off, got %+v", th)
	}
}

func TestWithAccountModelsBuildsFromSiblingAndCatalogWins(t *testing.T) {
	ResetAccountModels()
	t.Cleanup(ResetAccountModels)
	models, err := ParseClaudeAccountModels([]byte(claudeAccountModelsBody), accountModelsNow)
	if err != nil {
		t.Fatal(err)
	}
	if !SetAccountModels("auth-a", "claude", "acct-a", models) {
		t.Fatal("first read must report a change")
	}
	if SetAccountModels("auth-a", "claude", "acct-a", models) {
		t.Fatal("an identical read must not report a change")
	}

	catalog := GetClaudeModels()
	got := WithAccountModels("auth-a", "claude", "acct-a", catalog)
	if len(got) != len(catalog)+3 {
		t.Fatalf("got %d models, want the catalog plus 3 (catalogued claude-fable-5-2 not duplicated)", len(got))
	}
	for i := range catalog {
		if got[i] != catalog[i] {
			t.Fatalf("catalog entry %s was replaced", catalog[i].ID)
		}
	}
	byID := make(map[string]*ModelInfo)
	for _, model := range got[len(catalog):] {
		byID[model.ID] = model
	}
	fable := byID["claude-fable-6"]
	if fable == nil || fable.DisplayName != "Claude Fable 6" || fable.ContextLength != 2000000 || fable.MaxCompletionTokens != 256000 ||
		fable.Type != "claude" || fable.OwnedBy != "anthropic" || fable.SupportsWebSearch || fable.NativeCapabilities != nil {
		t.Fatalf("claude-fable-6 = %+v", fable)
	}
	// Like its Fable sibling: adaptive effort levels and no way to turn thinking off.
	if th := fable.Thinking; th == nil || len(th.Levels) != 5 || th.ZeroAllowed || th.DisableType != "" {
		t.Fatalf("claude-fable-6 thinking = %+v", fable.Thinking)
	}
	if th := byID["claude-mythos-6"].Thinking; th == nil || !slices.Equal(th.Levels, []string{"low", "medium", "high"}) || th.DisableType != "between_tools" {
		t.Fatalf("claude-mythos-6 thinking = %+v", th)
	}
	// Levels make the executor send adaptive thinking, so a budget-only model has none.
	if th := byID["claude-opus-budget-7"].Thinking; th == nil || len(th.Levels) != 0 || th.Max == 0 {
		t.Fatalf("claude-opus-budget-7 thinking = %+v", th)
	}

	// Once the catalog lists a model, its entry wins over the discovered one.
	curated := &ModelInfo{ID: "claude-fable-6", DisplayName: "Curated Fable 6", Type: "claude"}
	withCurated := WithAccountModels("auth-a", "claude", "acct-a", append(slices.Clone(catalog), curated))
	count := 0
	for _, model := range withCurated {
		if model.ID == "claude-fable-6" {
			count++
			if model != curated {
				t.Fatal("the discovered model replaced the catalog entry")
			}
		}
	}
	if count != 1 {
		t.Fatalf("claude-fable-6 listed %d times", count)
	}

	if other := WithAccountModels("auth-b", "claude", "acct-b", catalog); len(other) != len(catalog) {
		t.Fatal("another credential received auth-a's models")
	}
	if moved := WithAccountModels("auth-a", "claude", "acct-other", catalog); len(moved) != len(catalog) {
		t.Fatal("models recorded for another account identity were applied")
	}
}
