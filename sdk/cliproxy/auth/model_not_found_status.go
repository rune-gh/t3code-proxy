package auth

import (
	"fmt"
	"net/http"
	"strings"
)

// candidatesRejectedModel reports whether every enabled candidate is blocked for
// the model because its upstream answered 404 for it (for Claude:
// not_found_error "model: <id>"). MarkResult suspends such a model, for 12 hours if
// the answer names it, so callers should get a 404 rather than a retryable 503 "no auth available".
func candidatesRejectedModel(auths []*Auth, modelFor func(*Auth) string) bool {
	found := false
	for _, candidate := range auths {
		if candidate == nil || candidate.Disabled || candidate.Status == StatusDisabled {
			continue
		}
		model := modelFor(candidate)
		state := existingModelState(candidate, model)
		if state == nil || !state.Unavailable || state.LastError == nil || state.LastError.HTTPStatus != http.StatusNotFound {
			return false
		}
		found = true
	}
	return found
}

// newModelRejectedError builds the non-retryable 404 returned once every
// candidate's upstream has rejected the model as unknown.
func newModelRejectedError(model string, cause error) error {
	model = strings.TrimSpace(model)
	return WithCause(&Error{
		Code:       "model_not_found",
		Message:    fmt.Sprintf("model %s was not found on any configured account; its provider does not serve it to these credentials", model),
		Retryable:  false,
		HTTPStatus: http.StatusNotFound,
	}, cause)
}
