package management

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/internal/quotahistory"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Only retry the panel's read-only Claude quota requests. The general API call
// endpoint also accepts arbitrary destinations, request bodies and credentials.
func isClaudeQuotaRead(req *http.Request, auth *coreauth.Auth, token string) bool {
	if auth == nil || !strings.EqualFold(auth.Provider, "claude") || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
		token == "" || claudeQuotaAccess(auth) == "" || req.Method != http.MethodGet || (req.Body != nil && req.Body != http.NoBody) ||
		req.Host != req.URL.Host || req.Header.Get("Authorization") != "Bearer "+token {
		return false
	}
	u := *req.URL
	u.RawQuery = ""
	u.ForceQuery = false
	return u.String() == quotahistory.ClaudeUsageURL || u.String() == quotahistory.ClaudeProfileURL
}

func (h *Handler) doManagementRequest(client *http.Client, req *http.Request, auth *coreauth.Auth, token string) (*http.Response, error) {
	if !isClaudeQuotaRead(req, auth, token) {
		return client.Do(req)
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager == nil {
		return client.Do(req)
	}

	// A usage and a profile read may share a snapshot from before rotation.
	current, ok := manager.GetByID(auth.ID)
	if !ok || current.RegistrationEpoch != auth.RegistrationEpoch || current.Provider != auth.Provider ||
		current.Disabled || current.Status == coreauth.StatusDisabled || current.ProxyURL != auth.ProxyURL {
		return client.Do(req)
	}
	auth = current
	if access := claudeQuotaAccess(auth); access != "" && access != token {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+access)
		token = access
	}
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || resp.Request == nil || resp.Request.Response != nil ||
		req.Context().Err() != nil || auth.RequiresSignIn || auth.NextRefreshAfter.After(time.Now()) ||
		claudeQuotaAccess(auth) != token || (stringValue(auth.Metadata, "refresh_token") == "" && stringValue(auth.Metadata, "refreshToken") == "") {
		return resp, err
	}

	// A scope error on a usage endpoint must not invalidate working inference.
	// Preserve the original response (including the caller's body limit) on failure.
	prefix, errRead := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if errRead != nil {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("closing unreadable Claude quota response")
		}
		return nil, errRead
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), resp.Body), resp.Body}
	message := strings.ToLower(ojson.GetBytes(prefix, "error.message").String())
	if auth.HasValidAccessToken(time.Now()) && !strings.Contains(message, "access token has expired") {
		return resp, nil
	}

	// Use the same per-account lock and persistence path as model requests.
	unauthorized := &coreauth.Error{HTTPStatus: http.StatusUnauthorized, Message: "OAuth access token has expired"}
	renewed, ok := manager.RefreshAfterUnauthorized(req.Context(), auth, unauthorized, false)
	if !ok || renewed == nil || renewed.ProxyURL != auth.ProxyURL || renewed.RegistrationEpoch != auth.RegistrationEpoch || renewed.Disabled || renewed.Status == coreauth.StatusDisabled {
		return resp, nil
	}
	access := claudeQuotaAccess(renewed)
	if access == "" || access == token {
		return resp, nil
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.WithError(errClose).Debug("closing expired Claude quota response")
	}
	retry := req.Clone(req.Context())
	retry.Header.Set("Authorization", "Bearer "+access)
	return client.Do(retry)
}

func claudeQuotaAccess(auth *coreauth.Auth) string {
	if access := stringValue(auth.Metadata, "access_token"); access != "" {
		return access
	}
	return stringValue(auth.Metadata, "accessToken")
}
