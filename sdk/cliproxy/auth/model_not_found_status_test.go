package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

// A model every account's upstream rejects as unknown must keep answering 404
// on later requests, not 503 "no auth available", which clients show as a
// temporary server problem and retry.
func TestManager_Execute_ModelNotFoundOnEveryAuthStays404(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	model := "claude-missing-model-404"
	notFound := func() error {
		return &Error{
			HTTPStatus: http.StatusNotFound,
			Message:    `{"type":"error","error":{"type":"not_found_error","message":"model: ` + model + `"}}`,
		}
	}
	executor := &authFallbackExecutor{
		id: "claude",
		executeErrors: map[string]error{
			"mnf-auth-a": notFound(),
			"mnf-auth-b": notFound(),
		},
	}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{"mnf-auth-a", "mnf-auth-b"} {
		auth := &Auth{ID: id, Provider: "claude"}
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	for attempt := 1; attempt <= 3; attempt++ {
		_, err := m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if err == nil {
			t.Fatalf("attempt %d: expected an error", attempt)
		}
		if got := statusCodeFromError(err); got != http.StatusNotFound {
			t.Fatalf("attempt %d: status = %d (%v), want 404", attempt, got, err)
		}
		var authErr *Error
		if errors.As(err, &authErr) && authErr.Retryable {
			t.Fatalf("attempt %d: error is retryable: %v", attempt, err)
		}
	}
}

// When only some accounts reject the model, the others may recover, so the
// error must stay a retryable unavailability rather than a 404.
func TestManager_Execute_ModelNotFoundOnSomeAuthsIsNot404(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	model := "claude-partly-missing-model-404"
	executor := &authFallbackExecutor{
		id: "claude",
		executeErrors: map[string]error{
			"pmnf-auth-a": &Error{
				HTTPStatus: http.StatusNotFound,
				Message:    `{"type":"error","error":{"type":"not_found_error","message":"model: ` + model + `"}}`,
			},
			"pmnf-auth-b": &Error{
				HTTPStatus: http.StatusServiceUnavailable,
				Message:    `{"type":"error","error":{"type":"api_error","message":"upstream unavailable"}}`,
			},
		},
	}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{"pmnf-auth-a", "pmnf-auth-b"} {
		auth := &Auth{ID: id, Provider: "claude"}
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	for attempt := 1; attempt <= 2; attempt++ {
		_, err := m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		if err == nil {
			t.Fatalf("attempt %d: expected an error", attempt)
		}
		if attempt == 2 && statusCodeFromError(err) == http.StatusNotFound {
			t.Fatalf("attempt %d: got 404 although one account did not reject the model: %v", attempt, err)
		}
	}
}
