package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminui"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/types"
)

// noReconfigureGate is a reconfigure gate that never finds active media.
func noReconfigureGate(context.Context, bool) (func(bool), error) { return func(bool) {}, nil }

func TestMountAdminEmptyOriginOK(t *testing.T) {
	app := newTestApp(t)
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	// No GATEWAY_ADMIN_ORIGIN / PUBLIC_URL required; empty config mounts.
	if _, err := mountAdmin(r, app, adminConfig{}, nil, noReconfigureGate, false, time.Now()); err != nil {
		t.Fatalf("mount with empty origin must succeed: %v", err)
	}
}

func TestMountAdminRequiresReconfigureGate(t *testing.T) {
	app := newTestApp(t)
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mountAdmin(r, app, adminConfig{}, nil, nil, false, time.Now()); err == nil {
		t.Fatal("mount without a reconfigure gate must fail")
	}
}

func TestMountedMediaBufferDisabledVersusMissingProvider(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		status  int
	}{
		{name: "disabled", enabled: false, status: http.StatusOK},
		{name: "expected provider missing", enabled: true, status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(t)
			collection, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
			if err != nil {
				t.Fatal(err)
			}
			superuser := core.NewRecord(collection)
			superuser.SetEmail("mounted-buffer@example.test")
			superuser.SetPassword("SuperSecret1!")
			if err := app.Save(superuser); err != nil {
				t.Fatal(err)
			}
			token, err := superuser.NewAuthToken()
			if err != nil {
				t.Fatal(err)
			}
			registry := telemetry.New(nil)
			r, err := apis.NewRouter(app)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mountAdmin(r, app, adminConfig{MediaBufferEnabled: func() bool { return tc.enabled }}, registry, noReconfigureGate, false, time.Now()); err != nil {
				t.Fatal(err)
			}
			h, err := r.BuildMux()
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]string{"token": token})
			sessionResponse := httptest.NewRecorder()
			sessionRequest := httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body))
			sessionRequest.Host = "admin.example.test"
			sessionRequest.Header.Set("Origin", "http://admin.example.test")
			sessionRequest.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(sessionResponse, sessionRequest)
			if sessionResponse.Code != http.StatusOK {
				t.Fatalf("session: %d %s", sessionResponse.Code, sessionResponse.Body.String())
			}
			var cookie *http.Cookie
			for _, candidate := range sessionResponse.Result().Cookies() {
				if candidate.Name == adminauth.CookieDev || candidate.Name == adminauth.CookieSecure {
					cookie = candidate
					break
				}
			}
			if cookie == nil {
				t.Fatal("missing session cookie")
			}
			for _, path := range []string{"/admin/api/v1/media-buffer/streams", "/admin/api/v1/media-buffer/streams/1"} {
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.AddCookie(cookie)
				h.ServeHTTP(response, request)
				if response.Code != tc.status {
					t.Fatalf("%s: status=%d body=%s", path, response.Code, response.Body.String())
				}
				if tc.enabled && !strings.Contains(response.Body.String(), `"error":"provider_unavailable"`) {
					t.Fatalf("%s: missing bounded provider error: %s", path, response.Body.String())
				}
				if !tc.enabled && path == "/admin/api/v1/media-buffer/streams/1" && !strings.Contains(response.Body.String(), `"boot_id":"`+registry.BootID()+`","item":null`) {
					t.Fatalf("disabled detail wrapper=%s", response.Body.String())
				}
			}
		})
	}
}

func TestSuperuserAuthRateLimitMiddleware(t *testing.T) {
	app := newTestApp(t)
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		return &core.RequestEvent{App: app, Event: router.Event{Request: req, Response: w}}, nil
	})
	r.POST("/api/{path...}", func(e *core.RequestEvent) error { return e.NoContent(http.StatusNoContent) })
	// Tight limit for a fast unit test; include resolved collection id.
	ids := superuserAuthCollectionIDs(app)
	bindSuperuserAuthRateLimit(r, adminauth.NewRateLimiter(2, time.Minute), ids...)

	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}

	passwordPath := "/api/collections/" + superuserCollectionName + "/auth-with-password"
	refreshPath := "/api/collections/" + superuserCollectionName + "/auth-refresh"

	remote := "[2001:db8::10]:12345"
	post := func(path string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = remote
		mux.ServeHTTP(rr, req)
		return rr
	}

	for i := 0; i < 2; i++ {
		rr := post(passwordPath)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("attempt %d unexpectedly rate limited: body=%q", i+1, rr.Body.String())
		}
	}
	remote = "[2001:db8::11]:12345"
	rr := post(passwordPath)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d body=%q", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control=%q", rr.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rr.Body.String(), "rate limit") {
		t.Fatalf("body=%q", rr.Body.String())
	}

	// Unrelated path is not limited by this middleware.
	rr = post("/api/health")
	if rr.Code == http.StatusTooManyRequests {
		t.Fatalf("unrelated path rate limited: body=%q", rr.Body.String())
	}

	// auth-refresh shares the same limiter key (same IP already exhausted).
	rr = post(refreshPath)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("auth-refresh expected 429, got %d body=%q", rr.Code, rr.Body.String())
	}

	// Collection-id form of the path is also rate-limited (same IP key).
	var idPath string
	for _, id := range ids {
		if id != superuserCollectionName {
			idPath = "/api/collections/" + id + "/auth-with-password"
			break
		}
	}
	if idPath == "" {
		t.Fatal("expected resolved superusers collection id")
	}
	rr = post(idPath)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("collection-id auth path expected 429, got %d body=%q", rr.Code, rr.Body.String())
	}
	remote = "[2001:db8:0:1::11]:12345"
	if rr := post(passwordPath); rr.Code != http.StatusNoContent {
		t.Fatalf("independent subnet status = %d, want 204", rr.Code)
	}
}

func TestIsSuperuserAuthRateLimitedPath(t *testing.T) {
	t.Parallel()
	// Fake collection id exercises the id-form matcher without needing a live app.
	ids := []string{superuserCollectionName, "pbc_fake_superusers_id"}
	passwordByName := "/api/collections/" + superuserCollectionName + "/auth-with-password"
	refreshByName := "/api/collections/" + superuserCollectionName + "/auth-refresh"
	passwordByID := "/api/collections/pbc_fake_superusers_id/auth-with-password"
	refreshByID := "/api/collections/pbc_fake_superusers_id/auth-refresh"

	if !isSuperuserAuthRateLimitedPath(passwordByName, ids) {
		t.Fatal("password path by name")
	}
	if !isSuperuserAuthRateLimitedPath(refreshByName, ids) {
		t.Fatal("refresh path by name")
	}
	if !isSuperuserAuthRateLimitedPath(passwordByID, ids) {
		t.Fatal("password path by collection id")
	}
	if !isSuperuserAuthRateLimitedPath(refreshByID, ids) {
		t.Fatal("refresh path by collection id")
	}
	if isSuperuserAuthRateLimitedPath("/api/collections/users/auth-with-password", ids) {
		t.Fatal("users collection must not match")
	}
	if isSuperuserAuthRateLimitedPath("/admin/api/v1/session", ids) {
		t.Fatal("admin session must not match")
	}
	// Default when no ids provided still matches name form.
	if !isSuperuserAuthRateLimitedPath(passwordByName, nil) {
		t.Fatal("nil ids should default to _superusers name")
	}
	for _, tc := range []struct {
		collection string
		action     string
		want       bool
	}{
		{"_SuperUsers", "auth-with-password", true},
		{superuserCollectionName, "auth-with-otp", true},
		{superuserCollectionName, "request-otp", true},
		{superuserCollectionName, "request-password-reset", true},
		{superuserCollectionName, "confirm-password-reset", true},
		{"PBC_FAKE_SUPERUSERS_ID", "auth-refresh", false},
		{superuserCollectionName, "auth-methods", false},
	} {
		path := "/api/collections/" + tc.collection + "/" + tc.action
		if got := isSuperuserAuthRateLimitedPath(path, ids); got != tc.want {
			t.Errorf("classification of %q = %v, want %v", path, got, tc.want)
		}
	}
}

func TestAdminCachesOnlyEmbeddedFingerprintedAssets(t *testing.T) {
	app := newTestApp(t)
	r := newTestRouter(t, app, true)
	if _, err := mountAdmin(r, app, adminConfig{}, nil, noReconfigureGate, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
		return rr
	}

	for _, ext := range []string{"js", "css"} {
		assets, err := fs.Glob(adminui.Dist, "dist/assets/*."+ext)
		if err != nil || len(assets) == 0 {
			t.Fatalf("missing embedded %s assets: %v", ext, err)
		}
		for _, asset := range assets {
			path := "/admin/" + strings.TrimPrefix(asset, "dist/")
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rr := request(method, path+"?v=1")
				h := rr.Header()
				if rr.Code != http.StatusOK || h.Get("Cache-Control") != "private, max-age=31536000, immutable" {
					t.Fatalf("%s %s: status=%d cache=%q", method, path, rr.Code, h.Get("Cache-Control"))
				}
				if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") == "" {
					t.Fatalf("missing security headers for %s", path)
				}
				if strings.HasPrefix(h.Get("Content-Type"), "text/html") {
					t.Fatalf("%s returned the HTML fallback", path)
				}
			}
		}
		path := "/admin/" + strings.TrimPrefix(assets[0], "dist/")
		if got := request(http.MethodPost, path).Header().Get("Cache-Control"); got != "private, no-store" {
			t.Errorf("POST %s: cache=%q", path, got)
		}
	}
	for _, path := range []string{
		"/admin/", "/admin/index.html", "/admin/users", "/admin/assets/missing-12345678.js", "/admin/api/v1/system",
	} {
		rr := request(http.MethodGet, path)
		if got := rr.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Errorf("%s: status=%d cache=%q", path, rr.Code, got)
		}
	}
}

func TestRegistrationPathNotCapturedBySPAWhenAdminMountedWebDisabled(t *testing.T) {
	app := newTestApp(t)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatal(err)
	}
	r := newTestRouter(t, app, true)

	// Web disabled: no registration from mountGatewayRoutes.
	mountGatewayRoutes(r, http.NotFoundHandler(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(418)
	}), false)

	reg := telemetry.New(nil)
	_, err := mountAdmin(r, app, adminConfig{}, reg, noReconfigureGate, false /* web not ready */, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}

	// Registration path must 404 (reserved), not SPA HTML.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/service/registration/validate", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("registration code=%d body=%q", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "Admin UI") {
		t.Fatalf("SPA captured registration path: %s", rr.Body.String())
	}

	// SPA root should serve placeholder (Static may 301 /admin → /admin/).
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("spa code=%d body=%q", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Emby Auth Gateway") && !strings.Contains(rr.Body.String(), "Admin UI build pending") {
		t.Fatalf("spa body=%q", rr.Body.String())
	}

	// API path must not be SPA.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/v1/system", nil))
	if rr.Code == http.StatusOK && (strings.Contains(rr.Body.String(), "Admin UI build pending") || strings.Contains(rr.Body.String(), "Emby Auth Gateway")) {
		t.Fatal("API captured by SPA")
	}
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("api code=%d body=%q", rr.Code, rr.Body.String())
	}
}

func TestRegistrationHandlerWhenWebReadyStillWorksWithAdmin(t *testing.T) {
	app := newTestApp(t)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatal(err)
	}
	r := newTestRouter(t, app, true)

	// Web ready: registration mounted by mountGatewayRoutes.
	mountGatewayRoutes(r, http.NotFoundHandler(), http.NotFoundHandler(), true)

	_, err := mountAdmin(r, app, adminConfig{}, nil, noReconfigureGate, true, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/service/registration/validate", nil))
	// Real registration handler returns 200 JSON stubs.
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q", rr.Code, rr.Body.String())
	}
}

func TestCleanupAuditLogs(t *testing.T) {
	app := newTestApp(t)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	row := dbx.Params{"id": "recent", "created": now.AddDate(0, 0, -31).Format(types.DefaultDateLayout)}
	if _, err := app.DB().Insert("audit_logs", row).Execute(); err != nil {
		t.Fatal(err)
	}
	store := pbstore.New(app)
	// 106752 days is the first whole day beyond time.Duration's range.
	for _, days := range []int{106752, 2147483647} {
		if err := store.PruneAuditLogs(t.Context(), now, days); err != nil {
			t.Fatal(err)
		}
		if count, err := app.CountRecords("audit_logs"); err != nil || count != 1 {
			t.Fatalf("retention of %d days kept %d rows, want 1: %v", days, count, err)
		}
	}
}

func TestCleanupKeepsRowsAtTheMillisecondCutoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 16, 12, 0, 0, 123_000_000, time.FixedZone("offset", 3600))
	for _, test := range []struct {
		table, field string
		retention    time.Duration
		cleanup      func(*pbstore.Store, context.Context, time.Time) error
	}{
		{"gateway_sessions", "expires_at", 7 * 24 * time.Hour, (*pbstore.Store).PruneGatewaySessions},
		{"gateway_sessions", "revoked_at", 7 * 24 * time.Hour, (*pbstore.Store).PruneGatewaySessions},
		{"audit_logs", "created", 30 * 24 * time.Hour, func(store *pbstore.Store, ctx context.Context, at time.Time) error {
			return store.PruneAuditLogs(ctx, at, 0)
		}},
	} {
		t.Run(test.field, func(t *testing.T) {
			app := newTestApp(t)
			if err := pbschema.Ensure(app); err != nil {
				t.Fatal(err)
			}
			cutoff := now.Add(-test.retention)
			for id, at := range map[string]time.Time{"before": cutoff.Add(-time.Millisecond), "equal": cutoff} {
				fields := dbx.Params{"id": id, test.field: at.UTC().Format(types.DefaultDateLayout)}
				if test.table == "gateway_sessions" {
					fields["gateway_token_hash"] = id
					if test.field == "revoked_at" {
						fields["expires_at"] = now.UTC().Format(types.DefaultDateLayout)
					}
				}
				if _, err := app.DB().Insert(test.table, fields).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			store := pbstore.New(app)
			if err := test.cleanup(store, t.Context(), now); err != nil {
				t.Fatal(err)
			}
			rows, err := app.FindRecordsByFilter(test.table, "", "id", 0, 0)
			if err != nil || len(rows) != 1 || rows[0].Id != "equal" {
				t.Fatalf("cleanup %s retained %v, %v, want only the cutoff row", test.field, rows, err)
			}
			if err := test.cleanup(store, t.Context(), now.Add(time.Nanosecond)); err != nil {
				t.Fatal(err)
			}
			if count, err := app.CountRecords(test.table); err != nil || count != 0 {
				t.Errorf("cleanup %s one nanosecond later retained %d rows, %v, want none", test.field, count, err)
			}
		})
	}
}
