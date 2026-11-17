package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

type lifecycleBlockingFallback struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (f *lifecycleBlockingFallback) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if f.calls.Add(1) == 1 {
		close(f.entered)
		<-f.release
	}
	return (&FillFirstSelector{}).Pick(ctx, provider, model, opts, auths)
}

func TestRemovedIncarnationCannotBecomeDurableThroughLiveCache(t *testing.T) {
	affinityKV(t)
	f := &lifecycleBlockingFallback{entered: make(chan struct{}), release: make(chan struct{})}
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: f})
	t.Cleanup(s.Stop)
	m := NewManager(nil, s, nil)
	t.Cleanup(m.CloseSessionAffinityPersistence)
	m.RegisterExecutor(schedulerProviderTestExecutor{provider: "claude"})
	b, err := m.Register(t.Context(), &Auth{ID: "sol-removed-b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	const model = "sol-lifecycle-model"
	reg := registry.GetGlobalRegistry()
	registerModel := func(id string) { reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}}) }
	registerModel(b.ID)
	t.Cleanup(func() { reg.UnregisterClient(b.ID); reg.UnregisterClient("sol-a") })
	options := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"sol-remove-session"}}}
	}
	done := make(chan error, 1)
	go func() { _, errPick := m.SelectAuth(t.Context(), "claude", model, options()); done <- errPick }()
	<-f.entered
	m.Remove(t.Context(), b.ID)
	close(f.release)
	if errPick := <-done; errPick != nil {
		t.Fatal(errPick)
	}
	s.persistence.mu.Lock()
	durableImmediatelyAfterRemoval := len(s.persistence.cache.entries)
	s.persistence.mu.Unlock()
	if durableImmediatelyAfterRemoval != 0 {
		t.Fatalf("stale selection directly persisted %d aliases", durableImmediatelyAfterRemoval)
	}
	// Administrative removal has finished before the old selection installs
	// its live binding. Its direct durable write is correctly tombstoned.
	a, err := m.Register(t.Context(), &Auth{ID: "sol-a", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	registerModel(a.ID)
	replacement, err := m.Register(t.Context(), &Auth{ID: b.ID, Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	registerModel(replacement.ID)
	got, err := m.SelectAuth(t.Context(), "claude", model, options())
	if err != nil {
		t.Fatal(err)
	}
	s.persistence.flush()
	fresh := persistentSelector(t, time.Hour)
	restored, err := fresh.Pick(t.Context(), "claude", model, options(), []*Auth{a, replacement})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != a.ID || restored.ID != a.ID {
		t.Fatalf("removed incarnation's session revived: live=%s restarted=%s, want fresh selection %s", got.ID, restored.ID, a.ID)
	}
}

func TestDelayedPreserveCannotReviveRemovedIncarnation(t *testing.T) {
	affinityKV(t)
	f := &lifecycleBlockingFallback{entered: make(chan struct{}), release: make(chan struct{})}
	f.calls.Store(1)
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: f, RebindOn: SessionAffinityRebindOnQuota})
	t.Cleanup(s.Stop)
	m := NewManager(nil, s, nil)
	t.Cleanup(m.CloseSessionAffinityPersistence)
	m.RegisterExecutor(schedulerProviderTestExecutor{provider: "claude"})
	const model = "review-delayed-preserve-model"
	reg := registry.GetGlobalRegistry()
	register := func(id string) *Auth {
		t.Helper()
		a, err := m.Register(t.Context(), &Auth{ID: id, Provider: "claude"})
		if err != nil {
			t.Fatal(err)
		}
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		return a
	}
	b := register("review-b")
	options := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"review-preserve-session"}}}
	}
	if got, err := m.SelectAuth(t.Context(), "claude", model, options()); err != nil || got.ID != b.ID {
		t.Fatalf("seed %v %v", got, err)
	}
	a := register("review-a")
	m.MarkResult(t.Context(), Result{AuthID: b.ID, Provider: "claude", Model: model, Error: &Error{HTTPStatus: 502, Message: "overloaded"}, Options: options()})
	f.calls.Store(0)
	done := make(chan error, 1)
	go func() { _, err := m.SelectAuth(t.Context(), "claude", model, options()); done <- err }()
	<-f.entered
	m.Remove(t.Context(), b.ID)
	replacement := register(b.ID)
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := m.SelectAuth(t.Context(), "claude", model, options())
	if err != nil {
		t.Fatal(err)
	}
	s.persistence.flush()
	fresh := persistentSelector(t, time.Hour)
	restored, err := fresh.Pick(t.Context(), "claude", model, options(), []*Auth{a, replacement})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != a.ID || restored.ID != a.ID {
		t.Fatalf("retired binding revived: live=%s restarted=%s want=%s", got.ID, restored.ID, a.ID)
	}
}
