package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProxyUserDataOverlaySelectsRecommendationsAndNowPlaying(t *testing.T) {
	t.Parallel()

	const item = `{"Id":"movie","Type":"Movie","UserData":{"Played":true,"IsFavorite":false,"Likes":true,"PlaybackPositionTicks":500},"MediaSources":[{"Id":"source","Type":"Video","RunTimeTicks":900}],"ProviderIds":{"Id":"provider","Type":"Movie"}}`
	for _, test := range []struct {
		path string
		json string
	}{
		{path: "/Movies/Recommendations", json: `[{"RecommendationType":"SimilarToRecentlyPlayed","Items":[` + item + `]}]`},
		{path: "/Sessions", json: `[{"Id":"session","DeviceId":"backend-device","MediaSources":[],"NowPlayingItem":` + item + `},{"Id":"other-session","DeviceId":"other-device"}]`},
	} {
		t.Run(test.path, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, test.json)
			}))
			defer upstream.Close()

			base := testStore(upstream.URL + "/emby")
			source := base.UpstreamSources["source"]
			source.ClientIdentity = backendIdentityForTest("backend-device")
			base.UpstreamSources["source"] = source
			store := &countingPlaybackStore{MemoryStore: base}
			session := testSession()
			store.Sessions[session.GatewayTokenHash] = session
			if err := store.SavePlaybackState(t.Context(), PlaybackState{
				GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID,
				ItemID: "movie", IsFavorite: true, PlaybackPositionTicks: 250,
			}); err != nil {
				t.Fatal(err)
			}

			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby"+test.path+"?api_key=gateway-token", nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			var groups []struct {
				Items          []map[string]any
				NowPlayingItem map[string]any
				UserData       map[string]any
			}
			decodeJSON(t, response.Body, &groups)
			if len(groups) != 1 || groups[0].UserData != nil {
				t.Fatalf("expected one wrapper without UserData, got %#v", groups)
			}
			media := groups[0].NowPlayingItem
			if len(groups[0].Items) == 1 {
				media = groups[0].Items[0]
			}
			userData, _ := mapField(media, "UserData")
			if _, hasLikes := userData["Likes"]; hasLikes || userData["IsFavorite"] != true ||
				userData["Played"] != false || userData["PlaybackPositionTicks"] != float64(250) {
				t.Errorf("nested UserData = %#v, want local favorite and position", userData)
			}
			if got := mustJSON(t, media["MediaSources"]); got != `[{"Id":"source","RunTimeTicks":900,"Type":"Video"}]` {
				t.Errorf("media sources changed: %s", got)
			}
			if got := mustJSON(t, media["ProviderIds"]); got != `{"Id":"provider","Type":"Movie"}` {
				t.Errorf("provider IDs changed: %s", got)
			}
			if len(store.batchItemIDs) != 1 || store.batchItemIDs[0] != "movie" {
				t.Errorf("batch lookup IDs = %v, want [movie]", store.batchItemIDs)
			}
		})
	}
}
