// Package adminapi implements the /admin/api/v1 control plane HTTP API.
package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/version"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

const (
	ctxSessionKey = "adminSession"
	apiPrefix     = "/admin/api/v1"
)

// Config configures the admin API.
type Config struct {
	App                core.App
	Sessions           *adminauth.Store
	Query              *adminquery.Querier
	Telemetry          *telemetry.Registry // optional
	Media              *adminmedia.Service
	MatchMediaIdentity func(stored, itemType, name, seriesID string) bool
	MediaLimit         *adminauth.RateLimiter
	ImageLimit         *adminauth.RateLimiter
	// MediaBufferEnabled reports whether media buffering is configured and
	// expected. False is the intentional disabled mode; true requires a
	// usable telemetry provider for the media-buffer routes.
	MediaBufferEnabled func() bool
	// AcquireReconfigure is the reconfigure exclusion gate (required). It is
	// used for the non-forced preflight and again around the stored-configuration
	// swap after the probe. force=false refuses active media immediately.
	// force=true interrupts copies and waits for cleanup within the request and
	// time bounds. Release reports whether the swap committed.
	AcquireReconfigure func(ctx context.Context, force bool) (release func(swapped bool), err error)
	StartedAt          time.Time
	BootID             string
	LoginLimit         *adminauth.RateLimiter
	APILimit           *adminauth.RateLimiter
	// History serves persisted admin history; nil disables the history routes.
	History HistoryReader
	// HistoryStatus reports the history recorder; optional.
	HistoryStatus func() history.Status
}

// Server is the admin API handler set.
type Server struct {
	cfg  Config
	live liveHub
}

// New creates an admin API server.
func New(cfg Config) (*Server, error) {
	if cfg.App == nil {
		return nil, errors.New("adminapi: app is required")
	}
	if cfg.AcquireReconfigure == nil {
		return nil, errors.New("adminapi: reconfigure gate is required")
	}
	if cfg.Sessions == nil {
		cfg.Sessions = adminauth.NewStore(adminauth.DefaultMaxSessions)
	}
	if cfg.Query == nil {
		cfg.Query = adminquery.New(cfg.App, adminquery.DefaultConcurrency)
	}
	if cfg.LoginLimit == nil {
		cfg.LoginLimit = adminauth.NewRateLimiter(20, time.Minute)
	}
	if cfg.APILimit == nil {
		cfg.APILimit = adminauth.NewRateLimiter(600, time.Minute)
	}
	if cfg.MediaLimit == nil {
		cfg.MediaLimit = adminauth.NewRateLimiter(240, time.Minute)
	}
	if cfg.ImageLimit == nil {
		cfg.ImageLimit = adminauth.NewRateLimiter(600, time.Minute)
	}
	if cfg.StartedAt.IsZero() {
		cfg.StartedAt = time.Now().UTC()
	}
	return &Server{cfg: cfg}, nil
}

// Mount registers routes under /admin/api/v1 on the PocketBase router.
func (s *Server) Mount(r *router.Router[*core.RequestEvent]) {
	if r == nil || s == nil {
		return
	}
	s.cfg.App.OnRecordAuthRequest(core.CollectionNameSuperusers).Bind(&hook.Handler[*core.RecordAuthRequestEvent]{
		Id:   "gatewayAdminCredentialAuth",
		Func: markCredentialAuth,
	})
	g := r.Group(apiPrefix)
	g.BindFunc(errorEnvelope, s.securityHeaders, requireSuperuserIP)
	// Unbind global CORS so we never emit Access-Control-Allow-Origin: *.
	g.Unbind(apis.DefaultCorsMiddlewareId)

	// Session create is unauthenticated (exchanges PB JWT).
	g.POST("/session", s.handleSessionCreate)
	g.POST("/session/logout", s.handleSessionLogout)
	g.GET("/session", s.withAuth(s.handleSessionGet))
	g.POST("/session/reauth", s.withAuthWrite(s.handleSessionReauth))

	g.GET("/live", s.withAuth(s.handleLive))
	g.GET("/history/metrics", s.withAuth(s.handleHistoryMetrics))
	g.GET("/history/summary", s.withAuth(s.handleHistorySummary))
	g.GET("/history/playbacks", s.withAuth(s.handleHistoryPlaybacks))
	g.GET("/history/playbacks/{id}", s.withAuth(s.handleHistoryPlayback))
	g.GET("/history/streams", s.withAuth(s.handleHistoryStreams))
	g.GET("/history/status", s.withAuth(s.handleHistoryStatus))
	g.GET("/users", s.withAuth(s.handleListUsers))
	g.GET("/users/{id}", s.withAuth(s.handleGetUser))
	g.GET("/users/{id}/media", s.withAuth(s.handleUserMedia))
	// Metadata and image bursts have their own budgets but the same session
	// validation, revocation and expiry as every other route.
	g.GET("/media/items", s.withAuthLimited(s.cfg.MediaLimit, s.handleMediaItems))
	g.GET("/media/items/{id}", s.withAuthLimited(s.cfg.MediaLimit, s.handleMediaItem))
	g.GET("/media/items/{id}/images/{type}", s.withAuthLimited(s.cfg.ImageLimit, s.handleMediaImage))
	g.GET("/sessions", s.withAuth(s.handleListSessions))
	g.GET("/media-buffer/streams", s.withAuth(s.handleMediaBufferStreams))
	g.GET("/media-buffer/streams/{stream_id}", s.withAuth(s.handleMediaBufferStreamDetail))
	g.GET("/transcoding/jobs", s.withAuth(s.handleTranscodingJobs))
	g.GET("/transcoding/jobs/{job_id}", s.withAuth(s.handleTranscodingJob))
	g.GET("/transcoding/recent", s.withAuth(s.handleTranscodingRecent))
	g.GET("/subtitles", s.withAuth(s.handleSubtitles))
	g.GET("/audit", s.withAuth(s.handleAudit))
	g.GET("/audit/{id}", s.withAuth(s.handleAuditDetail))
	g.GET("/system", s.withAuth(s.handleSystem))
	g.GET("/path-policies", s.withAuth(s.handleListPolicies))
	g.GET("/path-policies/preview", s.withAuth(s.handlePreviewPolicy))
	g.GET("/upstream", s.withAuth(s.handleGetUpstream))
	g.GET("/upstream/endpoints", s.withAuth(s.handleListEndpoints))
	g.POST("/upstream/endpoints", s.withAuthWrite(s.handleCreateEndpoint))
	g.PUT("/upstream/endpoints/{id}", s.withAuthWrite(s.handleUpdateEndpoint))
	g.DELETE("/upstream/endpoints/{id}", s.withAuthWrite(s.handleDeleteEndpoint))
	g.POST("/upstream/endpoints/{id}/probe-ws", s.withAuthWrite(s.handleProbeEndpointWebSocket))

	g.GET("/route-rules", s.withAuth(s.handleListRouteRules))
	g.GET("/route-rules/preview", s.withAuth(s.handlePreviewRouteRule))
	g.POST("/route-rules", s.withAuthWrite(s.handleCreateRouteRule))
	g.PUT("/route-rules/{id}", s.withAuthWrite(s.handleUpdateRouteRule))
	g.DELETE("/route-rules/{id}", s.withAuthWrite(s.handleDeleteRouteRule))

	g.POST("/users", s.withAuthWrite(s.handleCreateUser))
	g.POST("/users/{id}/enable", s.withAuthWrite(s.handleEnableUser))
	g.POST("/users/{id}/disable", s.withAuthWrite(s.handleDisableUser))
	g.POST("/users/{id}/password", s.withAuthWrite(s.handleResetPassword))
	g.POST("/users/{id}/sessions/revoke-all", s.withAuthWrite(s.handleRevokeUserSessions))
	g.POST("/sessions/{id}/revoke", s.withAuthWrite(s.handleRevokeSession))
	g.POST("/path-policies", s.withAuthWrite(s.handleCreatePolicy))
	g.PUT("/path-policies/{id}", s.withAuthWrite(s.handleUpdatePolicy))
	g.DELETE("/path-policies/{id}", s.withAuthWrite(s.handleDeletePolicy))
	g.POST("/path-policies/install-defaults", s.withAuthWrite(s.handleInstallDefaults))
	g.POST("/upstream/probe", s.withAuthWrite(s.handleUpstreamProbe))
	g.POST("/upstream/reconfigure", s.withAuthWrite(s.handleUpstreamReconfigure))
}

func (s *Server) securityHeaders(e *core.RequestEvent) error {
	h := e.Response.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	// Explicitly avoid CORS *.
	h.Del("Access-Control-Allow-Origin")
	h.Del("Access-Control-Allow-Credentials")
	return e.Next()
}

func requireSuperuserIP(e *core.RequestEvent) error {
	allowed := e.App.Settings().SuperuserIPs
	if len(allowed) == 0 {
		return e.Next()
	}
	if addr, err := netip.ParseAddr(e.RealIP()); err == nil {
		for _, entry := range allowed {
			if ip, err := netip.ParseAddr(entry); err == nil && ip == addr {
				return e.Next()
			}
			if subnet, err := netip.ParsePrefix(entry); err == nil && subnet.Contains(addr) {
				return e.Next()
			}
		}
	}
	return e.ForbiddenError("superuser IP is not allowed", nil)
}

func (s *Server) withAuth(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return s.withAuthLimited(s.cfg.APILimit, next)
}

// withAuthLimited validates the admin session, spends one request of the
// session's budget in limiter, keeps the session alive and runs next.
func (s *Server) withAuthLimited(limiter *adminauth.RateLimiter, next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		sess, err := s.loadSession(e)
		if err != nil {
			return err
		}
		if !limiter.Allow("sess:" + sess.ID) {
			return e.TooManyRequestsError("rate limit exceeded", nil)
		}
		if _, err := s.cfg.Sessions.Touch(sess.ID); err != nil {
			return e.UnauthorizedError("session expired", nil)
		}
		e.Set(ctxSessionKey, sess)
		return next(e)
	}
}

func (s *Server) withAuthWrite(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return s.withAuth(func(e *core.RequestEvent) error {
		if _, err := s.requireOrigin(e); err != nil {
			return err
		}
		sess := sessionFromEvent(e)
		csrf := e.Request.Header.Get(adminauth.CSRFHeader)
		if err := s.cfg.Sessions.ValidateCSRF(sess.ID, csrf); err != nil {
			return e.ForbiddenError("csrf validation failed", nil)
		}
		return next(e)
	})
}

func (s *Server) loadSession(e *core.RequestEvent) (*adminauth.Session, error) {
	id := adminauth.ReadSessionID(e.Request)
	if id == "" {
		return nil, e.UnauthorizedError("missing admin session", nil)
	}
	sess, err := s.cfg.Sessions.Get(id)
	if err != nil {
		return nil, e.UnauthorizedError("invalid admin session", nil)
	}
	record, err := findSuperuserToken(e, sess.Token)
	if err != nil {
		if errors.Is(err, errInvalidSuperuserToken) {
			s.cfg.Sessions.Delete(id)
		}
		return nil, err
	}
	e.Auth = record
	return sess, nil
}

var errInvalidSuperuserToken = router.NewUnauthorizedError("invalid superuser token", nil)

// findSuperuserToken separates PocketBase's record lookup from JWT validation
// so database failures do not invalidate otherwise usable sessions.
func findSuperuserToken(e *core.RequestEvent, token string) (*core.Record, error) {
	if err := e.Request.Context().Err(); err != nil {
		return nil, err
	}
	claims, err := security.ParseUnverifiedJWT(token)
	id, _ := claims[core.TokenClaimId].(string)
	collectionID, _ := claims[core.TokenClaimCollectionId].(string)
	if err != nil || id == "" || collectionID == "" || claims[core.TokenClaimType] != core.TokenTypeAuth {
		return nil, errInvalidSuperuserToken
	}
	// Authentication also runs before the first bounded read and during SSE
	// revalidation. Limit the lookup without shortening the stream lifetime.
	ctx, cancel := context.WithTimeout(e.Request.Context(), adminquery.QueryTimeout)
	defer cancel()
	record, err := e.App.FindRecordById(core.CollectionNameSuperusers, id, func(q *dbx.SelectQuery) error {
		q.WithContext(ctx)
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errInvalidSuperuserToken
	}
	if err != nil {
		return nil, router.NewApiError(http.StatusServiceUnavailable, "superuser authentication unavailable", err)
	}
	if record == nil || !record.IsSuperuser() || collectionID != record.Collection().Id {
		return nil, errInvalidSuperuserToken
	}
	if _, err := security.ParseJWT(token, record.TokenKey()+record.Collection().AuthToken.Secret); err != nil {
		return nil, errInvalidSuperuserToken
	}
	return record, nil
}

func sessionFromEvent(e *core.RequestEvent) *adminauth.Session {
	v := e.Get(ctxSessionKey)
	if v == nil {
		return nil
	}
	sess, _ := v.(*adminauth.Session)
	return sess
}

// requireOrigin enforces same-origin CSRF for writes and session create:
// Origin must equal the current request origin (scheme://Host), or when Origin
// is absent Sec-Fetch-Site must be same-origin.
func (s *Server) requireOrigin(e *core.RequestEvent) (bool, error) {
	settings := e.App.Settings()
	expected := webcontext.RequestOrigin(e.Request, settings != nil && len(settings.TrustedProxy.Headers) > 0)
	if expected.Host == "" {
		return false, e.ForbiddenError("origin required", nil)
	}
	req := e.Request
	origin := strings.TrimRight(strings.TrimSpace(req.Header.Get("Origin")), "/")
	if origin == "" {
		if site := req.Header.Get("Sec-Fetch-Site"); site == "same-origin" {
			return expected.Scheme == "https", nil
		}
		return false, e.ForbiddenError("origin required", nil)
	}
	if origin != expected.String() {
		return false, e.ForbiddenError("origin mismatch", nil)
	}
	return expected.Scheme == "https", nil
}

// --- session handlers ---

type sessionCreateBody struct {
	Token string `json:"token"`
}

func (s *Server) handleSessionCreate(e *core.RequestEvent) error {
	secure, err := s.requireOrigin(e)
	if err != nil {
		return err
	}
	if !s.cfg.LoginLimit.Allow(adminauth.IPRateKey(e.RealIP())) {
		return e.TooManyRequestsError("login rate limit exceeded", nil)
	}
	var body sessionCreateBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	token := strings.TrimSpace(body.Token)
	if token == "" {
		return e.BadRequestError("token is required", nil)
	}
	record, err := findSuperuserToken(e, token)
	if err != nil {
		return err
	}
	sess, err := s.cfg.Sessions.Create(token, adminauth.Claims{
		SuperuserID: record.Id,
		Email:       record.Email(),
	})
	if err != nil {
		if errors.Is(err, adminauth.ErrSessionFull) {
			return e.TooManyRequestsError("admin session capacity full", nil)
		}
		return e.InternalServerError("failed to create session", err)
	}
	adminauth.SetSessionCookie(e.Response, secure, sess.ID, int(adminauth.AbsoluteTTL.Seconds()))
	return e.JSON(http.StatusOK, map[string]any{
		"csrf":         sess.CSRF,
		"superuser_id": sess.SuperuserID,
		"email":        sess.Email,
		"created":      sess.Created,
		"expires_at":   sess.PublicView().ExpiresAt,
	})
}

func (s *Server) handleSessionGet(e *core.RequestEvent) error {
	sess := sessionFromEvent(e)
	if sess == nil {
		return e.UnauthorizedError("not authenticated", nil)
	}
	return e.JSON(http.StatusOK, sess.PublicView())
}

func (s *Server) handleSessionLogout(e *core.RequestEvent) error {
	// Same-origin only, so a cross-site POST cannot clear the cookie. Past
	// that, logout is best-effort: clear the cookie even without a session.
	secure, err := s.requireOrigin(e)
	if err != nil {
		return err
	}
	id := adminauth.ReadSessionID(e.Request)
	if id != "" {
		s.cfg.Sessions.Delete(id)
	}
	adminauth.ClearSessionCookie(e.Response, secure)
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

const credentialAuthTimeClaim = "eag_auth_time"

// reauthTokenMaxAge is how old a superuser token may be and still count as
// proof of a recent password (or OTP) entry.
const reauthTokenMaxAge = 2 * time.Minute

// markCredentialAuth records credential provenance on tokens issued by PocketBase.
func markCredentialAuth(e *core.RecordAuthRequestEvent) error {
	if e.AuthMethod != core.MFAMethodPassword && e.AuthMethod != core.MFAMethodOTP {
		return e.Next()
	}
	key := e.Record.TokenKey() + e.Record.Collection().AuthToken.Secret
	claims, err := security.ParseJWT(e.Token, key)
	if err != nil {
		return e.InternalServerError("failed to validate superuser auth token", err)
	}
	claims[credentialAuthTimeClaim] = time.Now().Unix()
	e.Token, err = security.NewJWT(claims, key, 0)
	if err != nil {
		return e.InternalServerError("failed to sign superuser auth token", err)
	}
	return e.Next()
}

// reauthTokenFresh checks the credential sign-in time on an already validated JWT.
func reauthTokenFresh(token string, now time.Time) bool {
	claims, err := security.ParseUnverifiedJWT(token)
	if err != nil {
		return false
	}
	if refreshable, _ := claims[core.TokenClaimRefreshable].(bool); !refreshable {
		return false
	}
	authTime, ok := claims[credentialAuthTimeClaim].(float64)
	age := now.Sub(time.Unix(int64(authTime), 0))
	return ok && age >= 0 && age <= reauthTokenMaxAge
}

// handleSessionReauth exchanges a freshly issued superuser token for a
// single-use reauth ticket. The token is swapped into the current session in
// place: the session id, cookie and CSRF token stay the same, so /live and
// requests already in flight keep working.
func (s *Server) handleSessionReauth(e *core.RequestEvent) error {
	sess := sessionFromEvent(e)
	var body sessionCreateBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	token := strings.TrimSpace(body.Token)
	if token == "" {
		return e.BadRequestError("token is required", nil)
	}
	record, err := findSuperuserToken(e, token)
	if err != nil {
		return err
	}
	if record.Id != sess.SuperuserID {
		return e.ForbiddenError("token does not match session superuser", nil)
	}
	if !reauthTokenFresh(token, time.Now()) {
		return e.ForbiddenError("recent password or OTP sign-in required", nil)
	}
	refreshed, err := s.cfg.Sessions.Refresh(sess.ID, token)
	if err != nil {
		return e.UnauthorizedError("session expired", err)
	}
	ticket, exp, err := s.cfg.Sessions.IssueReauth(refreshed.ID)
	if err != nil {
		return e.InternalServerError("failed to issue reauth ticket", err)
	}
	return e.JSON(http.StatusOK, map[string]any{
		"reauth_ticket": ticket,
		"expires_at":    exp,
		"csrf":          refreshed.CSRF,
		"superuser_id":  refreshed.SuperuserID,
		"email":         refreshed.Email,
	})
}

// --- read handlers ---

func (s *Server) handleListUsers(e *core.RequestEvent) error {
	q := e.Request.URL.Query()
	limit, err := limitParam(e)
	if err != nil {
		return badRequest("invalid_request", "limit must be a positive integer")
	}
	page, err := s.cfg.Query.ListUsersPage(e.Request.Context(), adminquery.UserListFilter{
		Limit: limit, Cursor: q.Get("cursor"), Query: q.Get("q"),
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleGetUser(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	user, err := s.cfg.Query.GetUser(e.Request.Context(), id)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, user)
}

func (s *Server) handleListSessions(e *core.RequestEvent) error {
	q := e.Request.URL.Query()
	limit, err := limitParam(e)
	if err != nil {
		return badRequest("invalid_request", "limit must be a positive integer")
	}
	filter := adminquery.SessionListFilter{Limit: limit, Cursor: q.Get("cursor"), UserID: q.Get("user_id")}
	if raw := q.Get("active"); raw != "" {
		active, err := strconv.ParseBool(raw)
		if err != nil {
			return badRequest("invalid_request", "active must be true or false")
		}
		filter.Active = &active
	}
	page, err := s.cfg.Query.ListSessionsPage(e.Request.Context(), filter)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) activeTransfers() []adminTransfer {
	var items []telemetry.Transfer
	if s.cfg.Telemetry != nil {
		items = s.cfg.Telemetry.ActiveTransfers()
	}
	if items == nil {
		items = []telemetry.Transfer{}
	}
	// ActiveTransfers and the live registry are copied independently.  Validate
	// direct linkage only after both source snapshots have released their locks.
	if s.cfg.Telemetry != nil {
		boot := s.cfg.Telemetry.BootID()
		for i := range items {
			ref := items[i].MediaBuffer
			if ref == nil || ref.BootID != boot {
				items[i].MediaBuffer = nil
				continue
			}
			if _, ok := s.cfg.Telemetry.MediaBufferStreamDetail(ref.StreamID); !ok {
				items[i].MediaBuffer = nil
			}
		}
	}
	responseItems := make([]adminTransfer, len(items))
	for i := range items {
		responseItems[i] = newAdminTransfer(items[i])
	}
	return responseItems
}

func (s *Server) handleAudit(e *core.RequestEvent) error {
	q := e.Request.URL.Query()
	now := time.Now().UTC()
	from, to := now.Add(-time.Hour), now
	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return e.BadRequestError("invalid from", err)
		}
		from = t.UTC()
	}
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return e.BadRequestError("invalid to", err)
		}
		to = t.UTC()
	}
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return e.BadRequestError("invalid limit", err)
		}
		limit = n
	}
	page, err := s.cfg.Query.ListAuditPage(e.Request.Context(), adminquery.AuditFilter{
		From: from, To: to, Limit: limit, Cursor: q.Get("cursor"), View: q.Get("view"),
		Event: q.Get("event"), ErrorKind: q.Get("error_kind"), Direction: q.Get("direction"), UserID: q.Get("user_id"),
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, page)
}

func (s *Server) handleSystem(e *core.RequestEvent) error {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	uptime := int64(time.Since(s.cfg.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	return e.JSON(http.StatusOK, map[string]any{
		"version":    version.Version,
		"boot_id":    s.cfg.BootID,
		"started_at": s.cfg.StartedAt.UTC(),
		"uptime_sec": uptime,
		"goroutines": runtime.NumGoroutine(),
		"heap_bytes": ms.HeapAlloc,
		"go_version": runtime.Version(),
	})
}

func (s *Server) handleListPolicies(e *core.RequestEvent) error {
	items, err := s.cfg.Query.ListPolicies(e.Request.Context())
	if err != nil {
		return e.InternalServerError("list policies failed", err)
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handlePreviewPolicy(e *core.RequestEvent) error {
	method := e.Request.URL.Query().Get("method")
	path := e.Request.URL.Query().Get("path")
	if method == "" || path == "" {
		return e.BadRequestError("method and path are required", nil)
	}
	dec, err := s.cfg.Query.PreviewPolicy(e.Request.Context(), method, path)
	if err != nil {
		return e.InternalServerError("preview failed", err)
	}
	return e.JSON(http.StatusOK, dec)
}

func (s *Server) handleGetUpstream(e *core.RequestEvent) error {
	up, err := s.cfg.Query.GetUpstream(e.Request.Context())
	if err != nil {
		return e.InternalServerError("get upstream failed", err)
	}
	return e.JSON(http.StatusOK, up)
}

// --- audit ---

// auditAdmin records a successful admin mutation into audit_logs.
// Message must be a short non-secret summary (no passwords/tokens).
// Returns an error when the audit row cannot be written; callers may still
// succeed the mutation but should surface the failure (log / audit_warning).
func (s *Server) auditAdmin(e *core.RequestEvent, event, message string) error {
	if e == nil || e.App == nil || e.Request == nil {
		return fmt.Errorf("audit context unavailable")
	}
	col, err := e.App.FindCollectionByNameOrId("audit_logs")
	if err != nil {
		logAuditFailure(e, event, err)
		return err
	}
	rec := core.NewRecord(col)
	rec.Set("event", event)
	rec.Set("message", message)
	rec.Set("remote_ip", e.RealIP())
	rec.Set("method", e.Request.Method)
	rec.Set("path", e.Request.URL.Path)
	rec.Set("status", http.StatusOK)
	if err := e.App.Save(rec); err != nil {
		logAuditFailure(e, event, err)
		return err
	}
	return nil
}

func logAuditFailure(e *core.RequestEvent, event string, err error) {
	if e == nil || e.App == nil || err == nil {
		return
	}
	e.App.Logger().Error("admin audit log save failed", "event", event, "error", err)
}

func actorSummary(e *core.RequestEvent) string {
	sess := sessionFromEvent(e)
	if sess == nil {
		return "unknown"
	}
	email := strings.TrimSpace(sess.Email)
	id := strings.TrimSpace(sess.SuperuserID)
	switch {
	case email != "" && id != "":
		return email + " (" + id + ")"
	case email != "":
		return email
	case id != "":
		return id
	default:
		return "unknown"
	}
}

// --- write handlers ---

type createUserBody struct {
	Username        string `json:"username"`
	Password        string `json:"password"`
	SyntheticUserID string `json:"synthetic_user_id"`
}

func (s *Server) handleCreateUser(e *core.RequestEvent) error {
	var body createUserBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	if err := controlplane.CreateUser(e.Request.Context(), e.App, controlplane.UpsertUserInput{
		Username:        body.Username,
		Password:        body.Password,
		SyntheticUserID: body.SyntheticUserID,
	}); err != nil {
		return err
	}
	// Always return UserDTO for the created user (never bare {ok:true}).
	user, err := s.cfg.Query.GetUserByUsername(e.Request.Context(), body.Username)
	if err != nil {
		return e.InternalServerError("created user lookup failed", err)
	}
	_ = s.auditAdmin(e, "admin_user_create", fmt.Sprintf("actor=%s created user username=%s id=%s", actorSummary(e), user.Username, user.ID))
	return e.JSON(http.StatusOK, user)
}

func (s *Server) handleEnableUser(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if err := controlplane.SetUserEnabled(e.Request.Context(), e.App, id, true); err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_user_enable", fmt.Sprintf("actor=%s enabled user id=%s", actorSummary(e), id))
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDisableUser(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if err := controlplane.SetUserEnabled(e.Request.Context(), e.App, id, false); err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_user_disable", fmt.Sprintf("actor=%s disabled user id=%s", actorSummary(e), id))
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

type passwordBody struct {
	Password string `json:"password"`
}

func (s *Server) handleResetPassword(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	var body passwordBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	if err := controlplane.ResetUserPassword(e.Request.Context(), e.App, id, body.Password); err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_user_password", fmt.Sprintf("actor=%s reset password for user id=%s", actorSummary(e), id))
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRevokeUserSessions(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	n, err := controlplane.RevokeUserSessions(e.Request.Context(), e.App, id)
	if err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_session_revoke", fmt.Sprintf("actor=%s revoked all sessions for user id=%s count=%d", actorSummary(e), id, n))
	return e.JSON(http.StatusOK, map[string]any{"revoked": n})
}

func (s *Server) handleRevokeSession(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if err := controlplane.RevokeSessionByID(e.Request.Context(), e.App, id); err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_session_revoke", fmt.Sprintf("actor=%s revoked session id=%s", actorSummary(e), id))
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

type policyBody struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Action   string `json:"action"`
	Reason   string `json:"reason"`
	Priority int    `json:"priority"`
	// Enabled defaults to true on create and is required on PUT.
	Enabled *bool `json:"enabled"`
	// Updated is an optional optimistic concurrency token (RFC3339 from list).
	Updated string `json:"updated"`
}

func (s *Server) handleCreatePolicy(e *core.RequestEvent) error {
	var body policyBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	p, err := controlplane.UpsertPolicy(e.Request.Context(), e.App, pathpolicy.Policy{
		Method:   body.Method,
		Path:     body.Path,
		Action:   body.Action,
		Reason:   body.Reason,
		Priority: body.Priority,
		Enabled:  enabledOnCreate(body.Enabled),
	})
	if err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_policy_create", fmt.Sprintf("actor=%s created policy id=%s method=%s path=%s action=%s", actorSummary(e), p.ID, p.Method, p.Path, p.Action))
	return e.JSON(http.StatusOK, controlplane.NewPolicyDTO(p))
}

func (s *Server) handleUpdatePolicy(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	var body policyBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	enabled, err := enabledOnReplace(body.Enabled)
	if err != nil {
		return err
	}
	expectedUpdated, err := parseUpdatedToken(body.Updated)
	if err != nil {
		return err
	}
	p, err := controlplane.UpsertPolicy(e.Request.Context(), e.App, pathpolicy.Policy{
		ID:       id,
		Method:   body.Method,
		Path:     body.Path,
		Action:   body.Action,
		Reason:   body.Reason,
		Priority: body.Priority,
		Enabled:  enabled,
		Updated:  expectedUpdated,
	})
	if err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_policy_update", fmt.Sprintf("actor=%s updated policy id=%s method=%s path=%s action=%s", actorSummary(e), p.ID, p.Method, p.Path, p.Action))
	return e.JSON(http.StatusOK, controlplane.NewPolicyDTO(p))
}

func (s *Server) handleDeletePolicy(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	if err := controlplane.DeletePolicy(e.Request.Context(), e.App, id); err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_policy_delete", fmt.Sprintf("actor=%s deleted policy id=%s", actorSummary(e), id))
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleInstallDefaults(e *core.RequestEvent) error {
	created, preserved, err := controlplane.InstallDefaultPolicies(e.App)
	if err != nil {
		return e.InternalServerError("install defaults failed", err)
	}
	_ = s.auditAdmin(e, "admin_policy_install_defaults", fmt.Sprintf("actor=%s installed default policies created=%d preserved=%d", actorSummary(e), created, preserved))
	return e.JSON(http.StatusOK, map[string]any{"created": created, "preserved": preserved})
}

type upstreamBody struct {
	EmbyBaseURL                 string `json:"emby_base_url"`
	BackendUsername             string `json:"backend_username"`
	BackendPassword             string `json:"backend_password"`
	BackendUserAgent            string `json:"backend_user_agent"`
	BackendAuthorizationClient  string `json:"backend_authorization_client"`
	BackendAuthorizationDevice  string `json:"backend_authorization_device"`
	BackendAuthorizationVersion string `json:"backend_authorization_version"`
	Force                       bool   `json:"force"`
}

func (s *Server) handleUpstreamProbe(e *core.RequestEvent) error {
	var body upstreamBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	serverID, name, ver, backendUserID, latency, err := controlplane.ProbeUpstream(e.Request.Context(), e.App, controlplane.UpstreamReconfigureInput{
		EmbyBaseURL:                 body.EmbyBaseURL,
		BackendUsername:             body.BackendUsername,
		BackendPassword:             body.BackendPassword,
		BackendUserAgent:            body.BackendUserAgent,
		BackendAuthorizationClient:  body.BackendAuthorizationClient,
		BackendAuthorizationDevice:  body.BackendAuthorizationDevice,
		BackendAuthorizationVersion: body.BackendAuthorizationVersion,
	})
	if err != nil {
		return err
	}
	_ = s.auditAdmin(e, "admin_upstream_probe", fmt.Sprintf("actor=%s probed upstream server_id=%s latency_ms=%d", actorSummary(e), serverID, latency))
	return e.JSON(http.StatusOK, map[string]any{
		"server_id":       serverID,
		"server_name":     name,
		"server_version":  ver,
		"backend_user_id": backendUserID,
		"latency_ms":      latency,
	})
}

// errReconfigureReauth marks a reauth ticket that was valid when the request
// arrived but could no longer be consumed at the swap.
var errReconfigureReauth = errors.New("valid reauth ticket required")

// reconfigureBusy is a media-gate refusal (active media, or a forced wait that
// ran out or was cancelled).
type reconfigureBusy struct{ err error }

func (b *reconfigureBusy) Error() string { return b.err.Error() }
func (b *reconfigureBusy) Unwrap() error { return b.err }

func activeMediaConflict(force bool) error {
	message := "active transfers or media jobs present; pass force=true to proceed"
	if force {
		message = "media transfers did not finish in time; retry later"
	}
	return newAPIError(http.StatusConflict, "active_media_load", message)
}

// handleUpstreamReconfigure runs bind -> validate -> probe -> gate -> consume
// reauth ticket -> swap. The ticket is only checked up front and consumed once
// the gate is held, so a malformed body, a failed probe or an active-media 409
// leaves it usable for the retry. The media gate is never held across the
// upstream login/probe, only around the stored-configuration swap.
func (s *Server) handleUpstreamReconfigure(e *core.RequestEvent) error {
	sess := sessionFromEvent(e)
	var body upstreamBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("invalid body", err)
	}
	if _, err := controlplane.NormalizeUpstreamURL(body.EmbyBaseURL); err != nil {
		return err
	}
	ticket := e.Request.Header.Get(adminauth.ReauthHeader)
	if err := s.cfg.Sessions.CheckReauth(sess.ID, ticket); err != nil {
		return e.ForbiddenError("valid reauth ticket required", err)
	}
	// Refuse early when a non-forced change would be refused anyway, so the
	// upstream login below is not spent on it. The gate re-checks at the swap.
	if !body.Force {
		release, err := s.cfg.AcquireReconfigure(e.Request.Context(), false)
		if err != nil {
			return activeMediaConflict(false)
		}
		release(false)
	}
	gated := false
	gate := func(ctx context.Context) (func(bool), error) {
		gated = true
		release, err := s.cfg.AcquireReconfigure(ctx, body.Force)
		if err != nil {
			return nil, &reconfigureBusy{err: err}
		}
		if err := s.cfg.Sessions.ConsumeReauth(sess.ID, ticket); err != nil {
			release(false)
			return nil, errReconfigureReauth
		}
		return release, nil
	}
	result, err := controlplane.ReconfigureUpstream(e.Request.Context(), e.App, controlplane.UpstreamReconfigureInput{
		EmbyBaseURL:                 body.EmbyBaseURL,
		BackendUsername:             body.BackendUsername,
		BackendPassword:             body.BackendPassword,
		BackendUserAgent:            body.BackendUserAgent,
		BackendAuthorizationClient:  body.BackendAuthorizationClient,
		BackendAuthorizationDevice:  body.BackendAuthorizationDevice,
		BackendAuthorizationVersion: body.BackendAuthorizationVersion,
		AllowCreate:                 false,
		Gate:                        gate,
	})
	var busy *reconfigureBusy
	switch {
	case errors.Is(err, errReconfigureReauth):
		return e.ForbiddenError("valid reauth ticket required", err)
	case errors.As(err, &busy):
		if ctxErr := e.Request.Context().Err(); ctxErr != nil {
			// The admin went away while the forced change waited; nothing changed.
			return ctxErr
		}
		return activeMediaConflict(body.Force)
	case err != nil:
		return err
	}
	if !gated {
		// An exact no-op changes nothing and never reaches the gate; still
		// spend the ticket so it stays single-use per confirmed action.
		_ = s.cfg.Sessions.ConsumeReauth(sess.ID, ticket)
	}
	resp := map[string]any{
		"cleanup_warning": result.CleanupWarning,
	}
	if auditErr := s.auditAdmin(e, "admin_upstream_reconfigure", fmt.Sprintf("actor=%s reconfigured upstream force=%t", actorSummary(e), body.Force)); auditErr != nil {
		// Mutation succeeded; do not fail solely on audit write, but make it visible.
		resp["audit_warning"] = "audit log write failed"
	}
	up, _ := s.cfg.Query.GetUpstream(e.Request.Context())
	resp["upstream"] = up
	return e.JSON(http.StatusOK, resp)
}
