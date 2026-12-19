package registry

import (
	"slices"
	"testing"
	"time"
)

// mistralModelList follows the shape of Mistral's GET /v1/models (December 2026).
const mistralModelList = `{"object":"list","data":[
{"id":"codestral-2508","object":"model","name":"codestral-2508","max_context_length":256000,"aliases":["codestral-latest"],"deprecation":null,"reasoning_efforts":null,
 "capabilities":{"completion_chat":true,"vision":false,"reasoning":false}},
{"id":"codestral-latest","object":"model","name":"codestral-2508","max_context_length":256000,"deprecation":null,"reasoning_efforts":null,
 "capabilities":{"completion_chat":true,"vision":false,"reasoning":false}},
{"id":"mistral-5-flash","object":"model","name":"mistral-5-flash","max_context_length":1048576,"deprecation":null,"reasoning_efforts":["low","high","max"],
 "capabilities":{"completion_chat":true,"vision":true,"reasoning":true}},
{"id":"mistral-medium-latest","object":"model","name":"mistral-medium-latest","max_context_length":262144,"reasoning_efforts":["none","high"],
 "capabilities":{"completion_chat":true,"vision":true,"reasoning":true}},
{"id":"mistral-embed","object":"model","name":"mistral-embed-2312","max_context_length":8192,
 "capabilities":{"completion_chat":false,"embedding":true}},
{"id":"voxtral-mini-2602","object":"model","name":"Voxtral Mini Transcribe","max_context_length":16384,"deprecation":"2027-02-28T12:00:00Z",
 "capabilities":{"completion_chat":false,"audio_transcription":true}},
{"id":"mistral-old-2401","object":"model","name":"mistral-old-2401","max_context_length":32768,"deprecation":"2026-11-30T12:00:00Z",
 "capabilities":{"completion_chat":true}},
{"id":"mistral-retiring-2603","object":"model","name":"mistral-retiring-2603","max_context_length":32768,"deprecation":"2027-03-01",
 "capabilities":{"completion_chat":true}},
{"id":"plain-model","object":"model"}
]}`

func TestParseOpenAICompatModelsKeepsCurrentChatModels(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	models, err := ParseOpenAICompatModels([]byte(mistralModelList), now)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	byID := make(map[string]UpstreamModel, len(models))
	var ids []string
	for _, model := range models {
		byID[model.ID] = model
		ids = append(ids, model.ID)
	}
	want := []string{"codestral-2508", "codestral-latest", "mistral-5-flash", "mistral-medium-latest", "mistral-retiring-2603", "plain-model"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v (no embeddings, transcription or past deprecations)", ids, want)
	}

	alias := byID["codestral-latest"]
	if alias.DisplayName != "codestral-2508" || alias.ContextLength != 256000 || alias.Vision {
		t.Fatalf("alias = %+v, want the canonical model's name, its context and no vision", alias)
	}
	if !alias.ThinkingKnown || alias.Thinking != nil {
		t.Fatalf("codestral thinking = %v/%+v, want known to have none", alias.ThinkingKnown, alias.Thinking)
	}

	flash := byID["mistral-5-flash"]
	if !flash.Vision || flash.ContextLength != 1048576 || !flash.ThinkingKnown || flash.Thinking == nil ||
		!slices.Equal(flash.Thinking.Levels, []string{"low", "high", "max"}) || flash.Thinking.ZeroAllowed {
		t.Fatalf("mistral-5-flash = %+v thinking %+v", flash, flash.Thinking)
	}
	if medium := byID["mistral-medium-latest"]; medium.Thinking == nil || !medium.Thinking.ZeroAllowed {
		t.Fatalf("a model listing reasoning effort none must allow turning reasoning off: %+v", medium.Thinking)
	}
	if plain := byID["plain-model"]; plain.DisplayName != "plain-model" || plain.ThinkingKnown || plain.ContextLength != 0 {
		t.Fatalf("a bare OpenAI entry = %+v, want its ID as name and nothing else known", plain)
	}
}

func TestParseOpenAICompatModelsRejectsBodiesWithoutData(t *testing.T) {
	for _, body := range []string{``, `{"object":"list"}`, `{"data":{}}`, `not json`} {
		if _, err := ParseOpenAICompatModels([]byte(body), time.Now()); err == nil {
			t.Fatalf("body %q parsed without error", body)
		}
	}
}

func TestUpstreamModelsAreScopedToTheirFingerprint(t *testing.T) {
	ResetUpstreamModels()
	t.Cleanup(ResetUpstreamModels)
	models := []UpstreamModel{{ID: "mistral-5-flash"}, {ID: "Codestral-Latest"}, {ID: "mistral-5-flash"}, {ID: "bad id"}}
	if !SetUpstreamModels("0:mistral-vibe", "Mistral-Vibe", "fp-1", models) {
		t.Fatal("first list must report a change")
	}
	if SetUpstreamModels("0:mistral-vibe", "Mistral-Vibe", "fp-1", models) {
		t.Fatal("the same list must not report a change")
	}
	if got := UndeclaredUpstreamModels("0:mistral-vibe", "fp-2", nil, ""); got != nil {
		t.Fatalf("a list read under another fingerprint must be ignored: %+v", got)
	}
	got := UndeclaredUpstreamModels("0:mistral-vibe", "fp-1", []string{"codestral-latest", ""}, "")
	if len(got) != 1 || got[0].ID != "mistral-5-flash" {
		t.Fatalf("undeclared = %+v, want only mistral-5-flash (declared names match case-insensitively, duplicates and bad IDs dropped)", got)
	}
	if got := UndeclaredUpstreamModels("1:mistral-vibe", "fp-1", nil, ""); got != nil {
		t.Fatalf("another entry's key must not see this list: %+v", got)
	}
	if !ForgetUpstreamModels("0:mistral-vibe") || UpstreamModelsRecorded("0:mistral-vibe") {
		t.Fatal("forget must drop the list")
	}
}
