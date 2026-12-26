package quotahistory

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// latest must keep what a full scan that remembers the last successful sample
// of each account keeps.
func TestLatestEqualsFullScan(t *testing.T) {
	for seed := range int64(60) {
		rnd := rand.New(rand.NewSource(seed))
		store := openTestStore(t)
		store.db.NoSync = true
		clock := int64(1000)
		for range 200 {
			clock += rnd.Int63n(10)
			if rnd.Intn(60) == 0 {
				clock -= rnd.Int63n(150) // the clock is set back
			}
			rec := record{Sample: Sample{T: clock, AuthIndex: "a" + strconv.Itoa(rnd.Intn(8)), Windows: map[string]Window{}}, Plan: strconv.Itoa(rnd.Int())}
			if rnd.Intn(3) == 0 {
				rec.Error = "HTTP 503"
			}
			if errPut := store.put(rec); errPut != nil {
				t.Fatal(errPut)
			}
		}
		for range 10 {
			since, until := map[string]int64{"never": 1}, clock+rnd.Int63n(300)-200
			for i := range 8 {
				if rnd.Intn(4) > 0 {
					since["a"+strconv.Itoa(i)] = rnd.Int63n(clock)
				}
			}
			want := make(map[string]record)
			for _, rec := range collect(t, store, 0, until) {
				if oldest, wanted := since[rec.AuthIndex]; wanted && rec.T >= oldest && rec.Error == "" {
					want[rec.AuthIndex] = rec
				}
			}
			if got, errLatest := store.latest(since, until); errLatest != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d [%v, %d]: %v\n got %+v\nwant %+v", seed, since, until, errLatest, got, want)
			}
		}
	}
}

// Old samples are first read when they are pruned or charted, while the hub is
// serving. A damaged page there must cost the history, not the hub.
func TestStoreReportsDamagedPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qh.db")
	store, errOpen := OpenStore(path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	store.db.NoSync = true
	const samples = 2000
	for at := int64(1); at <= samples; at++ {
		if errPut := store.put(record{Sample: Sample{T: at, AuthIndex: "a"}}); errPut != nil {
			t.Fatal(errPut)
		}
	}
	pageSize := store.db.Info().PageSize
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	const leafFlag = 2 // page header: 8 bytes of page number, then the type
	oldest := sampleKey(1, "a")
	for page := 2 * pageSize; page < len(data); page += pageSize {
		if data[page+8] == leafFlag && bytes.Contains(data[page:page+pageSize], oldest) {
			clear(data[page : page+pageSize])
		}
	}
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if store, errOpen = OpenStore(path); errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() { _ = store.Close() })

	if n, errPrune := store.prune(samples / 2); errPrune == nil || n != 0 {
		t.Fatalf("prune = %d, %v, want an error", n, errPrune)
	}
	if errScan := store.scan(0, samples, func(record) {}); errScan == nil {
		t.Fatal("scan reported no damage")
	}
	if _, errDigest := store.digest(0, samples, samples, func(string) bool { return false }); errDigest == nil {
		t.Fatal("digest reported no damage")
	}
	if _, errLatest := store.latest(map[string]int64{"never": 1}, samples); errLatest == nil {
		t.Fatal("latest reported no damage")
	}
	// Recent samples stay readable and new ones are still recorded.
	if errPut := store.put(record{Sample: Sample{T: samples + 1, AuthIndex: "a"}}); errPut != nil {
		t.Fatal(errPut)
	}
	got, errLatest := store.latest(map[string]int64{"a": 1}, samples+1)
	if errLatest != nil || got["a"].T != samples+1 {
		t.Fatalf("latest = %+v, %v", got, errLatest)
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
