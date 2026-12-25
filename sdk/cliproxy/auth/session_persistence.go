package auth

import (
	"context"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/internal/kvstore"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const affinitySnapshotKey = "session-affinity:v1"

// sessionAffinityPersistence is shared by a manager's selectors, including while
// affinity is disabled. Only explicit identities enter this bounded cache. Keys
// and credential IDs are hashed before entering it, so snapshots contain neither
// session text nor caller keys. The local KV store remains optional.
type sessionAffinityPersistence struct {
	mu            sync.Mutex
	flushMu       sync.Mutex
	cache         *SessionCache
	client        *kvstore.BoltStore
	dirty         bool // Unless set, the stored snapshot names no credential the cache does not.
	now           func() time.Time
	stop          chan struct{}
	done          chan struct{}
	closed        bool
	suspended     bool
	nextRefresh   time.Time
	flushInterval time.Duration
	retired       map[string]affinityAuthVersion
}

func newSessionAffinityPersistence() *sessionAffinityPersistence {
	p := &sessionAffinityPersistence{now: time.Now, flushInterval: time.Second, retired: make(map[string]affinityAuthVersion)}
	p.cache = &SessionCache{maxEntries: defaultMaxSessionEntries, nowFunc: func() time.Time { return p.now() }}
	p.cache.ensureInitializedLocked()
	return p
}

// localLocked loads once per local store instance. Home owns its routing state.
func (p *sessionAffinityPersistence) localLocked() bool {
	client, _, errClient := kvstore.CurrentKVClient()
	local, ok := client.(*kvstore.BoltStore)
	if errClient != nil || !ok || p.closed || p.suspended {
		return false
	}
	if local == p.client {
		return true
	}
	raw, found, errGet := local.KVGet(context.Background(), affinitySnapshotKey)
	if errGet != nil {
		log.WithError(errGet).Warn("session-affinity: load local bindings")
		return false
	}
	p.client = local
	previous := p.cache.groups
	p.cache = &SessionCache{maxEntries: defaultMaxSessionEntries, nowFunc: func() time.Time { return p.now() }}
	p.cache.ensureInitializedLocked()
	p.dirty = false
	if found {
		root := ojson.ParseBytes(raw)
		for _, item := range root.Get("groups").Array() {
			expires := time.Unix(0, item.Get("expires").Int())
			touched := time.Unix(0, item.Get("touched").Int())
			authHash := item.Get("auth").String()
			aliases := []string{}
			for _, alias := range item.Get("aliases").Array() {
				aliases = append(aliases, alias.String())
			}
			if _, retired := p.retired[authHash]; retired {
				p.dirty = true
				continue
			}
			if !p.now().Before(expires) || touched.After(p.now()) || authHash == "" || len(aliases) == 0 {
				p.dirty = true
				continue
			}
			p.cache.replaceAliasGroupsLocked(authHash, expires, compactSessionAliases(aliases), sessionBinding{})
			entry := p.cache.groups[aliases[0]]
			entry.touchedAt = touched
			p.cache.groups[aliases[0]] = entry
			for _, alias := range entry.aliases {
				p.cache.entries[alias] = entry
			}
		}
	}
	// Runtime bindings can be newer than this store's last snapshot, including
	// bindings made with disk persistence disabled.
	for _, entry := range previous {
		if !p.now().Before(entry.expiresAt) {
			continue
		}
		conflicts := []sessionEntry{}
		for _, alias := range entry.aliases {
			if existing, ok := p.cache.entries[alias]; ok {
				conflicts = append(conflicts, existing)
			}
		}
		p.cache.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, entry.aliases, sessionBinding{}, conflicts...)
		p.cache.groups[entry.aliases[0]] = entry
		for _, alias := range entry.aliases {
			p.cache.entries[alias] = entry
		}
		p.dirty = true
	}
	if p.stop == nil {
		p.stop, p.done = make(chan struct{}), make(chan struct{})
		go p.run()
	}
	return true
}

func (p *sessionAffinityPersistence) run() {
	defer close(p.done)
	ticker := time.NewTicker(p.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.flush()
		}
	}
}

func persistedAffinityKey(key string) string {
	prefix := "session:"
	if isLocalPromptCacheSessionAlias(key) {
		prefix = "pck:"
	}
	return prefix + kvstore.HashKeyPart(key)
}

func (p *sessionAffinityPersistence) get(key string, ttl time.Duration, candidates []*Auth) (string, time.Time, bool) {
	if p == nil {
		return "", time.Time{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.getLocked(key, ttl, candidates)
}

// getLocked allows restoration to publish into the live cache before retirement.
func (p *sessionAffinityPersistence) getLocked(key string, ttl time.Duration, candidates []*Auth) (string, time.Time, bool) {
	if p.closed {
		return "", time.Time{}, false
	}
	p.localLocked()
	key = persistedAffinityKey(key)
	entry, ok := p.cache.entries[key]
	now := p.now()
	if !ok || !now.Before(entry.expiresAt) || !now.Before(entry.touchedAt.Add(ttl)) {
		return "", time.Time{}, false
	}
	for _, auth := range candidates {
		if auth != nil && !auth.Disabled && auth.Status != StatusDisabled && kvstore.HashKeyPart(auth.ID) == entry.authID {
			return auth.ID, minAffinityExpiry(entry, ttl), true
		}
	}
	return "", time.Time{}, false
}

// bind publishes live and durable state under the retirement lock. Publication
// must only touch the selector cache; manager lookups must happen before this call.
func (p *sessionAffinityPersistence) bind(auth *Auth, ttl time.Duration, publish func(), keys ...string) {
	if p == nil || auth == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.localLocked()
	authHash := kvstore.HashKeyPart(auth.ID)
	if version, retired := p.retired[authHash]; retired && (auth.RegistrationEpoch < version.epoch || (auth.RegistrationEpoch == version.epoch && auth.Generation <= version.generation)) {
		return
	}
	if publish != nil {
		publish()
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return
	}
	aliases := make([]string, 0, len(keys))
	for _, key := range keys {
		aliases = append(aliases, persistedAffinityKey(key))
	}
	changed := false
	for _, alias := range aliases {
		previous, ok := p.cache.entries[alias]
		if !ok || previous.authID != authHash {
			changed = true
			break
		}
	}
	p.cache.ttl = ttl
	p.cache.SetAliases(authHash, aliases...)
	p.markDirtyLocked(ttl, changed)
}

func (p *sessionAffinityPersistence) remove(authID string, keys ...string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.localLocked()
	for _, key := range keys {
		if p.cache.CompareAndDelete(persistedAffinityKey(key), kvstore.HashKeyPart(authID)) {
			p.dirty = true
		}
	}
}

func (p *sessionAffinityPersistence) invalidateAuth(authID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.localLocked()
	if p.cache.invalidateAuth(kvstore.HashKeyPart(authID)) {
		p.dirty = true
	}
	p.mu.Unlock()
	// Credential removal is administrative. Commit the deletion before returning,
	// serialized with earlier snapshots so an in-flight write cannot restore it.
	// Without a binding there is nothing to delete, so this writes nothing.
	p.flush()
}

func (p *sessionAffinityPersistence) flush() {
	if p == nil {
		return
	}
	p.flushMu.Lock()
	defer p.flushMu.Unlock()
	p.mu.Lock()
	current, _, _ := kvstore.CurrentKVClient()
	if !p.dirty || p.client == nil || current != p.client || p.suspended {
		p.mu.Unlock()
		return
	}
	p.cache.cleanup()
	groups := make([]map[string]any, 0, len(p.cache.groups))
	var expiresAt time.Time
	for _, entry := range p.cache.groups {
		groups = append(groups, map[string]any{"auth": entry.authID, "expires": entry.expiresAt.UnixNano(), "touched": entry.touchedAt.UnixNano(), "aliases": entry.aliases})
		if entry.expiresAt.After(expiresAt) {
			expiresAt = entry.expiresAt
		}
	}
	client := p.client
	p.dirty = false
	p.nextRefresh = p.now().Add(min(p.cache.ttl/4, time.Minute))
	p.mu.Unlock()
	var errWrite error
	if len(groups) == 0 {
		_, errWrite = client.KVDel(context.Background(), affinitySnapshotKey)
	} else {
		doc := ojson.NewDocString(`{}`)
		errWrite = doc.Set("groups", groups)
		if errWrite == nil {
			ttl := expiresAt.Sub(p.now())
			if ttl > 0 {
				_, errWrite = client.KVSet(context.Background(), affinitySnapshotKey, doc.Bytes(), kvstore.KVSetOptions{PX: ttl})
			} else {
				_, errWrite = client.KVDel(context.Background(), affinitySnapshotKey)
			}
		}
	}
	if errWrite != nil {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
		log.WithError(errWrite).Warn("session-affinity: persist local bindings")
	}
}

func (p *sessionAffinityPersistence) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.dirty = p.dirty || len(p.cache.groups) > 0
	stop, done := p.stop, p.done
	p.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	p.flush()
}

// affinityRequestNamespace scopes explicit bindings just as tightly in memory
// as on disk. Empty legacy metadata retains its existing namespace.
func affinityRequestNamespace(provider string, metadata map[string]any) string {
	namespace := providerAffinityNamespace(provider, metadata)
	if scope := affinityRequestScope(metadata); scope != "" {
		return namespace + "/request/" + scope
	}
	return namespace
}

func affinityRequestScope(metadata map[string]any) string {
	caller := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" {
		return ""
	}
	return kvstore.HashKeyPart(caller)
}

func (p *sessionAffinityPersistence) touch(authID string, ttl time.Duration, key string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.localLocked()
	p.cache.ttl = ttl
	if p.cache.Touch(persistedAffinityKey(key), kvstore.HashKeyPart(authID)) {
		p.markDirtyLocked(ttl, false)
	}
}

type affinityAuthVersion struct{ epoch, generation uint64 }

func (p *sessionAffinityPersistence) retireAuth(authID string, epoch, generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retired[kvstore.HashKeyPart(authID)] = affinityAuthVersion{epoch: epoch, generation: generation}
	p.localLocked()
	if p.cache.invalidateAuth(kvstore.HashKeyPart(authID)) {
		p.dirty = true
	}
}

func (s *SessionAffinitySelector) restoreExplicitBinding(key string, candidates []*Auth) {
	if _, ok := s.cache.Get(key); ok {
		return
	}
	if s.authCandidates != nil {
		candidates = s.authCandidates()
	}
	// Match bind's lock order so a retired snapshot cannot be published after
	// removal has already invalidated the live cache.
	s.persistence.mu.Lock()
	defer s.persistence.mu.Unlock()
	if authID, expiresAt, ok := s.persistence.getLocked(key, s.cache.ttl, candidates); ok {
		s.cache.mu.Lock()
		s.cache.ensureInitializedLocked()
		// A concurrent request may already have installed a newer binding.
		if entry, exists := s.cache.entries[key]; !exists || !s.cache.now().Before(entry.expiresAt) {
			s.cache.replaceAliasGroupsLocked(authID, expiresAt, []string{key}, sessionBinding{})
		}
		s.cache.mu.Unlock()
	}
}

// CloseSessionAffinityPersistence flushes pending local bindings during shutdown.
func (m *Manager) CloseSessionAffinityPersistence() {
	if m == nil {
		return
	}
	m.mu.RLock()
	persistence := m.affinityPersistence
	m.mu.RUnlock()
	persistence.close()
}

func minAffinityExpiry(entry sessionEntry, ttl time.Duration) time.Time {
	if limit := entry.touchedAt.Add(ttl); limit.Before(entry.expiresAt) {
		return limit
	}
	return entry.expiresAt
}

func (p *sessionAffinityPersistence) markDirtyLocked(ttl time.Duration, changed bool) {
	if changed || !p.now().Before(p.nextRefresh) {
		p.dirty = true
		p.nextRefresh = p.now().Add(min(ttl/4, time.Minute))
	}
}

// SetSessionAffinityPersistenceEnabled keeps memory affinity available while
// local storage is disabled. Clear old snapshots when disabling so removals
// during that interval cannot revive old bindings in a later process.
func (m *Manager) SetSessionAffinityPersistenceEnabled(enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.affinityPersistence == nil {
		m.affinityPersistence = newSessionAffinityPersistence()
	}
	p := m.affinityPersistence
	m.mu.Unlock()
	p.flushMu.Lock()
	defer p.flushMu.Unlock()
	p.mu.Lock()
	if enabled {
		p.suspended = false
		if p.client != nil || len(p.cache.groups) > 0 {
			p.localLocked()
		}
		p.mu.Unlock()
		return
	}
	if p.suspended {
		p.mu.Unlock()
		return
	}
	p.localLocked()
	p.suspended = true
	client := p.client
	p.mu.Unlock()
	if client != nil {
		if _, errDelete := client.KVDel(context.Background(), affinitySnapshotKey); errDelete != nil {
			log.WithError(errDelete).Warn("session-affinity: clear disabled persistence")
		}
	}
}
