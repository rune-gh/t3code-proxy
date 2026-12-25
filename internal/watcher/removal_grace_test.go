package watcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rune-oai/t3code-proxy/internal/config"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

const graceAccount = "account.json"

// endRemovalGrace settles every removal that is still waiting, as the event loop
// does once the grace period is over.
func endRemovalGrace(w *Watcher) {
	w.settleRemovals(time.Now().Add(removalGrace))
}

// graceFixture is a watcher with one loaded account. Its methods change the file and
// deliver the event for that change.
type graceFixture struct {
	*testing.T
	w    *Watcher
	path string
}

func newGraceFixture(t *testing.T) *graceFixture {
	t.Helper()
	dir := t.TempDir()
	f := &graceFixture{T: t, path: filepath.Join(dir, graceAccount), w: &Watcher{
		authDir:   dir,
		config:    &config.Config{AuthDir: dir},
		authQueue: make(chan AuthUpdate, 16),
	}}
	f.write("v1")
	f.w.reloadClients(true, nil, false)
	if !f.loaded("v1") {
		t.Fatal("initial scan did not load the account")
	}
	f.updates()
	return f
}

func (f *graceFixture) write(prefix string) {
	f.Helper()
	if errWrite := os.WriteFile(f.path, []byte(fmt.Sprintf(`{"type":"codex","prefix":%q}`, prefix)), 0o600); errWrite != nil {
		f.Fatal(errWrite)
	}
}

func (f *graceFixture) create(prefix string) {
	f.Helper()
	f.write(prefix)
	f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Create})
}

func (f *graceFixture) remove() {
	f.Helper()
	if errRemove := os.Remove(f.path); errRemove != nil {
		f.Fatal(errRemove)
	}
	f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Remove})
}

func (f *graceFixture) loaded(prefix string) bool {
	auth := f.w.currentAuths[graceAccount]
	return auth != nil && auth.Prefix == prefix
}

// updates returns the actions queued for the account since the last call.
func (f *graceFixture) updates() string {
	update := f.w.pendingUpdates[graceAccount]
	f.w.pendingUpdates, f.w.pendingOrder = nil, nil
	return string(update.Action)
}

func TestRemovalGraceEndsInTheStateOnDisk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		steps      func(f *graceFixture)
		wantPrefix string // Empty when the account must be gone.
		wantUpdate AuthUpdateAction
	}{
		{"stays_removed", func(f *graceFixture) { f.remove() }, "", AuthUpdateActionDelete},
		{"removed_reported_twice", func(f *graceFixture) {
			f.remove()
			f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Rename})
		}, "", AuthUpdateActionDelete},
		{"back_unchanged", func(f *graceFixture) { f.remove(); f.create("v1") }, "v1", ""},
		{"back_changed", func(f *graceFixture) { f.remove(); f.create("v2") }, "v2", AuthUpdateActionModify},
		{"back_without_an_event", func(f *graceFixture) { f.remove(); f.write("v2") }, "v2", AuthUpdateActionModify},
		{"back_then_written", func(f *graceFixture) {
			f.remove()
			f.create("v2")
			f.write("v3")
			f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Write})
		}, "v3", AuthUpdateActionModify},
		{"back_after_the_deadline", func(f *graceFixture) {
			f.remove()
			endRemovalGrace(f.w)
			if got := f.updates(); got != string(AuthUpdateActionDelete) {
				f.Fatalf("update at the deadline = %q, want delete", got)
			}
			f.create("v1")
		}, "v1", AuthUpdateActionAdd},
		{"removed_recreated_removed", func(f *graceFixture) { f.remove(); f.create("v1"); f.remove() }, "", AuthUpdateActionDelete},
		{"removed_again_after_the_deadline", func(f *graceFixture) {
			f.remove()
			endRemovalGrace(f.w)
			f.create("v1")
			f.remove()
		}, "", AuthUpdateActionDelete},
		{"stale_create_event_after_second_remove", func(f *graceFixture) {
			f.remove()
			f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Create})
		}, "", AuthUpdateActionDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGraceFixture(t)
			tc.steps(f)
			endRemovalGrace(f.w)
			if tc.wantPrefix == "" && f.w.currentAuths[graceAccount] != nil {
				t.Error("the file is gone but its account is still loaded")
			}
			if tc.wantPrefix != "" && !f.loaded(tc.wantPrefix) {
				t.Errorf("account = %+v, want prefix %q", f.w.currentAuths[graceAccount], tc.wantPrefix)
			}
			if got := f.updates(); got != string(tc.wantUpdate) {
				t.Errorf("last update = %q, want %q", got, tc.wantUpdate)
			}
		})
	}
}

func TestSecondRemovalGetsItsOwnGrace(t *testing.T) {
	f := newGraceFixture(t)
	f.remove()
	f.w.pendingRemovals[0].due = time.Now()
	f.write("v1")
	f.remove()
	f.w.settleRemovals(time.Now())
	if !f.loaded("v1") {
		t.Fatal("the first removal's deadline ended the second removal's grace")
	}
}

func TestUnreadableAuthDirIsNotARemoval(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file permissions and a non-root user")
	}
	f := newGraceFixture(t)
	dir := filepath.Dir(f.path)
	t.Cleanup(func() {
		if errChmod := os.Chmod(dir, 0o700); errChmod != nil {
			t.Error(errChmod)
		}
	})
	f.remove()
	if errChmod := os.Chmod(dir, 0); errChmod != nil {
		t.Fatal(errChmod)
	}
	endRemovalGrace(f.w)
	f.w.reloadClients(true, nil, false)
	endRemovalGrace(f.w)
	if got := f.updates(); got != "" || !f.loaded("v1") {
		t.Fatalf("an unreadable directory dropped the account, update = %q", got)
	}
	// No further event arrives, yet the removal must still be noticed.
	if errChmod := os.Chmod(dir, 0o700); errChmod != nil {
		t.Fatal(errChmod)
	}
	endRemovalGrace(f.w)
	if got := f.updates(); got != string(AuthUpdateActionDelete) {
		t.Fatalf("update once the directory is readable = %q, want delete", got)
	}
}

func TestScanDuringGraceEndsInTheStateOnDisk(t *testing.T) {
	scans := map[string]func(*Watcher){
		"full_reload":     func(w *Watcher) { w.reloadClients(true, nil, false) },
		"config_reload":   func(w *Watcher) { w.reloadClients(false, nil, true) },
		"provider_reload": func(w *Watcher) { w.reloadClients(false, []string{"codex"}, false) },
	}
	for name, scan := range scans {
		for _, back := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/back=%t", name, back), func(t *testing.T) {
				f := newGraceFixture(t)
				f.remove()
				scan(f.w)
				if back {
					f.create("v1")
				}
				endRemovalGrace(f.w)
				if f.loaded("v1") != back {
					t.Fatalf("account loaded = %t, want %t", !back, back)
				}
			})
		}
	}
}

// Events that were lost cannot leave the pool wrong until the next restart.
func TestLostEventsAreMadeUpFor(t *testing.T) {
	f := newGraceFixture(t)
	queue := make(chan AuthUpdate, 4)
	f.w.SetAuthUpdateQueue(queue)
	defer f.w.stopDispatch()
	added := filepath.Join(filepath.Dir(f.path), "added.json")
	if errRename := os.Rename(f.path, added); errRename != nil {
		t.Fatal(errRename)
	}
	f.w.watcher = &fsnotify.Watcher{Events: make(chan fsnotify.Event), Errors: make(chan error)}
	go f.w.processEvents(t.Context())
	f.w.watcher.Errors <- fsnotify.ErrEventOverflow
	got := map[string]AuthUpdateAction{}
	for range 2 {
		update := <-queue
		got[update.ID] = update.Action
	}
	if got[graceAccount] != AuthUpdateActionDelete || got["added.json"] != AuthUpdateActionAdd {
		t.Fatalf("updates after an overflow = %v", got)
	}
}

func TestFileDroppedByScanLoadsWhenItReturnsUnchanged(t *testing.T) {
	f := newGraceFixture(t)
	if errRemove := os.Remove(f.path); errRemove != nil {
		t.Fatal(errRemove)
	}
	f.w.refreshAuthState(false) // The scan sees the gap before the event arrives.
	f.w.handleEvent(fsnotify.Event{Name: f.path, Op: fsnotify.Remove})
	f.create("v1")
	endRemovalGrace(f.w)
	if !f.loaded("v1") {
		t.Fatal("the file is back but its account is not")
	}
}

// The hub registers a login it saved before the event for the new file arrives.
func TestLoginRemovedBeforeItsFileEventIsDropped(t *testing.T) {
	f := newGraceFixture(t)
	const login = "login.json"
	path := filepath.Join(filepath.Dir(f.path), login)
	auth := &coreauth.Auth{ID: login, Provider: "codex", Attributes: map[string]string{coreauth.AttributePath: path}}
	if !f.w.DispatchPersistedAuthUpdate(AuthUpdate{Action: AuthUpdateActionAdd, ID: login, Auth: auth}) {
		t.Fatal("the login was not registered")
	}
	f.w.handleEvent(fsnotify.Event{Name: path, Op: fsnotify.Remove})
	endRemovalGrace(f.w)
	if f.w.currentAuths[login] != nil {
		t.Fatal("the login's file is gone but its account is still loaded")
	}
}

func TestPendingRemovalIsDroppedWithItsAuthDir(t *testing.T) {
	f := newGraceFixture(t)
	f.remove()
	oldPath, newDir := f.path, t.TempDir()
	f.path = filepath.Join(newDir, graceAccount)
	f.write("v2")
	f.w.SetConfig(&config.Config{AuthDir: newDir})
	f.w.reloadClients(true, nil, false)
	if !f.loaded("v2") {
		t.Fatal("the new directory was not loaded")
	}
	f.updates()
	endRemovalGrace(f.w)
	if got := f.updates(); got != "" || !f.loaded("v2") {
		t.Fatalf("a removal in the old directory touched the new one, update = %q", got)
	}
	if f.w.isKnownAuthFile(oldPath) {
		t.Fatal("the file in the old directory is still known")
	}
}

func TestNoRemovalAfterStop(t *testing.T) {
	f := newGraceFixture(t)
	watcher, errNew := fsnotify.NewWatcher()
	if errNew != nil {
		t.Fatal(errNew)
	}
	f.w.watcher = watcher
	f.remove()
	if errStop := f.w.Stop(); errStop != nil {
		t.Fatal(errStop)
	}
	endRemovalGrace(f.w)
	if got := f.updates(); got != "" || !f.loaded("v1") {
		t.Fatalf("a removal fired after Stop, update = %q", got)
	}
}

// Runs the real event loop: the waits of a bulk delete overlap, files that come back
// are kept, and a file added right after the delete does not queue behind it.
func TestBulkRemovalWaitsOnce(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("auth-dir: "+dir+"\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	path := func(name string) string { return filepath.Join(dir, name+".json") }
	write := func(target, prefix string) {
		t.Helper()
		if errWrite := os.WriteFile(target, []byte(fmt.Sprintf(`{"type":"codex","prefix":%q}`, prefix)), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	const bulk = 80
	for i := range bulk {
		write(path(fmt.Sprintf("bulk-%02d", i)), "v1")
	}
	write(path("replaced"), "v1")
	write(path("edited"), "v1")

	w, errNew := NewWatcher(configPath, dir, nil)
	if errNew != nil {
		t.Fatal(errNew)
	}
	w.SetConfig(&config.Config{AuthDir: dir})
	queue := make(chan AuthUpdate, 4*bulk)
	w.SetAuthUpdateQueue(queue)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatal(errStart)
	}
	defer func() {
		if errStop := w.Stop(); errStop != nil {
			t.Error(errStop)
		}
	}()
	timeout := time.After(bulk * removalGrace)
	next := func() AuthUpdate {
		t.Helper()
		select {
		case update := <-queue:
			return update
		case <-timeout:
			t.Fatal("removals waited for each other")
			return AuthUpdate{}
		}
	}
	for range bulk + 2 {
		next()
	}

	timeout = time.After(bulk * removalGrace / 2)
	write(filepath.Join(dir, "replaced.tmp"), "v2")
	for i := range bulk {
		if errRemove := os.Remove(path(fmt.Sprintf("bulk-%02d", i))); errRemove != nil {
			t.Fatal(errRemove)
		}
	}
	if errRename := os.Rename(filepath.Join(dir, "replaced.tmp"), path("replaced")); errRename != nil {
		t.Fatal(errRename)
	}
	if errRename := os.Rename(path("edited"), path("edited")+"~"); errRename != nil {
		t.Fatal(errRename)
	}
	write(path("edited"), "v2")
	write(path("added"), "v1")

	deleted, changed := map[string]bool{}, map[string]string{}
	for len(deleted) < bulk || changed["replaced.json"] != "v2" || changed["edited.json"] != "v2" || changed["added.json"] != "v1" {
		update := next()
		if update.Action != AuthUpdateActionDelete {
			changed[update.ID] = update.Auth.Prefix
			continue
		}
		if matched, _ := filepath.Match("bulk-*.json", update.ID); !matched {
			t.Fatalf("%s was deleted although its file came back", update.ID)
		}
		deleted[update.ID] = true
	}
}
