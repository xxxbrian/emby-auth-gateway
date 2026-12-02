package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/version"
)

const gatewayVersionHeader = "X-Emby-Auth-Gateway-Version"

type Server struct {
	cfg                  Config
	store                Store
	client               *http.Client
	proxyClient          *http.Client
	emitter              *observe.Emitter
	meter                TrafficMeter
	logins               *loginFailureLimiter
	upstreamAuth         *upstreamAuthenticator
	playbackGuards       *playbackGuardTracker
	mediaDeadlineWarning atomic.Bool
	// mediaGate excludes reconfigure from concurrent media body copies.
	// Copies take RLock; reconfigure only ever TryLocks, so a waiting
	// reconfigure never blocks new copies (see tryBeginReconfigure).
	mediaGate sync.RWMutex
	// reconfigureWait bounds how long force reconfigure waits for in-flight
	// copies to drain; reconfigurePoll is the TryLock retry interval.
	reconfigureWait time.Duration
	reconfigurePoll time.Duration
	// mediaInflight counts in-progress media body copies (metrics / ActiveMediaCopies).
	mediaInflight       atomic.Int64
	mediaBuffer         *mediaBuffer
	mediaBufferLive     *telemetry.MediaBufferLiveRegistry
	mediaBufferLiveMu   sync.Mutex
	mediaBufferHooks    *mediaBufferServerHooks
	anonymousImages     anonymousImageNamespaceState
	anonymousImageNow   func() time.Time
	anonymousImageSlots chan struct{}
	// overlayAuditAt throttles overlay_failure audit rows (unix nanos).
	overlayAuditAt atomic.Int64
}

type mediaBufferServerHooks struct {
	afterHeaderCommit  func()
	beforeFailureAudit func()
	beforeLiveRegister func(uint64)
}

func NewServer(cfg Config, store Store) *Server {
	if cfg.GatewayBasePath == "" {
		cfg.GatewayBasePath = "/emby"
	}
	if !strings.HasPrefix(cfg.GatewayBasePath, "/") {
		cfg.GatewayBasePath = "/" + cfg.GatewayBasePath
	}
	if cfg.GatewayServerID == "" {
		cfg.GatewayServerID = "emby-auth-gateway"
	}
	if cfg.MinResumePct <= 0 {
		cfg.MinResumePct = defaultMinResumePct
	}
	if cfg.MaxResumePct <= 0 {
		cfg.MaxResumePct = defaultMaxResumePct
	}
	if cfg.MinResumeDurationSeconds <= 0 {
		cfg.MinResumeDurationSeconds = defaultMinResumeDurationSeconds
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: backendAuthTimeout}
	}
	proxyClient := newProxyClient(cfg.HTTPClient)
	return &Server{cfg: cfg, store: store, client: client, proxyClient: proxyClient, emitter: cfg.Emitter, meter: cfg.Meter, upstreamAuth: newUpstreamAuthenticator(store, client), logins: newLoginFailureLimiter(), reconfigureWait: defaultReconfigureWait, reconfigurePoll: defaultReconfigurePoll, playbackGuards: newPlaybackGuardTracker(), mediaBuffer: configuredMediaBuffer(cfg.MediaBuffer), mediaBufferLive: cfg.MediaBufferLive, anonymousImageNow: time.Now, anonymousImageSlots: make(chan struct{}, anonymousImageValidationConcurrency)}
}

// Emitter returns the optional non-blocking observe emitter (nil if unset).
func (s *Server) Emitter() *observe.Emitter {
	if s == nil {
		return nil
	}
	return s.emitter
}

// emit enqueues an observation without blocking. Nil emitter is a no-op.
func (s *Server) emit(ev observe.Event) {
	if s == nil || s.emitter == nil {
		return
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	_ = s.emitter.TryEmit(ev)
}

// noteSession refreshes session liveness for telemetry as soon as a request's
// session is resolved. The request itself is counted when it finishes.
func (s *Server) noteSession(session *Session) {
	if session == nil {
		return
	}
	s.emit(observe.Event{
		Kind:      observe.KindSession,
		UserID:    session.GatewayUserID,
		Username:  session.GatewayUsername,
		SessionID: session.GatewayTokenHash,
		Device:    session.Device,
	})
}

func (s *Server) emitUpstreamAttempt(started time.Time, status int, err error) {
	ev := observe.Event{
		Kind:       observe.KindUpstreamRequest,
		DurationMS: time.Since(started).Milliseconds(),
		Direction:  observe.DirectionUpstream,
	}
	if err != nil {
		ev.Outcome = observe.OutcomeError
		ev.StatusClass = observe.Status0
		s.emit(ev)
		return
	}
	ev.StatusClass = observe.StatusClassOf(status)
	if status >= 500 || status <= 0 {
		ev.Outcome = observe.OutcomeError
	} else {
		ev.Outcome = observe.OutcomeOK
	}
	s.emit(ev)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.observeRequest(w, r, s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(gatewayVersionHeader, version.Version)
	if !validRequestPath(r) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	rel, ok := s.relativePath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// Credential-accepting routes reject malformed query encoding before any
	// store operation (path policy, session, audit, etc.).
	if acceptsClientCredentials(r.Method, rel) {
		if isAnonymousItemImageRoute(r, rel) {
			w.Header().Set("Cache-Control", "no-store")
		}
		if err := validateRawQuery(r.URL.RawQuery); err != nil {
			writeCredentialQueryError(w, err)
			return
		}
	}
	if !s.pathPolicyAllows(w, r, rel) {
		return
	}
	if isAnonymousItemImageRoute(r, rel) && !hasAuthControlOccurrence(r) && !hasReservedResourceCookie(r) {
		s.handleAnonymousItemImage(w, r, rel)
		return
	}

	switch {
	case r.Method == http.MethodPost && equalPath(rel, "/Users/AuthenticateByName"):
		s.handleAuthenticate(w, r)
	case r.Method == http.MethodGet && equalPath(rel, "/System/Info/Public"):
		s.handlePublicSystemInfo(w, r)
	case (r.Method == http.MethodGet || r.Method == http.MethodPost) && equalPath(rel, "/System/Ping"):
		s.handlePing(w, r)
	case r.Method == http.MethodPost && equalPath(rel, "/Sessions/Logout"):
		s.handleLogout(w, r, rel)
	case r.Method == http.MethodGet && equalPath(rel, "/Users/Public"):
		s.handlePublicUsers(w, r)
	case r.Method == http.MethodGet && isSingleUserPath(rel):
		s.handleCurrentUser(w, r, rel)
	case r.Method == http.MethodGet && equalPath(rel, "/Branding/Configuration"):
		s.handleBrandingConfiguration(w, r)
	case r.Method == http.MethodGet && equalPath(rel, "/Branding/Css.css"):
		s.handleBrandingCSS(w, r)
	default:
		s.handleProxy(w, r, rel)
	}
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request, rel string) {
	resourceKind := resourceRoute(r, rel)
	if resourceKind != resourceRouteNone {
		r = r.WithContext(context.WithValue(r.Context(), resourceCookieContextKey{}, resourceKind))
		applyResourceCachePolicy(w.Header(), resourceKind, http.StatusUnauthorized)
	}
	gatewayToken := ExtractToken(r)
	cookieAuthenticated := false
	if gatewayToken == "" {
		gatewayToken, _, cookieAuthenticated = resourceCookieToken(r, rel)
	}
	session, ok := s.activeSession(w, r, gatewayToken)
	if !ok {
		return
	}
	if err := s.guardProxyQueryCredentials(r.Context(), r.URL.RawQuery, gatewayToken); err != nil {
		writeCredentialQueryError(w, err)
		return
	}
	playbackItemID, isPlaybackInfo := playbackInfoItemID(r.Method, rel)
	if (s.cfg.Subtitles != nil || s.cfg.WebSubtitlesEnabled) && s.handleWebSubtitleRoute(w, r, rel, session) {
		return
	}
	if s.cfg.Transcoder != nil && s.handleAudioRoute(w, r, rel, session, gatewayToken) {
		return
	}
	if isPlaybackInfo && (s.cfg.Transcoder != nil || s.isSubtitleWebRequest(r, session)) {
		r = withPlaybackOptions(r)
		if r.Context().Err() != nil {
			panic(http.ErrAbortHandler)
		}
	}
	guardKey := playbackGuardKey{GatewayTokenHash: session.GatewayTokenHash, ItemID: playbackItemID}
	guardGeneration := uint64(0)
	if isPlaybackInfo {
		guardGeneration = s.playbackGuards.snapshot(guardKey)
	}
	if s.handlePersonalDataRequest(w, r, rel, session, gatewayToken) {
		return
	}
	runtime, err := s.upstreamAuth.Ensure(r.Context())
	if err != nil {
		if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
			panic(http.ErrAbortHandler)
		}
		s.emitAuthUnavailable(session)
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "backend_auth_failure", Message: "backend authentication failed", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
		http.Error(w, "backend authentication failed", http.StatusBadGateway)
		return
	}
	upstream, err := s.selectUpstreamSnapshot(r.Context(), runtime, r, rel)
	if err != nil {
		http.Error(w, "backend authentication failed", http.StatusBadGateway)
		return
	}
	if isUpgradeRequest(r) {
		upstream = s.prepareBackendUpgrade(r.Context(), r, rel, session, upstream)
	}
	r = withObservedMediaSource(r, upstream)
	proxyURL, err := s.proxyURL(upstream, session, rel, r.URL.RawQuery, gatewayToken)
	if err != nil {
		if errors.Is(err, errMalformedQuery) || errors.Is(err, errCredentialConflict) || errors.Is(err, errCredentialStore) {
			writeCredentialQueryError(w, err)
			return
		}
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "proxy_backend_unavailable", Message: "backend url unavailable", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
		http.Error(w, "bad backend url", http.StatusBadGateway)
		return
	}
	if isUpgradeRequest(r) {
		s.handleUpgradeProxy(w, r, proxyURL, session, upstream, gatewayToken, rel)
		return
	}
	body, rawBody, replayable, err := s.rewriteRequestBody(r, session, upstream, gatewayToken)
	if err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	req, err := http.NewRequestWithContext(withRedirectCredentialTokens(r.Context(), gatewayToken, upstream.token), r.Method, proxyURL.String(), body)
	if err != nil {
		http.Error(w, "bad proxy request", http.StatusInternalServerError)
		return
	}
	if body != nil {
		req.ContentLength = contentLength(body)
	}
	copyRequestHeaders(req.Header, r.Header)
	s.rewriteRequestHeaders(req.Header, upstream)
	req.Host = proxyURL.Host

	attemptStarted := time.Now()
	resp, err := s.proxyClient.Do(req)
	wrapResponseBodyOnce(resp)
	if err != nil {
		s.emitUpstreamAttempt(attemptStarted, 0, err)
		upstreamStatus := closeResponseOnError(resp)
		s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: time.Since(attemptStarted), UpstreamStatus: upstreamStatus})
		return
	}
	s.emitUpstreamAttempt(attemptStarted, resp.StatusCode, nil)
	defer resp.Body.Close()
	if isPlaybackInfo && resp.StatusCode == http.StatusUnauthorized && isConcurrentPlaybackDenial(resp) {
		s.writeConcurrentPlaybackDenied(w, r, rel, session, guardKey)
		return
	}
	if resp.StatusCode == http.StatusUnauthorized && replayable {
		if refreshed, confirmed, refreshErr := s.refreshAfterUnauthorized(r.Context(), upstream); confirmed && refreshErr == nil {
			upstream = refreshed
			r = withObservedMediaSource(r, upstream)
			s.auditBackendTokenRefresh(r, rel, session, "backend_token_refresh", "backend token refreshed after unauthorized response", http.StatusOK)
			_ = resp.Body.Close()
			retryURL, retryErr := s.proxyURL(upstream, session, rel, r.URL.RawQuery, gatewayToken)
			if retryErr != nil {
				s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "proxy_backend_unavailable", Message: "backend url unavailable", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
				http.Error(w, "bad backend url", http.StatusBadGateway)
				return
			}
			var retryBody io.Reader
			if rawBody != nil {
				retryBody = s.rewriteRequestBodyData(rawBody, session, upstream, gatewayToken)
			}
			retryReq, retryErr := http.NewRequestWithContext(withRedirectCredentialTokens(r.Context(), gatewayToken, upstream.token), r.Method, retryURL.String(), retryBody)
			if retryErr != nil {
				http.Error(w, "bad proxy request", http.StatusInternalServerError)
				return
			}
			if retryBody != nil {
				retryReq.ContentLength = contentLength(retryBody)
			}
			copyRequestHeaders(retryReq.Header, r.Header)
			s.rewriteRequestHeaders(retryReq.Header, upstream)
			retryReq.Host = retryURL.Host
			attemptStarted = time.Now()
			resp, err = s.proxyClient.Do(retryReq)
			wrapResponseBodyOnce(resp)
			if err != nil {
				s.emitUpstreamAttempt(attemptStarted, 0, err)
				upstreamStatus := closeResponseOnError(resp)
				s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: time.Since(attemptStarted), UpstreamStatus: upstreamStatus})
				return
			}
			s.emitUpstreamAttempt(attemptStarted, resp.StatusCode, nil)
			defer resp.Body.Close()
			if isPlaybackInfo && resp.StatusCode == http.StatusUnauthorized && isConcurrentPlaybackDenial(resp) {
				s.writeConcurrentPlaybackDenied(w, r, rel, session, guardKey)
				return
			}
		} else {
			s.auditBackendTokenRefreshFailure(r.Context(), r, rel, session, confirmed, refreshErr, "backend token refresh failed after unauthorized response")
		}
	}
	if resp.StatusCode == http.StatusForbidden {
		if fallback, fallbackErr := s.tryDownloadDirectStreamFallback(r, rel, session, upstream, gatewayToken); fallbackErr == nil {
			_ = resp.Body.Close()
			resp = fallback
			wrapResponseBodyOnce(resp)
			defer resp.Body.Close()
		}
	}
	if isPlaybackInfo && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		s.playbackGuards.clearIfGeneration(guardKey, guardGeneration)
	}

	rewriteToken := gatewayToken
	if cookieAuthenticated {
		rewriteToken = ""
	}
	s.writeProxyResponseWithSnapshot(w, r, rel, resp, session, upstream, rewriteToken, s.gatewayBaseForRequest(r))
}

func (s *Server) handleUpgradeProxy(w http.ResponseWriter, r *http.Request, proxyURL *url.URL, session *Session, upstream upstreamRequestSnapshot, gatewayToken, rel string) {
	started := time.Now()
	inbound := r
	r = r.WithContext(withRedirectCredentialTokens(r.Context(), gatewayToken, upstream.token))
	trackedWriter := &upgradeResponseWriter{ResponseWriter: w}
	proxy := &httputil.ReverseProxy{
		Transport: &upgradeRetryTransport{base: s.proxyClient.Transport, server: s, original: inbound, session: session, upstream: upstream, gatewayToken: gatewayToken, rel: rel},
		Director: func(req *http.Request) {
			req.URL = proxyURL
			req.Host = proxyURL.Host
			s.rewriteRequestHeaders(req.Header, upstream)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if trackedWriter.finalResponse.Load() || trackedWriter.hijacked.Load() {
				return
			}
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: time.Since(started)})
		},
	}
	proxy.ServeHTTP(trackedWriter, r)
}

// prepareBackendUpgrade is best-effort: a failed validity probe must not block
// a usable websocket handshake.
func (s *Server) prepareBackendUpgrade(ctx context.Context, r *http.Request, rel string, session *Session, upstream upstreamRequestSnapshot) upstreamRequestSnapshot {
	if refreshed, confirmed, err := s.refreshAfterUnauthorized(ctx, upstream); confirmed && err == nil {
		s.auditBackendTokenRefresh(r, rel, session, "backend_token_refresh", "backend token refreshed before upgrade", http.StatusOK)
		return refreshed
	} else {
		s.auditBackendTokenRefreshFailure(ctx, r, rel, session, confirmed, err, "backend token refresh failed before upgrade")
	}
	return upstream
}

// refreshAfterUnauthorized confirms that a route-specific 401 reflects shared
// source credentials before rotating them. Probe failures deliberately leave
// the original response in place, since they do not establish global expiry.
//
// The 401 was observed on the endpoint the request was routed to. When that
// endpoint is the default endpoint (where the shared token was issued and
// ordinary REST traffic is served), a literal 401 is global expiry. When the
// request was routed to a non-default endpoint (e.g. a WS-only CDN that may
// 401 REST paths such as /System/Info), the default endpoint is probed first:
// only its 401 justifies rotating the shared token for everyone.
func (s *Server) refreshAfterUnauthorized(ctx context.Context, upstream upstreamRequestSnapshot) (upstreamRequestSnapshot, bool, error) {
	// Fast path: routed endpoint IS the default endpoint (endpointKey is empty
	// or equals the default key) — the probe of that endpoint is authoritative.
	confirm := upstream
	if upstream.endpointKey != "" {
		runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			return upstream, false, err
		}
		defaultSnapshot, err := upstreamRequestSnapshotFromRuntime(runtime)
		if err != nil {
			return upstream, false, err
		}
		if defaultSnapshot.baseURL != upstream.baseURL {
			confirm = defaultSnapshot
		}
	}
	unauthorized, err := s.upstreamSnapshotUnauthorized(ctx, confirm)
	if err != nil || !unauthorized {
		// The authoritative endpoint is healthy with this token: the routed
		// endpoint's 401 is endpoint-specific, not global expiry. Keep the
		// original response and do NOT rotate the shared token.
		return upstream, false, err
	}
	// Authoritative endpoint confirms the shared token is expired. Refresh it.
	runtime, err := s.upstreamAuth.Refresh(ctx, upstream.token)
	if err != nil {
		return upstream, true, err
	}
	// Preserve the endpoint this request was routed to: the refreshed token is
	// shared across endpoints, but the request must continue on its endpoint.
	refreshed, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, upstream.endpointKey)
	if err != nil {
		return upstream, true, err
	}
	return refreshed, true, nil
}

// upstreamSnapshotUnauthorized probes the exact failed source credentials
// without cookies or redirects. Only a literal 401 confirms global expiry.
func (s *Server) upstreamSnapshotUnauthorized(ctx context.Context, upstream upstreamRequestSnapshot) (bool, error) {
	u, err := backendURL(upstream.baseURL, "/System/Info")
	if err != nil {
		return false, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, upstreamAuthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	s.rewriteRequestHeaders(req.Header, upstream)
	resp, err := s.upstreamAuth.client.Do(req)
	wrapResponseBodyOnce(resp)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized, nil
}

func (s *Server) pathPolicyAllows(w http.ResponseWriter, r *http.Request, rel string) bool {
	decision, err := s.store.CheckPathPolicy(r.Context(), r.Method, rel)
	if err != nil {
		s.audit(r.Context(), s.auditForRequest(r, rel, "path_policy_error", "path policy check failed", http.StatusInternalServerError))
		http.Error(w, "path policy unavailable", http.StatusInternalServerError)
		return false
	}
	if !decision.Allowed {
		message := "path policy denied request"
		if decision.PolicyID != "" || decision.Reason != "" {
			message = fmt.Sprintf("path policy denied request: policy=%s reason=%s", decision.PolicyID, decision.Reason)
		}
		s.audit(r.Context(), s.auditForRequest(r, rel, "path_denied", message, http.StatusForbidden))
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func validRequestPath(r *http.Request) bool {
	raw := r.URL.EscapedPath()
	if raw == "" {
		raw = r.URL.Path
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' || raw[i] == 0 {
			return false
		}
		if raw[i] == '%' {
			if i+2 >= len(raw) || !pathHex(raw[i+1]) || !pathHex(raw[i+2]) {
				return false
			}
			v := strings.ToLower(raw[i+1 : i+3])
			if v == "2f" || v == "5c" || v == "00" {
				return false
			}
			i += 2
		}
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.ContainsAny(decoded, "\\\x00") {
		return false
	}
	segments := strings.Split(decoded, "/")
	for i, segment := range segments {
		if segment == "." || segment == ".." {
			return false
		}
		if segment == "" && i != 0 && i != len(segments)-1 {
			return false
		}
	}
	return true
}

func pathHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// selectUpstreamSnapshot projects the runtime onto the endpoint chosen for
// this request: WebSocket Upgrades and method/path rules may select a
// non-default endpoint; anything else falls back to the default endpoint.
// A rule whose target endpoint is unavailable falls back to the default
// endpoint so a stale/misconfigured rule can never break proxying.
func (s *Server) selectUpstreamSnapshot(ctx context.Context, runtime *UpstreamRuntime, r *http.Request, rel string) (upstreamRequestSnapshot, error) {
	transport := routepolicy.TransportHTTP
	if isUpgradeRequest(r) {
		transport = routepolicy.TransportWebSocket
	}
	rules, err := s.store.ListRouteRules(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, err
	}
	endpointKey := ""
	if len(rules) > 0 {
		converted := make([]routepolicy.Rule, 0, len(rules))
		for _, rule := range rules {
			converted = append(converted, routepolicy.Rule{
				ID: rule.ID, Method: rule.Method, Path: rule.Path, Transport: rule.Transport,
				Target: rule.Target, Priority: rule.Priority, Enabled: rule.Enabled, Reason: rule.Reason,
			})
		}
		endpointKey = routepolicy.Select(converted, routepolicy.Request{Method: r.Method, Path: rel, Transport: transport})
		if endpointKey != "" && runtime.Endpoints.EnabledByKey(endpointKey) == nil {
			// Stale rule: target endpoint is disabled or missing. Fall back to
			// the default endpoint (audit below via the caller is not required).
			endpointKey = ""
		}
	}
	return upstreamRequestSnapshotFromRuntimeEndpoint(runtime, endpointKey)
}

// proxyURL builds the upstream URL for the snapshot's endpoint.
func (s *Server) proxyURL(upstream upstreamRequestSnapshot, session *Session, rel, rawQuery, gatewayToken string) (*url.URL, error) {
	backend, err := backendURL(upstream.baseURL, rel)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(backend)
	if err != nil {
		return nil, err
	}
	q, err := parseRawQuery(rawQuery)
	if err != nil {
		return nil, errMalformedQuery
	}
	rewriteProxyQueryValues(q, gatewayToken, session, upstream)
	u.RawQuery = q.Encode()
	u.Path = strings.ReplaceAll(u.Path, session.SyntheticUserID, upstream.userID)
	return u, nil
}

func (s *Server) rewriteRequestHeaders(h http.Header, upstream upstreamRequestSnapshot) {
	stripResourceCookie(h)
	// Set replaces all values for a key, collapsing duplicate client headers.
	for _, name := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if len(h.Values(name)) > 0 {
			h.Set(name, upstream.token)
		}
	}
	if len(h.Values("X-Emby-Token")) == 0 {
		h.Set("X-Emby-Token", upstream.token)
	}
	identity := upstream.identity.WithDefaults()
	h.Set("User-Agent", identity.UserAgent)
	auth := backendAuthHeader(identity, upstream.userID, upstream.token).String()
	h.Set("X-Emby-Authorization", auth)
	if len(h.Values("Authorization")) > 0 {
		h.Set("Authorization", auth)
	}
}

func backendAuthHeader(identity BackendClientIdentity, userID, token string) AuthHeader {
	identity = identity.WithDefaults()
	return AuthHeader{
		Scheme:   "Emby",
		UserID:   userID,
		Client:   identity.Client,
		Device:   identity.Device,
		DeviceID: identity.DeviceID,
		Version:  identity.Version,
		Token:    token,
		Fields:   map[string]string{},
	}
}

func (s *Server) rewriteRequestBody(r *http.Request, session *Session, upstream upstreamRequestSnapshot, gatewayToken string) (io.Reader, []byte, bool, error) {
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil, nil, true, nil
	}
	if !isRewriteableContentType(r.Header.Get("Content-Type")) {
		return r.Body, nil, false, nil
	}
	data, err := io.ReadAll(http.MaxBytesReader(nilResponseWriter{}, r.Body, 10<<20))
	if err != nil {
		return nil, nil, false, err
	}
	return s.rewriteRequestBodyData(data, session, upstream, gatewayToken), data, true, nil
}

func (s *Server) rewriteRequestBodyData(data []byte, session *Session, upstream upstreamRequestSnapshot, gatewayToken string) io.Reader {
	text := strings.ReplaceAll(string(data), gatewayToken, upstream.token)
	text = strings.ReplaceAll(text, session.SyntheticUserID, upstream.userID)
	return strings.NewReader(text)
}

func backendURL(base, rel string) (string, error) {
	if strings.TrimSpace(base) == "" {
		return "", errors.New("empty backend base url")
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	baseURL.Path = path.Join(basePath, "/"+strings.TrimLeft(rel, "/"))
	return baseURL.String(), nil
}

func (s *Server) relativePath(requestPath string) (string, bool) {
	base := strings.TrimRight(s.cfg.GatewayBasePath, "/")
	if requestPath == base {
		return "/", true
	}
	if !strings.HasPrefix(requestPath, base+"/") {
		return "", false
	}
	return "/" + strings.TrimPrefix(requestPath, base+"/"), true
}

func (s *Server) publicGatewayBase() string {
	base := strings.TrimRight(s.cfg.PublicBaseURL, "/")
	if base == "" {
		return strings.TrimRight(s.cfg.GatewayBasePath, "/")
	}
	pathPart := strings.TrimRight(s.cfg.GatewayBasePath, "/")
	if strings.HasSuffix(base, pathPart) {
		return base
	}
	return base + pathPart
}

func (s *Server) gatewayBaseForRequest(r *http.Request) string {
	if strings.TrimSpace(s.cfg.PublicBaseURL) != "" {
		return s.publicGatewayBase()
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return s.publicGatewayBase()
	}
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return strings.TrimRight(scheme+"://"+host, "/") + strings.TrimRight(s.cfg.GatewayBasePath, "/")
}

func equalPath(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(b, "/"))
}

func contentLength(r io.Reader) int64 {
	if sr, ok := r.(*strings.Reader); ok {
		return int64(sr.Len())
	}
	if br, ok := r.(*bytes.Reader); ok {
		return int64(br.Len())
	}
	return -1
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return data, nil
}

func defaultProxyTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       proxyIdleConnTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: proxyResponseHeaderTimeout,
	}
}

type nilResponseWriter struct{}

func (nilResponseWriter) Header() http.Header       { return http.Header{} }
func (nilResponseWriter) Write([]byte) (int, error) { return 0, nil }
func (nilResponseWriter) WriteHeader(int)           {}
