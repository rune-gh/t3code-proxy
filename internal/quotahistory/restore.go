package quotahistory

import (
	"context"
	"math"
	"time"

	log "github.com/sirupsen/logrus"
)

// restoreRouting reuses the latest successful sample, like a live poll failure
// which leaves the preceding reading intact. A newer successful empty sample
// supersedes earlier windows. Removed, disabled and untracked accounts are ignored.
func (r *Recorder) restoreRouting(store *Store, settings Settings) error {
	now := r.now()
	tracked := r.trackable(r.pluginProviders(context.Background(), false))
	since := make(map[string]int64, len(tracked))
	for _, auth := range tracked {
		if isDisabled(auth) || !routed(auth) {
			continue
		}
		// A sample from before the credential existed is never restored, so the
		// search for a new account's reading ends there.
		oldest := max(now.Add(-settings.Retention).UnixMilli(), auth.CreatedAt.UnixMilli())
		if other, shared := since[auth.Index]; shared {
			oldest = min(oldest, other)
		}
		since[auth.Index] = oldest
	}
	r.noSuccessAfter = make(map[string]int64)
	latest, errLatest := store.latest(since, now.UnixMilli())
	if errLatest != nil {
		return errLatest
	}
	r.noSuccessAfter = latest.noSuccessAfter
	log.Debugf("quota-history: found the last reading of %d of %d accounts in %d samples", len(latest.records), len(since), latest.read)
	for _, auth := range tracked {
		rec, found := latest.records[auth.Index]
		if !found || isDisabled(auth) || !routed(auth) {
			continue
		}
		// Re-read after the history scan. A removed or replaced credential
		// must not receive an older incarnation's reading.
		current := r.current(auth.ID)
		if current == nil || isDisabled(current) || current.Index != rec.AuthIndex || providerOf(current) != providerOf(auth) {
			continue
		}
		auth = current
		observedAt := time.UnixMilli(rec.T)
		if rec.T <= 0 || observedAt.After(now) || (!auth.CreatedAt.IsZero() && auth.CreatedAt.UnixMilli() > rec.T) {
			continue
		}
		windows := make(map[string]Window)
		for key, window := range rec.Windows {
			if rec.RoutingVersion == 0 {
				// Claude's legacy parser always read utilization and has recoverable
				// weekly family scopes. Codex's assumed 100% was indistinguishable from
				// a measured exhausted window. Other providers may have lost arbitrary model scopes.
				switch providerOf(auth) {
				case "claude":
				case "codex":
					if window.UsedPercent == 100 {
						continue
					}
				default:
					continue
				}
			} else if rec.RoutingVersion == 1 {
				window.modelScope = rec.RoutingScopes[key]
				for _, estimated := range rec.EstimatedWindows {
					if estimated == key {
						window.estimated = true
						break
					}
				}
			} else {
				continue
			}
			if !restorableWindow(window, observedAt, now) {
				continue
			}
			windows[key] = window
		}
		// Use the already restored plan. A historical reading must not overwrite
		// a plan learned more recently in this recorder's lifetime.
		r.publishWindows(auth, r.plan(auth.Index), windows, observedAt)
	}
	return nil
}

func restorableWindow(window Window, observedAt, now time.Time) bool {
	if window.estimated || window.ResetsAt == nil || *window.ResetsAt <= 0 ||
		window.PeriodHours <= 0 || math.IsNaN(window.PeriodHours) || math.IsInf(window.PeriodHours, 0) ||
		math.IsNaN(window.UsedPercent) || math.IsInf(window.UsedPercent, 0) || window.UsedPercent < 0 {
		return false
	}
	// Match routing's period-plus-one-day tolerance without overflowing a
	// duration from malformed history. A passed reset is never rolled forward.
	maxAge := (window.PeriodHours + 24) * float64(time.Hour)
	reset := time.UnixMilli(*window.ResetsAt)
	return reset.After(now) && !observedAt.After(now) &&
		float64(now.Sub(observedAt)) <= maxAge && float64(reset.Sub(observedAt)) <= maxAge
}
