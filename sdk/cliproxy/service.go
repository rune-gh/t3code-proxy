// Package cliproxy provides the core service implementation for t3code-proxy.
// It includes service lifecycle management, authentication handling, file watching,
// and integration with various AI service providers through a unified interface.
package cliproxy

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/api"
	"github.com/rune-oai/t3code-proxy/internal/home"
	"github.com/rune-oai/t3code-proxy/internal/homeplugins"
	"github.com/rune-oai/t3code-proxy/internal/pluginhost"
	"github.com/rune-oai/t3code-proxy/internal/watcher"
	"github.com/rune-oai/t3code-proxy/internal/wsrelay"
	sdkaccess "github.com/rune-oai/t3code-proxy/sdk/access"
	"github.com/rune-oai/t3code-proxy/sdk/api/handlers"
	sdkAuth "github.com/rune-oai/t3code-proxy/sdk/auth"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/cliproxy/executionregistry"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	sdkpluginstore "github.com/rune-oai/t3code-proxy/sdk/pluginstore"
)

// Service wraps the proxy server lifecycle so external programs can embed the CLI proxy.
// It manages the complete lifecycle including authentication, file watching, HTTP server,
// and integration with various AI service providers.
type Service struct {
	// cfg holds the current application configuration.
	cfg *config.Config

	// cfgMu protects concurrent access to the configuration.
	cfgMu sync.RWMutex

	// configUpdateMu serializes config updates across watcher + home.
	configUpdateMu sync.Mutex

	// configRuntimeMu orders side-effecting runtime application after config commits.
	configRuntimeMu        sync.Mutex
	executorRegistrationMu sync.Mutex
	authUpdateMu           sync.Mutex
	authRevisions          map[string]uint64
	authRegWaitMu          sync.Mutex
	authRegWaiters         map[string]chan struct{}
	configSequence         uint64
	appliedRoutingState    *routingRuntimeState

	// proxyPoolPublisher scopes connection-pool fencing to this service, so a reload
	// here never retires config snapshots served by another service.
	proxyPoolPublisher uint64

	// configPath is the path to the configuration file.
	configPath string

	// tokenProvider handles loading token-based clients.
	tokenProvider TokenClientProvider

	// apiKeyProvider handles loading API key-based clients.
	apiKeyProvider APIKeyClientProvider

	// watcherFactory creates file watcher instances.
	watcherFactory WatcherFactory

	// hooks provides lifecycle callbacks.
	hooks Hooks

	// serverOptions contains additional server configuration options.
	serverOptions []api.ServerOption

	// server is the HTTP API server instance.
	server *api.Server

	// pprofServer manages the optional pprof HTTP debug server.
	pprofServer *pprofServer

	// discoveryManager manages local network mDNS / DNS-SD service advertising.
	discoveryManager *discoveryAdvertiserManager

	// kvStoreManaged tracks whether this service instance owns local KVStore lifecycle.
	kvStoreManaged atomic.Bool

	// serverErr channel for server startup/shutdown errors.
	serverErr chan error

	// watcher handles file system monitoring.
	watcher *WatcherWrapper

	// watcherCancel cancels the watcher context.
	watcherCancel context.CancelFunc

	// authUpdates channel for authentication updates.
	authUpdates chan watcher.AuthUpdate

	// authQueueStop cancels the auth update queue processing.
	authQueueStop context.CancelFunc

	// authManager handles legacy authentication operations.
	authManager *sdkAuth.Manager

	// accessManager handles request authentication providers.
	accessManager *sdkaccess.Manager

	// coreManager handles core authentication and execution.
	coreManager *coreauth.Manager

	// cooldownStateStore persists runtime cooldown state when enabled.
	cooldownStateStore coreauth.CooldownStateStore

	// pluginHost owns dynamic plugin lifecycle and runtime capability adapters.
	pluginHost *pluginhost.Host

	// pluginInterceptorHost optionally overrides the PluginInterceptorHost
	// installed on request handlers. Nil means the internal pluginHost is used.
	pluginInterceptorHost handlers.PluginInterceptorHost

	// shutdownOnce ensures shutdown teardown runs only once.
	shutdownOnce sync.Once

	// shutdownRefreshWaiters counts concurrent Shutdown calls waiting for auto-refresh saves.
	shutdownRefreshWaiters atomic.Int32

	// shutdownCleanupStarted records whether one-time shutdown teardown has begun.
	shutdownCleanupStarted atomic.Bool

	// wsGateway manages websocket Gemini providers.
	wsGateway *wsrelay.Manager

	homeLifecycleMu              sync.Mutex
	homeOwnershipMu              sync.Mutex
	homeConfigCommitMu           sync.Mutex
	homeConfigStageHook          func()
	homeConfigCommitHook         func()
	homeConfigRuntimeHook        func()
	homeSubscriberRetryWait      func(context.Context, time.Duration) bool
	applyPprofConfigContextFn    func(context.Context, *config.Config) bool
	updateServerClientsContextFn func(context.Context, *config.Config) bool
	homeSupervisor               *homeSubscriberSupervisor
	homeMu                       sync.Mutex
	homeGeneration               uint64
	homeClient                   *home.Client
	homeRegistry                 *executionregistry.Registry
	homeDispatchBundle           *coreauth.HomeDispatchBundle
	homeDrainBound               time.Duration
	homeCancel                   context.CancelFunc
	runCancel                    context.CancelFunc
	homeLogForwarder             homeLogForwarder
	homeLogForwarderClient       *home.Client
	homePluginSyncMu             sync.Mutex
	homePluginSyncKey            string
	homePluginSyncFetch          func(context.Context, sdkpluginstore.PluginSyncRequest) (sdkpluginstore.PluginSyncResponse, error)
	homePluginDeleteTask         func(context.Context, *config.Config, home.PluginTask) homeplugins.SyncReport
	antigravityProbeWg           sync.WaitGroup
	// antigravityContext is protected by cfgMu and owns background model probes.
	antigravityContext       context.Context
	antigravityProbeMu       sync.Mutex
	antigravityAccountProbes map[string]map[*antigravityAccountProbe]struct{}
	antigravityRefreshWake   chan struct{}
	// antigravityRefreshChanged holds the accounts behind a pending wake ("" for
	// all of them). It is protected by antigravityProbeMu.
	antigravityRefreshChanged map[string]struct{}
	// antigravityRefreshPending is protected by antigravityProbeMu. Each entry
	// owns one worker and at most one queued snapshot shared by all probe entry
	// points. A nil value means the worker is running without a queued successor.
	antigravityRefreshPending map[string]*antigravityModelRefreshRequest
	antigravityPersistPending map[string]*antigravityHintPersistRequest
	antigravityPersistActive  map[string]*antigravityHintPersistRequest

	// adoptedModels holds models requested by clients before the catalog listed
	// them; see service_model_adoption.go.
	adoptedModels adoptedModelSet
	// codexAccountModels schedules Codex credential model list reads; see
	// codex_account_models.go.
	codexAccountModels codexAccountModelsState
	// accountModels schedules Claude and xAI credential model list reads; see
	// account_models.go.
	accountModels accountModelsState
}

// SetResultPolicy sets an execution result policy on the underlying core auth manager.
func (s *Service) SetResultPolicy(policy coreauth.ResultPolicy) {
	if s == nil || s.coreManager == nil {
		return
	}
	s.coreManager.SetResultPolicy(policy)
}

// ResultPolicy returns the execution result policy configured on the core auth manager.
func (s *Service) ResultPolicy() coreauth.ResultPolicy {
	if s == nil || s.coreManager == nil {
		return nil
	}
	return s.coreManager.ResultPolicy()
}
