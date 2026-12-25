// events.go implements fsnotify event handling for config and auth file changes.
// It normalizes paths, debounces noisy events, and triggers reload/update logic.
package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	log "github.com/sirupsen/logrus"
)

func matchProvider(provider string, targets []string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	for _, t := range targets {
		if strings.EqualFold(p, strings.TrimSpace(t)) {
			return p, true
		}
	}
	return p, false
}

func (w *Watcher) start(ctx context.Context) error {
	if _, errStat := os.Stat(w.configPath); errStat != nil {
		log.Errorf("failed to watch config file %s: %v", w.configPath, errStat)
		return errStat
	}
	// Watch the parent directory, not the file: editors and tools that save by
	// writing a temp file and renaming it over the config replace the inode, and a
	// file-level watch silently stops delivering events after that. handleEvent
	// filters directory events down to the config path.
	configDir := w.configDir()
	if errAddConfig := w.watcher.Add(configDir); errAddConfig != nil {
		log.Errorf("failed to watch config directory %s: %v", configDir, errAddConfig)
		return errAddConfig
	}
	log.Debugf("watching config file: %s (via directory %s)", w.configPath, configDir)

	w.watchMu.Lock()
	authDir := w.currentAuthDir()
	if errAddAuthDir := w.watcher.Add(authDir); errAddAuthDir != nil {
		w.watchMu.Unlock()
		log.Errorf("failed to watch auth directory %s: %v", authDir, errAddAuthDir)
		return errAddAuthDir
	}
	w.started = true
	w.watchedAuthDir = authDir
	w.watchMu.Unlock()
	log.Debugf("watching auth directory: %s", authDir)

	go w.processEvents(ctx)

	w.reloadClients(true, nil, false)
	return nil
}

// configDir returns the directory watched for config file changes.
func (w *Watcher) configDir() string {
	return filepath.Dir(w.configPath)
}

func (w *Watcher) syncAuthDirWatch() {
	if w == nil || w.watcher == nil || w.stopped.Load() {
		return
	}
	w.watchMu.Lock()
	defer w.watchMu.Unlock()
	if !w.started || w.stopped.Load() {
		return
	}
	target := strings.TrimSpace(w.currentAuthDir())
	oldWatched := strings.TrimSpace(w.watchedAuthDir)
	if oldWatched == target {
		return
	}
	if oldWatched != "" && !w.sameNormalizedAuthPath(oldWatched, w.configDir()) && !w.sameNormalizedAuthPath(oldWatched, target) {
		if errRemove := w.watcher.Remove(oldWatched); errRemove != nil {
			log.Debugf("failed to remove previous auth directory watch %s: %v", oldWatched, errRemove)
		}
		w.watchedAuthDir = ""
	}
	if target == "" {
		w.watchedAuthDir = ""
		return
	}
	if w.watchedAuthDir != "" && w.sameNormalizedAuthPath(w.watchedAuthDir, target) {
		w.watchedAuthDir = target
		return
	}
	if errAdd := w.watcher.Add(target); errAdd != nil {
		log.Errorf("failed to watch auth directory %s: %v", target, errAdd)
		return
	}
	w.watchedAuthDir = target
	log.Debugf("watching auth directory: %s", target)
}

func (w *Watcher) processEvents(ctx context.Context) {
	settle := time.NewTimer(removalGrace)
	defer settle.Stop()
	for {
		var graceOver <-chan time.Time
		if len(w.removalQueue) > 0 {
			settle.Reset(time.Until(w.removalQueue[0].due))
			graceOver = settle.C
		}
		select {
		case <-ctx.Done():
			return
		case <-graceOver:
			w.settleRemovals(time.Now())
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case errWatch, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			log.Errorf("file watcher error: %v", errWatch)
		}
	}
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
	// Filter only relevant events: config file or auth-dir JSON files.
	configOps := fsnotify.Write | fsnotify.Create | fsnotify.Rename
	normalizedName := w.normalizeAuthPath(event.Name)
	normalizedConfigPath := w.normalizeAuthPath(w.configPath)
	normalizedAuthDir := w.normalizeAuthPath(w.currentAuthDir())
	isConfigEvent := normalizedName == normalizedConfigPath && event.Op&configOps != 0
	authOps := fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename
	isAuthJSON := filepath.Dir(normalizedName) == normalizedAuthDir && strings.HasSuffix(normalizedName, ".json") && event.Op&authOps != 0
	if !isConfigEvent && !isAuthJSON {
		// Ignore unrelated files (e.g., cookie snapshots *.cookie) and other noise.
		return
	}

	now := time.Now()
	log.Debugf("file system event detected: %s %s", event.Op.String(), event.Name)

	// Handle config file changes
	if isConfigEvent {
		log.Debugf("config file change details - operation: %s, timestamp: %s", event.Op.String(), now.Format("2006-01-02 15:04:05.000"))
		w.scheduleConfigReload()
		return
	}

	// Handle auth directory changes incrementally (.json only)
	w.authRescanMu.Lock()
	defer w.authRescanMu.Unlock()
	if !w.isPathInAuthDir(normalizedName, w.currentAuthDir()) {
		return
	}
	w.observeAuthFile(event.Name)

	if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		w.deferRemovalLocked(event.Name)
		return
	}
	if event.Op&(fsnotify.Create|fsnotify.Write) != 0 {
		w.applyAuthFileLocked(event.Name, event.Op.String())
	}
}

// pendingRemoval is a removed auth file whose grace period is running.
type pendingRemoval struct {
	path string
	due  time.Time
}

// deferRemovalLocked starts the grace period of a removed auth file, or starts it
// again. Each file waits on its own deadline and nothing blocks meanwhile, so
// removing many files takes one grace period in total. Callers hold authRescanMu.
func (w *Watcher) deferRemovalLocked(path string) {
	removal := pendingRemoval{path: path, due: time.Now().Add(removalGrace)}
	w.removalQueue = append(w.removalQueue, removal)
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if w.pendingRemovals == nil {
		w.pendingRemovals = make(map[string]time.Time)
	}
	w.pendingRemovals[w.normalizeAuthPath(path)] = removal.due
}

// takeRemoval ends a grace period. It reports false if the file came back or was
// removed again since, so that this deadline no longer counts.
func (w *Watcher) takeRemoval(removal pendingRemoval) bool {
	normalized := w.normalizeAuthPath(removal.path)
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if due, pending := w.pendingRemovals[normalized]; !pending || !due.Equal(removal.due) {
		return false
	}
	delete(w.pendingRemovals, normalized)
	return true
}

// settleRemovals looks again at every file whose grace period is over by now.
// What is on disk decides: a file that is back is an update, a missing one is gone.
func (w *Watcher) settleRemovals(now time.Time) {
	w.authRescanMu.Lock()
	defer w.authRescanMu.Unlock()
	for len(w.removalQueue) > 0 && !w.removalQueue[0].due.After(now) {
		removal := w.removalQueue[0]
		w.removalQueue = w.removalQueue[1:]
		// A scan that is running now may have missed the file; make it defer to us.
		w.observeAuthFile(removal.path)
		if !w.takeRemoval(removal) {
			continue
		}
		_, errStat := os.Stat(removal.path)
		// Stat can hang on a network folder, so check for Stop after it.
		if w.stopped.Load() {
			return
		}
		name := filepath.Base(removal.path)
		switch {
		case errStat == nil:
			w.applyAuthFileLocked(removal.path, "replaced")
		case !w.isKnownAuthFile(removal.path):
			log.Debugf("ignoring remove for unknown auth file: %s", name)
		case errors.Is(errStat, fs.ErrNotExist):
			log.Infof("auth file removed: %s, processing incrementally", name)
			w.removeClientLocked(removal.path)
		default:
			// Unreadable is not gone. Keep the account and look again later.
			log.Debugf("cannot tell whether auth file %s was removed: %v", name, errStat)
			w.deferRemovalLocked(removal.path)
		}
	}
}

// applyAuthFileLocked loads an auth file that exists, unless its content is the
// one already loaded. Callers hold authRescanMu.
func (w *Watcher) applyAuthFileLocked(path, change string) {
	unchanged, errSame := w.authFileUnchanged(path)
	if errSame == nil {
		// The file is back, so a removal that is still waiting is void.
		w.clientsMutex.Lock()
		delete(w.pendingRemovals, w.normalizeAuthPath(path))
		w.clientsMutex.Unlock()
		if unchanged {
			log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(path))
			return
		}
	}
	log.Infof("auth file changed (%s): %s, processing incrementally", change, filepath.Base(path))
	w.addOrUpdateClientLocked(path)
}

// observeAuthFile invalidates in-flight scans even if hash or content deduplication
// suppresses an update. It must not invalidate an otherwise valid queued auth event.
func (w *Watcher) observeAuthFile(path string) {
	normalized := w.normalizeAuthPath(path)
	if normalized == "" {
		return
	}
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if !w.isPathInCurrentAuthDirLocked(normalized) {
		return
	}
	if w.fileObservations == nil {
		w.fileObservations = make(map[string]uint64)
	}
	w.fileObservations[normalized]++
	if w.activeAuthScans > 0 {
		// A reload may cache a hash before publishing its auth. Force the event
		// to parse it even if the scan finishes first, retaining the known path.
		if _, known := w.lastAuthHashes[normalized]; known {
			w.lastAuthHashes[normalized] = ""
		}
	}
}

func (w *Watcher) authFileUnchanged(path string) (bool, error) {
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		return false, errRead
	}
	if len(data) == 0 {
		return false, nil
	}
	sum := sha256.Sum256(data)
	curHash := hex.EncodeToString(sum[:])

	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.RLock()
	prevHash, ok := w.lastAuthHashes[normalized]
	w.clientsMutex.RUnlock()
	if ok && prevHash == curHash {
		return true, nil
	}
	return false, nil
}

func (w *Watcher) isKnownAuthFile(path string) bool {
	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	_, ok := w.lastAuthHashes[normalized]
	return ok
}

func (w *Watcher) normalizeAuthPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS == "windows" {
		cleaned = strings.TrimPrefix(cleaned, `\\?\`)
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}
