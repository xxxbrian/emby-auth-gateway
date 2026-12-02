package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func TestDoUpstreamWrapsBodyAndEmitsOneAttempt(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "backend-token" {
			t.Errorf("upstream auth header = %q", r.Header.Get("X-Emby-Token"))
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	defer backend.Close()
	em := observe.NewEmitter(8)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", HTTPClient: backend.Client(), Emitter: em}, NewMemoryStore())
	upstream := upstreamRequestSnapshot{baseURL: backend.URL, token: "backend-token", userID: "backend-user"}
	target, _ := url.Parse(backend.URL + "/System/Info")

	req, err := s.newUpstreamRequest(t.Context(), http.MethodGet, target, nil, http.Header{"X-Emby-Token": {"gateway-token"}}, nil, upstream)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.doUpstream(nil, req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, ok := resp.Body.(*onceReadCloser); !ok {
		t.Fatalf("body %T is not close-once", resp.Body)
	}
	attempts := eventsOf(drainEvents(em), observe.KindUpstreamRequest)
	if len(attempts) != 1 || attempts[0].StatusClass != observe.Status4xx || attempts[0].Outcome != observe.OutcomeOK {
		t.Fatalf("attempt events = %+v", attempts)
	}
}

func TestDoUpstreamTransportErrorKeepsCause(t *testing.T) {
	em := observe.NewEmitter(8)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", Emitter: em}, NewMemoryStore())
	cause := errors.New("dial refused")
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, cause })}
	req, _ := http.NewRequest(http.MethodGet, "http://upstream.test/System/Info", nil)

	resp, err := s.doUpstream(client, req)
	var attemptErr *upstreamAttemptError
	if resp != nil || !errors.As(err, &attemptErr) || !errors.Is(err, cause) {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	attempts := eventsOf(drainEvents(em), observe.KindUpstreamRequest)
	if len(attempts) != 1 || attempts[0].Outcome != observe.OutcomeError {
		t.Fatalf("attempt events = %+v", attempts)
	}
}

func TestDoUpstreamWithRefreshHonoursNoRetry(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer backend.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", HTTPClient: backend.Client()}, NewMemoryStore())
	upstream := upstreamRequestSnapshot{baseURL: backend.URL, token: "backend-token", userID: "backend-user"}
	calls := 0

	result, err := s.doUpstreamWithRefresh(t.Context(), upstream, upstreamCall{
		build: func(up upstreamRequestSnapshot, retry bool) (*http.Request, error) {
			if retry {
				t.Fatal("retried despite noRetry")
			}
			target, _ := url.Parse(up.baseURL + "/Items")
			return s.newUpstreamRequest(t.Context(), http.MethodGet, target, nil, nil, nil, up)
		},
		noRetry: func(resp *http.Response) bool { calls++; return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer result.resp.Body.Close()
	if result.resp.StatusCode != http.StatusUnauthorized || calls != 1 || hits.Load() != 1 || result.refreshErr != nil {
		t.Fatalf("status=%d noRetry calls=%d hits=%d refreshErr=%v", result.resp.StatusCode, calls, hits.Load(), result.refreshErr)
	}
}
