package gateway

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type latestListFailureStore struct{ *MemoryStore }

func (*latestListFailureStore) ListPlaybackStates(context.Context, string, domain.PlaybackStateFilter) ([]domain.PlaybackState, error) {
	return nil, domain.ErrStoreUnavailable
}

func TestLatestDistinguishesReadFailuresFromEmptyResult(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, query, upstreamBody, wantBody string
		wrapStore                           func(*MemoryStore) Store
		upstreamStatus, wantStatus, calls   int
	}{
		{
			name: "played state unavailable", wantStatus: http.StatusInternalServerError, wantBody: "latest unavailable\n",
			upstreamStatus: http.StatusOK, upstreamBody: `[]`,
			wrapStore: func(store *MemoryStore) Store { return &latestListFailureStore{store} },
		},
		{
			name: "explicit played overlay unavailable", query: "?IsPlayed=true",
			upstreamStatus: http.StatusOK, upstreamBody: `[{"Id":"movie","Type":"Movie"}]`, calls: 1,
			wantStatus: http.StatusInternalServerError, wantBody: "latest unavailable\n",
			wrapStore: func(store *MemoryStore) Store { return &failingOverlayStore{store} },
		},
		{
			name: "upstream status", upstreamStatus: http.StatusServiceUnavailable, upstreamBody: `{"Error":"upstream unavailable"}`, calls: 1,
			wantStatus: http.StatusBadGateway, wantBody: "backend unavailable\n",
		},
		{
			name: "empty", upstreamStatus: http.StatusOK, upstreamBody: `[]`, calls: 1,
			wantStatus: http.StatusOK, wantBody: "[]\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			memory := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeRawJSON(w, test.upstreamStatus, []byte(test.upstreamBody))
			})
			var store Store = memory
			if test.wrapStore != nil {
				store = test.wrapStore(memory)
			}
			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			const path = "/Users/gateway-user/Items/Latest"
			resp := playbackLifecycleRequest(t, server, http.MethodGet, path+test.query, "", test.wantStatus)
			if resp.Body.String() != test.wantBody || int(calls.Load()) != test.calls {
				t.Errorf("body = %q, upstream calls = %d, want %q and %d calls",
					resp.Body.String(), calls.Load(), test.wantBody, test.calls)
			}
		})
	}
}
