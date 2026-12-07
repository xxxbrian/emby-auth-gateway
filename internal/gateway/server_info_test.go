package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestRefreshUpstreamServerInfoValidatesNamespaceOnce pins the startup probe
// count: refreshing server info probes /System/Info/Public once for the
// metadata and validates the anonymous image namespace against that same
// snapshot, so startup no longer probes the endpoint twice back to back.
func TestRefreshUpstreamServerInfoValidatesNamespaceOnce(t *testing.T) {
	var probes atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/System/Info/Public" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		probes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"backend-server","ServerName":"Emby","Version":"4.8.11.0"}`))
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	if err := server.RefreshUpstreamServerInfo(context.Background()); err != nil {
		t.Fatalf("refresh server info: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("public probe count = %d, want 1", got)
	}
	if _, ok := server.ValidatedAnonymousImageOrigin(context.Background()); !ok {
		t.Fatal("namespace was not validated by the refresh")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("validated origin re-probed upstream: %d probes", got)
	}
}
