package cliproxy

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/kvstore"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestServiceRoutingReloadPreservesExplicitAffinity(t *testing.T) {
	cfg := &config.Config{Routing: config.RoutingConfig{Strategy: "fill-first", SessionAffinity: true, SessionAffinityTTL: "1h"}}
	selector := newRoutingSelector(normalizedRoutingRuntimeState(cfg))
	manager := coreauth.NewManager(nil, selector, nil)
	t.Cleanup(manager.CloseSessionAffinityPersistence)
	service := &Service{coreManager: manager, cfg: cfg}
	a, err := manager.Register(context.Background(), &coreauth.Auth{ID: "a", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := manager.Register(context.Background(), &coreauth.Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"service-reload-session"}}}
	if _, err := selector.Pick(context.Background(), "claude", "model", opts, []*coreauth.Auth{b}); err != nil {
		t.Fatal(err)
	}
	next := *cfg
	next.Routing.SessionAffinityRebindOn = "quota"
	if !service.applyManagerConfig(context.Background(), configCommit{cfg: &next, sequence: 1}) {
		t.Fatal("routing reload failed")
	}
	replacement := manager.Selector()
	if replacement == selector {
		t.Fatal("test did not replace selector")
	}
	t.Cleanup(func() {
		if stoppable, ok := replacement.(coreauth.StoppableSelector); ok {
			stoppable.Stop()
		}
	})
	got, err := replacement.Pick(context.Background(), "claude", "model", opts, []*coreauth.Auth{a, b})
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("reload changed warm account: %v, %v", got, err)
	}
}

func TestServiceAffinityStorageDisableDoesNotResurrectRemovedCredential(t *testing.T) {
	cfg := &config.Config{KVStore: config.KVStoreConfig{Path: filepath.Join(t.TempDir(), "kv.db")}}
	first := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	manager := coreauth.NewManager(nil, first, nil)
	service := &Service{coreManager: manager}
	service.applyKVStoreConfig(cfg)
	t.Cleanup(func() {
		first.Stop()
		if err := service.shutdownKVStore(); err != nil {
			t.Error(err)
		}
	})
	b, err := manager.Register(context.Background(), &coreauth.Auth{ID: "b", Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"disable-storage-session"}}}
	if _, err := first.Pick(context.Background(), "claude", "model", opts, []*coreauth.Auth{b}); err != nil {
		t.Fatal(err)
	}
	first.Stop() // Flush while the initial store is still enabled.
	disabled := *cfg
	disabled.KVStore.Disabled = true
	service.applyKVStoreConfig(&disabled)
	previousHooks := log.StandardLogger().Hooks
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	for range 3 {
		service.applyKVStoreConfig(&disabled)
	}
	for _, entry := range hook.AllEntries() {
		if entry.Message == "session-affinity: clear disabled persistence" {
			t.Fatal("disabled reload tried to clear a closed KV store")
		}
	}
	manager.Remove(context.Background(), b.ID)
	service.applyKVStoreConfig(cfg)
	// A new manager simulates a new process with no runtime removal tombstones.
	fresh := coreauth.NewSessionAffinitySelector(&coreauth.FillFirstSelector{})
	t.Cleanup(fresh.Stop)
	got, err := fresh.Pick(context.Background(), "claude", "model", opts, []*coreauth.Auth{{ID: "a"}, b})
	if err != nil || got == nil || got.ID != "a" {
		t.Fatalf("disabled storage revived removed binding: %v, %v", got, err)
	}
	if _, enabled, err := kvstore.CurrentKVClient(); err != nil || !enabled {
		t.Fatalf("KV did not re-enable: %t, %v", enabled, err)
	}
}
