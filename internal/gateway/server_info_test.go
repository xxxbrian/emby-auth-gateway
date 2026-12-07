package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// refreshProbeBackend serves the Emby public info probe and counts it. mode ""
// answers with serverID, "mismatch" with another server, otherwise 503.
func refreshProbeBackend(t *testing.T, serverID, mode string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var probes atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/System/Info/Public" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		probes.Add(1)
		if mode == "unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			writeTestJSON(w, map[string]any{"Id": cmp.Or(mode, serverID), "ServerName": "Emby", "Version": "4.8.11.0"})
		}
	}))
	t.Cleanup(backend.Close)
	return backend, &probes
}

// failingServerInfoStore fails only the metadata write so the namespace path
// after the same probe still runs.
type failingServerInfoStore struct {
	*MemoryStore
	writeErr error
}

func (s *failingServerInfoStore) UpdateUpstreamServerInfo(context.Context, UpstreamServerInfoUpdate) error {
	return s.writeErr
}

// TestRefreshUpstreamServerInfoValidatesOnce keeps the startup probe count at
// one: the same /System/Info/Public probe refreshes metadata and validates the
// anonymous image namespace.
func TestRefreshUpstreamServerInfoValidatesOnce(t *testing.T) {
	backend, probes := refreshProbeBackend(t, "backend-server", "")
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	if err := server.RefreshUpstreamServerInfo(context.Background()); err != nil {
		t.Fatalf("refresh server info: %v", err)
	}
	if _, ok := server.ValidatedAnonymousImageOrigin(context.Background()); !ok || probes.Load() != 1 {
		t.Fatalf("origin ok=%v probes=%d, want true/1", ok, probes.Load())
	}
}

// TestRefreshUpstreamServerInfoKeepsOriginOnWriteError pins that a failed
// metadata write after a successful identity probe still validates the
// namespace with the runtime-key recheck, keeps the origin available, and
// returns the write error with one probe.
func TestRefreshUpstreamServerInfoKeepsOriginOnWriteError(t *testing.T) {
	backend, probes := refreshProbeBackend(t, "backend-server", "")
	store := &failingServerInfoStore{MemoryStore: NewMemoryStore(), writeErr: errors.New("metadata write failed")}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	err := server.RefreshUpstreamServerInfo(context.Background())
	var namespaceErr *AnonymousImageNamespaceError
	if !errors.Is(err, store.writeErr) || errors.As(err, &namespaceErr) {
		t.Fatalf("refresh err=%v, want the metadata write error only", err)
	}
	if _, ok := server.ValidatedAnonymousImageOrigin(context.Background()); !ok || probes.Load() != 1 {
		t.Fatalf("origin ok=%v probes=%d, want true/1", ok, probes.Load())
	}
}

// TestRefreshUpstreamServerInfoKeepsNamespaceFailureKinds pins the validator's
// classification through refresh and its fail-closed clearing of the origin.
func TestRefreshUpstreamServerInfoKeepsNamespaceFailureKinds(t *testing.T) {
	const serverID = "backend-server"
	cases := []struct {
		name, mode string
		mutate     func(store *MemoryStore)
		want       AnonymousImageNamespaceErrorKind
	}{
		{name: "unavailable topology", mutate: func(store *MemoryStore) {
			store.UpstreamSources, store.UpstreamEndpoints = map[string]UpstreamSource{}, map[string]UpstreamEndpoint{}
		}, want: AnonymousImageNamespaceStaticError},
		{name: "invalid topology", mutate: func(store *MemoryStore) {
			store.UpstreamSources["source-2"] = UpstreamSource{ID: "source-2", Key: "default", ServerID: serverID, BackendUsername: "backend", ClientIdentity: backendIdentityForTest("device")}
		}, want: AnonymousImageNamespaceStaticError},
		{name: "server id mismatch", mode: "other-server", want: AnonymousImageNamespaceMismatchError},
		{name: "probe unavailable", mode: "unavailable", want: AnonymousImageNamespaceTransientError},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			backend, probes := refreshProbeBackend(t, serverID, testCase.mode)
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			if testCase.mutate != nil {
				testCase.mutate(store)
			}
			server := NewServer(Config{GatewayBasePath: "/emby"}, store)

			err := server.RefreshUpstreamServerInfo(context.Background())
			var namespaceErr *AnonymousImageNamespaceError
			if !errors.As(err, &namespaceErr) || namespaceErr.Kind != testCase.want {
				t.Fatalf("refresh err=%v, want namespace kind %d", err, testCase.want)
			}
			if _, ok := server.ValidatedAnonymousImageOrigin(context.Background()); ok {
				t.Fatal("failed refresh left an origin available")
			}
			if got := probes.Load(); got > 1 {
				t.Fatalf("probes=%d, want at most 1", got)
			}
		})
	}
}
