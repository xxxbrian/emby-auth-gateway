package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// drainEvents collects every queued observation without waiting.
func drainEvents(em *observe.Emitter) []observe.Event {
	var out []observe.Event
	for {
		select {
		case ev := <-em.Events():
			out = append(out, ev)
		default:
			return out
		}
	}
}

func eventsOf(events []observe.Event, kind observe.Kind) []observe.Event {
	var out []observe.Event
	for _, ev := range events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func TestServeHTTPCountsEachClientRequestOnceWithFinalStatus(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer backend.Close()
	store := testStore(backend.URL + "/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	em := observe.NewEmitter(64)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", HTTPClient: backend.Client(), Emitter: em}, store)

	for _, tc := range []struct {
		name, target string
		status       int
		class        string
		outcome      string
		session      bool
	}{
		{"anonymous local", "/emby/System/Ping", http.StatusOK, observe.Status2xx, observe.OutcomeOK, false},
		{"unauthenticated", "/emby/Users/gateway-user/Items", http.StatusUnauthorized, observe.Status4xx, observe.OutcomeOK, false},
		{"upstream failure served to the client", "/emby/Items/item-1/Similar?api_key=gateway-token", http.StatusInternalServerError, observe.Status5xx, observe.OutcomeError, true},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://gateway.test"+tc.target, nil))
		if rec.Code != tc.status {
			t.Fatalf("%s: status %d want %d", tc.name, rec.Code, tc.status)
		}
		events := drainEvents(em)
		requests := eventsOf(events, observe.KindRequest)
		if len(requests) != 1 || requests[0].StatusClass != tc.class || requests[0].Outcome != tc.outcome {
			t.Fatalf("%s: request events = %+v", tc.name, requests)
		}
		if got := len(eventsOf(events, observe.KindSession)) > 0; got != tc.session {
			t.Fatalf("%s: session liveness emitted = %v", tc.name, got)
		}
	}
}

func TestObserveRequestClassifiesAbortedResponses(t *testing.T) {
	em := observe.NewEmitter(8)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", Emitter: em}, NewMemoryStore())
	abort := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	}
	serve := func(ctx context.Context) (recovered any) {
		defer func() { recovered = recover() }()
		r := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Videos/1/stream", nil).WithContext(ctx)
		s.observeRequest(httptest.NewRecorder(), r, abort)
		return nil
	}

	if got := serve(context.Background()); got != http.ErrAbortHandler {
		t.Fatalf("panic not propagated: %v", got)
	}
	requests := eventsOf(drainEvents(em), observe.KindRequest)
	if len(requests) != 1 || requests[0].Outcome != observe.OutcomeError || requests[0].StatusClass != observe.Status0 {
		t.Fatalf("gateway abort = %+v", requests)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := serve(ctx); got != http.ErrAbortHandler {
		t.Fatalf("panic not propagated: %v", got)
	}
	requests = eventsOf(drainEvents(em), observe.KindRequest)
	if len(requests) != 1 || requests[0].Outcome != observe.OutcomeCanceled || requests[0].StatusClass != observe.Status2xx {
		t.Fatalf("client abort = %+v", requests)
	}
}

func TestUserDataSaveFailureEmitsReliabilityAndAudit(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), saveErr: errors.New("disk full")}
	store.Sessions[HashToken("gateway-token")] = testSession()
	em := observe.NewEmitter(64)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", Emitter: em}, store)

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "http://gateway.test/emby/Users/gateway-user/FavoriteItems/item-1?api_key=gateway-token", nil),
		httptest.NewRequest(http.MethodPost, "http://gateway.test/emby/Sessions/Playing/Progress?api_key=gateway-token", strings.NewReader(`{"ItemId":"item-1","PositionTicks":250}`)),
	} {
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s: status %d", req.URL.Path, rec.Code)
		}
		events := drainEvents(em)
		rel := eventsOf(events, observe.KindReliability)
		if len(rel) != 1 || rel[0].ErrorKind != observe.ReliabilityUserdataWrite || rel[0].UserID != "u1" {
			t.Fatalf("%s: reliability events = %+v", req.URL.Path, rel)
		}
		if reqs := eventsOf(events, observe.KindRequest); len(reqs) != 1 || reqs[0].Outcome != observe.OutcomeError {
			t.Fatalf("%s: request events = %+v", req.URL.Path, reqs)
		}
	}
	var audits []AuditLog
	for _, a := range store.AuditLogs {
		if a.Event == "userdata_write_failure" {
			audits = append(audits, a)
		}
	}
	if len(audits) != 2 || audits[0].Path != "/Users/gateway-user/FavoriteItems/item-1" || !strings.Contains(audits[0].Message, "disk full") || audits[0].GatewayUserID != "u1" {
		t.Fatalf("audits = %+v", audits)
	}
}

type failingOverlayStore struct {
	*MemoryStore
}

func (f *failingOverlayStore) ListPlaybackStatesByItemIDs(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*PlaybackState, error) {
	return nil, ErrStoreUnavailable
}

func TestOverlayFailureEmitsReliabilityAndThrottledAudit(t *testing.T) {
	store := &failingOverlayStore{MemoryStore: NewMemoryStore()}
	em := observe.NewEmitter(64)
	defer em.Close()
	s := NewServer(Config{GatewayBasePath: "/emby", Emitter: em}, store)
	session := testSession()
	r := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Users/gateway-user/Items", nil)
	value := func() any {
		return map[string]any{"Items": []any{map[string]any{"Id": "item-1", "Type": "Movie", "UserData": map[string]any{}}}}
	}

	s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, value(), session, upstreamRequestSnapshot{}, "gateway-token", "")
	s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, value(), session, upstreamRequestSnapshot{}, "gateway-token", "")
	rel := eventsOf(drainEvents(em), observe.KindReliability)
	if len(rel) != 2 || rel[0].ErrorKind != observe.ReliabilityOverlay {
		t.Fatalf("reliability events = %+v", rel)
	}
	count := func() int {
		n := 0
		for _, a := range store.AuditLogs {
			if a.Event == "overlay_failure" {
				n++
				if a.Path != "/Users/gateway-user/Items" || a.GatewayUserID != "u1" {
					t.Fatalf("audit = %+v", a)
				}
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("overlay audits = %d, want one per interval", n)
	}
	s.overlayAuditAt.Store(time.Now().Add(-overlayAuditInterval - time.Second).UnixNano())
	s.rewriteProxyJSONValueForRequestWithSnapshot(r.Context(), r, value(), session, upstreamRequestSnapshot{}, "gateway-token", "")
	if n := count(); n != 2 {
		t.Fatalf("overlay audits after interval = %d", n)
	}

	// A client that went away is not a gateway failure.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.rewriteProxyJSONValueForRequestWithSnapshot(ctx, r.WithContext(ctx), value(), session, upstreamRequestSnapshot{}, "gateway-token", "")
	if rel := eventsOf(drainEvents(em), observe.KindReliability); len(rel) != 1 {
		t.Fatalf("canceled overlay emitted: %+v", rel)
	}
}
