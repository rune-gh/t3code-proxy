package auth

import (
	"testing"
	"time"
)

func TestClearAntigravityCreditsHintIfKeepsNewerHint(t *testing.T) {
	const authID = "ag-clear-if-newer"
	t.Cleanup(func() { antigravityCreditsHintByAuth.Delete(authID) })

	stale := AntigravityCreditsHint{Known: true, Available: false, MinCreditAmount: 1, UpdatedAt: time.Now().Add(-time.Hour)}
	SetAntigravityCreditsHint(authID, stale)
	read, _ := GetAntigravityCreditsHint(authID)

	// A refresh publishes a topped-up balance after the caller read the stale hint.
	SetAntigravityCreditsHint(authID, AntigravityCreditsHint{Known: true, Available: true, CreditAmount: 2516, MinCreditAmount: 50})

	if ClearAntigravityCreditsHintIf(authID, read) {
		t.Fatal("cleared a hint that changed after it was read")
	}
	if got, _ := GetAntigravityCreditsHint(authID); !got.Available || got.CreditAmount != 2516 {
		t.Fatalf("hint = %#v, want the topped-up hint kept", got)
	}
}

func TestClearAntigravityCreditsHintIfClearsUnchangedHint(t *testing.T) {
	const authID = "ag-clear-if-unchanged"
	t.Cleanup(func() { antigravityCreditsHintByAuth.Delete(authID) })

	SetAntigravityCreditsHint(authID, AntigravityCreditsHint{Known: true, Available: false, MinCreditAmount: 1})
	read, _ := GetAntigravityCreditsHint(authID)

	if !ClearAntigravityCreditsHintIf(authID, read) {
		t.Fatal("did not clear an unchanged hint")
	}
	if got, ok := GetAntigravityCreditsHint(authID); !ok || got.Known || got.UpdatedAt.IsZero() {
		t.Fatalf("hint = %#v (ok=%v), want an unknown hint with UpdatedAt set", got, ok)
	}
}
