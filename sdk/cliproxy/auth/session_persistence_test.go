package auth

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/kvstore"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

func affinityKV(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kv.db")
	if err := kvstore.ConfigureLocal(true, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := kvstore.ShutdownLocal(); err != nil {
			t.Error(err)
		}
	})
	return path
}

func persistentSelector(t *testing.T, ttl time.Duration) *SessionAffinitySelector {
	t.Helper()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: ttl, Fallback: &FillFirstSelector{}})
	selector.persistence.flushInterval = time.Hour // Flush explicitly for deterministic crash/restart boundaries.
	t.Cleanup(selector.Stop)
	return selector
}

func affinityOptions() cliproxyexecutor.Options {
	return cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"private-session-text"}},
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"private-prompt-text"}]}`),
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "private-caller-key", cliproxyexecutor.ServiceTierMetadataKey: "default"}}
}

func expectAffinityPick(t *testing.T, selector *SessionAffinitySelector, ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth, want string) {
	t.Helper()
	got, err := selector.Pick(ctx, provider, model, opts, auths)
	if err != nil || got == nil || got.ID != want {
		t.Fatalf("Pick() = %v, %v, want %s", got, err, want)
	}
}

func TestPersistentAffinityRestartAndIsolation(t *testing.T) {
	path := affinityKV(t)
	a, b := &Auth{ID: "a", Provider: "claude"}, &Auth{ID: "b-private-auth", Provider: "claude"}
	original := persistentSelector(t, time.Hour)
	expectAffinityPick(t, original, context.Background(), "claude", "model", affinityOptions(), []*Auth{b}, b.ID)
	original.Stop() // A graceful stop commits queued writes.
	client, _, _ := kvstore.CurrentKVClient()
	raw, found, err := client.KVGet(context.Background(), affinitySnapshotKey)
	if err != nil || !found {
		t.Fatalf("missing snapshot: %v", err)
	}
	for _, private := range []string{"private-session-text", "private-prompt-text", "private-caller-key", b.ID} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatalf("snapshot contains %q", private)
		}
	}
	if err := kvstore.ShutdownLocal(); err != nil {
		t.Fatal(err)
	}
	if err := kvstore.ConfigureLocal(true, path); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"same", "caller", "model", "provider", "tier", "transport", "provider-scope"} {
		t.Run(name, func(t *testing.T) {
			restored := persistentSelector(t, time.Hour)
			opts := affinityOptions()
			ctx, provider, model, want := context.Background(), "claude", "model", "a"
			switch name {
			case "same":
				want = b.ID
			case "caller":
				opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "other-caller"
			case "model":
				model = "other-model"
			case "provider":
				provider = "other-provider"
			case "tier":
				opts.Metadata[cliproxyexecutor.ServiceTierMetadataKey] = "priority"
				want = b.ID
			case "transport":
				ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
				want = b.ID
			case "provider-scope":
				opts.Metadata[cliproxyexecutor.ProviderScopeMetadataKey] = "restricted"
			}
			expectAffinityPick(t, restored, ctx, provider, model, opts, []*Auth{a, b}, want)
		})
	}
}

func TestSessionAffinityLiveTierToggleKeepsBinding(t *testing.T) {
	selector := persistentSelector(t, time.Hour)
	a, b := &Auth{ID: "a", Provider: "codex"}, &Auth{ID: "b", Provider: "codex"}
	opts := affinityOptions()
	opts.Metadata[cliproxyexecutor.ServiceTierMetadataKey] = "auto"
	expectAffinityPick(t, selector, context.Background(), "codex", "model", opts, []*Auth{b}, b.ID)
	for _, tier := range []string{"priority", "auto", "", "default", "priority"} {
		opts.Metadata[cliproxyexecutor.ServiceTierMetadataKey] = tier
		expectAffinityPick(t, selector, context.Background(), "codex", "model", opts, []*Auth{a, b}, b.ID)
		if got, ok := selector.boundAuthForRequest([]string{"codex"}, "model", opts); !ok || got != b.ID {
			t.Fatalf("tier %q lost bound request lookup: %s, %t", tier, got, ok)
		}
	}
	// Results use the same tier-independent key as selection.
	selector.OnResult(Result{AuthID: b.ID, Provider: "codex", Model: "model", Options: opts})
	expectAffinityPick(t, selector, context.Background(), "codex", "model", affinityOptions(), []*Auth{a, b}, a.ID)
}

func TestPersistentAffinityTransportSwitchRestoresLatestBinding(t *testing.T) {
	for _, firstTransport := range []string{"http", "ws"} {
		t.Run(firstTransport, func(t *testing.T) {
			path := affinityKV(t)
			httpCtx := context.Background()
			wsCtx := cliproxyexecutor.WithDownstreamWebsocket(httpCtx)
			firstCtx, secondCtx := httpCtx, wsCtx
			if firstTransport == "ws" {
				firstCtx, secondCtx = wsCtx, httpCtx
			}
			a, b := &Auth{ID: "a", Provider: "codex"}, &Auth{ID: "b", Provider: "codex"}
			original := persistentSelector(t, time.Hour)
			firstOpts, secondOpts := affinityOptions(), affinityOptions()
			expectAffinityPick(t, original, firstCtx, "codex", "model", firstOpts, []*Auth{a}, a.ID)
			expectAffinityPick(t, original, secondCtx, "codex", "model", secondOpts, []*Auth{b}, b.ID)
			// An older transport's delayed failure cannot delete the newer binding.
			original.OnResult(Result{AuthID: a.ID, Provider: "codex", Model: "model", Options: firstOpts})
			original.Stop()
			if err := kvstore.ShutdownLocal(); err != nil {
				t.Fatal(err)
			}
			if err := kvstore.ConfigureLocal(true, path); err != nil {
				t.Fatal(err)
			}
			restored := persistentSelector(t, time.Hour)
			expectAffinityPick(t, restored, firstCtx, "codex", "model", affinityOptions(), []*Auth{a, b}, b.ID)
			// A result on the original transport invalidates the shared durable binding.
			restored.OnResult(Result{AuthID: b.ID, Provider: "codex", Model: "model", Options: affinityOptions()})
			restored.Stop()
			fresh := persistentSelector(t, time.Hour)
			expectAffinityPick(t, fresh, secondCtx, "codex", "model", affinityOptions(), []*Auth{a, b}, a.ID)
		})
	}
}

func TestPersistentAffinityTransportRestoreRespectsEligibleCandidates(t *testing.T) {
	affinityKV(t)
	a, b := &Auth{ID: "a", Provider: "codex"}, &Auth{ID: "b", Provider: "codex"}
	original := persistentSelector(t, time.Hour)
	wsCtx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
	expectAffinityPick(t, original, wsCtx, "codex", "model", affinityOptions(), []*Auth{b}, b.ID)
	original.Stop()
	restored := persistentSelector(t, time.Hour)
	// Managers expose all registered credentials for restoration, while the
	// request's candidates have already passed provider/model/caller eligibility.
	restored.authCandidates = func() []*Auth { return []*Auth{a, b} }
	expectAffinityPick(t, restored, context.Background(), "codex", "model", affinityOptions(), []*Auth{a}, a.ID)
	restored.Stop()
	fresh := persistentSelector(t, time.Hour)
	expectAffinityPick(t, fresh, wsCtx, "codex", "model", affinityOptions(), []*Auth{a, b}, a.ID)
}

func TestPersistentAffinityReloadBeforeFlushAndRemoval(t *testing.T) {
	affinityKV(t)
	first := persistentSelector(t, time.Hour)
	manager := NewManager(nil, first, nil)
	t.Cleanup(manager.CloseSessionAffinityPersistence)
	a, err := manager.Register(context.Background(), &Auth{ID: "a", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := manager.Register(context.Background(), &Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	opts := affinityOptions()
	expectAffinityPick(t, first, context.Background(), "claude", "model", opts, []*Auth{b}, "b")
	second := persistentSelector(t, time.Hour)
	manager.SetSelector(second)
	if second.persistence != first.persistence {
		t.Fatal("reload did not retain pending bindings")
	}
	expectAffinityPick(t, second, context.Background(), "claude", "model", affinityOptions(), []*Auth{a, b}, "b")
	// Removal while session affinity is disabled must still invalidate snapshots
	// which the next selector has not loaded into its own session cache.
	manager.SetSelector(&FillFirstSelector{})
	manager.Remove(context.Background(), "b")
	// An already-running selection cannot write the removed incarnation back.
	first.persistence.bind(b, time.Hour, nil, "delayed-selection")
	third := persistentSelector(t, time.Hour)
	manager.SetSelector(third)
	readded, err := manager.Register(context.Background(), &Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	expectAffinityPick(t, third, context.Background(), "claude", "model", affinityOptions(), []*Auth{a, readded}, "a")
	third.persistence.mu.Lock()
	_, resurrected := third.persistence.cache.Get(persistedAffinityKey("delayed-selection"))
	third.persistence.mu.Unlock()
	if resurrected {
		t.Fatal("delayed selection resurrected removed auth")
	}
	// The deletion must also survive a fresh process with no in-memory tombstones.
	third.persistence.flush()
	fresh := persistentSelector(t, time.Hour)
	expectAffinityPick(t, fresh, context.Background(), "claude", "model", affinityOptions(), []*Auth{a, readded}, "a")
}

func TestPersistentAffinityTTLAndSlidingRefresh(t *testing.T) {
	affinityKV(t)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	p := newSessionAffinityPersistence()
	p.now, p.flushInterval = now, time.Hour
	t.Cleanup(p.close)
	auth := &Auth{ID: "auth"}
	p.bind(auth, time.Hour, nil, "route")
	clock.Add(int64(40 * time.Minute))
	p.touch(auth.ID, time.Hour, "route")
	p.flush()
	fresh := newSessionAffinityPersistence()
	fresh.now, fresh.flushInterval = now, time.Hour
	t.Cleanup(fresh.close)
	clock.Add(int64(40 * time.Minute))
	if _, _, ok := fresh.get("route", time.Hour, []*Auth{auth}); !ok {
		t.Fatal("sliding refresh lost across restart")
	}
	if _, _, ok := fresh.get("route", 30*time.Minute, []*Auth{auth}); ok {
		t.Fatal("shorter reload TTL reused an expired binding")
	}
	clock.Add(int64(20 * time.Minute))
	if _, _, ok := fresh.get("route", time.Hour, []*Auth{auth}); ok {
		t.Fatal("binding survived its exact expiration")
	}
}

func TestPersistentAffinityAliasRebindAndResultInvalidation(t *testing.T) {
	affinityKV(t)
	p := newSessionAffinityPersistence()
	p.flushInterval = time.Hour
	t.Cleanup(p.close)
	a, b := &Auth{ID: "a"}, &Auth{ID: "b"}
	p.bind(a, time.Hour, nil, "conversation", "pck:old")
	p.bind(b, time.Hour, nil, "conversation", "pck:new")
	// An older result must not delete the new account's alias.
	p.remove(a.ID, "conversation")
	p.flush()
	fresh := newSessionAffinityPersistence()
	fresh.flushInterval = time.Hour
	t.Cleanup(fresh.close)
	for _, key := range []string{"conversation", "pck:new"} {
		if got, _, ok := fresh.get(key, time.Hour, []*Auth{a, b}); !ok || got != b.ID {
			t.Fatalf("%s = %s, %t", key, got, ok)
		}
	}
	if _, _, ok := fresh.get("pck:old", time.Hour, []*Auth{a, b}); ok {
		t.Fatal("obsolete prompt alias resurrected")
	}
	fresh.remove(b.ID, "conversation", "pck:new")
	fresh.flush()
	restarted := newSessionAffinityPersistence()
	restarted.flushInterval = time.Hour
	t.Cleanup(restarted.close)
	if _, _, ok := restarted.get("conversation", time.Hour, []*Auth{a, b}); ok {
		t.Fatal("failed binding resurrected")
	}
}

func TestPersistentAffinityDisabledCredentialAndOptionalStore(t *testing.T) {
	affinityKV(t)
	selector := persistentSelector(t, time.Hour)
	manager := NewManager(nil, selector, nil)
	t.Cleanup(manager.CloseSessionAffinityPersistence)
	b, err := manager.Register(context.Background(), &Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	expectAffinityPick(t, selector, context.Background(), "claude", "model", affinityOptions(), []*Auth{b}, "b")
	disabled := b.Clone()
	disabled.Disabled = true
	if _, err := manager.Update(context.Background(), disabled); err != nil {
		t.Fatal(err)
	}
	selector.persistence.flush()
	fresh := persistentSelector(t, time.Hour)
	expectAffinityPick(t, fresh, context.Background(), "claude", "model", affinityOptions(), []*Auth{{ID: "a"}, b}, "a")
	if err := kvstore.ShutdownLocal(); err != nil {
		t.Fatal(err)
	}
	memory := persistentSelector(t, time.Hour)
	expectAffinityPick(t, memory, context.Background(), "claude", "model", affinityOptions(), []*Auth{b}, "b")
	expectAffinityPick(t, memory, context.Background(), "claude", "model", affinityOptions(), []*Auth{{ID: "a"}, b}, "b")
	if memory.persistence.client != nil || memory.persistence.stop != nil {
		t.Fatal("disabled storage started persistence")
	}
}

func TestPersistentAffinityDoesNotWriteOnPick(t *testing.T) {
	affinityKV(t)
	selector := persistentSelector(t, time.Hour)
	expectAffinityPick(t, selector, context.Background(), "claude", "model", affinityOptions(), []*Auth{{ID: "b"}}, "b")
	client, _, _ := kvstore.CurrentKVClient()
	if _, found, err := client.KVGet(context.Background(), affinitySnapshotKey); err != nil || found {
		t.Fatalf("Pick wrote disk: %t, %v", found, err)
	}
	selector.persistence.flush()
	if _, found, err := client.KVGet(context.Background(), affinitySnapshotKey); err != nil || !found {
		t.Fatalf("flush failed: %t, %v", found, err)
	}
}

func TestPersistentAffinityConcurrentRemovalCannotResurrect(t *testing.T) {
	affinityKV(t)
	p := newSessionAffinityPersistence()
	p.flushInterval = time.Hour
	t.Cleanup(p.close)
	old := &Auth{ID: "removed", RegistrationEpoch: 1, Generation: 1}
	p.bind(old, time.Hour, nil, "route")
	p.flush()
	// Both asynchronous work and old in-flight selections compete with removal.
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 50 {
			p.bind(old, time.Hour, nil, "route")
			p.flush()
		}
	}()
	close(start)
	p.retireAuth(old.ID, old.RegistrationEpoch, ^uint64(0))
	p.invalidateAuth(old.ID)
	<-done
	p.flush()
	fresh := newSessionAffinityPersistence()
	fresh.flushInterval = time.Hour
	t.Cleanup(fresh.close)
	if _, _, ok := fresh.get("route", time.Hour, []*Auth{{ID: old.ID, RegistrationEpoch: 3}}); ok {
		t.Fatal("concurrent stale selection revived removed binding")
	}
}

func TestPersistentAffinityRefreshWritesAreThrottled(t *testing.T) {
	affinityKV(t)
	var timestamp atomic.Int64
	timestamp.Store(time.Now().UnixNano())
	p := newSessionAffinityPersistence()
	p.now = func() time.Time { return time.Unix(0, timestamp.Load()) }
	p.flushInterval = time.Hour
	t.Cleanup(p.close)
	auth := &Auth{ID: "auth"}
	p.bind(auth, time.Hour, nil, "route")
	p.flush()
	timestamp.Add(int64(30 * time.Second))
	p.bind(auth, time.Hour, nil, "route")
	p.touch(auth.ID, time.Hour, "route")
	p.mu.Lock()
	dirty := p.dirty
	p.mu.Unlock()
	if dirty {
		t.Fatal("unchanged binding scheduled another snapshot inside refresh throttle")
	}
	timestamp.Add(int64(30 * time.Second))
	p.touch(auth.ID, time.Hour, "route")
	p.mu.Lock()
	dirty = p.dirty
	p.mu.Unlock()
	if !dirty {
		t.Fatal("due TTL refresh did not schedule persistence")
	}
}

func TestSessionAffinityScopedLookupAndGuardianIsolation(t *testing.T) {
	selector := persistentSelector(t, time.Hour)
	a, b := &Auth{ID: "a", Provider: "codex"}, &Auth{ID: "b", Provider: "codex"}
	opts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {"main-thread"}}, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-a"}}
	expectAffinityPick(t, selector, context.Background(), "codex", "team::model", opts, []*Auth{b}, "b")
	if authID, status := selector.LookupAffinity("codex", "team::model", "main-thread"); authID != "b" || status != "bound" {
		t.Fatalf("scoped lookup = %s, %s", authID, status)
	}
	child := cliproxyexecutor.Options{Headers: http.Header{"Session_id": {"main-thread:agent:child"}, "X-Openai-Subagent": {"guardian"}}, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-b"}}
	expectAffinityPick(t, selector, context.Background(), "codex", "review", child, []*Auth{a, b}, "a")
}

func TestRemovalWritesTheStoreOnlyForABoundCredential(t *testing.T) {
	path := affinityKV(t)
	selector := persistentSelector(t, time.Hour)
	manager := NewManager(nil, selector, nil)
	t.Cleanup(manager.CloseSessionAffinityPersistence)
	for _, id := range []string{"bound", "unbound"} {
		if _, err := manager.Register(t.Context(), &Auth{ID: id, Provider: "claude"}); err != nil {
			t.Fatal(err)
		}
	}
	expectAffinityPick(t, selector, t.Context(), "claude", "model", affinityOptions(), []*Auth{{ID: "bound"}}, "bound")
	selector.persistence.flush()
	stored := func() []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := stored()
	manager.Remove(t.Context(), "unbound")
	if !bytes.Equal(before, stored()) {
		t.Fatal("removing a credential without sessions wrote the store")
	}
	manager.Remove(t.Context(), "bound")
	if bytes.Equal(before, stored()) {
		t.Fatal("removing a bound credential returned before its bindings were deleted")
	}
}

// The hub restarts, the credential is removed before any request loads the stored
// bindings, and the hub dies before the next periodic write.
func TestRemovalRightAfterRestartSurvivesACrash(t *testing.T) {
	path := affinityKV(t)
	original := persistentSelector(t, time.Hour)
	expectAffinityPick(t, original, t.Context(), "claude", "model", affinityOptions(), []*Auth{{ID: "b"}}, "b")
	original.Stop()
	if err := kvstore.ShutdownLocal(); err != nil {
		t.Fatal(err)
	}
	if err := kvstore.ConfigureLocal(true, path); err != nil {
		t.Fatal(err)
	}
	restarted := persistentSelector(t, time.Hour)
	manager := NewManager(nil, restarted, nil)
	t.Cleanup(manager.CloseSessionAffinityPersistence)
	b, err := manager.Register(t.Context(), &Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	manager.Remove(t.Context(), b.ID)
	// Nothing is flushed or closed: a new process reads what Remove left on disk.
	afterCrash := persistentSelector(t, time.Hour)
	expectAffinityPick(t, afterCrash, t.Context(), "claude", "model", affinityOptions(), []*Auth{{ID: "a"}, {ID: "b"}}, "a")
}
