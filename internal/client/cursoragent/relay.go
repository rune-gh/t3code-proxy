// Package cursoragent relays Grok Build (the Cursor SDK that T3 Code embeds) to
// Cursor. The hub keeps the Cursor API key. Clients only hold a hub access key.
//
// The SDK trades its API key for a session token, then sends that token with
// every call. The relay answers the trade with the caller's own hub key, so the
// calls that follow pass the hub's normal authentication, and swaps in the real
// session token on the way out.
package cursoragent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	"github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// Provider is the auth file type of a Cursor credential.
	Provider = "cursor"

	exchangePath   = "/auth/exchange_user_api_key"
	defaultBackend = "https://api2.cursor.sh"
	defaultAPI     = "https://api.cursor.com"

	// exchangeTimeout bounds credential acquisition only. Relayed calls have no timeout.
	exchangeTimeout  = 30 * time.Second
	maxExchangeBytes = 1 << 20
	// sessionLifetime applies when the session token does not say when it expires.
	sessionLifetime = 30 * time.Minute
	sessionMargin   = 5 * time.Minute
)

// apiPaths take the API key itself and live on Cursor's public API host.
var apiPaths = map[string]bool{"/v1/me": true, "/v1/models": true}

// backendPaths take a session token. The dashboard service can also create API
// keys and change the account, so only the calls Grok Build makes are relayed.
var backendPaths = map[string]bool{
	"/agent.v1.AgentService/Run":                                           true,
	"/agent.v1.AgentService/RunSSE":                                        true,
	"/aiserver.v1.BidiService/BidiAppend":                                  true,
	"/aiserver.v1.ServerConfigService/GetServerConfig":                     true,
	"/aiserver.v1.AnalyticsService/TrackEvents":                            true,
	"/aiserver.v1.AnalyticsService/BootstrapStatsig":                       true,
	"/aiserver.v1.AiService/AvailableModels":                               true,
	"/aiserver.v1.DashboardService/GetTeamAdminSettingsOrEmptyIfNotInTeam": true,
	"/aiserver.v1.DashboardService/GetTeamReposOrEmptyIfNotInTeam":         true,
	"/aiserver.v1.DashboardService/GetUserPrivacyMode":                     true,
	"/aiserver.v1.DashboardService/GetCurrentPeriodUsage":                  true,
	"/aiserver.v1.DashboardService/GetFilteredUsageEvents":                 true,
	"/aiserver.v1.DashboardService/GetEffectiveUserPlugins":                true,
}

type session struct {
	apiKey  string
	token   string
	expires time.Time
}

// Handler relays Grok Build calls with the hub's Cursor credential.
type Handler struct {
	authManager *auth.Manager
	now         func() time.Time

	mu  sync.RWMutex
	cfg *config.Config

	// sessionMu also serializes exchanges, so concurrent calls share one.
	sessionMu sync.Mutex
	sessions  map[string]session
}

// NewHandler constructs the relay.
func NewHandler(authManager *auth.Manager, cfg *config.Config) *Handler {
	return &Handler{authManager: authManager, cfg: cfg, now: time.Now, sessions: map[string]session{}}
}

// UpdateConfig replaces the configuration used for outbound connections.
func (h *Handler) UpdateConfig(cfg *config.Config) {
	h.mu.Lock()
	h.cfg = cfg
	h.mu.Unlock()
}

func (h *Handler) config() *config.Config {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cfg
}

// upstreamError is an answer from Cursor that the client should see as is.
type upstreamError struct {
	status     int
	body       []byte
	retryAfter string
}

func (e *upstreamError) Error() string {
	return "cursor: key exchange returned " + http.StatusText(e.status)
}

// Handle serves /provider/cursor/*path.
func (h *Handler) Handle(c *gin.Context) {
	path := c.Param("path")
	method := http.MethodPost
	if apiPaths[path] {
		method = http.MethodGet
	}
	if (path != exchangePath && !apiPaths[path] && !backendPaths[path]) || c.Request.Method != method {
		log.WithFields(log.Fields{"method": c.Request.Method, "path": path}).Warn("cursor relay: path is not relayed")
		writeError(c, http.StatusNotFound, "not_found", "the hub does not relay this Cursor path")
		return
	}
	if h.authManager == nil || h.authManager.HomeEnabled() {
		writeError(c, http.StatusServiceUnavailable, "unavailable", "Cursor is not available on this hub")
		return
	}
	credential := h.credential()
	if credential == nil {
		writeError(c, http.StatusServiceUnavailable, "unavailable", "the hub has no enabled Cursor credential")
		return
	}

	token := apiKey(credential)
	if !apiPaths[path] {
		var errSession error
		if token, errSession = h.sessionToken(c.Request.Context(), credential); errSession != nil {
			writeExchangeError(c, errSession)
			return
		}
	}
	if path == exchangePath {
		// Never hand out the real token. An open hub has no caller key to return.
		own := bearer(c.Request.Header)
		if own == "" {
			own = "hub"
		}
		c.JSON(http.StatusOK, gin.H{"accessToken": own})
		return
	}
	h.relay(c, credential, path, token)
}

func (h *Handler) relay(c *gin.Context, credential *auth.Auth, path, token string) {
	target := backendURL(credential, apiPaths[path]) + path
	if query := relayQuery(c.Request.URL.Query()); query != "" {
		target += "?" + query
	}
	req, errRequest := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, c.Request.Body)
	if errRequest != nil {
		writeError(c, http.StatusBadGateway, "unavailable", "could not build the Cursor request")
		return
	}
	req.ContentLength = c.Request.ContentLength
	req.Header = relayHeaders(c.Request.Header)
	req.Header.Set("Authorization", "Bearer "+token)

	client := helps.NewProxyAwareHTTPClient(c.Request.Context(), h.config(), credential, 0)
	// A redirect must not carry the credential to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, errDo := client.Do(req)
	if errDo != nil {
		if c.Request.Context().Err() == nil {
			log.WithError(errDo).WithField("path", path).Warn("cursor relay: request failed")
			writeError(c, http.StatusBadGateway, "unavailable", "could not reach Cursor")
		}
		return
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("cursor relay: close response body")
		}
	}()
	if resp.StatusCode == http.StatusUnauthorized {
		// The SDK trades its key again after a 401, which then needs a fresh token.
		h.forget(credential.ID, token)
	}

	header := c.Writer.Header()
	for name, values := range resp.Header {
		if !hopHeaders[name] && name != "Set-Cookie" && name != "Location" && !strings.HasPrefix(name, "Access-Control-") {
			header[name] = append([]string(nil), values...)
		}
	}
	c.Status(resp.StatusCode)
	c.Writer.WriteHeaderNow()
	c.Writer.Flush()
	if errCopy := copyFlushing(c.Writer, resp.Body); errCopy != nil && c.Request.Context().Err() == nil {
		log.WithError(errCopy).WithField("path", path).Warn("cursor relay: stream ended early")
		// The status is already sent. Abort so the client sees a broken stream, not a clean end.
		panic(http.ErrAbortHandler)
	}
}

// credential returns the enabled Cursor credential. An agent run spans several
// calls that Cursor ties to one account, so accounts are not rotated: with more
// than one, the first by ID is used.
func (h *Handler) credential() *auth.Auth {
	var found []*auth.Auth
	for _, candidate := range h.authManager.List() {
		if candidate != nil && !candidate.Disabled && candidate.Status != auth.StatusDisabled &&
			strings.EqualFold(strings.TrimSpace(candidate.Provider), Provider) && apiKey(candidate) != "" {
			found = append(found, candidate)
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found[0]
}

func (h *Handler) sessionToken(ctx context.Context, credential *auth.Auth) (string, error) {
	h.sessionMu.Lock()
	defer h.sessionMu.Unlock()
	key := apiKey(credential)
	if current, ok := h.sessions[credential.ID]; ok && current.apiKey == key && h.now().Before(current.expires) {
		return current.token, nil
	}

	// The token is shared, so one caller leaving must not fail the others.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exchangeTimeout)
	defer cancel()
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, backendURL(credential, false)+exchangePath, bytes.NewReader([]byte("{}")))
	if errRequest != nil {
		return "", errRequest
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	client := helps.NewProxyAwareHTTPClient(ctx, h.config(), credential, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, errDo := client.Do(req)
	if errDo != nil {
		return "", errDo
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxExchangeBytes))
	if errClose := resp.Body.Close(); errClose != nil {
		log.WithError(errClose).Debug("cursor relay: close exchange body")
	}
	if errRead != nil {
		return "", errRead
	}
	if resp.StatusCode != http.StatusOK {
		return "", &upstreamError{status: resp.StatusCode, body: body, retryAfter: resp.Header.Get("Retry-After")}
	}
	token := strings.TrimSpace(ojson.ParseBytes(body).Get("accessToken").String())
	if token == "" {
		return "", errors.New("cursor: key exchange returned no token")
	}
	h.sessions[credential.ID] = session{apiKey: key, token: token, expires: renewAt(token, h.now())}
	return token, nil
}

// forget drops a refused token unless another call already replaced it.
func (h *Handler) forget(authID, token string) {
	h.sessionMu.Lock()
	defer h.sessionMu.Unlock()
	if h.sessions[authID].token == token {
		delete(h.sessions, authID)
	}
}

// renewAt returns when to replace a token: a margin before it expires, or halfway
// through a life too short for the margin.
func renewAt(token string, now time.Time) time.Time {
	expires := now.Add(sessionLifetime)
	if parts := strings.Split(token, "."); len(parts) == 3 {
		if claims, errDecode := base64.RawURLEncoding.DecodeString(parts[1]); errDecode == nil {
			if exp := ojson.ParseBytes(claims).Get("exp").Int(); exp > 0 {
				expires = time.Unix(exp, 0)
			}
		}
	}
	if left := expires.Sub(now); left < 2*sessionMargin {
		return now.Add(left / 2)
	}
	return expires.Add(-sessionMargin)
}

func apiKey(credential *auth.Auth) string {
	if value, ok := credential.Metadata["api_key"].(string); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(credential.Attributes["api_key"])
}

// backendURL returns the host for a path. A base_url on the credential replaces both hosts.
func backendURL(credential *auth.Auth, publicAPI bool) string {
	base := strings.TrimSpace(credential.Attributes["base_url"])
	if value, ok := credential.Metadata["base_url"].(string); ok && base == "" {
		base = strings.TrimSpace(value)
	}
	switch {
	case base != "":
		return strings.TrimRight(base, "/")
	case publicAPI:
		return defaultAPI
	default:
		return defaultBackend
	}
}

// hopHeaders describe one connection and are never forwarded.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// relayHeaders copies the client's headers without the hub's own credentials or
// what a proxy in front of the hub adds about the caller.
func relayHeaders(in http.Header) http.Header {
	out := make(http.Header, len(in))
	for name, values := range in {
		switch {
		case hopHeaders[name],
			name == "Authorization", name == "X-Api-Key", name == "X-Goog-Api-Key", name == "Cookie",
			name == "Forwarded", name == "Via", name == "X-Real-Ip",
			strings.HasPrefix(name, "X-Forwarded-"), strings.HasPrefix(name, "Tailscale-"), strings.HasPrefix(name, "Cf-"):
			continue
		}
		out[name] = append([]string(nil), values...)
	}
	for _, listed := range in.Values("Connection") {
		for _, name := range strings.Split(listed, ",") {
			out.Del(strings.TrimSpace(name))
		}
	}
	if _, ok := out["User-Agent"]; !ok {
		out["User-Agent"] = nil // keep net/http from adding its own
	}
	return out
}

// relayQuery drops the query parameters that can carry a hub key.
func relayQuery(values url.Values) string {
	values.Del("key")
	values.Del("auth_token")
	return values.Encode()
}

func bearer(header http.Header) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header.Get("Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func copyFlushing(w gin.ResponseWriter, body io.Reader) error {
	buffer := make([]byte, 32<<10)
	for {
		n, errRead := body.Read(buffer)
		if n > 0 {
			if _, errWrite := w.Write(buffer[:n]); errWrite != nil {
				return errWrite
			}
			w.Flush()
		}
		if errors.Is(errRead, io.EOF) {
			return nil
		}
		if errRead != nil {
			return errRead
		}
	}
}

func writeExchangeError(c *gin.Context, err error) {
	var refused *upstreamError
	if !errors.As(err, &refused) {
		log.WithError(err).Warn("cursor relay: key exchange failed")
		writeError(c, http.StatusBadGateway, "unavailable", "could not sign in to Cursor")
		return
	}
	log.WithField("status", refused.status).Warn("cursor relay: Cursor refused the API key exchange")
	if refused.retryAfter != "" {
		c.Header("Retry-After", refused.retryAfter)
	}
	message := "Cursor refused the hub's API key"
	parsed := ojson.ParseBytes(refused.body)
	for _, field := range []string{"error.message", "message"} {
		if value := strings.TrimSpace(parsed.Get(field).String()); value != "" {
			message = value
			break
		}
	}
	status, code := refused.status, "unavailable"
	switch {
	case status == http.StatusUnauthorized:
		code = "unauthenticated"
	case status == http.StatusForbidden:
		code = "permission_denied"
	case status == http.StatusTooManyRequests:
		code = "resource_exhausted"
	case status < http.StatusBadRequest:
		status = http.StatusBadGateway
	}
	writeError(c, status, code, message)
}

// writeError uses the Connect error shape, which the SDK reads.
func writeError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"code": code, "message": message})
}
