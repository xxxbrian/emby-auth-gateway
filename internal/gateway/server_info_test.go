package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// refreshProbeBackend serves the Emby public info probe and counts it. mode ""
// answers with serverID, "unavailable" is a 503, anything else is that ID.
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
			return
		}
		writeTestJSON(w, map[string]any{"Id": cmp.Or(mode, serverID), "ServerName": "Emby", "Version": "4.8.11.0"})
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

func (s *failingServerInfoStore) UpdateUpstreamServerInfo(context.Context, domain.UpstreamServerInfoUpdate) error {
	return s.writeErr
}

// TestRefreshUpstreamServerInfoOutcomes pins every refresh outcome through the
// real entry point. One /System/Info/Public probe serves both results: a
// successful probe records the origin even when the metadata write fails, and a
// namespace failure keeps its classification, redacted message and original
// cause while leaving the origin unavailable.
func TestRefreshUpstreamServerInfoOutcomes(t *testing.T) {
	const serverID = "backend-server"
	const topologyUnavailable = "anonymous image singleton topology unavailable"
	writeErr := errors.New("metadata write failed")
	corrupt := func(store *MemoryStore) {
		store.UpstreamSources["source-2"] = domain.UpstreamSource{ID: "source-2", Key: "default", ServerID: serverID, BackendUsername: "backend", ClientIdentity: backendIdentityForTest("device")}
	}
	cases := []struct {
		name, mode string
		ctx        context.Context
		mutate     func(*MemoryStore)
		probes     int32
		writeErr   error
		cause      error
		message    string
		want       AnonymousImageNamespaceErrorKind
		validated  bool
	}{
		{name: "write succeeds", probes: 1, validated: true},
		{name: "write error keeps origin", probes: 1, writeErr: writeErr, validated: true},
		{name: "unavailable topology", mutate: func(store *MemoryStore) {
			store.UpstreamSources, store.UpstreamEndpoints = map[string]domain.UpstreamSource{}, map[string]domain.UpstreamEndpoint{}
		}, cause: domain.ErrUpstreamNotFound, message: topologyUnavailable, want: AnonymousImageNamespaceStaticError},
		{name: "invalid topology", mutate: corrupt, cause: domain.ErrInvalidUpstreamTopology, message: topologyUnavailable, want: AnonymousImageNamespaceStaticError},
		{name: "canceled runtime lookup", ctx: canceledContext(), cause: context.Canceled, message: topologyUnavailable, want: AnonymousImageNamespaceStaticError},
		{name: "server id mismatch", mode: "other-server", probes: 1, cause: domain.ErrUpstreamServerInfoConflict, message: "anonymous image backend server identity mismatch", want: AnonymousImageNamespaceMismatchError},
		{name: "probe unavailable", mode: "unavailable", probes: 1, message: "anonymous image active endpoint probe unavailable", want: AnonymousImageNamespaceTransientError},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			backend, probes := refreshProbeBackend(t, serverID, testCase.mode)
			store := anonymousImageTestStore(backend.URL+"/emby", serverID)
			if testCase.mutate != nil {
				testCase.mutate(store)
			}
			var target Store = store
			if testCase.writeErr != nil {
				target = &failingServerInfoStore{MemoryStore: store, writeErr: testCase.writeErr}
			}
			server := NewServer(Config{GatewayBasePath: "/emby"}, target)

			err := server.RefreshUpstreamServerInfo(cmp.Or(testCase.ctx, context.Background()))
			var namespaceErr *AnonymousImageNamespaceError
			switch {
			case testCase.validated:
				// The probe proved the origin, so it stays usable and only a
				// metadata write error may surface.
				if !errors.Is(err, testCase.writeErr) || errors.As(err, &namespaceErr) {
					t.Fatalf("refresh err=%v, want %v only", err, testCase.writeErr)
				}
			default:
				if !errors.As(err, &namespaceErr) || namespaceErr.Kind != testCase.want {
					t.Fatalf("refresh err=%v, want namespace kind %d", err, testCase.want)
				}
				// The redacted message is what startup logs; the original cause
				// stays available to errors.Is without leaking store detail.
				if err.Error() != testCase.message || testCase.cause != nil && !errors.Is(err, testCase.cause) {
					t.Fatalf("refresh err=%v, want message %q and cause %v", err, testCase.message, testCase.cause)
				}
			}
			if _, ok := server.ValidatedAnonymousImageOrigin(context.Background()); ok != testCase.validated {
				t.Fatalf("origin available = %v, want %v", ok, testCase.validated)
			}
			if got := probes.Load(); got != testCase.probes {
				t.Fatalf("probes=%d, want %d", got, testCase.probes)
			}
		})
	}
}
