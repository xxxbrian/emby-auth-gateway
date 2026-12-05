package controlplane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

const upstreamResponseLimit = 1 << 20

// ErrUpstreamProbe reports a failed upstream request or an invalid upstream response.
var ErrUpstreamProbe = errors.New("upstream probe failed")

// cleanupGraceTimeout is the maximum time a logout may outlive a cancelled
// setup operation. It is deliberately shorter than the normal request limit.
const cleanupGraceTimeout = 2 * time.Second

type upstreamPublicInfo struct {
	ID       string `json:"Id"`
	ServerID string `json:"ServerId"`
	Name     string `json:"ServerName"`
	Version  string `json:"Version"`
}

type upstreamAuthInfo struct {
	ServerID   string `json:"ServerId"`
	ServerName string `json:"ServerName"`
	Version    string `json:"Version"`
	User       struct {
		ID string `json:"Id"`
	} `json:"User"`
}

type upstreamProbeResult struct {
	serverID, serverName, version, token, userID string
}

type upstreamProbeRequest struct {
	baseURL, deviceID, expectedServerID string
	identity                            gateway.BackendClientIdentity
	reusesStoredPassword                bool
	checkRetryURL                       func(string) error
}

type upstreamStatusError struct {
	status   int
	redirect bool
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("unexpected HTTP status %d", e.status)
}

// NewUpstreamHTTPClient is a test hook for injecting HTTP clients.
// Redirects are not followed automatically: a gateway root often 308s to
// /emby/web/ (HTML), which is not a valid Emby API base. Callers should use
// the Emby API base path (e.g. https://host/emby). See probeUpstreamPublic.
var NewUpstreamHTTPClient = func() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ResolveBackendPassword returns a non-empty backend password for probe/reconfigure.
// When password is empty and an existing upstream source stores a password, that
// stored secret is reused only if targetBaseURL exactly matches the currently
// configured upstream endpoint base after NormalizeUpstreamURL (no path
// equivalence shortcuts). This prevents a compromised admin session from
// probing attacker URLs with the stored credential. Empty password with no
// reusable secret returns a clear error.
func ResolveBackendPassword(app core.App, password, targetBaseURL string) (string, error) {
	if password != "" {
		return password, nil
	}
	if app == nil {
		return "", fmt.Errorf("%w: backend password is required", ErrInvalidInput)
	}
	state, err := LoadUpstreamStateForCreate(app)
	if err != nil {
		return "", err
	}
	return resolveStoredBackendPassword(state, targetBaseURL)
}

func resolveStoredBackendPassword(state UpstreamState, targetBaseURL string) (string, error) {
	if state.Source == nil || state.Source.GetString("backend_password") == "" {
		return "", fmt.Errorf("%w: backend password is required (no stored upstream password to reuse)", ErrInvalidInput)
	}
	target, err := NormalizeUpstreamURL(targetBaseURL)
	if err != nil {
		return "", err
	}
	// Prefer default endpoint base_url; fall back to any endpoint.
	var configured string
	for _, ep := range state.Endpoints {
		if ep == nil {
			continue
		}
		base := strings.TrimSpace(ep.GetString("base_url"))
		if base == "" {
			continue
		}
		if ep.GetBool("is_default") || configured == "" {
			configured = base
		}
		if ep.GetBool("is_default") {
			break
		}
	}
	if configured == "" {
		return "", fmt.Errorf("%w: backend password is required (no configured upstream URL to match for reuse)", ErrInvalidInput)
	}
	cfgNorm, err := NormalizeUpstreamURL(configured)
	if err != nil {
		return "", errors.New("stored upstream base URL is invalid")
	}
	// Exact normalized base only. Do not treat /emby as equivalent: different
	// path roots can route to different services and would leak credentials.
	if target != cfgNorm {
		return "", fmt.Errorf("%w: backend password is required for a different upstream base URL", ErrInvalidInput)
	}
	return state.Source.GetString("backend_password"), nil
}

// ProbeUpstream performs a full upstream check: public system info plus AuthenticateByName.
// On success it returns server identity, backend user id, and latency. The temporary
// access token is logged out and never returned. Wrong credentials fail the probe.
// When password is empty, app may be used to reuse the stored upstream password
// (same as reconfigure); pass nil app to require an explicit password.
func ProbeUpstream(ctx context.Context, app core.App, in UpstreamReconfigureInput) (serverID, serverName, serverVersion, backendUserID string, latencyMS int64, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", "", "", 0, err
	}
	baseURL, err := NormalizeUpstreamURL(in.EmbyBaseURL)
	if err != nil {
		return "", "", "", "", 0, err
	}
	username := strings.TrimSpace(in.BackendUsername)
	if username == "" {
		return "", "", "", "", 0, fmt.Errorf("%w: backend username is required", ErrInvalidInput)
	}
	password, err := ResolveBackendPassword(app, in.BackendPassword, baseURL)
	if err != nil {
		return "", "", "", "", 0, err
	}
	identity := in.identity()
	deviceID, err := newBackendDeviceID()
	if err != nil {
		return "", "", "", "", 0, err
	}
	start := time.Now()
	probe, effectiveBase, err := probeUpstream(ctx, upstreamProbeRequest{
		baseURL: baseURL, deviceID: deviceID, identity: identity, reusesStoredPassword: in.BackendPassword == "",
	}, username, password)
	latencyMS = time.Since(start).Milliseconds()
	if effectiveBase != "" {
		baseURL = effectiveBase
	}
	if probe.token != "" {
		_ = cleanupInvocationToken(ctx, app, baseURL, identity, deviceID, probe.userID, probe.token)
	}
	if err != nil {
		return "", "", "", "", latencyMS, err
	}
	return probe.serverID, probe.serverName, probe.version, probe.userID, latencyMS, nil
}

// NormalizeUpstreamURL validates and normalizes an Emby base URL.
func NormalizeUpstreamURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: upstream URL must be an absolute http(s) URL without userinfo, query, or fragment", ErrInvalidInput)
	}
	escapedPath := u.EscapedPath()
	if trimmed := strings.TrimRight(escapedPath, "/"); trimmed != escapedPath {
		u.Path, _ = url.PathUnescape(trimmed)
		u.RawPath = trimmed
	}
	return u.String(), nil
}

func embyAuthorization(identity gateway.BackendClientIdentity, deviceID, userID, token string) string {
	identity = identity.WithDefaults()
	return gateway.AuthHeader{Scheme: "Emby", Client: identity.Client, Device: identity.Device, DeviceID: deviceID, Version: identity.Version, UserID: userID, Token: token}.String()
}

func upstreamURL(baseURL, suffix string) string { return strings.TrimRight(baseURL, "/") + suffix }

func probeUpstream(ctx context.Context, request upstreamProbeRequest, username, password string) (upstreamProbeResult, string, error) {
	client := NewUpstreamHTTPClient()
	public, publicID, effectiveBase, err := probeUpstreamPublic(ctx, client, request)
	if err != nil {
		return upstreamProbeResult{}, effectiveBase, err
	}
	result, err := authenticateUpstream(ctx, client, effectiveBase, username, password, request.deviceID, request.identity, public, publicID)
	return result, effectiveBase, err
}

// probeUpstreamPublic returns public info, server ID, and the effective base URL
// (may append /emby after a redirect-style failure on the bare host).
func probeUpstreamPublic(ctx context.Context, client *http.Client, request upstreamProbeRequest) (upstreamPublicInfo, string, string, error) {
	public := upstreamPublicInfo{}
	effective := request.baseURL
	err := UpstreamRequest(ctx, client, http.MethodGet, upstreamURL(effective, "/System/Info/Public"), nil, request.identity, request.deviceID, "", "", &public, false)
	if err != nil {
		alt := embyBaseRetryURL(effective, err)
		if alt == "" {
			return public, "", effective, fmt.Errorf("%w: public info: %w", ErrUpstreamProbe, err)
		}
		if request.reusesStoredPassword {
			return public, "", effective, fmt.Errorf("%w: supply the backend password to try a different upstream base URL", ErrInvalidInput)
		}
		if request.checkRetryURL != nil {
			if err := request.checkRetryURL(alt); err != nil {
				return public, "", effective, err
			}
		}
		public = upstreamPublicInfo{}
		if err := UpstreamRequest(ctx, client, http.MethodGet, upstreamURL(alt, "/System/Info/Public"), nil, request.identity, request.deviceID, "", "", &public, false); err != nil {
			return public, "", effective, fmt.Errorf("%w: public info after adding /emby: %w", ErrUpstreamProbe, err)
		}
		effective = alt
	}
	publicID := firstNonEmptyTrimmed(public.ID, public.ServerID)
	if publicID == "" || utf8.RuneCountInString(publicID) > gateway.UpstreamServerIDMaxLength {
		return public, "", effective, fmt.Errorf("%w: invalid public info server ID", ErrUpstreamProbe)
	}
	if request.expectedServerID != "" && publicID != strings.TrimSpace(request.expectedServerID) {
		return public, "", effective, fmt.Errorf("%w: public info server ID differs from the stored source", ErrInvalidInput)
	}
	return public, publicID, effective, nil
}

// embyBaseRetryURL suggests an alternate Emby API base when the first probe
// hits a redirect/HTML gateway root. Returns "" when no retry is warranted.
func embyBaseRetryURL(baseURL string, probeErr error) string {
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	var status *upstreamStatusError
	switch {
	case errors.As(probeErr, &syntax), errors.As(probeErr, &mismatch), errors.As(probeErr, &status) && status.redirect:
	default:
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/emby") {
		return upstreamURL(baseURL, "/emby")
	}
	return ""
}

func authenticateUpstream(ctx context.Context, client *http.Client, baseURL, username, password, deviceID string, identity gateway.BackendClientIdentity, public upstreamPublicInfo, publicID string) (upstreamProbeResult, error) {
	body, err := json.Marshal(map[string]string{"Username": username, "Pw": password})
	if err != nil {
		return upstreamProbeResult{}, fmt.Errorf("encode authentication request: %w", err)
	}
	var rawAuth json.RawMessage
	if err := UpstreamRequest(ctx, client, http.MethodPost, upstreamURL(baseURL, "/Users/AuthenticateByName"), body, identity, deviceID, "", "", &rawAuth, false); err != nil {
		var status *upstreamStatusError
		if errors.As(err, &status) && (status.status == http.StatusUnauthorized || status.status == http.StatusForbidden) {
			return upstreamProbeResult{}, fmt.Errorf("%w: authentication probe was rejected by the upstream", ErrInvalidInput)
		}
		return upstreamProbeResult{}, fmt.Errorf("%w: authentication: %w", ErrUpstreamProbe, err)
	}
	result, auth, err := decodeUpstreamAuth(rawAuth)
	if err != nil {
		return result, fmt.Errorf("%w: invalid authentication response", ErrUpstreamProbe)
	}
	if strings.TrimSpace(result.token) == "" || result.token != strings.TrimSpace(result.token) || strings.TrimSpace(result.userID) == "" || result.userID != strings.TrimSpace(result.userID) || strings.TrimSpace(auth.ServerID) == "" {
		return result, fmt.Errorf("%w: response missing required authentication fields", ErrUpstreamProbe)
	}
	authServerID := strings.TrimSpace(auth.ServerID)
	if authServerID != publicID {
		return result, fmt.Errorf("%w: authentication server ID does not match public info", ErrUpstreamProbe)
	}
	result.serverID, result.serverName, result.version = publicID, firstNonEmpty(auth.ServerName, public.Name), firstNonEmpty(auth.Version, public.Version)
	if utf8.RuneCountInString(result.serverName) > gateway.UpstreamServerNameMaxLength || utf8.RuneCountInString(result.version) > gateway.UpstreamServerVersionMaxLength ||
		len(result.userID) > gateway.UpstreamBackendUserIDMaxLength || (&core.TextField{}).ValidatePlainValue(result.token) != nil {
		return result, fmt.Errorf("%w: response exceeds upstream source field limits", ErrUpstreamProbe)
	}
	return result, nil
}

// decodeUpstreamAuth extracts AccessToken independently so callers can revoke
// a valid token even when unrelated response fields have incompatible shapes.
func decodeUpstreamAuth(raw json.RawMessage) (upstreamProbeResult, upstreamAuthInfo, error) {
	var credential struct{ AccessToken string }
	if err := json.Unmarshal(raw, &credential); err != nil {
		return upstreamProbeResult{}, upstreamAuthInfo{}, err
	}
	result := upstreamProbeResult{token: credential.AccessToken}
	var auth upstreamAuthInfo
	if err := json.Unmarshal(raw, &auth); err != nil {
		return result, auth, err
	}
	result.userID = auth.User.ID
	return result, auth, nil
}

// wsProbeTimeout bounds a WebSocket capability probe handshake.
const wsProbeTimeout = 10 * time.Second

// ProbeEndpointWebSocket performs a real WebSocket Upgrade handshake against
// the Emby WebSocket path of baseURL. A 101 Switching Protocols response means
// the endpoint supports WebSocket transport. When token is non-empty it is
// presented as X-Emby-Token (matching real Emby clients); without a token the
// probe is anonymous. The probe closes the connection right after the
// handshake and never exchanges frames.
func ProbeEndpointWebSocket(ctx context.Context, baseURL, userAgent, token string) error {
	probeCtx, cancel := context.WithTimeout(ctx, wsProbeTimeout)
	defer cancel()
	baseURL, err := NormalizeUpstreamURL(baseURL)
	if err != nil {
		return errors.New("invalid websocket probe URL")
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, upstreamURL(baseURL, "/embywebsocket"), nil)
	if err != nil {
		return sanitizeWebSocketProbeError(err)
	}
	if strings.TrimSpace(userAgent) == "" {
		userAgent = gateway.DefaultBackendClientIdentity().UserAgent
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	// RFC 6455 requires a fresh nonce-like key; generate one per probe so
	// strict servers cannot reject a cached constant.
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err == nil {
		req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(nonce))
	} else {
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("X-Emby-Token", token)
	}

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       wsProbeTimeout,
	}
	resp, err := client.Do(req)
	if err != nil {
		return sanitizeWebSocketProbeError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("websocket probe: unexpected HTTP status %d (a 101 Switching Protocols response is required)", resp.StatusCode)
	}
	return nil
}

func sanitizeWebSocketProbeError(err error) error {
	var transportErr *url.Error
	if !errors.As(err, &transportErr) {
		return err
	}
	switch {
	case errors.Is(transportErr, context.Canceled):
		return fmt.Errorf("websocket probe transport: %w", context.Canceled)
	case transportErr.Timeout():
		return fmt.Errorf("websocket probe transport: %w", context.DeadlineExceeded)
	default:
		return errors.New("websocket probe transport failed")
	}
}

// UpstreamRequest performs an Emby HTTP request (exported for tests via pbsetup wrappers).
func UpstreamRequest(ctx context.Context, client *http.Client, method, endpoint string, body []byte, identity gateway.BackendClientIdentity, deviceID, userID, token string, output any, allowEmptySuccess bool) error {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", identity.WithDefaults().UserAgent)
	req.Header.Set("X-Emby-Authorization", embyAuthorization(identity, deviceID, userID, token))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		redirect := resp.StatusCode >= 300 && resp.StatusCode < 400 && strings.TrimSpace(resp.Header.Get("Location")) != ""
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			redirect = true
		}
		return &upstreamStatusError{status: resp.StatusCode, redirect: redirect}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, upstreamResponseLimit+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(data) > upstreamResponseLimit {
		return fmt.Errorf("response exceeds 1 MiB limit")
	}
	if allowEmptySuccess && len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("invalid JSON response: %w", err)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
