package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type latestListFailureStore struct{ *MemoryStore }

func (*latestListFailureStore) ListPlaybackStates(context.Context, string, PlaybackStateFilter) ([]PlaybackState, error) {
	return nil, ErrStoreUnavailable
}

func TestLatestDistinguishesReadFailuresFromEmptyResult(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, query, upstreamBody, wantBody string
		wrapStore                           func(*MemoryStore) Store
		upstreamStatus, want, calls         int
	}{
		{
			name: "played state unavailable", want: http.StatusInternalServerError, wantBody: "latest unavailable\n",
			upstreamStatus: http.StatusOK, upstreamBody: `[]`,
			wrapStore: func(store *MemoryStore) Store { return &latestListFailureStore{store} },
		},
		{
			name: "explicit played overlay unavailable", query: "&IsPlayed=true",
			upstreamStatus: http.StatusOK, upstreamBody: `[{"Id":"movie","Type":"Movie"}]`, calls: 1,
			want: http.StatusInternalServerError, wantBody: "latest unavailable\n",
			wrapStore: func(store *MemoryStore) Store { return &failingOverlayStore{store} },
		},
		{
			name: "upstream status", upstreamStatus: http.StatusServiceUnavailable, upstreamBody: `{"Error":"upstream unavailable"}`, calls: 1,
			want: http.StatusBadGateway, wantBody: "backend unavailable\n",
		},
		{
			name: "empty", upstreamStatus: http.StatusOK, upstreamBody: `[]`, calls: 1,
			want: http.StatusOK, wantBody: "[]\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			server, store := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeRawJSON(w, test.upstreamStatus, []byte(test.upstreamBody))
			})
			if test.wrapStore != nil {
				server = NewServer(Config{GatewayBasePath: "/emby"}, test.wrapStore(store))
			}
			const path = "/emby/Users/gateway-user/Items/Latest?api_key=gateway-token"
			resp := httptest.NewRecorder()
			server.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path+test.query, nil))
			if resp.Code != test.want || resp.Body.String() != test.wantBody || int(calls.Load()) != test.calls {
				t.Errorf("response = %d %q, upstream calls = %d, want %d %q and %d calls",
					resp.Code, resp.Body.String(), calls.Load(), test.want, test.wantBody, test.calls)
			}
		})
	}
}
