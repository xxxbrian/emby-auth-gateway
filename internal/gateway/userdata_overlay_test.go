package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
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
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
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

func TestFilteredSessionsOnlyOverlaySelectedDevice(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, []map[string]any{
			{"Id": "selected", "DeviceId": "backend-device", "NowPlayingItem": map[string]any{"Id": "selected-movie", "Type": "Movie", "Name": "Current title"}},
			{"Id": "excluded", "DeviceId": "other-device", "NowPlayingItem": map[string]any{"Id": "excluded-movie", "Type": "Movie", "Name": "Other device title"}},
		})
	}))
	defer upstream.Close()
	store := testStore(upstream.URL + "/emby")
	source := store.UpstreamSources["source"]
	source.ClientIdentity = backendIdentityForTest("backend-device")
	store.UpstreamSources["source"] = source
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	for _, id := range []string{"selected-movie", "excluded-movie"} {
		if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
			GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID,
			ItemID: id, ItemType: "Movie", ItemName: "Stored title", IsFavorite: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/Sessions?api_key=gateway-token", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
	}
	var sessions []map[string]any
	decodeJSON(t, response.Body, &sessions)
	if len(sessions) != 1 || sessions[0]["Id"] != "selected" {
		t.Fatalf("sessions = %v, want only the selected backend device", sessions)
	}
	item, _ := mapField(sessions[0], "NowPlayingItem")
	userData, _ := mapField(item, "UserData")
	if userData["IsFavorite"] != true {
		t.Errorf("selected UserData = %v, want the local favorite", userData)
	}
	for id, title := range map[string]string{"selected-movie": "Current title", "excluded-movie": "Stored title"} {
		state, err := store.FindPlaybackState(t.Context(), session.GatewayUserID, id)
		if err != nil || state == nil || state.ItemName != title {
			t.Errorf("stored item %s = %#v, %v, want title %q", id, state, err, title)
		}
	}
}
