package gateway

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
)

func TestResolveRoutePrecedenceAndNearMatches(t *testing.T) {
	t.Parallel()
	upgrade := http.Header{"Connection": {"keep-alive, Upgrade"}, "Upgrade": {"websocket"}}
	server := &Server{cfg: Config{GatewayBasePath: "/emby"}}
	for _, tc := range []struct {
		method, path string
		headers      http.Header
		want         proxyRouteKind
	}{
		{http.MethodPost, "/users/authenticatebyname/", nil, routeAuthenticate},
		{http.MethodGet, "/Users/AuthenticateByName", nil, routeCurrentUser},
		{http.MethodGet, "/users/public/", nil, routePublicUsers},
		{http.MethodPost, "/Users/Public", nil, routeUpstreamProxy},
		{http.MethodPost, "/Sessions/Logout/", nil, routeLogout},
		{http.MethodHead, "/items/123/images/primary/0", nil, routeAnonymousItemImage},
		{http.MethodGet, "/Items/123/Images/Primary", http.Header{"X-Emby-Token": {""}}, routeUpstreamProxy},
		{http.MethodGet, "/Items/123/Images/Primary", http.Header{"Cookie": {resourceCookieName + "=token"}}, routeUpstreamProxy},
		{http.MethodGet, "/Items/123/Images/Primary/", nil, routeUpstreamProxy},
		{http.MethodGet, "/videos/v1/gateway-subtitles/t1/stream.vtt", nil, routeWebSubtitle},
		{http.MethodGet, "/Videos/v1/Gateway-Subtitles/t1/stream.vtt", nil, routeUpstreamProxy},
		{http.MethodPost, "/videos/v1/audio/eag-1/index.m3u8", nil, routeAudioStream},
		{http.MethodGet, "/Videos/v1/Audio/eag-1/index.m3u8", nil, routeUpstreamProxy},
		{http.MethodPost, "/sessions/playing/progress/", nil, routePlaybackReport},
		{http.MethodPost, "/Sessions/Playing/Ping", nil, routePlaybackKeepalive},
		{http.MethodDelete, "/Users/u1/PlayedItems/i1", nil, routePlayedItem},
		{http.MethodGet, "/Users/u1/Items/i1/UserData", nil, routeUpstreamProxy},
		{http.MethodGet, "/Users/u1/Items/Resume/", nil, routeResumeItems},
		{http.MethodGet, "/embywebsocket/", upgrade, routeWebSocketUpgrade},
		{http.MethodGet, "/socket", nil, routeUpstreamProxy},
		{http.MethodGet, "/Items/i1/PlaybackInfo", upgrade, routePlaybackInfo},
		{http.MethodPost, "/Items/%20/PlaybackInfo", nil, routeUpstreamProxy},
		{http.MethodHead, "/Items/i1/Download/", nil, routeDownload},
		{http.MethodPost, "/Items/i1/Download", nil, routeUpstreamProxy},
	} {
		req := httptest.NewRequest(tc.method, "/emby"+tc.path, nil)
		req.Header = tc.headers
		if route, ok := server.resolveProxyRoute(req); !ok || route.kind != tc.want {
			t.Errorf("%s %s headers %v selected route %d, want %d", tc.method, tc.path, tc.headers, route.kind, tc.want)
		}
	}
}

func TestProxyRouteDispatchAndExchangeParity(t *testing.T) {
	t.Parallel()
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/emby/Items/i1/Download" || r.Header.Get("X-Emby-Token") != "backend-token" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	store.PathPolicies = []pathpolicy.Policy{{ID: "deny-latest", Method: http.MethodGet, Path: "/Users/{id}/Items/Latest", Action: "deny", Reason: "blocked", Enabled: true}}
	server := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server", HTTPClient: upstream.Client()}, store)
	for _, tc := range []struct {
		method, path string
		want         int
		upstreamHits int32
	}{
		{http.MethodGet, "/Users/gateway-user/Items/Latest", http.StatusForbidden, 0},
		{http.MethodGet, "/Users/other/Items/Resume?Likes=true", http.StatusForbidden, 0},
		{http.MethodPost, "/Users/other/FavoriteItems/i1/Delete", http.StatusForbidden, 0},
		{http.MethodPost, "/Users/other/PlayedItems/i1/Delete", http.StatusForbidden, 0},
		{http.MethodPost, "/Users/other/Items/i1/Rating/Delete", http.StatusForbidden, 0},
		{http.MethodGet, "/Users/gateway-user/Items/Resume?Likes=true", http.StatusBadRequest, 0},
		{http.MethodGet, "/Items/i1/PlaybackInfo?IsFavorite=true", http.StatusBadRequest, 0},
		{http.MethodPost, "/Sessions/Playing/Ping", http.StatusNoContent, 0},
		{http.MethodPost, "/Items/i1/Download", http.StatusForbidden, 1},
	} {
		req := httptest.NewRequest(tc.method, "/emby"+tc.path, nil)
		req.Header.Set("X-Emby-Token", "gateway-token")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != tc.want || upstreamHits.Load() != tc.upstreamHits {
			t.Fatalf("%s %s = %d with %d upstream calls, want %d with %d calls",
				tc.method, tc.path, rec.Code, upstreamHits.Load(), tc.want, tc.upstreamHits)
		}
	}
}
