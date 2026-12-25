package quotahistory

import (
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// A client may extend a response only while these rules hold; web/tests/quotaHistoryReader.test.ts
// checks what the panel makes of them.
func TestHistoryDelta(t *testing.T) {
	r := newTestRecorder(t, &fakeUpstream{})
	mistral := func(id string) *coreauth.Auth {
		return &coreauth.Auth{ID: id, Index: id, Provider: "openai-compatibility", Attributes: map[string]string{
			"api_key": "key-" + id, "auth_kind": "api_key", "base_url": "https://api.mistral.ai/v1"}}
	}
	auths := []*coreauth.Auth{mistral("one"), mistral("two")}
	r.deps.ListAuths = func() []*coreauth.Auth { return auths }
	if errApply := r.Apply(enabledSettings(t)); errApply != nil {
		t.Fatal(errApply)
	}
	now := r.now().UnixMilli()
	put := func(at int64) {
		t.Helper()
		if errPut := r.store.put(record{Sample: Sample{T: at, AuthIndex: "one"}}); errPut != nil {
			t.Fatal(errPut)
		}
	}
	read := func() *Delta {
		t.Helper()
		history, errHistory := r.History(now-DefaultRange.Milliseconds(), now)
		if errHistory != nil {
			t.Fatal(errHistory)
		}
		return history.Delta
	}

	empty := read()
	if empty == nil || empty.Revision == "" || empty.Oldest != nil || empty.MaxSamples != MaxSamplesPerAccount {
		t.Fatalf("empty history delta = %+v", empty)
	}
	start := now - time.Hour.Milliseconds()
	put(start)
	if got := read(); got.Revision != empty.Revision || got.Oldest == nil || *got.Oldest != start {
		t.Fatalf("after one sample = %+v, want revision %q", got, empty.Revision)
	}

	// Two keys of one customer: the second key's samples disappear without a write.
	r.plansMu.Lock()
	r.customers["one"], r.customers["two"] = "customer", "customer"
	r.plansMu.Unlock()
	if got := read(); got.Revision == empty.Revision {
		t.Fatal("hiding an account kept the revision")
	}

	for i := int64(1); i <= MaxSamplesPerAccount; i++ {
		put(start + i)
	}
	if got := read(); got != nil {
		t.Fatalf("a thinned-out response must not be extended: %+v", got)
	}
}
