package executor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/internal/util"
)

type (
	replayObject = map[string]any
	replayList   = []any
)

// generatedReplayCase is a conversation as the provider saw it, the ledger the hub kept of
// it, and what a client sends back later.
type generatedReplayCase struct {
	payload []byte
	items   [][]byte
	schemas map[string]any
	openAI  bool // context marks of an OpenAI Chat client, which the frozen copy predates
}

func replayJSON(value any) []byte {
	raw, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		panic(errMarshal)
	}
	return raw
}

func generateReplayCase(r *rand.Rand) generatedReplayCase {
	chance := func(percent int) bool { return r.IntN(100) < percent }
	pick := func(values ...any) any { return values[r.IntN(len(values))] }
	// Most conversations come back intact except for their IDs; the others are damaged.
	damage := pick(0, 0, 2, 8, 25).(int)
	schemas := map[string]any{}
	for _, name := range []string{"Bash", "Read", "Edit"} {
		schemas[name] = replayObject{"type": "object", "properties": replayObject{"command": replayObject{"type": "string"}, "all": replayObject{"type": "boolean", "default": false}}}
	}
	request := replayObject{
		"systemInstruction": replayObject{"parts": replayList{replayObject{"text": "system"}}},
		"tools":             replayList{replayObject{"functionDeclarations": replayList{replayObject{"name": "Bash"}}}},
	}

	type callPlace struct{ content, part int }
	var contents replayList
	var calls []callPlace
	responses := map[callPlace]callPlace{}
	add := func(role string, parts replayList) int {
		contents = append(contents, replayObject{"role": role, "parts": parts})
		return len(contents) - 1
	}
	add("user", replayList{replayObject{"text": "start & <go>"}})
	turns := 1 + r.IntN(7)
	for turn := range turns {
		var parts replayList
		if chance(30) {
			parts = append(parts, replayObject{"text": fmt.Sprintf("plan %d", r.IntN(3)), "thought": true})
		}
		if chance(60) {
			text := replayObject{"text": fmt.Sprintf("step %d", r.IntN(3))}
			if chance(25) {
				text["thoughtSignature"] = fmt.Sprintf("text-sig-%d", r.IntN(4))
			}
			parts = append(parts, text)
		}
		if turn < turns-1 && chance(12) { // an answer without a call, then the person types again
			add("model", append(parts, replayObject{"text": "done", "thoughtSignature": pick("final-sig", "").(string)}))
			add("user", replayList{replayObject{"text": "next"}})
			continue
		}
		count := 1
		if chance(30) {
			count = 2 + r.IntN(2)
		}
		model := len(contents)
		var results replayList
		for i := range count {
			name := pick("Bash", "Bash", "Read", "Undeclared").(string)
			arguments := replayObject{"command": pick("ls", "ls", "cat a", fmt.Sprintf("echo %d", turn)), "n": pick(1, 2.5, "x")}
			if chance(20) {
				arguments["all"] = pick(false, true)
			}
			id := fmt.Sprintf("native-%d-%d", turn, i)
			if chance(4) {
				id = pick("native-0-0", "Bash-1", "").(string)
			}
			call := replayObject{"functionCall": replayObject{"name": name, "id": id, "args": arguments}}
			if i == 0 || chance(20) {
				if signature := pick("", "skip_thought_signature_validator", fmt.Sprintf("sig-%d", r.IntN(2*turns)), fmt.Sprintf("sig-%d", turn)).(string); signature != "" {
					call["thoughtSignature"] = signature
				}
			}
			calls = append(calls, callPlace{model, len(parts)})
			responses[calls[len(calls)-1]] = callPlace{model + 1, len(results)}
			parts = append(parts, call)
			results = append(results, replayObject{"functionResponse": replayObject{"name": name, "id": id, "response": replayObject{"result": fmt.Sprintf("out %d", r.IntN(3))}}})
		}
		add("model", parts)
		add(pick("user", "user", "function").(string), results)
	}
	request["contents"] = contents
	native := replayJSON(replayObject{"request": request})

	// The ledger.
	items := antigravityReasoningReplayItemsFromRequest(native)
	nativeIndex := newAntigravityReplayRequestIndex(native)
	openAI := chance(30)
	for i := range items {
		if openAI && ojson.GetBytes(items[i], "contextHash").String() != "" {
			items[i], _ = ojson.SetBytes(items[i], "contextHash", nativeIndex.openAIChatContextFingerprint(int(ojson.GetBytes(items[i], "contentIndex").Int())))
		}
		for _, field := range []string{"contextHash", "targetOccurrence", "call_id", "thoughtSignature", "targetHash"} {
			if chance(damage / 4) {
				items[i], _ = ojson.DeleteBytes(items[i], field)
			}
		}
	}
	if chance(damage) {
		r.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	}
	if len(items) > 1 && chance(damage) {
		items = append(items, items[r.IntN(len(items))])
	}
	if len(items) > 1 && chance(damage) {
		items = slices.Delete(items, 0, 1)
	}

	// What the client sends back.
	var client replayObject
	if errUnmarshal := json.Unmarshal(native, &client); errUnmarshal != nil {
		panic(errUnmarshal)
	}
	request = client["request"].(replayObject)
	contents = request["contents"].(replayList)
	part := func(place callPlace) replayObject {
		return contents[place.content].(replayObject)["parts"].(replayList)[place.part].(replayObject)
	}
	style := pick("numbered", "numbered", "numbered", "stable", "native", "none", "mixed").(string)
	restart := len(calls)
	if chance(25) {
		restart = r.IntN(len(calls) + 1) // the hub restarted and numbers from 1 again
	}
	for number, place := range calls {
		call, response := part(place)["functionCall"].(replayObject), part(responses[place])["functionResponse"].(replayObject)
		id, _ := call["id"].(string)
		name := call["name"].(string)
		used := style
		if style == "mixed" {
			used = pick("numbered", "stable", "native", "none").(string)
		}
		switch used {
		case "numbered":
			id = fmt.Sprintf("%s-%d", name, number+1)
			if number >= restart {
				id = fmt.Sprintf("%s-%d", name, number-restart+1)
			}
			if chance(damage / 2) {
				id = name + "-1"
			}
		case "stable":
			id = util.GeminiClaudeToolUseID(id, name, ojson.GetBytes(native, fmt.Sprintf("request.contents.%d.parts.%d.functionCall.args", place.content, place.part)).Raw)
		case "none":
			id = ""
		}
		responseID := id
		if chance(damage / 3) {
			responseID = pick("", "Bash-1", "native-0-0").(string)
		}
		for target, value := range map[*replayObject]string{&call: id, &response: responseID} {
			if value == "" {
				delete(*target, "id")
			} else {
				(*target)["id"] = value
			}
		}
		if chance(damage / 3) {
			response["name"] = pick("unknown", "", "Other")
		}
		if chance(damage / 3) {
			call["name"] = pick("Read", "Other")
		}
		arguments := call["args"].(replayObject)
		if chance(damage / 2) {
			arguments["command"] = "edited"
		}
		if chance(15) { // clients add or leave out defaults
			if _, exists := arguments["all"]; exists {
				delete(arguments, "all")
			} else {
				arguments["all"] = false
			}
		}
	}
	for _, content := range contents {
		for _, value := range content.(replayObject)["parts"].(replayList) {
			value := value.(replayObject)
			if !chance(damage/2 + 3) {
				delete(value, "thoughtSignature")
			} else if chance(30) {
				value["thoughtSignature"] = pick("skip_thought_signature_validator", "broken", "sig-0")
			}
			if text, exists := value["text"]; exists && chance(damage/3) {
				value["text"] = fmt.Sprint(text, " edited")
			}
		}
	}
	if chance(damage) {
		content := contents[r.IntN(len(contents))].(replayObject)
		switch r.IntN(4) {
		case 0:
			content["role"] = pick("user", "model", " MODEL ", "")
		case 1:
			parts := content["parts"].(replayList)
			i := r.IntN(len(parts))
			content["parts"] = append(slices.Clone(parts[:i]), parts[i+1:]...)
		case 2:
			parts := content["parts"].(replayList)
			content["parts"] = append(slices.Clone(parts), parts[r.IntN(len(parts))])
		case 3:
			content["parts"] = replayList{}
		}
	}
	if chance(damage) { // compacted: the oldest part became a summary
		contents = append(replayList{replayObject{"role": "user", "parts": replayList{replayObject{"text": "summary"}}}}, contents[r.IntN(len(contents)):]...)
	} else if chance(damage) { // one message is gone
		i := r.IntN(len(contents))
		contents = append(slices.Clone(contents[:i]), contents[i+1:]...)
	}
	request["contents"] = contents
	if chance(damage) {
		request["tools"] = replayList{replayObject{"functionDeclarations": replayList{replayObject{"name": "Other"}}}}
	}
	if chance(damage) {
		delete(schemas, "Bash")
	}
	if chance(damage) {
		request["toolConfig"] = replayObject{"functionCallingConfig": replayObject{"mode": "ANY"}}
	}
	payload := replayJSON(client)
	// Some of the ledger was written while the history still had the client's IDs.
	clientIndex := newAntigravityReplayRequestIndex(payload)
	for i := range items {
		if chance(damage) {
			contentIndex := int(ojson.GetBytes(items[i], "contentIndex").Int())
			context := clientIndex.contextFingerprint(contentIndex)
			if openAI {
				context = clientIndex.openAIChatContextFingerprint(contentIndex)
			}
			items[i], _ = ojson.SetBytes(items[i], "contextHash", context)
		}
	}
	return generatedReplayCase{payload, items, schemas, openAI}
}

// TestReplayMatchesOldPathOnGeneratedHistories compares the request byte for byte with the one
// built by applying the items one at a time, and with the frozen copy of that path, over
// histories as clients return and damage them.
func TestReplayMatchesOldPathOnGeneratedHistories(t *testing.T) {
	const cases, chunks = 6000, 24
	var numbered, restored [chunks]int
	t.Cleanup(func() {
		var total [2]int
		for i := range chunks {
			total[0], total[1] = total[0]+numbered[i], total[1]+restored[i]
		}
		t.Logf("%d histories, %d with numbered IDs, %d with something to restore", cases, total[0], total[1])
		if total[0] < cases/4 || total[1] < cases/2 {
			t.Error("the generator no longer covers numbered IDs or restores")
		}
	})
	for chunk := range chunks {
		t.Run(fmt.Sprint(chunk), func(t *testing.T) {
			t.Parallel()
			for seed := chunk; seed < cases; seed += chunks {
				c := generateReplayCase(rand.New(rand.NewPCG(uint64(seed), 7)))
				before := bytes.Clone(c.payload)
				want, wantChanged := applyAntigravityReasoningReplayItemsSequential(newAntigravityReplayRequestIndex(c.payload), c.payload, c.items, c.schemas)
				check := func(path string, got []byte, gotChanged bool) {
					if gotChanged != wantChanged || !bytes.Equal(got, want) {
						t.Fatalf("seed %d, %s: changed %t, want %t\nclient: %s\nitems: %s\n   got: %s\n  want: %s", seed, path, gotChanged, wantChanged, before, bytes.Join(c.items, []byte("\n       ")), got, want)
					}
				}
				if !c.openAI {
					frozen, frozenChanged := legacyApplyAntigravityReasoningReplayItems(c.payload, c.items, c.schemas)
					check("frozen copy", frozen, frozenChanged)
				}
				got, gotChanged := applyAntigravityReasoningReplayItems(c.payload, c.items, c.schemas)
				check("batch", got, gotChanged)
				if !bytes.Equal(c.payload, before) {
					t.Fatalf("seed %d: the client's request was modified in place", seed)
				}
				if wantChanged {
					restored[chunk]++
				}
				if strings.Contains(string(before), `"id":"Bash-`) {
					numbered[chunk]++
				}
			}
		})
	}
}

// A Claude client knows its calls by numbered IDs, so every past call needs a restore. All of
// them must fit one batch: one at a time, each turn costs steps times context.
func TestNumberedIDsAreRestoredInOneBatch(t *testing.T) {
	const turns = 60
	var native, client strings.Builder
	number := 0
	for turn := range turns {
		var calls, results [2][]string
		for i := range 1 + turn%3 {
			number++
			arguments := fmt.Sprintf(`{"command":"cat %d"}`, turn/2) // some calls repeat
			for side, id := range []string{fmt.Sprintf("native-%d-%d", turn, i), fmt.Sprintf("Bash-%d", number)} {
				signature := ""
				if side == 0 && i == 0 {
					signature = fmt.Sprintf(`,"thoughtSignature":"sig-%d"`, turn)
				}
				calls[side] = append(calls[side], fmt.Sprintf(`{"functionCall":{"name":"Bash","id":"%s","args":%s}%s}`, id, arguments, signature))
				results[side] = append(results[side], fmt.Sprintf(`{"functionResponse":{"name":"Bash","id":"%s","response":{"result":"ok"}}}`, id))
			}
		}
		for side, history := range []*strings.Builder{&native, &client} {
			fmt.Fprintf(history, `,{"role":"model","parts":[%s]},{"role":"user","parts":[%s]}`, strings.Join(calls[side], ","), strings.Join(results[side], ","))
		}
	}
	request := func(history string) []byte {
		return []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"start"}]}` + history + `]}}`)
	}
	want, payload := request(native.String()), request(client.String())
	items := antigravityReasoningReplayItemsFromRequest(want)
	if len(items) != number {
		t.Fatalf("ledger has %d items, want %d", len(items), number)
	}
	schemas := map[string]any{"Bash": map[string]any{"type": "object"}}

	got, changed, handled := applyAntigravityReplayItemsBatch(newAntigravityReplayRequestIndex(payload), payload, items, schemas)
	if !handled || !changed {
		t.Fatalf("handled = %t, changed = %t; the batch did not take all %d calls", handled, changed, number)
	}
	old, _ := applyAntigravityReasoningReplayItemsSequential(newAntigravityReplayRequestIndex(payload), payload, items, schemas)
	if !bytes.Equal(got, old) {
		t.Fatalf("batch differs from one at a time\n got: %s\nwant: %s", got, old)
	}
	if !bytes.Equal(antigravityCanonicalReplayJSON(got), antigravityCanonicalReplayJSON(want)) {
		t.Fatalf("the provider's own history was not restored\n got: %s\nwant: %s", got, want)
	}
}
