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

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/version"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

const gatewayVersionHeader = "X-Emby-Auth-Gateway-Version"

type Server struct {
	cfg                  Config
	upstream             UpstreamStore
	auth                 AuthStore
	policy               PolicyStore
	personal             PersonalStore
	audits               AuditStore
	client               *http.Client
	proxyClient          *http.Client
	anonymousImageClient *http.Client
	emitter              *observe.Emitter
	meter                TrafficMeter
	logins               *loginFailureLimiter
	upstreamAuth         *upstreamAuthenticator
	upgradeChecks        upgradeProbeCache
	upgrades             upgradeRegistry
	playbackGuards       *playbackGuardTracker
	negativeCursors      negativeScanCursors
	nextUpEpisodes       nextUpEpisodeCache
	mediaDeadlineWarning atomic.Bool
	mediaGate            mediaCopyGate
	mediaBuffer          *mediaBuffer
	mediaBufferLive      *telemetry.MediaBufferLiveRegistry
	mediaBufferLiveMu    sync.Mutex
	mediaBufferHooks     *mediaBufferServerHooks
	anonymousImages      anonymousImageNamespaceState
	anonymousImageNow    func() time.Time
	anonymousImageSlots  chan struct{}
	anonymousImageQueue  chan struct{}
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
	return &Server{cfg: cfg, upstream: store, auth: store, policy: store, personal: store, audits: store, client: client, proxyClient: proxyClient, anonymousImageClient: newAnonymousImageClient(proxyClient), emitter: cfg.Emitter, meter: cfg.Meter, upstreamAuth: newUpstreamAuthenticator(store, client), logins: newLoginFailureLimiter(time.Now), playbackGuards: newPlaybackGuardTracker(), mediaBuffer: configuredMediaBuffer(cfg.MediaBuffer), mediaBufferLive: cfg.MediaBufferLive, anonymousImageNow: time.Now, anonymousImageSlots: make(chan struct{}, anonymousImageConcurrency), anonymousImageQueue: make(chan struct{}, 2*anonymousImageConcurrency)}
}

// Close cancels upgrades and joins detached upstream authentication cleanup.
func (s *Server) Close() error {
	s.upgrades.closeAll()
	s.upstreamAuth.close()
	if s.cfg.HTTPClient == nil {
		s.client.CloseIdleConnections()
		s.proxyClient.CloseIdleConnections()
	}
	return nil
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
func (s *Server) noteSession(session *domain.Session) {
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
	if _, ok := validateEscapedRequestPath(r.URL.EscapedPath()); !ok {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	route, ok := s.resolveProxyRoute(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ex := s.newProxyExchange(w, r, route)
	// Credential-accepting routes reject malformed query encoding before any
	// store operation (path policy, session, audit, etc.).
	if !route.public {
		if route.anonymousImage {
			w.Header().Set("Cache-Control", "no-store")
		}
		if err := validateRawQuery(r.URL.RawQuery); err != nil {
			writeCredentialQueryError(w, err)
			return
		}
	}
	if !s.pathPolicyAllows(ex) {
		return
	}
	if route.stage == routeStagePreProxy {
		route.handle(s, ex)
		return
	}
	s.handleProxy(ex)
}

func (s *Server) handleProxy(ex *proxyExchange) {
	w, r, rel := ex.w, ex.r, ex.route.rel
	resourceKind := ex.route.cookieRoute
	var originalCacheHeaders http.Header
	if resourceKind != resourceRouteNone {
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
		gatewayToken, _, cookieAuthenticated = resourceCookieToken(r, resourceKind)
	}
	webSocketUpgrade := ex.isWebSocketUpgrade()
	if webSocketUpgrade && gatewayToken != "" {
		ctx, release := s.upgrades.register(r.Context(), HashToken(gatewayToken))
		defer release()
		r = r.WithContext(ctx)
		ex.r = r
	}
	session, status := s.activeSession(w, r, gatewayToken)
	if webSocketUpgrade && r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
	if status != http.StatusOK {
		return
	}
	if webSocketUpgrade && !session.ExpiresAt.IsZero() {
		ctx, cancel := context.WithDeadline(r.Context(), session.ExpiresAt)
		defer cancel()
		r = r.WithContext(ctx)
		ex.r = r
	}
	ex.session, ex.clientToken, ex.cookieAuthenticated = session, gatewayToken, cookieAuthenticated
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
	if ex.route.stage == routeStagePreUser && ex.route.handle(s, ex) {
		return
	}
	if len(ex.route.segments) >= 4 && ex.route.userID != "" && ex.route.userID != session.SyntheticUserID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if ex.route.stage == routeStagePersonal && ex.route.handle(s, ex) {
		return
	}
	isPlaybackInfo := ex.isPlaybackInfo()
	if isPlaybackInfo && (s.cfg.Transcoder != nil || s.isSubtitleWebRequest(r, session)) {
		ex.playbackOptions = loadPlaybackOptions(r)
		if r.Context().Err() != nil {
			panic(http.ErrAbortHandler)
		}
	}
	guardKey := playbackGuardKey{GatewayTokenHash: session.GatewayTokenHash, ItemID: ex.route.itemID}
	guardGeneration := uint64(0)
	if isPlaybackInfo {
		guardGeneration = s.playbackGuards.snapshot(guardKey)
	}
	if r.Method == http.MethodGet && queryHasPersonalFilter(r.URL.Query()) && !isClearlyNonItemEndpoint(ex.route.segments) {
		http.Error(w, "unsupported personal filter path", http.StatusBadRequest)
		return
	}
	ex.mediaGeneration = s.mediaGate.generation.Load()
	runtime, err := s.upstreamAuth.Ensure(r.Context())
	if err != nil {
		if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
			panic(http.ErrAbortHandler)
		}
		s.emitAuthUnavailable(session)
		ex.audit(r.Context(), "backend_auth_failure", "backend authentication failed", http.StatusBadGateway)
		http.Error(w, "backend authentication failed", http.StatusBadGateway)
		return
	}
	upstream, err := s.selectUpstreamSnapshot(r.Context(), runtime, r.Method, rel, webSocketUpgrade)
	if err != nil {
		http.Error(w, "backend authentication failed", http.StatusBadGateway)
		return
	}
	ex.setUpstream(upstream)
	if webSocketUpgrade {
		upstream = s.prepareBackendUpgrade(r.Context(), ex)
		if upstream.token != ex.upstream.token {
			ex.r = r.WithContext(withRedirectCredentialTokens(r.Context(), ex.upstream.token))
		}
		ex.setUpstream(upstream)
	}
	proxyURL, err := ex.proxyURL(upstream)
	if err != nil {
		if errors.Is(err, errMalformedQuery) || errors.Is(err, errCredentialConflict) || errors.Is(err, errCredentialStore) {
			writeCredentialQueryError(w, err)
			return
		}
		ex.audit(r.Context(), "proxy_backend_unavailable", "backend url unavailable", http.StatusBadGateway)
		http.Error(w, "bad backend url", http.StatusBadGateway)
		return
	}
	if webSocketUpgrade {
		s.handleUpgradeProxy(ex, proxyURL)
		return
	}
	body, rawBody, replayable, err := ex.rewriteRequestBody()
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
				reboundURL, err := ex.proxyURL(up)
				if err != nil {
					return nil, fmt.Errorf("%w: %w", errUpstreamURL, err)
				}
				target = reboundURL
			}
			if retry {
				ex.setUpstream(up)
				reqBody = nil
				if rawBody != nil {
					reqBody = ex.rewriter().rewriteRequestBodyData(r.Header.Get("Content-Type"), ex.route, rawBody)
				}
			}
			ctx := s.withRedirectPathPolicy(r.Context(), up.baseURL)
			return s.newUpstreamRequest(withRedirectCredentialTokens(ctx, gatewayToken, up.token), r.Method, target, reqBody, inbound, nil, up)
		},
		noRetry: func(resp *http.Response) bool {
			denied = isPlaybackInfo && isConcurrentPlaybackDenial(resp)
			return denied || !replayable
		},
		audit: ex.refreshAudit("after unauthorized response", ""),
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
			s.writePathPolicyFailure(ex, policyErr)
			return
		}
		s.writeUpstreamCallError(ex, err)
	}
	result, err := s.doUpstreamWithRefresh(r.Context(), upstream, call)
	if err != nil {
		writeCallError(err)
		return
	}
	resp, upstream := result.resp, result.upstream
	ex.setUpstream(upstream)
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
		ex.setUpstream(upstream)
		defer resp.Body.Close()
		kind = classifyProxyResponse(r, rel, resp)
	}
	if denied {
		if resourceKind == resourceRouteNone {
			applyPersonalizedCachePolicy(headers, resourceRouteNone)
		}
		s.writeConcurrentPlaybackDenied(ex, guardKey)
		return
	}
	if resp.StatusCode == http.StatusForbidden {
		fallback, fallbackErr := s.tryDownloadDirectStreamFallback(ex)
		if fallbackErr == nil {
			_ = resp.Body.Close()
			resp, ex.upstream = fallback.resp, fallback.upstream
			defer resp.Body.Close()
			kind = classifyProxyResponse(r, rel, resp)
		}
		var policyErr *pathPolicyFailure
		switch {
		case classifyProxyFailure(r.Context(), fallbackErr) == proxyFailureCanceled:
			s.handlePreHeaderProxyFailure(ex, fallbackErr, proxyFailureDetails{})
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
		s.writeProxyReadFailure(ex, io.ErrUnexpectedEOF, time.Now(), resp.StatusCode)
		return
	}
	if isPlaybackInfo && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		s.playbackGuards.clearIfGeneration(guardKey, guardGeneration)
	}

	s.writeProxyResponse(ex, resp, kind)
}

// writeUpstreamCallError answers a proxied request whose upstream call failed
// before any response.
func (s *Server) writeUpstreamCallError(ex *proxyExchange, err error) {
	if ex.route.cookieRoute == resourceRouteNone {
		applyPersonalizedCachePolicy(ex.w.Header(), resourceRouteNone)
	}
	var attemptErr *upstreamAttemptError
	switch {
	case errors.As(err, &attemptErr):
		s.handlePreHeaderProxyFailure(ex, attemptErr.err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: attemptErr.elapsed, UpstreamStatus: attemptErr.status})
	case errors.Is(err, errUpstreamURL):
		ex.audit(ex.r.Context(), "proxy_backend_unavailable", "backend url unavailable", http.StatusBadGateway)
		http.Error(ex.w, "bad backend url", http.StatusBadGateway)
	default:
		http.Error(ex.w, "bad proxy request", http.StatusInternalServerError)
	}
}

// errUpstreamURL marks a retry whose upstream URL could not be built.
var errUpstreamURL = errors.New("backend url unavailable")

func (s *Server) handleUpgradeProxy(ex *proxyExchange, proxyURL *url.URL) {
	started := time.Now()
	r := ex.r.WithContext(withRedirectCredentialTokens(ex.r.Context(), ex.clientToken, ex.upstream.token))
	trackedWriter := &upgradeResponseWriter{ResponseWriter: ex.w, ctx: r.Context()}
	proxy := &httputil.ReverseProxy{
		Transport: &upgradeRetryTransport{base: s.proxyClient.Transport, ex: ex},
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL = proxyURL
			req.Out.Host = proxyURL.Host
			s.rewriteRequestHeaders(req.Out.Header, ex.upstream)
			req.Out.Header.Del("Sec-WebSocket-Extensions")
		},
		ModifyResponse: func(resp *http.Response) error {
			return ex.prepareUpgradeResponse(resp, credentialTokensFromContext(r.Context()))
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) {
			if trackedWriter.finalResponse.Load() || trackedWriter.hijacked.Load() {
				return
			}
			// Some origins close the connection or return 403 on expiry. Check
			// again on reconnect without treating that response as a shared 401.
			s.upgradeChecks.invalidate(ex.upstream)
			s.handlePreHeaderProxyFailure(ex, err, proxyFailureDetails{Event: "proxy_backend_unavailable", AuditMessage: "backend unavailable", ClientBody: "backend unavailable", FallbackKind: "upstream_request_error", Duration: time.Since(started)})
		},
	}
	proxy.ServeHTTP(trackedWriter, r)
	if trackedWriter.stopDeadline != nil {
		trackedWriter.stopDeadline()
	}
}

// prepareBackendUpgrade is best-effort: a failed validity probe must not block
// a usable websocket handshake.
func (s *Server) prepareBackendUpgrade(ctx context.Context, ex *proxyExchange) upstreamRequestSnapshot {
	upstream, _, _ := s.refreshAndAudit(ctx, ex.upstream, upgradePreflight, ex.refreshAudit("before upgrade", ""))
	return upstream
}

type authCheck uint8

const (
	httpUnauthorized authCheck = iota
	upgradeUnauthorized
	upgradePreflight
)

// checkUpstreamAuth confirms that a route-specific 401 reflects shared
// source credentials before rotating them. Probe failures deliberately leave
// the original response in place, since they do not establish global expiry.
//
// For an upgrade, the handshake validates any replacement token. When the
// request was routed to a non-default endpoint (e.g. a WS-only CDN that may
// 401 REST paths such as /System/Info), the default endpoint is probed first:
// only its 401 justifies rotating the shared token for everyone.
func (s *Server) checkUpstreamAuth(ctx context.Context, upstream upstreamRequestSnapshot, check authCheck) (upstreamRequestSnapshot, bool, error) {
	validateViaHandshake := check != httpUnauthorized
	runtime, err := s.upstream.LoadDefaultUpstreamRuntime(ctx)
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
	defaultURL := runtime.Endpoints.Default().BaseURL
	var status int
	if check == upgradePreflight {
		status, err = s.upgradeChecks.probe(ctx, defaultURL, current, s.probeUpstreamAuth)
	} else {
		s.upgradeChecks.invalidate(current)
		status, err = s.probeUpstreamAuth(ctx, defaultURL, current)
	}
	if err != nil || status != http.StatusUnauthorized {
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
		status, err := s.probeUpstreamAuth(ctx, refreshed.baseURL, refreshed)
		if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
			return upstream, false, err
		}
	}
	return refreshed, true, nil
}

// probeUpstreamAuth checks credentials on the chosen endpoint without cookies
// or redirects. The caller decides which response establishes the auth state.
func (s *Server) probeUpstreamAuth(ctx context.Context, baseURL string, upstream upstreamRequestSnapshot) (int, error) {
	u, err := backendURL(baseURL, "/System/Info")
	if err != nil {
		return 0, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, upstreamAuthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	s.rewriteRequestHeaders(req.Header, upstream)
	resp, err := s.upstreamAuth.client.Do(req)
	wrapResponseBodyOnce(resp)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

type pathPolicyFailure struct {
	decision pathpolicy.Decision
	err      error
}

func (e *pathPolicyFailure) Error() string { return "path policy blocked request" }
func (e *pathPolicyFailure) Unwrap() error { return e.err }

func (s *Server) checkPathPolicy(ctx context.Context, method, rel string) *pathPolicyFailure {
	decision, err := s.policy.CheckPathPolicy(ctx, method, rel)
	if err != nil || !decision.Allowed {
		return &pathPolicyFailure{decision: decision, err: err}
	}
	return nil
}

func (s *Server) pathPolicyAllows(ex *proxyExchange) bool {
	if failure := s.checkPathPolicy(ex.r.Context(), ex.r.Method, ex.route.rel); failure != nil {
		s.writePathPolicyFailure(ex, failure)
		return false
	}
	return true
}

func (s *Server) writePathPolicyFailure(ex *proxyExchange, failure *pathPolicyFailure) {
	ctx := ex.r.Context()
	if failure.err != nil {
		ex.audit(ctx, "path_policy_error", "path policy check failed", http.StatusInternalServerError)
		http.Error(ex.w, "path policy unavailable", http.StatusInternalServerError)
		return
	}
	message := "path policy denied request"
	if decision := failure.decision; decision.PolicyID != "" || decision.Reason != "" {
		message = fmt.Sprintf("path policy denied request: policy=%s reason=%s", decision.PolicyID, decision.Reason)
	}
	ex.audit(ctx, "path_denied", message, http.StatusForbidden)
	ex.w.Header().Set("Cache-Control", "no-store")
	http.Error(ex.w, "forbidden", http.StatusForbidden)
}

func validateEscapedRequestPath(raw string) (string, bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' || raw[i] == 0 {
			return "", false
		}
		if raw[i] == '%' {
			if i+2 >= len(raw) || !pathHex(raw[i+1]) || !pathHex(raw[i+2]) {
				return "", false
			}
			v := strings.ToLower(raw[i+1 : i+3])
			if v == "2f" || v == "5c" || v == "00" {
				return "", false
			}
			i += 2
		}
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.ContainsAny(decoded, "\\\x00") {
		return "", false
	}
	segments := strings.Split(decoded, "/")
	for i, segment := range segments {
		if segment == "." || segment == ".." {
			return "", false
		}
		if segment == "" && i != 0 && i != len(segments)-1 {
			return "", false
		}
	}
	return decoded, true
}

func pathHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// selectUpstreamSnapshot projects the runtime onto the endpoint chosen for
// this request: WebSocket Upgrades and method/path rules may select a
// non-default endpoint; anything else falls back to the default endpoint.
// A rule whose target endpoint is unavailable falls back to the default
// endpoint so a stale/misconfigured rule can never break proxying.
func (s *Server) selectUpstreamSnapshot(ctx context.Context, runtime *domain.UpstreamRuntime, method, rel string, webSocket bool) (upstreamRequestSnapshot, error) {
	rules, err := s.policy.ListRouteRules(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, err
	}
	transport := routepolicy.TransportHTTP
	if webSocket {
		transport = routepolicy.TransportWebSocket
	}
	return upstreamRequestSnapshotForRoute(runtime, rules, method, rel, transport)
}

// upstreamRequestSnapshotForRoute applies the pure routing rule to rules. A
// stale rule whose endpoint is disabled or missing falls back to the default
// endpoint. The projection and the request path share it so they cannot drift.
func upstreamRequestSnapshotForRoute(runtime *domain.UpstreamRuntime, rules []routepolicy.Rule, method, rel, transport string) (upstreamRequestSnapshot, error) {
	endpointKey := ""
	if runtime != nil && len(rules) > 0 {
		endpointKey = routepolicy.Select(rules, routepolicy.Request{Method: method, Path: rel, Transport: transport})
		if endpointKey != "" && runtime.Endpoints.EnabledByKey(endpointKey) == nil {
			endpointKey = ""
		}
	}
	return upstreamRequestSnapshotFromRuntimeEndpoint(runtime, endpointKey)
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

func backendAuthHeader(identity domain.BackendClientIdentity, userID, token string) domain.AuthHeader {
	identity = identity.WithDefaults()
	return domain.AuthHeader{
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

// backendURL joins a configured upstream base URL and an escaped relative path
// as URL components, preserving base escaping, escaped relative segments, and
// meaningful trailing slashes without letting relative segments escape base.
func backendURL(base, escapedRel string) (*url.URL, error) {
	if strings.TrimSpace(base) == "" {
		return nil, errors.New("empty backend base url")
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if baseURL.Opaque != "" {
		return nil, errors.New("opaque backend base url")
	}
	if baseURL.Path == "" {
		baseURL.Path = "/"
	}
	if escapedRel == "" {
		return baseURL, nil
	}
	if _, err := url.PathUnescape(escapedRel); err != nil {
		return nil, err
	}
	trailingSlash := strings.HasSuffix(escapedRel, "/")
	cleaned := path.Clean("/" + escapedRel)
	if trailingSlash && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	baseURL.RawPath = strings.TrimRight(baseURL.EscapedPath(), "/") + cleaned
	baseURL.Path, err = url.PathUnescape(baseURL.RawPath)
	return baseURL, err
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
