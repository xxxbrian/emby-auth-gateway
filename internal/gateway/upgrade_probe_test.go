package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWebSocketForbiddenRechecksOnReconnect(t *testing.T) {
	var probes, handshakes atomic.Int32
	host := newUpgradeTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			probes.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/emby/embywebsocket":
			if handshakes.Add(1) == 2 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			switchWebSocket(t, w)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	requireSwitchingProtocols(t, upgradeHandshake(t, host))
	if status := upgradeHandshake(t, host); !strings.HasPrefix(status, "HTTP/1.1 502") {
		t.Fatalf("rejected handshake status: %s", status)
	}
	requireSwitchingProtocols(t, upgradeHandshake(t, host))
	if probes.Load() != 2 || handshakes.Load() != 3 {
		t.Fatalf("probes=%d handshakes=%d", probes.Load(), handshakes.Load())
	}
}

func TestUpgradeProbeScopeAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upgradeProbeCache
		up := upstreamRequestSnapshot{sourceID: "source", generationID: "first", token: "original"}
		defaultURL := "https://primary.test"
		calls := 0
		check := func(want int) {
			t.Helper()
			status, err := cache.probe(t.Context(), defaultURL, up, func(context.Context, string, upstreamRequestSnapshot) (int, error) {
				calls++
				return http.StatusOK, nil
			})
			if err != nil || status != http.StatusOK || calls != want {
				t.Fatalf("status=%d err=%v calls=%d want %d", status, err, calls, want)
			}
		}
		check(1)
		up.endpointKey, up.baseURL = "cdn", "https://cdn.test"
		time.Sleep(upgradeProbeTTL - time.Millisecond)
		check(1)
		time.Sleep(time.Millisecond)
		check(2)
		up.generationID = "second"
		check(3)
		up.token = "replacement"
		check(4)
		defaultURL = "https://new.test"
		check(5)
	})
}

func TestUpgradeProbeLateFailureKeepsReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upgradeProbeCache
		var calls atomic.Int32
		up := upstreamRequestSnapshot{sourceID: "source"}
		release := make(chan struct{})
		check := func() int {
			status, err := cache.probe(t.Context(), "https://primary.test", up, func(context.Context, string, upstreamRequestSnapshot) (int, error) {
				if calls.Add(1) == 1 {
					<-release
					return http.StatusServiceUnavailable, nil
				}
				return http.StatusOK, nil
			})
			if err != nil {
				t.Errorf("probe: %v", err)
			}
			return status
		}
		first := make(chan int, 1)
		go func() { first <- check() }()
		synctest.Wait()
		cache.invalidate(up)
		if check() != http.StatusOK {
			t.Error("replacement probe failed")
		}
		close(release)
		if <-first != http.StatusServiceUnavailable || check() != http.StatusOK || calls.Load() != 2 {
			t.Errorf("expected the replacement to remain cached, got %d probes", calls.Load())
		}
	})
}

func TestUpgradeProbeConcurrentDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upgradeProbeCache
		var calls atomic.Int32
		owner, cancelOwner := context.WithCancel(t.Context())
		waiter, cancelWaiter := context.WithCancel(t.Context())
		probe := func(ctx context.Context) error {
			_, err := cache.probe(ctx, "https://primary.test", upstreamRequestSnapshot{}, func(ctx context.Context, _ string, _ upstreamRequestSnapshot) (int, error) {
				if calls.Add(1) == 1 {
					<-ctx.Done()
					return 0, ctx.Err()
				}
				return http.StatusOK, nil
			})
			return err
		}
		ownerResult := make(chan error, 1)
		waiterResult := make(chan error, 1)
		go func() { ownerResult <- probe(owner) }()
		synctest.Wait()
		go func() { waiterResult <- probe(waiter) }()
		for range 8 {
			go func() {
				if err := probe(t.Context()); err != nil {
					t.Errorf("connected client: %v", err)
				}
			}()
		}
		synctest.Wait()
		cancelWaiter()
		if err := <-waiterResult; !errors.Is(err, context.Canceled) || calls.Load() != 1 {
			t.Errorf("canceled waiter: err=%v probes=%d", err, calls.Load())
		}
		cancelOwner()
		if err := <-ownerResult; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled owner: %v", err)
		}
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("want one replacement probe for all remaining clients, got %d probes total", calls.Load())
		}
	})
}
