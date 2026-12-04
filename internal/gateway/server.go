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
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

const gatewayVersionHeader = "X-Emby-Auth-Gateway-Version"

type Server struct {
	cfg                  Config
	store                Store
	client               *http.Client
	proxyClient          *http.Client
	anonymousImageClient *http.Client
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
	anonymousImageQueue chan struct{}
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
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = transport.Clone()
			transport.MaxIdleConnsPerHost = upstreamMaxIdleConnsPerHost
			client.Transport = transport
		}
	}
	proxyClient := newProxyClient(cfg.HTTPClient)
	return &Server{cfg: cfg, store: store, client: client, proxyClient: proxyClient, anonymousImageClient: newAnonymousImageClient(proxyClient), emitter: cfg.Emitter, meter: cfg.Meter, upstreamAuth: newUpstreamAuthenticator(store, client), logins: newLoginFailureLimiter(time.Now), reconfigureWait: defaultReconfigureWait, reconfigurePoll: defaultReconfigurePoll, playbackGuards: newPlaybackGuardTracker(), mediaBuffer: configuredMediaBuffer(cfg.MediaBuffer), mediaBufferLive: cfg.MediaBufferLive, anonymousImageNow: time.Now, anonymousImageSlots: make(chan struct{}, anonymousImageConcurrency), anonymousImageQueue: make(chan struct{}, 2*anonymousImageConcurrency)}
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
	var originalCacheHeaders http.Header
	if resourceKind != resourceRouteNone {
		r = r.WithContext(context.WithValue(r.Context(), resourceCookieContextKey{}, resourceKind))
		headers := w.Header()
		originalCacheHeaders = http.Header{
			"Cache-Control": headers["Cache-Control"],
			"Vary":          headers["Vary"],
		}
		applyResourceCachePolicy(headers, resourceKind, http.StatusUnauthorized)
	}
	gatewayToken := ExtractToken(r)
	cookieAuthenticated := false
	if gatewayToken == "" {
		gatewayToken, _, cookieAuthenticated = resourceCookieToken(r, rel)
	}
	session, status := s.activeSession(w, r, gatewayToken)
	if status != http.StatusOK {
		return
	}
	if err := s.guardProxyQueryCredentials(r.Context(), r.URL.RawQuery, gatewayToken); err != nil {
		writeCredentialQueryError(w, err)
		return
	}
	headers := w.Header()
	originalCacheControl, hadCacheControl := headers["Cache-Control"]
	originalVary, hadVary := headers["Vary"]
	if resourceKind == resourceRouteNone {
		applyPersonalizedCachePolicy(headers, resourceRouteNone)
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
	webSocketUpgrade := isWebSocketUpgradeRoute(r, rel)
	if webSocketUpgrade {
		upstream = s.prepareBackendUpgrade(r.Context(), r, rel, session, upstream)
	}
	r = withObservedMediaSource(r, upstream)
	escapedRel := s.escapedRelativePath(r.URL)
	proxyURL, err := s.proxyURL(upstream, session, escapedRel, r.URL.RawQuery, gatewayToken)
	if err != nil {
		if errors.Is(err, errMalformedQuery) || errors.Is(err, errCredentialConflict) || errors.Is(err, errCredentialStore) {
			writeCredentialQueryError(w, err)
			return
		}
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "proxy_backend_unavailable", Message: "backend url unavailable", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
		http.Error(w, "bad backend url", http.StatusBadGateway)
		return
	}
	if webSocketUpgrade {
		s.handleUpgradeProxy(w, r, proxyURL, session, upstream, gatewayToken, rel)
		return
	}
	body, rawBody, replayable, err := s.rewriteRequestBody(r, session, upstream, gatewayToken)
	if err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	if resourceKind == resourceRouteNone {
		headers.Del("Cache-Control")
		headers.Del("Vary")
		if hadCacheControl {
			headers["Cache-Control"] = originalCacheControl
		}
		if hadVary {
			headers["Vary"] = originalVary
		}
	}
	// Only replayable bodies are retried after a token refresh; a denial for
	// concurrent playback is answered locally instead of refreshing.
	var denied bool
	initialUpstream := upstream
	inbound := r.Header
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !routeMayServeUnrewrittenValidators(rel) {
		inbound = withoutConditionalHeaders(inbound)
	}
	call := upstreamCall{
		build: func(up upstreamRequestSnapshot, retry bool) (*http.Request, error) {
			target, reqBody := proxyURL, body
			if retry || up != initialUpstream {
				reboundURL, err := s.proxyURL(up, session, escapedRel, r.URL.RawQuery, gatewayToken)
				if err != nil {
					return nil, fmt.Errorf("%w: %w", errUpstreamURL, err)
				}
				target = reboundURL
			}
			if retry {
				r = withObservedMediaSource(r, up)
				reqBody = nil
				if rawBody != nil {
					reqBody = s.rewriteRequestBodyData(rawBody, session, up, gatewayToken)
				}
			}
			ctx := s.withRedirectPathPolicy(r.Context(), up.baseURL)
			return s.newUpstreamRequest(withRedirectCredentialTokens(ctx, gatewayToken, up.token), r.Method, target, reqBody, inbound, nil, up)
		},
		noRetry: func(resp *http.Response) bool {
			denied = isPlaybackInfo && isConcurrentPlaybackDenial(resp)
			return denied || !replayable
		},
		audit: &refreshAudit{r: r, rel: rel, session: session, when: "after unauthorized response"},
	}
	writeCallError := func(err error) {
		var policyErr *pathPolicyFailure
		if errors.As(err, &policyErr) && classifyProxyFailure(r.Context(), err) != proxyFailureCanceled {
			headers := w.Header()
			for name, values := range originalCacheHeaders {
				if values == nil {
					delete(headers, name)
				} else {
					headers[name] = values
				}
			}
			s.writePathPolicyFailure(w, r, rel, policyErr)
			return
		}
		s.writeUpstreamCallError(w, r, rel, session, err)
	}
	result, err := s.doUpstreamWithRefresh(r.Context(), upstream, call)
	if err != nil {
		writeCallError(err)
		return
	}
	resp, upstream := result.resp, result.upstream
	defer resp.Body.Close()
	kind := classifyProxyResponse(r, rel, resp)
	// A 206 whose Content-Range spans the whole entity is promoted to 200; a
	// true partial or 416 on a rewritten body is refetched whole without Range.
	if shouldRefetchRewrittenRange(r, rel, kind, resp) {
		_ = resp.Body.Close()
		inbound = withoutConditionalHeaders(withoutRangeHeaders(inbound))
		result, err = s.doUpstreamWithRefresh(r.Context(), upstream, call)
		if err != nil {
			writeCallError(err)
			return
		}
		resp, upstream = result.resp, result.upstream
		defer resp.Body.Close()
		kind = classifyProxyResponse(r, rel, resp)
	}
	if denied {
		if resourceKind == resourceRouteNone {
			applyPersonalizedCachePolicy(headers, resourceRouteNone)
		}
		s.writeConcurrentPlaybackDenied(w, r, rel, session, guardKey)
		return
	}
	if resp.StatusCode == http.StatusForbidden {
		fallback, fallbackErr := s.tryDownloadDirectStreamFallback(r, rel, session, upstream, gatewayToken)
		if fallbackErr == nil {
			_ = resp.Body.Close()
			resp, upstream = fallback.resp, fallback.upstream
			defer resp.Body.Close()
			kind = classifyProxyResponse(r, rel, resp)
		}
		var policyErr *pathPolicyFailure
		switch {
		case classifyProxyFailure(r.Context(), fallbackErr) == proxyFailureCanceled:
			s.handlePreHeaderProxyFailure(w, r, rel, session, fallbackErr, proxyFailureDetails{})
			return
		case errors.As(fallbackErr, &policyErr):
			writeCallError(fallbackErr)
			return
		}
	}
	if resourceKind == resourceRouteNone {
		applyPersonalizedCachePolicy(headers, resourceRouteNone)
	}
	if r.Method != http.MethodHead && resp.StatusCode == http.StatusPartialContent && kind.rewritesBody() && !promoteCompleteRange(resp) {
		s.writeProxyReadFailure(w, r, rel, session, io.ErrUnexpectedEOF, time.Now(), resp.StatusCode)
		return
	}
	if isPlaybackInfo && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		s.playbackGuards.clearIfGeneration(guardKey, guardGeneration)
	}

	rewriteToken := gatewayToken
	if cookieAuthenticated {
		rewriteToken = ""
	}
	s.writeProxyResponse(w, r, rel, resp, kind, session, upstream, rewriteToken, s.gatewayBaseForRequest(r))
}

// writeUpstreamCallError answers a proxied request whose upstream call failed
// before any response.
func (s *Server) writeUpstreamCallError(w http.ResponseWriter, r *http.Request, rel string, session *Session, err error) {
	if resourceRouteFromContext(r) == resourceRouteNone {
		applyPersonalizedCachePolicy(w.Header(), resourceRouteNone)
	}
	var attemptErr *upstreamAttemptError
	switch {
	case errors.As(err, &attemptErr):
		s.handlePreHeaderProxyFailure(w, r, rel, session, attemptErr.err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: attemptErr.elapsed, UpstreamStatus: attemptErr.status})
	case errors.Is(err, errUpstreamURL):
		s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: "proxy_backend_unavailable", Message: "backend url unavailable", RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
		http.Error(w, "bad backend url", http.StatusBadGateway)
	default:
		http.Error(w, "bad proxy request", http.StatusInternalServerError)
	}
}

// errUpstreamURL marks a retry whose upstream URL could not be built.
var errUpstreamURL = errors.New("backend url unavailable")

func isWebSocketUpgradeRoute(r *http.Request, rel string) bool {
	return r.Method == http.MethodGet &&
		(equalPath(rel, "/embywebsocket") || equalPath(rel, "/socket")) &&
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		headerHasToken(r.Header, "Connection", "upgrade")
}

func (s *Server) handleUpgradeProxy(w http.ResponseWriter, r *http.Request, proxyURL *url.URL, session *Session, upstream upstreamRequestSnapshot, gatewayToken, rel string) {
	started := time.Now()
	inbound := r
	r = r.WithContext(withRedirectCredentialTokens(r.Context(), gatewayToken, upstream.token))
	trackedWriter := &upgradeResponseWriter{ResponseWriter: w}
	proxy := &httputil.ReverseProxy{
		Transport: &upgradeRetryTransport{base: s.proxyClient.Transport, server: s, original: inbound, session: session, upstream: upstream, gatewayToken: gatewayToken, rel: rel},
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL = proxyURL
			req.Out.Host = proxyURL.Host
			s.rewriteRequestHeaders(req.Out.Header, upstream)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusSwitchingProtocols {
				return errors.New("backend did not switch protocols")
			}
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) {
			if trackedWriter.finalResponse.Load() || trackedWriter.hijacked.Load() {
				return
			}
			s.handlePreHeaderProxyFailure(w, inbound, rel, session, err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: time.Since(started)})
		},
	}
	proxy.ServeHTTP(trackedWriter, r)
}

// prepareBackendUpgrade is best-effort: a failed validity probe must not block
// a usable websocket handshake.
func (s *Server) prepareBackendUpgrade(ctx context.Context, r *http.Request, rel string, session *Session, upstream upstreamRequestSnapshot) upstreamRequestSnapshot {
	upstream, _, _ = s.refreshAndAudit(ctx, upstream, &refreshAudit{r: r, rel: rel, session: session, when: "before upgrade"})
	return upstream
}

// refreshAfterUnauthorized confirms that a route-specific 401 reflects shared
// source credentials before rotating them. Probe failures deliberately leave
// the original response in place, since they do not establish global expiry.
//
// For an upgrade, the handshake validates any replacement token. When the
// request was routed to a non-default endpoint (e.g. a WS-only CDN that may
// 401 REST paths such as /System/Info), the default endpoint is probed first:
// only its 401 justifies rotating the shared token for everyone.
func (s *Server) refreshAfterUnauthorized(ctx context.Context, upstream upstreamRequestSnapshot, validateViaHandshake bool) (upstreamRequestSnapshot, bool, error) {
	runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return upstream, false, err
	}
	current, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, upstream.endpointKey)
	if err != nil || current.baseURL != upstream.baseURL || current.serverID != upstream.serverID {
		return upstream, false, err
	}
	if current.token != upstream.token {
		return s.validateRefreshedToken(ctx, upstream, current, validateViaHandshake)
	}
	if err := s.upstreamAuth.backoffError(runtime); err != nil {
		return upstream, true, err
	}
	unauthorized, err := s.probeUpstreamAuth(ctx, runtime.Endpoints.Default().BaseURL, current, func(status int) bool { return status == http.StatusUnauthorized })
	if err != nil || !unauthorized {
		return upstream, false, err
	}
	// Authoritative endpoint confirms the shared token is expired. Refresh it.
	runtime, err = s.upstreamAuth.Refresh(ctx, upstream.token)
	if err != nil {
		return upstream, true, err
	}
	// Preserve the endpoint this request was routed to: the refreshed token is
	// shared across endpoints, but the request must continue on its endpoint.
	refreshed, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, upstream.endpointKey)
	if err != nil || refreshed.baseURL != upstream.baseURL || refreshed.serverID != upstream.serverID {
		return upstream, false, err
	}
	return s.validateRefreshedToken(ctx, upstream, refreshed, validateViaHandshake || refreshed.baseURL == runtime.Endpoints.Default().BaseURL)
}

func (s *Server) validateRefreshedToken(ctx context.Context, upstream, refreshed upstreamRequestSnapshot, skipProbe bool) (upstreamRequestSnapshot, bool, error) {
	if !skipProbe {
		accepted, err := s.probeUpstreamAuth(ctx, refreshed.baseURL, refreshed, func(status int) bool {
			return status >= http.StatusOK && status < http.StatusMultipleChoices
		})
		if err != nil || !accepted {
			return upstream, false, err
		}
	}
	return refreshed, true, nil
}

// probeUpstreamAuth checks credentials on the chosen endpoint without cookies
// or redirects. The caller decides which response establishes the auth state.
func (s *Server) probeUpstreamAuth(ctx context.Context, baseURL string, upstream upstreamRequestSnapshot, accept func(int) bool) (bool, error) {
	u, err := backendURL(baseURL, "/System/Info")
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
	return accept(resp.StatusCode), nil
}

type pathPolicyFailure struct {
	decision PathPolicyDecision
	err      error
}

func (e *pathPolicyFailure) Error() string { return "path policy blocked request" }
func (e *pathPolicyFailure) Unwrap() error { return e.err }

func (s *Server) checkPathPolicy(ctx context.Context, method, rel string) *pathPolicyFailure {
	decision, err := s.store.CheckPathPolicy(ctx, method, rel)
	if err != nil || !decision.Allowed {
		return &pathPolicyFailure{decision: decision, err: err}
	}
	return nil
}

func (s *Server) pathPolicyAllows(w http.ResponseWriter, r *http.Request, rel string) bool {
	if failure := s.checkPathPolicy(r.Context(), r.Method, rel); failure != nil {
		s.writePathPolicyFailure(w, r, rel, failure)
		return false
	}
	return true
}

func (s *Server) writePathPolicyFailure(w http.ResponseWriter, r *http.Request, rel string, failure *pathPolicyFailure) {
	if failure.err != nil {
		s.audit(r.Context(), s.auditForRequest(r, rel, "path_policy_error", "path policy check failed", http.StatusInternalServerError))
		http.Error(w, "path policy unavailable", http.StatusInternalServerError)
		return
	}
	message := "path policy denied request"
	if decision := failure.decision; decision.PolicyID != "" || decision.Reason != "" {
		message = fmt.Sprintf("path policy denied request: policy=%s reason=%s", decision.PolicyID, decision.Reason)
	}
	s.audit(r.Context(), s.auditForRequest(r, rel, "path_denied", message, http.StatusForbidden))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "forbidden", http.StatusForbidden)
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
	if isWebSocketUpgradeRoute(r, rel) {
		transport = routepolicy.TransportWebSocket
	}
	rules, err := s.store.ListRouteRules(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, err
	}
	endpointKey := ""
	if len(rules) > 0 {
		endpointKey = routepolicy.Select(rules, routepolicy.Request{Method: r.Method, Path: rel, Transport: transport})
		if endpointKey != "" && runtime.Endpoints.EnabledByKey(endpointKey) == nil {
			// Stale rule: target endpoint is disabled or missing. Fall back to
			// the default endpoint (audit below via the caller is not required).
			endpointKey = ""
		}
	}
	return upstreamRequestSnapshotFromRuntimeEndpoint(runtime, endpointKey)
}

// proxyURL builds the upstream URL from an escaped path relative to the gateway.
func (s *Server) proxyURL(upstream upstreamRequestSnapshot, session *Session, escapedRel, rawQuery, gatewayToken string) (*url.URL, error) {
	if strings.TrimSpace(upstream.baseURL) == "" {
		return nil, errors.New("empty backend base url")
	}
	baseURL, err := url.Parse(upstream.baseURL)
	if err != nil {
		return nil, err
	}
	if baseURL.Path == "" {
		baseURL.Path = "/"
	}
	q, err := parseRawQuery(rawQuery)
	if err != nil {
		return nil, errMalformedQuery
	}
	rewriteProxyQueryValues(q, gatewayToken, session, upstream)
	escapedRel = rewriteProxyUserPath(escapedRel, session.SyntheticUserID, upstream.userID)
	u := baseURL.JoinPath(strings.TrimRight(escapedRel, "/"))
	u.RawQuery = q.Encode()
	return u, nil
}

func rewriteProxyUserPath(escapedRel, syntheticID, upstreamID string) string {
	route, rest, hasID := strings.Cut(strings.TrimPrefix(escapedRel, "/"), "/")
	name, err := url.PathUnescape(route)
	if err != nil || !hasID || !strings.EqualFold(name, "Users") || syntheticID == "" {
		return escapedRel
	}
	escapedID, _, _ := strings.Cut(rest, "/")
	id, err := url.PathUnescape(escapedID)
	if err != nil || id != syntheticID {
		return escapedRel
	}
	return "/" + route + "/" + url.PathEscape(upstreamID) + rest[len(escapedID):]
}

func (s *Server) rewriteRequestHeaders(h http.Header, upstream upstreamRequestSnapshot) {
	stripResourceCookie(h)
	for name := range h {
		lower := strings.ToLower(name)
		if lower == "forwarded" || lower == "x-real-ip" || strings.HasPrefix(lower, "x-forwarded-") {
			delete(h, name)
		}
	}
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

// escapedRelativePath keeps the spelling of a matched, validated request path.
func (s *Server) escapedRelativePath(u *url.URL) string {
	escaped := u.EscapedPath()
	for range strings.Count(strings.TrimRight(s.cfg.GatewayBasePath, "/"), "/") {
		end := strings.IndexByte(escaped[1:], '/')
		if end < 0 {
			return "/"
		}
		escaped = escaped[end+1:]
	}
	return escaped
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
	origin := webcontext.RequestOrigin(r, len(s.trustedProxy().Headers) > 0)
	if origin.Host == "" {
		return s.publicGatewayBase()
	}
	return origin.String() + strings.TrimRight(s.cfg.GatewayBasePath, "/")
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
		MaxIdleConnsPerHost:   upstreamMaxIdleConnsPerHost,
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
