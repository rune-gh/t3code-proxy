package quotahistory

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

func forgetRouting(t *testing.T, auths ...*coreauth.Auth) {
	t.Helper()
	clear := func() {
		for _, auth := range auths {
			coreauth.ForgetQuotaWindows(auth.ID)
			coreauth.ForgetScopedWeeklyWindows(auth.ID)
			coreauth.ForgetShortWindowUsage(auth.ID)
			coreauth.ObserveAuthPlan(auth.ID, "")
		}
	}
	clear()
	t.Cleanup(clear)
}

func historyWindow(now time.Time, after time.Duration, used, period float64) Window {
	reset := now.Add(after).UnixMilli()
	return Window{UsedPercent: used, PeriodHours: period, ResetsAt: &reset}
}

func seedHistory(t *testing.T, settings Settings, records ...record) {
	t.Helper()
	store, err := OpenStore(settings.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if err := store.put(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecorderRestoresRoutingBeforeInitialPoll(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	observed := now.Add(-2 * time.Minute)
	a := &coreauth.Auth{ID: "restore-a", Index: "restore-a", Provider: "codex"}
	b := &coreauth.Auth{ID: "restore-b", Index: "restore-b", Provider: "codex"}
	forgetRouting(t, a, b)
	settings := enabledSettings(t)
	seedHistory(t, settings,
		record{Sample: Sample{T: observed.UnixMilli(), AuthIndex: a.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 4*24*time.Hour, 20, 168)}}},
		record{Sample: Sample{T: observed.UnixMilli(), AuthIndex: b.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 24*time.Hour, 20, 168)}}},
		record{Sample: Sample{T: now.Add(-time.Minute).UnixMilli(), AuthIndex: b.Index, Error: "HTTP 503"}},
	)
	var requests atomic.Int64
	r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return []*coreauth.Auth{a, b} }, Do: func(context.Context, *coreauth.Auth, string, string, map[string]string) (int, []byte, error) {
		requests.Add(1)
		return 500, nil, nil
	}})
	r.now = func() time.Time { return now }
	r.startupDelay = time.Hour
	t.Cleanup(r.Close)
	if err := r.Apply(settings); err != nil {
		t.Fatal(err)
	}
	for _, auth := range []*coreauth.Auth{a, b} {
		got, windows := coreauth.ObservedQuotaWindows(auth.ID)
		if !got.Equal(observed) || len(windows) != 1 {
			t.Fatalf("%s reading = %v, %+v", auth.ID, got, windows)
		}
	}
	selector := &coreauth.SoonestResetFirstSelector{}
	got, err := selector.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, []*coreauth.Auth{a, b})
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("restored Pick = %v, %v, want %s", got, err, b.ID)
	}
	if requests.Load() != 0 {
		t.Fatal("startup performed an upstream poll")
	}
	// Reconfiguration must preserve a live observation newer than the snapshot.
	newer := now.Add(-time.Second)
	coreauth.ObserveQuotaWindows(b.ID, newer, []coreauth.QuotaWindow{{Key: "new", UsedPercent: 30, ResetAt: now.Add(48 * time.Hour), Period: 168 * time.Hour}})
	settings.Interval += time.Minute
	if err := r.Apply(settings); err != nil {
		t.Fatal(err)
	}
	if ts, windows := coreauth.ObservedQuotaWindows(b.ID); !ts.Equal(newer) || len(windows) != 1 || windows[0].Key != "new" {
		t.Fatalf("reload replaced newer reading: %v, %+v", ts, windows)
	}
}

func TestRecorderRestoreRejectsUnsafeHistory(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	for _, name := range []string{"expired", "stale", "future-observation", "far-reset", "missing-reset", "estimated", "legacy-codex-estimate", "disabled", "removed", "api-key", "untracked", "unknown-version", "replaced"} {
		t.Run(name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: "restore-unsafe-" + name, Index: "restore-unsafe-" + name, Provider: "codex"}
			forgetRouting(t, auth)
			settings := enabledSettings(t)
			rec := record{Sample: Sample{T: now.Add(-time.Minute).UnixMilli(), AuthIndex: auth.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 24*time.Hour, 100, 168)}}, RoutingVersion: 1}
			auths := []*coreauth.Auth{auth}
			switch name {
			case "expired":
				rec.Windows[WindowSevenDay] = historyWindow(now, 0, 100, 168)
			case "stale":
				rec.T = now.Add(-9 * 24 * time.Hour).UnixMilli()
			case "future-observation":
				rec.T = now.Add(time.Millisecond).UnixMilli()
			case "far-reset":
				rec.Windows[WindowSevenDay] = historyWindow(now, 30*24*time.Hour, 100, 168)
			case "missing-reset":
				rec.Windows[WindowSevenDay] = Window{UsedPercent: 100, PeriodHours: 168}
			case "estimated":
				rec.EstimatedWindows = []string{WindowSevenDay}
			case "legacy-codex-estimate":
				rec.RoutingVersion = 0
			case "disabled":
				auth.Disabled = true
			case "removed":
				auths = nil
			case "api-key":
				auth.Attributes = map[string]string{"api_key": "synthetic-key"}
			case "untracked":
				settings.Providers = "claude"
			case "unknown-version":
				rec.RoutingVersion = 99
			case "replaced":
				auth.CreatedAt = now
			}
			seedHistory(t, settings, rec)
			r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return auths }})
			r.now = func() time.Time { return now }
			r.startupDelay = time.Hour
			t.Cleanup(r.Close)
			if err := r.Apply(settings); err != nil {
				t.Fatal(err)
			}
			if _, windows := coreauth.ObservedQuotaWindows(auth.ID); len(windows) != 0 {
				t.Fatalf("unsafe history restored: %+v", windows)
			}
		})
	}
}

func TestRecorderPersistsParserSafetyMetadata(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	auth := &coreauth.Auth{ID: "restore-parser", Index: "restore-parser", Provider: "codex"}
	forgetRouting(t, auth)
	source := NewRecorder(Deps{Do: func(context.Context, *coreauth.Auth, string, string, map[string]string) (int, []byte, error) {
		return 200, []byte(`{"rate_limit":{"limit_reached":true,"primary_window":{"limit_window_seconds":18000,"reset_after_seconds":3600},"secondary_window":{"used_percent":20,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`), nil
	}})
	source.now = func() time.Time { return now.Add(-time.Minute) }
	rec := source.sample(context.Background(), auth)
	if rec.Error != "" || len(rec.EstimatedWindows) != 1 {
		t.Fatalf("sample = %+v", rec)
	}
	// A provider-specific model scope must survive storage even though Window's
	// internal modelScope field is absent from the public history API.
	rec.RoutingScopes = map[string][]string{WindowSevenDay: {"gpt-5-*"}}
	settings := enabledSettings(t)
	seedHistory(t, settings, rec)
	coreauth.ForgetQuotaWindows(auth.ID)
	r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return []*coreauth.Auth{auth} }})
	r.now = func() time.Time { return now }
	r.startupDelay = time.Hour
	t.Cleanup(r.Close)
	if err := r.Apply(settings); err != nil {
		t.Fatal(err)
	}
	ts, windows := coreauth.ObservedQuotaWindows(auth.ID)
	if !ts.Equal(time.UnixMilli(rec.T)) || len(windows) != 1 || windows[0].Key != WindowSevenDay || len(windows[0].ModelScope) != 1 || windows[0].ModelScope[0] != "gpt-5-*" {
		t.Fatalf("restored = %v, %+v", ts, windows)
	}
}

func TestRecorderRestoreScopedCapsAndEmptySuccess(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	auth := &coreauth.Auth{ID: "restore-scoped", Index: "restore-scoped", Provider: "claude"}
	other := &coreauth.Auth{ID: "restore-scoped-other", Index: "restore-scoped-other", Provider: "claude"}
	forgetRouting(t, auth, other)
	settings := enabledSettings(t)
	seedHistory(t, settings,
		record{Sample: Sample{T: now.Add(-time.Minute).UnixMilli(), AuthIndex: auth.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 24*time.Hour, 10, 168), WindowSevenDayFable: historyWindow(now, 48*time.Hour, 100, 168)}}},
		record{Sample: Sample{T: now.Add(-time.Minute).UnixMilli(), AuthIndex: other.Index, Windows: map[string]Window{WindowSevenDay: historyWindow(now, 72*time.Hour, 10, 168)}}},
	)
	r := NewRecorder(Deps{ListAuths: func() []*coreauth.Auth { return []*coreauth.Auth{auth, other} }})
	r.now = func() time.Time { return now }
	r.startupDelay = time.Hour
	t.Cleanup(r.Close)
	if err := r.Apply(settings); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ model, want string }{{"claude-fable-5", other.ID}, {"claude-sonnet-5", auth.ID}} {
		got, err := (&coreauth.SoonestResetFirstSelector{}).Pick(context.Background(), "claude", tc.model, cliproxyexecutor.Options{}, []*coreauth.Auth{auth, other})
		if err != nil || got == nil || got.ID != tc.want {
			t.Fatalf("Pick(%s)=%v,%v,want %s", tc.model, got, err, tc.want)
		}
	}
	r.Close()
	seedHistory(t, settings, record{Sample: Sample{T: now.UnixMilli(), AuthIndex: auth.Index, Windows: map[string]Window{}}})
	coreauth.ForgetQuotaWindows(auth.ID)
	coreauth.ForgetScopedWeeklyWindows(auth.ID)
	if err := r.Apply(settings); err != nil {
		t.Fatal(err)
	}
	if _, windows := coreauth.ObservedQuotaWindows(auth.ID); len(windows) != 0 {
		t.Fatalf("empty success revived old windows: %+v", windows)
	}
}
