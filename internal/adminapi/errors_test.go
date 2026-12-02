package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
)

// decodeEnvelope asserts the one admin error shape and returns it.
func decodeEnvelope(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) map[string]json.RawMessage {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("code=%d want %d body=%s", rr.Code, status, rr.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
	var got string
	_ = json.Unmarshal(body["error"], &got)
	if got != code || len(body["message"]) == 0 {
		t.Fatalf("envelope=%s want error %q", rr.Body.String(), code)
	}
	for key := range body {
		if key != "error" && key != "message" && key != "data" {
			t.Fatalf("unexpected envelope key %q in %s", key, rr.Body.String())
		}
	}
	return body
}

func TestErrorEnvelopeCoversAuthValidationAndNotFound(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(10))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/api/v1/users", nil))
	decodeEnvelope(t, rr, http.StatusUnauthorized, "unauthorized")

	f := newReauthFixture(t, noMediaGate)
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/users/missing-user", nil, nil), http.StatusNotFound, "not_found")
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/audit?from=2026-01-01T00:00:00Z&to=2026-01-03T00:00:00Z", nil, nil), http.StatusBadRequest, "invalid_query")
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/audit?cursor=bad!", nil, nil), http.StatusBadRequest, "invalid_query")
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/audit/missing", nil, nil), http.StatusNotFound, "not_found")
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/audit?limit=x", nil, nil), http.StatusBadRequest, "invalid_request")
	decodeEnvelope(t, f.do(t, http.MethodPost, "/admin/api/v1/users/missing-user/enable", nil, nil), http.StatusNotFound, "not_found")
	decodeEnvelope(t, f.do(t, http.MethodGet, "/admin/api/v1/history/metrics", nil, nil), http.StatusServiceUnavailable, "history_unavailable")
}

func TestClassifyMapsSentinelsAndHidesInternals(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("audit: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "query_timeout"},
		{router.NewInternalServerError("list users failed", context.DeadlineExceeded), http.StatusServiceUnavailable, "query_timeout"},
		{adminquery.ErrRecordNotFound, http.StatusNotFound, "not_found"},
		{history.ErrNotFound, http.StatusNotFound, "not_found"},
		{fmt.Errorf("lookup: %w", history.ErrInvalidCursor), http.StatusBadRequest, "invalid_cursor"},
		{controlplane.ErrPolicyConflict, http.StatusConflict, "policy_conflict"},
		{controlplane.ErrRuleConflict, http.StatusConflict, "rule_conflict"},
		{router.NewTooManyRequestsError("slow down", nil), http.StatusTooManyRequests, "rate_limited"},
		{errors.New("sqlite: disk I/O error"), http.StatusInternalServerError, "internal_error"},
	} {
		got := classify(tc.err)
		if got.Status != tc.status || got.Code != tc.code {
			t.Fatalf("%v: %d %s want %d %s", tc.err, got.Status, got.Code, tc.status, tc.code)
		}
	}
	if got := classify(errors.New("sqlite: disk I/O error")); got.Message != "Internal error" {
		t.Fatalf("internal error leaked: %q", got.Message)
	}
}

func TestRejectedKeepsFieldErrorsAndConflicts(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	short := map[string]string{"username": "shorty", "password": "x"}
	body := decodeEnvelope(t, f.do(t, http.MethodPost, "/admin/api/v1/users", short, nil), http.StatusBadRequest, "invalid_request")
	var data map[string]any
	if err := json.Unmarshal(body["data"], &data); err != nil || data["password"] == nil {
		t.Fatalf("field errors lost: %s", body["data"])
	}
	for _, id := range []string{"legacy-viewer", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdeg"} {
		invalid := map[string]string{"username": "taken", "password": "LongEnough1!", "synthetic_user_id": id}
		decodeEnvelope(t, f.do(t, http.MethodPost, "/admin/api/v1/users", invalid, nil), http.StatusBadRequest, "invalid_synthetic_user_id")
	}
	ok := map[string]string{"username": "taken", "password": "LongEnough1!", "synthetic_user_id": "0123456789abcdef0123456789abcdef"}
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/users", ok, nil); rr.Code != http.StatusOK {
		t.Fatalf("create code=%d body=%s", rr.Code, rr.Body.String())
	}
	decodeEnvelope(t, f.do(t, http.MethodPost, "/admin/api/v1/users", ok, nil), http.StatusConflict, "user_exists")
	if ae := classify(rejected(controlplane.ErrUserExists)); ae.Status != http.StatusConflict || ae.Code != "user_exists" {
		t.Fatalf("user exists=%+v", ae)
	}
	if ae := classify(rejected(errors.New("path is required"))); ae.Status != http.StatusBadRequest || ae.Message != "path is required" || ae.Data != nil {
		t.Fatalf("plain rejection=%+v", ae)
	}
}

func TestLogoutRequiresSameOrigin(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/v1/session/logout", nil)
	req.Host = testHost
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(f.cookie)
	f.h.ServeHTTP(rr, req)
	decodeEnvelope(t, rr, http.StatusForbidden, "forbidden")
	if len(rr.Result().Cookies()) != 0 {
		t.Fatal("cross-site logout must not clear the cookie")
	}
	if _, err := f.sessions.Get(f.cookie.Value); err != nil {
		t.Fatalf("cross-site logout deleted the session: %v", err)
	}
	if rr := f.do(t, http.MethodPost, "/admin/api/v1/session/logout", nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("same-origin logout code=%d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := f.sessions.Get(f.cookie.Value); err == nil {
		t.Fatal("same-origin logout kept the session")
	}
}
