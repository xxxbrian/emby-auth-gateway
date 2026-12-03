package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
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

func TestMutationErrorsDistinguishValidationProbeAndStorage(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	seedSourceWithEndpoint(t, f.app)
	for _, test := range []struct {
		path string
		code string
		body map[string]string
	}{
		{"path-policies", "invalid_request", map[string]string{"path": "Items/{id}", "action": "deny"}},
		{"route-rules", "invalid_request", map[string]string{"path": "/Items/{id}", "target": "missing"}},
		{"upstream/endpoints", "invalid_endpoint", map[string]string{"key": "another", "base_url": "invalid"}},
	} {
		t.Run(test.path, func(t *testing.T) {
			rr := f.do(t, http.MethodPost, "/admin/api/v1/"+test.path, test.body, nil)
			decodeEnvelope(t, rr, http.StatusBadRequest, test.code)
		})
	}
	const privateDetail = "synthetic-internal-detail"
	t.Run("storage failure", func(t *testing.T) {
		f.app.OnRecordCreate("route_rules").BindFunc(func(e *core.RecordEvent) error {
			return fmt.Errorf("sqlite write failed: %s", privateDetail)
		})
		rule := map[string]string{"path": "/Items/{id}", "target": "primary"}
		rr := f.do(t, http.MethodPost, "/admin/api/v1/route-rules", rule, nil)
		decodeEnvelope(t, rr, http.StatusInternalServerError, "internal_error")
		if strings.Contains(rr.Body.String(), privateDetail) {
			t.Fatalf("storage error exposed internal detail: %s", rr.Body.String())
		}
	})
	t.Run("probe failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, privateDetail, http.StatusServiceUnavailable)
		}))
		defer server.Close()
		probe := map[string]string{"emby_base_url": server.URL, "backend_username": "backend", "backend_password": "fixture-password"}
		rr := f.do(t, http.MethodPost, "/admin/api/v1/upstream/probe", probe, nil)
		decodeEnvelope(t, rr, http.StatusBadGateway, "upstream_probe_failed")
		if strings.Contains(rr.Body.String(), privateDetail) {
			t.Fatalf("probe error exposed upstream detail: %s", rr.Body.String())
		}
	})
}

type probeTestTransport func(*http.Request) (*http.Response, error)

func (transport probeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestProbeTransportErrorsUseAdminEnvelope(t *testing.T) {
	f := newReauthFixture(t, noMediaGate)
	original := controlplane.NewUpstreamHTTPClient
	t.Cleanup(func() { controlplane.NewUpstreamHTTPClient = original })
	for _, test := range []struct {
		name         string
		transportErr error
		cancelCaller bool
		status       int
		code         string
	}{
		{"upstream timeout", context.DeadlineExceeded, false, http.StatusBadGateway, "upstream_probe_failed"},
		{"upstream cancellation", context.Canceled, false, http.StatusBadGateway, "upstream_probe_failed"},
		{"caller cancellation", context.Canceled, true, http.StatusServiceUnavailable, "request_canceled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			controlplane.NewUpstreamHTTPClient = func() *http.Client {
				return &http.Client{Transport: probeTestTransport(func(req *http.Request) (*http.Response, error) {
					if test.cancelCaller {
						cancel()
						return nil, req.Context().Err()
					}
					return nil, test.transportErr
				})}
			}
			const body = `{"emby_base_url":"http://127.0.0.1:1","backend_username":"backend","backend_password":"fixture-password"}`
			req := withSameOrigin(httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/api/v1/upstream/probe", strings.NewReader(body)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(adminauth.CSRFHeader, f.csrf)
			req.AddCookie(f.cookie)
			rr := httptest.NewRecorder()
			f.h.ServeHTTP(rr, req)
			decodeEnvelope(t, rr, test.status, test.code)
		})
	}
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
		{controlplane.ErrUpstreamConflict, http.StatusConflict, "upstream_conflict"},
		{fmt.Errorf("%w: path is required", controlplane.ErrInvalidInput), http.StatusBadRequest, "invalid_request"},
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

func TestErrorEnvelopeKeepsFieldErrorsAndConflicts(t *testing.T) {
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
