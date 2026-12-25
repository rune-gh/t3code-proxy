package quotahistory

import (
	"math/rand"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// scanLatest is the definition latest must match: a full scan that keeps the
// last successful sample of each account.
func scanLatest(t *testing.T, store *Store, since map[string]int64, until int64) map[string]record {
	t.Helper()
	want := make(map[string]record)
	if errScan := store.scan(0, until, func(rec record) {
		if oldest, wanted := since[rec.AuthIndex]; wanted && rec.T >= oldest && rec.Error == "" {
			want[rec.AuthIndex] = rec
		}
	}); errScan != nil {
		t.Fatal(errScan)
	}
	return want
}

func TestLatestEqualsFullScan(t *testing.T) {
	for seed := range int64(40) {
		rnd := rand.New(rand.NewSource(seed))
		path := filepath.Join(t.TempDir(), "qh.db")
		var store *Store
		r := NewRecorder(Deps{})
		clock, cutoff := int64(1000), int64(1)
		search := func() map[string]int64 {
			since := map[string]int64{"never": cutoff}
			for i := range 6 {
				if rnd.Intn(4) > 0 {
					since["a"+strconv.Itoa(i)] = cutoff + max(0, rnd.Int63n(clock)-clock/2)
				}
			}
			return since
		}
		// Each round is one run of the hub: open, restore, poll, close.
		for round := range 6 {
			var errOpen error
			if store, errOpen = OpenStore(path); errOpen != nil {
				t.Fatal(errOpen)
			}
			store.db.NoSync = true
			for range 3 {
				since, until := search(), clock+rnd.Int63n(200)-100
				got, errLatest := store.latest(since, until)
				if errLatest != nil {
					t.Fatal(errLatest)
				}
				if want := scanLatest(t, store, since, until); !reflect.DeepEqual(got.records, want) {
					t.Fatalf("seed %d round %d [%v, %d]:\n got %+v\nwant %+v", seed, round, since, until, got.records, want)
				}
			}
			restored, errLatest := store.latest(search(), clock)
			if errLatest != nil {
				t.Fatal(errLatest)
			}
			r.noSuccessAfter = restored.noSuccessAfter
			clock += rnd.Int63n(200) // the first poll comes later than the start
			for range 40 {
				clock += rnd.Int63n(10)
				if rnd.Intn(60) == 0 {
					clock = max(cutoff, clock-rnd.Int63n(150)) // the clock is set back
				}
				rec := record{Sample: Sample{T: clock, AuthIndex: "a" + strconv.Itoa(rnd.Intn(6)), Windows: map[string]Window{}}, Plan: strconv.Itoa(rnd.Int())}
				if rnd.Intn(4) > 0 {
					rec.Error = "HTTP 503"
				}
				if errPut := r.putSample(store, rec); errPut != nil {
					t.Fatal(errPut)
				}
			}
			if rnd.Intn(3) == 0 {
				cutoff = max(cutoff, clock-200)
				if _, errPrune := store.prune(cutoff); errPrune != nil {
					t.Fatal(errPrune)
				}
			}
			if errClose := store.Close(); errClose != nil {
				t.Fatal(errClose)
			}
		}
	}
}

// One account that cannot be polled must not make every later start read the
// whole history.
func TestLatestSkipsPastFailures(t *testing.T) {
	const first, last = 1000, 3000
	store := openTestStore(t)
	store.db.NoSync = true
	r := NewRecorder(Deps{})
	since := map[string]int64{"ok": first, "expired": first, "never": first}
	restored, errLatest := store.latest(since, first)
	if errLatest != nil {
		t.Fatal(errLatest)
	}
	r.noSuccessAfter = restored.noSuccessAfter
	for at := int64(first); at <= last; at++ {
		for index := range since {
			rec := record{Sample: Sample{T: at, AuthIndex: index}}
			if index == "never" || (index == "expired" && at > first+10) {
				rec.Error = "HTTP 401"
			}
			if errPut := r.putSample(store, rec); errPut != nil {
				t.Fatal(errPut)
			}
		}
	}
	for range 2 { // a restart must not lose the shortcut for the next one
		got, errLatest := store.latest(since, last)
		if errLatest != nil {
			t.Fatal(errLatest)
		}
		if len(got.records) != 2 || got.records["ok"].T != last || got.records["expired"].T != first+10 {
			t.Fatalf("records = %+v", got.records)
		}
		if got.read > 2*len(since) {
			t.Fatalf("read %d samples, want one round", got.read)
		}
		r.noSuccessAfter = got.noSuccessAfter
		if errPut := r.putSample(store, record{Sample: Sample{T: last, AuthIndex: "never", Error: "HTTP 401"}}); errPut != nil {
			t.Fatal(errPut)
		}
	}
}

// Apply also runs on a config reload, where accounts come and go meanwhile.
func TestRecorderRestoreSkipsCredentialsChangedMeanwhile(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	for name, change := range map[string]func(live map[string]*coreauth.Auth, id string){
		"replaced": func(live map[string]*coreauth.Auth, id string) {
			next := live[id].Clone()
			next.CreatedAt = now
			live[id] = next
		},
		"removed": func(live map[string]*coreauth.Auth, id string) { delete(live, id) },
	} {
		t.Run(name, func(t *testing.T) {
			first := &coreauth.Auth{ID: "restore-race-a", Index: "restore-race-a", Provider: "codex"}
			second := &coreauth.Auth{ID: "restore-race-b", Index: "restore-race-b", Provider: "codex"}
			forgetRouting(t, first, second)
			settings := enabledSettings(t)
			for _, auth := range []*coreauth.Auth{first, second} {
				seedHistory(t, settings, record{Sample: Sample{T: now.Add(-time.Minute).UnixMilli(), AuthIndex: auth.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 24*time.Hour, 90, 168)}}, RoutingVersion: 1})
			}
			live := map[string]*coreauth.Auth{first.ID: first, second.ID: second}
			restored := ""
			r := NewRecorder(Deps{
				ListAuths: func() []*coreauth.Auth {
					var out []*coreauth.Auth
					for _, auth := range live {
						out = append(out, auth.Clone())
					}
					return out
				},
				// As soon as one account is looked up for publishing, the other changes.
				GetAuth: func(id string) *coreauth.Auth {
					if restored == "" {
						restored = id
						for other := range live {
							if other != id {
								change(live, other)
							}
						}
					}
					return live[id].Clone()
				},
			})
			r.now = func() time.Time { return now }
			r.startupDelay = time.Hour
			t.Cleanup(r.Close)
			if errApply := r.Apply(settings); errApply != nil {
				t.Fatal(errApply)
			}
			if restored == "" {
				t.Fatal("no account was looked up again before publishing")
			}
			for _, auth := range []*coreauth.Auth{first, second} {
				_, windows := coreauth.ObservedQuotaWindows(auth.ID)
				if want := auth.ID == restored; (len(windows) == 1) != want {
					t.Errorf("%s has %d windows, restored = %v", auth.ID, len(windows), want)
				}
			}
		})
	}
}

func TestRecorderRestoresOnlyTheRightAccounts(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	old, recent := now.Add(-3*time.Hour), now.Add(-time.Hour)
	mistral := map[string]string{"api_key": "synthetic-key", "base_url": "https://api.mistral.ai/v1"}
	auths := []*coreauth.Auth{
		{ID: "only-healthy", Provider: "claude"},
		{ID: "only-failing", Provider: "claude"},
		{ID: "only-never", Provider: "claude"},
		{ID: "only-readded", Provider: "codex", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "only-readded-polled", Provider: "codex", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "only-renamed", Provider: "codex"},
		{ID: "only-disabled", Provider: "codex", Disabled: true},
		{ID: "only-mistral", Provider: "mistral", Attributes: mistral},
		{ID: "only-mistral-duplicate", Provider: "mistral", Attributes: mistral, Prefix: "team"},
	}
	for _, auth := range auths {
		auth.Index = auth.ID
	}
	forgetRouting(t, auths...)
	sample := func(index string, at time.Time, failure string) record {
		rec := record{Sample: Sample{T: at.UnixMilli(), AuthIndex: index, Error: failure}, RoutingVersion: 1}
		if failure == "" {
			rec.Windows = map[string]Window{WindowSevenDay: historyWindow(now, 24*time.Hour, 40, 168)}
		}
		return rec
	}
	settings := enabledSettings(t)
	seedHistory(t, settings,
		sample("only-healthy", old, ""), sample("only-healthy", recent, ""),
		sample("only-failing", old, ""), sample("only-failing", recent, "HTTP 503"),
		sample("only-never", old, "HTTP 401"), sample("only-never", recent, "HTTP 401"),
		sample("only-readded", old, ""),
		sample("only-readded-polled", old, ""), sample("only-readded-polled", recent, ""),
		sample("only-name-before", recent, ""),
		sample("only-disabled", recent, ""),
		sample("only-mistral", recent, ""), sample("only-mistral-duplicate", old, ""),
	)
	store, errOpen := OpenStore(settings.Path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	if errPut := store.putMistralCustomers(map[string]string{"only-mistral": "customer", "only-mistral-duplicate": "customer"}); errPut != nil {
		t.Fatal(errPut)
	}
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return auths }})
	r.now = func() time.Time { return now }
	r.startupDelay = time.Hour
	t.Cleanup(r.Close)
	if errApply := r.Apply(settings); errApply != nil {
		t.Fatal(errApply)
	}
	want := map[string]time.Time{"only-healthy": recent, "only-failing": old, "only-readded-polled": recent}
	for _, auth := range auths {
		observed, windows := coreauth.ObservedQuotaWindows(auth.ID)
		if at, restored := want[auth.ID]; !observed.Equal(at) || (len(windows) == 1) != restored {
			t.Errorf("%s: reading of %v with %d windows, want %v", auth.ID, observed, len(windows), at)
		}
	}
}
