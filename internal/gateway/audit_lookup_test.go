package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
)

func TestRejectedRequestsSkipAuditLookups(t *testing.T) {
	t.Parallel()
	store := &auditLookupStore{countingOpsStore: countingOpsStore{MemoryStore: testStore("http://backend.invalid/emby")}}
	store.PathPolicies = []pathpolicy.Policy{{Method: http.MethodGet, Path: "/Items/*", Action: "deny", Enabled: true}}
	server := NewServer(Config{}, store)
	login := func(body, peer string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(body))
		req.RemoteAddr = peer
		reply := httptest.NewRecorder()
		server.ServeHTTP(reply, req)
		if reply.Code != want {
			t.Fatalf("login status = %d, want %d", reply.Code, want)
		}
	}
	const peer = "192.0.2.1:1234"
	for range 4 {
		login(`{"Username":"alice"}`, peer, http.StatusBadRequest)
	}
	if store.userLookups != 0 {
		t.Errorf("missing-credential username lookups = %d, want 0", store.userLookups)
	}
	for range loginFailureLimit {
		login(`{"Username":"alice","Pw":"wrong"}`, peer, http.StatusUnauthorized)
	}
	before := store.userLookups
	for range 4 {
		login(`{"Username":"alice","Pw":"alice-pass"}`, peer, http.StatusUnauthorized)
	}
	if extra := store.userLookups - before; extra != 0 || store.authentications != loginFailureLimit {
		t.Errorf("blocked username lookups = %d, total authentication lookups = %d, want 0/%d", extra, store.authentications, loginFailureLimit)
	}
	login(`{"Username":"alice","Pw":"alice-pass"}`, "192.0.2.2:1234", http.StatusOK)

	const token = "fixture?token"
	const rel = "/Items/" + token + "/Images/Primary"
	const redacted = "/Items/[redacted]/Images/Primary"
	escaped := url.PathEscape(token)
	target := "/emby/Items/" + escaped + "/Images/Primary"
	header := httptest.NewRequest(http.MethodGet, target+"?api_key=fixture-query", nil)
	query := httptest.NewRequest(http.MethodGet, target+"?api_key="+escaped, nil)
	cookie := httptest.NewRequest(http.MethodGet, target, nil)
	header.Header.Set("X-Emby-Token", token)
	cookie.AddCookie(&http.Cookie{Name: resourceCookieName, Value: token})
	for source, req := range map[string]*http.Request{"header": header, "query": query, "cookie": cookie} {
		start := len(store.AuditLogs)
		reply := httptest.NewRecorder()
		server.ServeHTTP(reply, req)
		if reply.Code != http.StatusForbidden || reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s denial status/cache = %d/%q, want 403/no-store", source, reply.Code, reply.Header().Get("Cache-Control"))
		}
		ex := server.testExchange(reply, req, rel, nil)
		ex.audit(req.Context(), "backend_auth_failure", "authentication unavailable", http.StatusServiceUnavailable)
		server.auditBackendTokenRefresh(ex, "/Override/%66"+escaped[1:], "backend_token_refresh", "refreshed", http.StatusOK)
		for index, want := range []string{redacted, redacted, "/Override/[redacted]"} {
			if entry := store.AuditLogs[start+index]; entry.Path != want || entry.GatewayUserID != "" {
				t.Errorf("%s %s audit path/user = %q/%q, want %q/empty", source, entry.Event, entry.Path, entry.GatewayUserID, want)
			}
		}
	}
	if store.finds != 0 || store.exists != 0 {
		t.Errorf("policy-denied session lookups = %d/%d, want 0/0", store.finds, store.exists)
	}
}

type auditLookupStore struct {
	countingOpsStore
	userLookups     int
	authentications int
}

func (s *auditLookupStore) FindGatewayUserByUsername(ctx context.Context, username string) (*domain.GatewayUser, error) {
	s.userLookups++
	return s.MemoryStore.FindGatewayUserByUsername(ctx, username)
}

func (s *auditLookupStore) AuthenticateGatewayUser(ctx context.Context, username, password string) (*domain.GatewayUser, error) {
	s.authentications++
	return s.MemoryStore.AuthenticateGatewayUser(ctx, username, password)
}
