package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResolveRoutePrecedenceAndNearMatches(t *testing.T) {
	t.Parallel()
	wsHeaders := func(r *http.Request) {
		r.Header.Set("Connection", "keep-alive, Upgrade")
		r.Header.Set("Upgrade", "websocket")
	}
	for _, tc := range []struct {
		name, method, rel string
		setup             func(*http.Request)
		kind              proxyRouteKind
		public, anonImg   bool
		cookie            resourceRouteKind
		user, item, event string
	}{
		{"authenticate", http.MethodPost, "/users/authenticatebyname/", nil, routeAuthenticate, true, false, resourceRouteNone, "authenticatebyname", "", ""},
		{"get authenticate falls to current user", http.MethodGet, "/Users/AuthenticateByName", nil, routeCurrentUser, false, false, resourceRouteNone, "AuthenticateByName", "", ""},
		{"public users beats current user", http.MethodGet, "/users/public/", nil, routePublicUsers, true, false, resourceRouteNone, "public", "", ""},
		{"post public users proxies", http.MethodPost, "/Users/Public", nil, routeUpstreamProxy, false, false, resourceRouteNone, "Public", "", ""},
		{"current user Me", http.MethodGet, "/Users/Me", nil, routeCurrentUser, false, false, resourceRouteNone, "Me", "", ""},
		{"current user trailing slash", http.MethodGet, "/Users/u1/", nil, routeCurrentUser, false, false, resourceRouteNone, "u1", "", ""},
		{"bare users path proxies", http.MethodGet, "/Users/", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"public system info", http.MethodGet, "/System/Info/Public", nil, routePublicSystemInfo, true, false, resourceRouteNone, "", "", ""},
		{"ping post", http.MethodPost, "/system/ping/", nil, routePing, true, false, resourceRouteNone, "", "", ""},
		{"ping delete proxies", http.MethodDelete, "/System/Ping", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"branding config", http.MethodGet, "/Branding/Configuration", nil, routeBrandingConfig, true, false, resourceRouteNone, "", "", ""},
		{"branding css", http.MethodGet, "/Branding/Css.css", nil, routeBrandingCSS, true, false, resourceRouteNone, "", "", ""},
		{"branding config post proxies", http.MethodPost, "/Branding/Configuration", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"logout", http.MethodPost, "/Sessions/Logout/", nil, routeLogout, false, false, resourceRouteNone, "", "", ""},

		{"anonymous item image", http.MethodGet, "/Items/123/Images/Primary", nil, routeAnonymousItemImage, false, true, resourceRouteImage, "", "", ""},
		{"anonymous item image indexed head", http.MethodHead, "/items/123/images/primary/0", nil, routeAnonymousItemImage, false, true, resourceRouteImage, "", "", ""},
		{"item image empty auth header proxies", http.MethodGet, "/Items/123/Images/Primary", func(r *http.Request) { r.Header.Set("X-Emby-Token", "") }, routeUpstreamProxy, false, true, resourceRouteImage, "", "", ""},
		{"item image resource cookie proxies", http.MethodGet, "/Items/123/Images/Primary", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: resourceCookieName, Value: "tok"}) }, routeUpstreamProxy, false, true, resourceRouteImage, "", "", ""},
		{"item image trailing slash not canonical", http.MethodGet, "/Items/123/Images/Primary/", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"item image non-decimal index proxies", http.MethodGet, "/Items/123/Images/Primary/abc", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"user image is cookie image not anonymous", http.MethodGet, "/Users/u1/Images/Primary", nil, routeUpstreamProxy, false, false, resourceRouteImage, "u1", "", ""},

		{"web subtitle route", http.MethodGet, "/videos/v1/gateway-subtitles/t1/stream.vtt", nil, routeWebSubtitle, false, false, resourceRouteMedia, "", "v1", ""},
		{"web subtitle wrong case proxies", http.MethodGet, "/Videos/v1/Gateway-Subtitles/t1/stream.vtt", nil, routeUpstreamProxy, false, false, resourceRouteMedia, "", "", ""},
		{"audio stop post", http.MethodPost, "/Videos/ActiveEncodings/Delete/", nil, routeAudioStop, false, false, resourceRouteNone, "", "", ""},
		{"audio stop delete", http.MethodDelete, "/Videos/ActiveEncodings", nil, routeAudioStop, false, false, resourceRouteNone, "", "", ""},
		{"audio stream route", http.MethodPost, "/videos/v1/audio/eag-1/index.m3u8", nil, routeAudioStream, false, false, resourceRouteNone, "", "v1", ""},
		{"audio stream wrong case proxies", http.MethodGet, "/Videos/v1/Audio/eag-1/index.m3u8", nil, routeUpstreamProxy, false, false, resourceRouteMedia, "", "", ""},

		{"playback start", http.MethodPost, "/Sessions/Playing", nil, routePlaybackReport, false, false, resourceRouteNone, "", "", "playing"},
		{"playback progress", http.MethodPost, "/sessions/playing/progress/", nil, routePlaybackReport, false, false, resourceRouteNone, "", "", "progress"},
		{"playback stopped", http.MethodPost, "/Sessions/Playing/Stopped", nil, routePlaybackReport, false, false, resourceRouteNone, "", "", "stopped"},
		{"playback ping", http.MethodPost, "/Sessions/Playing/Ping", nil, routePlaybackKeepalive, false, false, resourceRouteNone, "", "", ""},
		{"session capabilities full", http.MethodPost, "/Sessions/Capabilities/Full", nil, routeSessionCapabilities, false, false, resourceRouteNone, "", "", ""},
		{"display preferences get", http.MethodGet, "/DisplayPreferences/usersettings", nil, routeDisplayPreferences, false, false, resourceRouteNone, "", "", ""},
		{"display preferences delete proxies", http.MethodDelete, "/DisplayPreferences/usersettings", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"played item delete", http.MethodDelete, "/Users/u1/PlayedItems/i1", nil, routePlayedItem, false, false, resourceRouteNone, "u1", "i1", ""},
		{"favorite item post", http.MethodPost, "/Users/u1/FavoriteItems/i1", nil, routeFavoriteItem, false, false, resourceRouteNone, "u1", "i1", ""},
		{"item rating post", http.MethodPost, "/Users/u1/Items/i1/Rating", nil, routeItemRating, false, false, resourceRouteNone, "u1", "i1", ""},
		{"item userdata post", http.MethodPost, "/Users/u1/Items/i1/UserData", nil, routeItemUserData, false, false, resourceRouteNone, "u1", "i1", ""},
		{"item userdata get proxies", http.MethodGet, "/Users/u1/Items/i1/UserData", nil, routeUpstreamProxy, false, false, resourceRouteNone, "u1", "", ""},
		{"hide from resume post", http.MethodPost, "/Users/u1/Items/i1/HideFromResume", nil, routeHideFromResume, false, false, resourceRouteNone, "u1", "i1", ""},
		{"hide from resume delete proxies", http.MethodDelete, "/Users/u1/Items/i1/HideFromResume", nil, routeUpstreamProxy, false, false, resourceRouteNone, "u1", "", ""},
		{"resume items", http.MethodGet, "/Users/u1/Items/Resume/", nil, routeResumeItems, false, false, resourceRouteNone, "u1", "", ""},
		{"next up", http.MethodGet, "/Shows/NextUp", nil, routeNextUp, false, false, resourceRouteNone, "", "", ""},
		{"latest items", http.MethodGet, "/Users/u1/Items/Latest", nil, routeLatestItems, false, false, resourceRouteNone, "u1", "", ""},
		{"sessions get", http.MethodGet, "/Sessions", nil, routeSessions, false, false, resourceRouteNone, "", "", ""},
		{"personal items shows episodes", http.MethodGet, "/Shows/s1/Episodes", nil, routePersonalItems, false, false, resourceRouteNone, "", "", ""},

		{"websocket embywebsocket", http.MethodGet, "/embywebsocket/", wsHeaders, routeWebSocketUpgrade, false, false, resourceRouteNone, "", "", ""},
		{"websocket socket", http.MethodGet, "/socket", wsHeaders, routeWebSocketUpgrade, false, false, resourceRouteNone, "", "", ""},
		{"websocket without headers proxies", http.MethodGet, "/socket", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"websocket headers on playbackinfo", http.MethodGet, "/Items/i1/PlaybackInfo", wsHeaders, routePlaybackInfo, false, false, resourceRouteNone, "", "i1", ""},
		{"playbackinfo blank id proxies", http.MethodPost, "/Items/ /PlaybackInfo", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
		{"download get", http.MethodGet, "/Items/i1/Download", nil, routeDownload, false, false, resourceRouteMedia, "", "i1", ""},
		{"download trailing slash not cookie media", http.MethodHead, "/Items/i1/Download/", nil, routeDownload, false, false, resourceRouteNone, "", "i1", ""},
		{"download post proxies", http.MethodPost, "/Items/i1/Download", nil, routeUpstreamProxy, false, false, resourceRouteNone, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://gateway.test/emby"+strings.ReplaceAll(tc.rel, " ", "%20"), nil)
			if tc.setup != nil {
				tc.setup(req)
			}
			got := resolveRoute(req, tc.rel, "")
			if got.kind != tc.kind || got.public != tc.public || got.cookieRoute != tc.cookie ||
				got.anonymousImage != tc.anonImg || got.userID != tc.user || got.itemID != tc.item || got.playbackEvent != tc.event {
				t.Fatalf("resolveRoute(%s %q) = %+v, want kind=%d public=%v anon=%v cookie=%d user=%q item=%q event=%q",
					tc.method, tc.rel, got, tc.kind, tc.public, tc.anonImg, tc.cookie, tc.user, tc.item, tc.event)
			}
		})
	}
}

func TestProxyRouteDispatchAndExchangeParity(t *testing.T) {
	t.Parallel()
	var upstreamHits, refreshLogins, itemsCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/System/Info" && r.Header.Get("X-Emby-Token") == "backend-token":
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			refreshLogins.Add(1)
			writeTestJSON(w, map[string]any{"AccessToken": "refreshed-token", "ServerId": "backend-server", "User": map[string]any{"Id": "backend-user"}})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Sessions/Logout":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/backend-user/Items":
			if r.URL.Query().Get("Ids") != "" {
				writeTestJSON(w, map[string]any{"Items": []any{map[string]any{"Id": "i1", "Name": "Item 1", "Type": "Movie"}}, "TotalRecordCount": 1})
				return
			}
			if itemsCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("X-Emby-Token") != "refreshed-token" || r.URL.Query().Get("api_key") != "refreshed-token" {
				t.Errorf("retry auth = header %q query %q", r.Header.Get("X-Emby-Token"), r.URL.Query().Get("api_key"))
			}
			writeTestJSON(w, map[string]any{"Items": []any{map[string]any{"Id": "m1", "Type": "Movie", "ServerId": "backend-server"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/System/Info":
			writeTestJSON(w, map[string]any{"Id": "backend-server"})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/backend-user/Items/i1":
			writeTestJSON(w, map[string]any{"Id": "i1", "Name": "Item 1", "Type": "Movie"})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/i1/Download":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "post-forbidden")
		default:
			t.Errorf("unexpected upstream request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	store := testStore(upstream.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	store.PathPolicies = []PathPolicy{{ID: "deny-latest", Method: http.MethodGet, Path: "/Users/{id}/Items/Latest", Action: "deny", Reason: "blocked", Enabled: true}}
	server := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server", HTTPClient: upstream.Client()}, store)
	send := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://gateway.test/emby"+path, nil)
		req.Header.Set("X-Emby-Token", "gateway-token")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	if rec := send(http.MethodGet, "/Users/gateway-user/Items/Latest"); rec.Code != http.StatusForbidden || upstreamHits.Load() != 0 {
		t.Fatalf("policy-denied local route = %d hits=%d, want 403/0", rec.Code, upstreamHits.Load())
	}
	rec := send(http.MethodGet, "/Users/gateway-user/Items?api_key=gateway-token")
	if rec.Code != http.StatusOK || refreshLogins.Load() != 1 || itemsCalls.Load() != 2 || !strings.Contains(rec.Body.String(), `"gateway-server"`) || strings.Contains(rec.Body.String(), "backend-server") {
		t.Fatalf("upstream retry = %d logins=%d calls=%d body=%q", rec.Code, refreshLogins.Load(), itemsCalls.Load(), rec.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/Users/other/Items/Resume?Likes=true", http.StatusForbidden},
		{http.MethodGet, "/Users/gateway-user/Items/Resume?Likes=true", http.StatusBadRequest},
		{http.MethodGet, "/Items/i1/PlaybackInfo?IsFavorite=true", http.StatusBadRequest},
		{http.MethodPost, "/Sessions/Playing/Ping", http.StatusNoContent},
		{http.MethodGet, "/Users/Me", http.StatusOK},
		{http.MethodPost, "/Users/gateway-user/FavoriteItems/i1", http.StatusOK},
		{http.MethodGet, "/Users/gateway-user/Items?IsFavorite=true", http.StatusOK},
		{http.MethodPost, "/Items/i1/Download", http.StatusForbidden},
		{http.MethodGet, "/System/Info?IsFavorite=true", http.StatusOK},
		{http.MethodPost, "/Sessions/Logout", http.StatusOK},
	} {
		if r := send(tc.method, tc.path); r.Code != tc.want {
			t.Fatalf("%s %s = %d (%q), want %d", tc.method, tc.path, r.Code, r.Body.String(), tc.want)
		}
	}
	for _, event := range []string{"path_denied", "backend_token_refresh", "logout_success"} {
		if !hasAuditEvent(store, event) {
			t.Errorf("missing expected audit event %q in %+v", event, store.AuditLogs)
		}
	}
}
