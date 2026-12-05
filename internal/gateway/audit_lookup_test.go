package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRejectedRequestsSkipAuditLookups(t *testing.T) {
	t.Parallel()
	store := &auditLookupStore{countingOpsStore: countingOpsStore{MemoryStore: testStore("http://backend.invalid/emby")}}
	store.PathPolicies = []PathPolicy{{Method: http.MethodGet, Path: "/Fixture/Denied/*", Action: "deny", Enabled: true}}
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

	for range 4 {
		req := httptest.NewRequest(http.MethodGet, "/emby/Fixture/Denied/fixture-token?api_key=fixture-query", nil)
		req.Header.Set("X-Emby-Token", "fixture-token")
		reply := httptest.NewRecorder()
		server.ServeHTTP(reply, req)
		if reply.Code != http.StatusForbidden || reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("denied status/cache = %d/%q, want 403/no-store", reply.Code, reply.Header().Get("Cache-Control"))
		}
	}
	if store.finds != 0 || store.exists != 0 {
		t.Errorf("policy-denied session lookups = %d/%d, want 0/0", store.finds, store.exists)
	}
	if last := store.AuditLogs[len(store.AuditLogs)-1]; last.Path != "/Fixture/Denied/[redacted]" || last.GatewayUserID != "" {
		t.Errorf("denial audit path/user = %q/%q, want redacted path and empty user", last.Path, last.GatewayUserID)
	}
}

type auditLookupStore struct {
	countingOpsStore
	userLookups     int
	authentications int
}

func (s *auditLookupStore) FindGatewayUserByUsername(ctx context.Context, username string) (*GatewayUser, error) {
	s.userLookups++
	return s.MemoryStore.FindGatewayUserByUsername(ctx, username)
}

func (s *auditLookupStore) AuthenticateGatewayUser(ctx context.Context, username, password string) (*GatewayUser, error) {
	s.authentications++
	return s.MemoryStore.AuthenticateGatewayUser(ctx, username, password)
}
