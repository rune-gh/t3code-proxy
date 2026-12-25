package auth

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestRegisterExecutorSchedulesRefreshesDeferredForItsAbsence(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	loop := newAuthAutoRefreshLoop(manager, time.Hour, 1)
	manager.refreshLoop = loop
	now := time.Now()
	registerIssue6199ExpiredAuth(t, manager, "deferred", now)

	due := func() bool {
		loop.applyDirty(now)
		next, ok := loop.peek()
		return ok && !next.After(now)
	}
	deferRefresh := func() {
		t.Helper()
		if !due() {
			t.Fatal("expired account is not due")
		}
		loop.handleDue(ctx, now)
		if due() {
			t.Fatal("an account without an executor stayed due")
		}
	}

	deferRefresh()
	manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
	if !due() {
		t.Fatal("the first executor did not make the deferred refresh due")
	}

	manager.UnregisterExecutor(issue6199RefreshProvider)
	deferRefresh()
	manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
	if !due() {
		t.Fatal("an executor registered after a removal did not make the deferred refresh due")
	}
}

// The service registers an executor once per account, so work per registration
// must not depend on the pool, or a large pool takes quadratic time to load.
func TestRegisterExecutorPerAccountStaysLinear(t *testing.T) {
	const accounts = 200
	manager := NewManager(nil, nil, nil)
	loop := newAuthAutoRefreshLoop(manager, time.Hour, 1)
	manager.refreshLoop = loop
	for i := range accounts {
		registerIssue6199ExpiredAuth(t, manager, fmt.Sprintf("linear-%d", i), time.Now())
	}
	loop.drainDirty()

	rescheduled := 0
	for range accounts {
		manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
		rescheduled += len(loop.drainDirty())
	}
	if rescheduled != accounts {
		t.Fatalf("%d registrations rescheduled %d refreshes, want each of the %d accounts once", accounts, rescheduled, accounts)
	}
}
