package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
)

// testHost is used with httptest; Origin must match requestOrigin (http://Host).
const testHost = "admin.example.test"
const testOrigin = "http://" + testHost

func newTestApp(t *testing.T) *tests.TestApp {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{
		DataDir:       t.TempDir(),
		EncryptionEnv: "test",
	})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	return app
}

func createSuperuser(t *testing.T, app core.App, email, password string) *core.Record {
	t.Helper()
	col, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(col)
	rec.SetEmail(email)
	rec.SetPassword(password)
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// noMediaGate is a reconfigure gate that never finds active media.
func noMediaGate(context.Context, bool) (func(bool), error) { return func(bool) {}, nil }

func buildHandler(t *testing.T, app core.App, sessions *adminauth.Store) http.Handler {
	t.Helper()
	srv, err := New(Config{
		App:                app,
		Sessions:           sessions,
		Query:              adminquery.New(app, 2),
		StartedAt:          time.Now().UTC(),
		BootID:             "test-boot",
		AcquireReconfigure: noMediaGate,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	// Match production CORS binding so Unbind is exercised.
	r.Bind(apis.CORS(apis.CORSConfig{AllowOrigins: []string{"*"}}))
	srv.Mount(r)
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	return mux
}

// withSameOrigin sets Host + Origin so CSRF same-origin checks pass.
func withSameOrigin(req *http.Request) *http.Request {
	req.Host = testHost
	req.Header.Set("Origin", testOrigin)
	return req
}

func TestAuthzMatrixNoCookie(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(10))

	paths := []string{
		"/admin/api/v1/session",
		"/admin/api/v1/audit",
		"/admin/api/v1/audit/example",
		"/admin/api/v1/users/example/media",
		"/admin/api/v1/media/items?ids=example",
		"/admin/api/v1/media/items/example",
		"/admin/api/v1/media/items/example/images/Primary",
		"/admin/api/v1/media-buffer/streams",
		"/admin/api/v1/media-buffer/streams/1?boot_id=x",
		"/admin/api/v1/transcoding/jobs",
		"/admin/api/v1/transcoding/jobs/example",
		"/admin/api/v1/transcoding/recent",
		"/admin/api/v1/subtitles",
		"/admin/api/v1/users",
		"/admin/api/v1/sessions",
		"/admin/api/v1/system",
	}
	for _, path := range paths {
		rr := httptest.NewRecorder()
		req := withSameOrigin(httptest.NewRequest(http.MethodGet, path, nil))
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s: code=%d body=%s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestAuthzMatrixBadCookie(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(10))

	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodGet, "/admin/api/v1/system", nil))
	req.AddCookie(&http.Cookie{Name: adminauth.CookieDev, Value: "not-a-real-session", Path: "/admin"})
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSessionCreateAndGet(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "admin@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	sessions := adminauth.NewStore(10)
	h := buildHandler(t, app, sessions)

	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("create code=%d body=%s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["csrf"] == nil || created["csrf"] == "" {
		t.Fatalf("missing csrf: %v", created)
	}
	cookies := rr.Result().Cookies()
	var sessionCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == adminauth.CookieDev || c.Name == adminauth.CookieSecure {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing session cookie")
	}

	// GET session with cookie.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/api/v1/session", nil)
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get code=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "admin@example.test") {
		t.Fatalf("body=%s", rr.Body.String())
	}

	// A read route with cookie.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/api/v1/system", nil)
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("system code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Write without CSRF fails.
	rr = httptest.NewRecorder()
	req = withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/users", bytes.NewReader([]byte(`{"username":"u","password":"p","synthetic_user_id":"s"}`))))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("write without csrf code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAdminSuperuserIPPolicy(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	app.Settings().SuperuserIPs = []string{"192.0.2.10", "2001:db8::/64"}
	h := buildHandler(t, app, adminauth.NewStore(10))
	for _, tc := range []struct {
		remote string
		status int
		code   string
	}{
		{"192.0.2.10:1234", http.StatusBadRequest, "invalid_request"},
		{"[2001:db8::5]:1234", http.StatusBadRequest, "invalid_request"},
		{"192.0.2.11:1234", http.StatusForbidden, "forbidden"},
	} {
		req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", strings.NewReader("{}")))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = tc.remote
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		decodeEnvelope(t, rr, tc.status, tc.code)
	}
}

func TestSessionLookupTimeoutRetainsSession(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, noMediaGate)
	db := f.app.ConcurrentDB().(*dbx.DB).DB()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Free the connection even if a regression causes the lookup to ignore cancellation.
	guard := time.AfterFunc(2*time.Second, func() { _ = conn.Close() })
	defer guard.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	req := withSameOrigin(httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/api/v1/session", nil))
	req.AddCookie(f.cookie)
	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, req)
	decodeEnvelope(t, recorder, http.StatusServiceUnavailable, "query_timeout")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if res := f.do(t, http.MethodGet, "/admin/api/v1/session", nil, nil); res.Code != http.StatusOK {
		t.Fatalf("session after recovery returned %d", res.Code)
	}
}

func TestSessionLookupRetainsSessionOnDatabaseError(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, noMediaGate)
	if err := f.app.ConcurrentDB().(*dbx.DB).Close(); err != nil {
		t.Fatal(err)
	}
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/session", nil, nil), http.StatusServiceUnavailable, "unavailable")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*liveRevalidateEvery)
		defer cancel()
		response := httptest.NewRecorder()
		event := &core.RequestEvent{App: f.app}
		event.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/api/v1/live", nil)
		event.Request.AddCookie(f.cookie)
		event.Response = response
		event.Set(ctxSessionKey, &adminauth.Session{ID: f.cookie.Value})
		server := &Server{cfg: Config{Sessions: f.sessions}}
		if err := server.handleLive(event); err == nil || classify(err).Status != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "event: session") {
			t.Fatalf("unexpected live revalidation result: %v", err)
		}
		if _, err := f.sessions.Get(f.cookie.Value); err != nil {
			t.Fatalf("session was lost: %v", err)
		}
	})
}

func TestSessionLookupDeletesRevokedSession(t *testing.T) {
	t.Parallel()
	f := newReauthFixture(t, noMediaGate)
	f.su.RefreshTokenKey()
	if err := f.app.Save(f.su); err != nil {
		t.Fatal(err)
	}
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/session", nil, nil), http.StatusUnauthorized, "unauthorized")
	if _, err := f.sessions.Get(f.cookie.Value); err != adminauth.ErrSessionMissing {
		t.Fatalf("session lookup error = %v, want missing", err)
	}
}

func TestSessionCreateEvilOriginRejected(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "admin2@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	h := buildHandler(t, app, adminauth.NewStore(10))
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body))
	req.Host = testHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSessionCreateMatchingOriginOK(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "match@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	h := buildHandler(t, app, adminauth.NewStore(10))
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSessionCreateSecFetchSiteSameOrigin(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "sfs@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	h := buildHandler(t, app, adminauth.NewStore(10))
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body))
	req.Host = testHost
	req.Header.Set("Content-Type", "application/json")
	// No Origin header; Sec-Fetch-Site same-origin is enough.
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSessionCreateMissingOriginRejected(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "noorigin@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	h := buildHandler(t, app, adminauth.NewStore(10))
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body))
	req.Host = testHost
	req.Header.Set("Content-Type", "application/json")
	// No Origin, no Sec-Fetch-Site.
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestNewRequiresReconfigureGate(t *testing.T) {
	app := newTestApp(t)
	if _, err := New(Config{App: app}); err == nil {
		t.Fatal("New without a reconfigure gate must fail")
	}
	if _, err := New(Config{App: app, AcquireReconfigure: noMediaGate}); err != nil {
		t.Fatalf("New: %v", err)
	}
}

func TestAdminSessionUsesConfiguredProxyOrigin(t *testing.T) {
	app := newTestApp(t)
	superuser := createSuperuser(t, app, "proxy-admin@example.test", "FixturePassword1!")
	token, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		t.Fatal(err)
	}
	handler := buildHandler(t, app, adminauth.NewStore(10))
	for _, test := range []struct {
		name, origin, cookie string
		trusted              bool
	}{
		{name: "direct", origin: "http://admin.test:8090", cookie: adminauth.CookieDev},
		{name: "trusted gateway", origin: "https://edge.test", cookie: adminauth.CookieSecure, trusted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.trusted {
				app.Settings().TrustedProxy.Headers = []string{"X-Forwarded-For"}
			}
			req := httptest.NewRequest(http.MethodPost, "http://admin.test:8090/admin/api/v1/session", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-Host", "edge.test")
			req.Header.Set("X-Forwarded-Proto", "http, https")
			req.Header.Set("Origin", test.origin)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			cookies := recorder.Result().Cookies()
			if recorder.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != test.cookie || cookies[0].Secure != test.trusted {
				t.Fatalf("session status = %d, cookies = %v, want %s", recorder.Code, cookies, test.cookie)
			}
		})
	}
}

func TestCreateUserReturnsUserDTO(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "admin-create@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	sessions := adminauth.NewStore(10)
	h := buildHandler(t, app, sessions)

	// Establish admin session.
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("session create code=%d body=%s", rr.Code, rr.Body.String())
	}
	var sess map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	csrf, _ := sess["csrf"].(string)
	var sessionCookie *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == adminauth.CookieDev || c.Name == adminauth.CookieSecure {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || csrf == "" {
		t.Fatal("missing session cookie or csrf")
	}

	userBody, _ := json.Marshal(map[string]string{
		"username": "dto_user",
		"password": "DtoPass123!",
	})
	rr = httptest.NewRecorder()
	req = withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/users", bytes.NewReader(userBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminauth.CSRFHeader, csrf)
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("create user code=%d body=%s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if _, ok := created["ok"]; ok {
		t.Fatalf("must not return bare ok payload: %v", created)
	}
	if created["id"] == nil || created["id"] == "" {
		t.Fatalf("missing id: %v", created)
	}
	if created["username"] != "dto_user" {
		t.Fatalf("username=%v", created["username"])
	}
	if id, _ := created["synthetic_user_id"].(string); !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("synthetic_user_id=%v", created["synthetic_user_id"])
	}
	if created["enabled"] != true {
		t.Fatalf("enabled=%v", created["enabled"])
	}

	// Successful create must write admin audit log (no secrets).
	audits, err := app.FindRecordsByFilter("audit_logs", `event = "admin_user_create"`, "-created", 5, 0, nil)
	if err != nil {
		t.Fatalf("list audits: %v", err)
	}
	if len(audits) == 0 {
		t.Fatal("expected admin_user_create audit log")
	}
	msg := audits[0].GetString("message")
	if !strings.Contains(msg, "admin-create@example.test") || !strings.Contains(msg, "dto_user") {
		t.Fatalf("audit message missing actor/username: %q", msg)
	}
	if strings.Contains(strings.ToLower(msg), "password") || strings.Contains(msg, "DtoPass") {
		t.Fatalf("audit message must not contain password material: %q", msg)
	}

	// Duplicate must be 409, not password overwrite.
	rr = httptest.NewRecorder()
	req = withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/users", bytes.NewReader(userBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminauth.CSRFHeader, csrf)
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestUpstreamProbeFailsOnBadPassword(t *testing.T) {
	app := newTestApp(t)
	su := createSuperuser(t, app, "probe@example.test", "SuperSecret1!")
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	sessions := adminauth.NewStore(10)
	h := buildHandler(t, app, sessions)

	// Session + CSRF.
	body, _ := json.Marshal(map[string]string{"token": token})
	rr := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("session create code=%d body=%s", rr.Code, rr.Body.String())
	}
	var sess map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	csrf, _ := sess["csrf"].(string)
	var sessionCookie *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == adminauth.CookieDev || c.Name == adminauth.CookieSecure {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || csrf == "" {
		t.Fatal("missing session cookie or csrf")
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server","ServerName":"Probe","Version":"1.0"}`))
		case "/Users/AuthenticateByName":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Invalid user or password"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer backend.Close()

	probeBody, _ := json.Marshal(map[string]any{
		"emby_base_url":                 backend.URL,
		"backend_username":              "u",
		"backend_password":              "bad",
		"backend_user_agent":            "ua",
		"backend_authorization_client":  "c",
		"backend_authorization_device":  "d",
		"backend_authorization_version": "v",
	})
	rr = httptest.NewRecorder()
	req = withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/upstream/probe", bytes.NewReader(probeBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminauth.CSRFHeader, csrf)
	req.AddCookie(sessionCookie)
	h.ServeHTTP(rr, req)
	if rr.Code == http.StatusOK {
		t.Fatalf("probe with bad password must not succeed: body=%s", rr.Body.String())
	}
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("probe code=%d body=%s", rr.Code, rr.Body.String())
	}
}

type firstSSEWriter struct {
	header     http.Header
	mu         sync.Mutex
	body       bytes.Buffer
	firstFrame chan []byte
	once       sync.Once
}

func newFirstSSEWriter() *firstSSEWriter {
	return &firstSSEWriter{header: make(http.Header), firstFrame: make(chan []byte, 1)}
}

func (w *firstSSEWriter) Header() http.Header { return w.header }
func (*firstSSEWriter) WriteHeader(int)       {}

func (w *firstSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *firstSSEWriter) Flush() {
	w.mu.Lock()
	frame := append([]byte(nil), w.body.Bytes()...)
	w.mu.Unlock()
	w.once.Do(func() { w.firstFrame <- frame })
}
