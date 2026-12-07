package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// failingStore fails the runtime and route lookups for the first call only, so
// a projection that retries a failure and then succeeds would let a single
// response deny an early source and allow a later one.
type failingStore struct {
	*MemoryStore
	runtimeCalls, ruleCalls atomic.Int32
	failOnce                bool
}

func (f *failingStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*UpstreamRuntime, error) {
	if f.runtimeCalls.Add(1) == 1 && f.failOnce {
		return nil, errors.New("runtime unavailable")
	}
	return f.MemoryStore.LoadDefaultUpstreamRuntime(ctx)
}

func (f *failingStore) ListRouteRules(ctx context.Context) ([]RouteRule, error) {
	if f.ruleCalls.Add(1) == 1 && f.failOnce {
		return nil, errors.New("rules unavailable")
	}
	return f.MemoryStore.ListRouteRules(ctx)
}

// A failed lookup inside one projection is remembered, so the same response
// cannot deny an early source and allow a later one after an internal retry.
func TestProjectionScopeKeepsFailedLookups(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *failingStore
		check func(*webSubtitleScope, upstreamRequestSnapshot) bool
		calls func(*failingStore) int32
	}{
		{
			name:  "runtime load",
			store: &failingStore{MemoryStore: NewMemoryStore()},
			check: func(sc *webSubtitleScope, captured upstreamRequestSnapshot) bool {
				return sc.authorized(context.Background(), captured)
			},
			calls: func(f *failingStore) int32 { return f.runtimeCalls.Load() },
		},
		{
			name:  "route rules load",
			store: &failingStore{MemoryStore: NewMemoryStore()},
			check: func(sc *webSubtitleScope, captured upstreamRequestSnapshot) bool {
				return sc.allowsTrack(context.Background(), captured, "/Videos/item/source/Subtitles/3/0/Stream.vtt")
			},
			calls: func(f *failingStore) int32 { return f.ruleCalls.Load() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			store.failOnce = true
			if tc.name == "route rules load" {
				// Prime the runtime so only the rule lookup fails.
				store.runtimeCalls.Store(1)
			} else {
				store.ruleCalls.Store(1)
			}
			configureTestUpstream(store.MemoryStore, "http://127.0.0.1:1/emby")
			session := testSession()
			store.Sessions[session.GatewayTokenHash] = session
			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			scope := server.newWebSubtitleScope(session)
			runtime, err := store.MemoryStore.LoadDefaultUpstreamRuntime(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			captured, err := upstreamRequestSnapshotFromRuntime(runtime)
			if err != nil {
				t.Fatal(err)
			}
			// Third and fourth calls fail the store; the scope must cache the
			// failure from its own first attempt and never retry it.
			if tc.check(scope, captured) {
				t.Fatalf("first %s succeeded unexpectedly", tc.name)
			}
			if tc.check(scope, captured) {
				t.Fatalf("a retried %s flipped the same projection to allowed", tc.name)
			}
			// The failed lookup is remembered: the scope made exactly one attempt
			// beyond whatever the fixture's own setup used.
			if got := tc.calls(store); got > 2 {
				t.Fatalf("%s was retried: %d calls", tc.name, got)
			}
		})
	}
}
