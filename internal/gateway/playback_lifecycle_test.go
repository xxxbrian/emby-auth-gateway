package gateway

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

const lifecycleMovieRuntime = 30 * 60 * embyTicksPerSecond

func TestPlaybackLifecycleWatchedRewatchStaysResumable(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		runtime        int64
		wantPercentage any
	}{
		{name: "known runtime", runtime: lifecycleMovieRuntime, wantPercentage: 50.0},
		{name: "unknown runtime"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			const upstreamItems = "/emby/Users/backend-user/Items"
			const gatewayItems = "/Users/gateway-user/Items"
			movie := map[string]any{
				"Id": "movie", "Name": "Movie", "Type": "Movie", "RunTimeTicks": test.runtime,
				"UserData": map[string]any{"PlayedPercentage": 100},
			}
			backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case upstreamItems:
					writeTestJSON(writer, map[string]any{"Items": []any{movie}, "TotalRecordCount": 1})
				case upstreamItems + "/movie":
					writeTestJSON(writer, movie)
				default:
					t.Errorf("unexpected backend request %s", request.URL.Path)
					http.NotFound(writer, request)
				}
			}))
			defer backend.Close()

			server, store := newPlaybackLifecycleServer()
			configureTestUpstream(store, backend.URL+"/emby")
			previousPlay := time.Now().UTC().Add(-time.Hour)
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID:    "u1",
				ItemID:           "movie",
				ItemName:         "Movie",
				ItemType:         "Movie",
				RunTimeTicks:     test.runtime,
				Played:           true,
				PlayCount:        2,
				PlayedPercentage: floatPtr(100),
				LastPlayedDate:   &previousPlay,
			}); err != nil {
				t.Fatal(err)
			}
			type item struct {
				ID       string         `json:"Id"`
				UserData map[string]any `json:"UserData"`
			}
			response := playbackLifecycleRequest(t, server, http.MethodGet, gatewayItems+"/movie", "", http.StatusOK)
			var completed item
			decodeJSON(t, response.Body, &completed)
			if data := completed.UserData; data["Played"] != true || data["PlaybackPositionTicks"] != 0.0 || data["PlayedPercentage"] != 100.0 {
				t.Fatalf("completed UserData = %+v, want watched at 100%% with no resume position", data)
			}

			playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Progress", `{"ItemId":"movie","PositionTicks":9000000000,"Played":false,"PlayedPercentage":100}`, http.StatusNoContent)
			playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Stopped", `{"ItemId":"movie"}`, http.StatusNoContent)
			state := playbackLifecycleState(t, store, "movie")
			if !state.Played || state.PlayCount != 2 || state.PlaybackPositionTicks != lifecycleMovieRuntime/2 || !state.IsResumable() {
				t.Errorf("rewatch state = %+v, want watched and resumable halfway", state)
			}
			var storedPercentage any
			if state.PlayedPercentage != nil {
				storedPercentage = *state.PlayedPercentage
			}
			if storedPercentage != test.wantPercentage {
				t.Errorf("stored percentage = %v, want %v", storedPercentage, test.wantPercentage)
			}
			if state.LastPlayedDate == nil || !state.LastPlayedDate.After(previousPlay) {
				t.Errorf("last played = %v, want date after %v", state.LastPlayedDate, previousPlay)
			}

			response = playbackLifecycleRequest(t, server, http.MethodGet, gatewayItems+"/Resume", "", http.StatusOK)
			var page struct{ Items []item }
			decodeJSON(t, response.Body, &page)
			if len(page.Items) != 1 || page.Items[0].ID != "movie" {
				t.Fatalf("resume items = %+v, want only movie", page.Items)
			}
			data := page.Items[0].UserData
			if data["Played"] != true || data["PlaybackPositionTicks"] != float64(lifecycleMovieRuntime/2) {
				t.Errorf("rewatch UserData = %+v, want watched and resumable halfway", data)
			}
			if percentage, present := data["PlayedPercentage"]; percentage != test.wantPercentage || present != (test.wantPercentage != nil) {
				t.Errorf("rewatch PlayedPercentage = %v (present %v), want %v", percentage, present, test.wantPercentage)
			}
		})
	}
}

func TestPlaybackLifecycleResumeFiltersResolvedWatchedContainers(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ids := strings.Split(request.URL.Query().Get("Ids"), ",")
		if request.URL.Path != "/emby/Users/backend-user/Items" || len(ids) == 0 || ids[0] == "" {
			t.Errorf("unexpected backend request %s", request.URL)
			http.NotFound(writer, request)
			return
		}
		items := slices.DeleteFunc([]map[string]any{
			{"Id": "series", "Type": "Series", "RecursiveItemCount": 2},
			{"Id": "season", "Type": "Season", "SeriesId": "series", "ChildCount": 2},
			{"Id": "movie", "Type": "Movie"},
		}, func(item map[string]any) bool { return !slices.Contains(ids, item["Id"].(string)) })
		writeTestJSON(writer, map[string]any{"TotalRecordCount": len(items), "Items": items})
	}))
	defer backend.Close()
	server, store := newPlaybackLifecycleServer()
	configureTestUpstream(store, backend.URL+"/emby")
	now := time.Now().UTC()
	for index, id := range []string{"series", "season", "movie"} {
		if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
			GatewayUserID:         "u1",
			ItemID:                id,
			Played:                id != "movie",
			PlaybackPositionTicks: lifecycleMovieRuntime / 2,
			UpdatedAt:             now.Add(-time.Duration(index) * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	response := playbackLifecycleRequest(t, server, http.MethodGet, "/Users/gateway-user/Items/Resume?Limit=1", "", http.StatusOK)
	var firstPage struct {
		Items            []struct{ ID string }
		TotalRecordCount int
	}
	decodeJSON(t, response.Body, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Items[0].ID != "movie" || firstPage.TotalRecordCount != 1 {
		t.Fatalf("first resume page = %+v, want only movie with total 1", firstPage)
	}
}

func TestPlaybackLifecycleStartAndProgressRestoreHiddenResume(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/Sessions/Playing", "/Sessions/Playing/Progress"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			server, store := newPlaybackLifecycleServer()
			oldActivity := time.Now().UTC().Add(-time.Hour)
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID:         "u1",
				ItemID:                "movie",
				PlaybackPositionTicks: lifecycleMovieRuntime / 2,
				PlayedPercentage:      floatPtr(100),
				LastPlayedDate:        &oldActivity,
			}); err != nil {
				t.Fatal(err)
			}
			playbackLifecycleRequest(t, server, http.MethodPost, "/Users/gateway-user/Items/movie/HideFromResume?Hide=true", "", http.StatusOK)
			playbackLifecycleRequest(t, server, http.MethodPost, path, `{"ItemId":"movie","PositionTicks":6000000000,"PlayedPercentage":100}`, http.StatusNoContent)

			state := playbackLifecycleState(t, store, "movie")
			if state.HideFromResume || !state.IsResumable() || state.LastPlayedDate == nil || !state.LastPlayedDate.After(oldActivity) || state.PlayedPercentage != nil {
				t.Fatalf("replayed state = %+v, want visible resume, fresh date, and no percentage for unknown runtime", state)
			}
		})
	}
}

func TestPlaybackLifecycleStopUsesEffectivePositionAndRuntime(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/emby/Users/backend-user/Items/movie" {
			t.Errorf("unexpected backend request %s", request.URL)
			http.NotFound(writer, request)
			return
		}
		writeTestJSON(writer, map[string]any{"Id": "movie", "Name": "Movie", "Type": "Movie", "RunTimeTicks": 0})
	}))
	t.Cleanup(backend.Close)
	for _, test := range []struct {
		name            string
		runtime         int64
		body            string
		query           string
		missingItemName bool
		wantRuntime     int64
		wantPosition    int64
		wantPercentage  *float64
		wantPlayed      bool
	}{
		{
			name:           "stale stored percentage after seek",
			runtime:        lifecycleMovieRuntime,
			body:           `{"ItemId":"movie","PositionTicks":4500000000}`,
			wantRuntime:    lifecycleMovieRuntime,
			wantPosition:   lifecycleMovieRuntime / 4,
			wantPercentage: floatPtr(25),
		},
		{
			name:           "stop falls back to saved position",
			runtime:        lifecycleMovieRuntime,
			body:           `{"ItemId":"movie","PlayedPercentage":100}`,
			wantRuntime:    lifecycleMovieRuntime,
			wantPosition:   lifecycleMovieRuntime / 2,
			wantPercentage: floatPtr(50),
		},
		{
			name:         "unknown runtime despite reported completion",
			body:         `{"Item":{"Id":"movie","RunTimeTicks":0},"RunTimeTicks":-1,"PositionTicks":9000000000,"PlayedPercentage":100,"Played":true}`,
			wantPosition: lifecycleMovieRuntime / 2,
		},
		{
			name:           "nested zero keeps stored runtime",
			runtime:        lifecycleMovieRuntime,
			body:           `{"Item":{"Id":"movie","RunTimeTicks":0},"PositionTicks":17400000000}`,
			wantRuntime:    lifecycleMovieRuntime,
			wantPercentage: floatPtr(100),
			wantPlayed:     true,
		},
		{
			name:           "nested zero allows positive top-level runtime",
			body:           `{"Item":{"Id":"movie","RunTimeTicks":0},"RunTimeTicks":18000000000,"PositionTicks":17400000000}`,
			wantRuntime:    lifecycleMovieRuntime,
			wantPercentage: floatPtr(100),
			wantPlayed:     true,
		},
		{
			name:           "negative query runtime keeps stored runtime",
			runtime:        lifecycleMovieRuntime,
			body:           `{"ItemId":"movie","PositionTicks":17400000000}`,
			query:          "?RunTimeTicks=-1",
			wantRuntime:    lifecycleMovieRuntime,
			wantPercentage: floatPtr(100),
			wantPlayed:     true,
		},
		{
			name:            "zero enrichment runtime keeps report runtime",
			body:            `{"ItemId":"movie","RunTimeTicks":18000000000,"PositionTicks":17400000000}`,
			missingItemName: true,
			wantRuntime:     lifecycleMovieRuntime,
			wantPercentage:  floatPtr(100),
			wantPlayed:      true,
		},
		{
			name:           "short video remains complete above minimum percentage",
			runtime:        240 * embyTicksPerSecond,
			body:           `{"ItemId":"movie","PositionTicks":240000000}`,
			wantRuntime:    240 * embyTicksPerSecond,
			wantPercentage: floatPtr(100),
			wantPlayed:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server, store := newPlaybackLifecycleServer()
			configureTestUpstream(store, backend.URL+"/emby")
			itemName := "Movie"
			if test.missingItemName {
				itemName = ""
			}
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID:         "u1",
				ItemID:                "movie",
				ItemName:              itemName,
				ItemType:              "Movie",
				RunTimeTicks:          test.runtime,
				PlaybackPositionTicks: lifecycleMovieRuntime / 2,
				PlayedPercentage:      floatPtr(100),
			}); err != nil {
				t.Fatal(err)
			}
			playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Stopped"+test.query, test.body, http.StatusNoContent)

			state := playbackLifecycleState(t, store, "movie")
			if state.RunTimeTicks != test.wantRuntime {
				t.Errorf("stopped runtime = %d, want %d", state.RunTimeTicks, test.wantRuntime)
			}
			if state.Played != test.wantPlayed || state.PlaybackPositionTicks != test.wantPosition {
				t.Errorf("stopped played/position = %v/%d, want %v/%d", state.Played, state.PlaybackPositionTicks, test.wantPlayed, test.wantPosition)
			}
			if test.wantPercentage == nil {
				if state.PlayedPercentage != nil {
					t.Errorf("played percentage = %v, want nil", *state.PlayedPercentage)
				}
			} else if state.PlayedPercentage == nil || *state.PlayedPercentage != *test.wantPercentage {
				t.Errorf("stopped state = %+v, want percentage %v", state, *test.wantPercentage)
			}
		})
	}
}

func TestPlaybackLifecycleFavoriteEditsPreserveLegacyRecency(t *testing.T) {
	t.Parallel()
	const itemsPath = "/emby/Users/backend-user/Items"
	older := map[string]any{"Id": "older", "Name": "Older", "Type": "Movie"}
	newer := map[string]any{"Id": "newer", "Name": "Newer", "Type": "Movie"}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case itemsPath:
			writeTestJSON(w, map[string]any{"Items": []any{older, newer}})
		case itemsPath + "/older":
			writeTestJSON(w, older)
		default:
			t.Errorf("unexpected backend request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	server, store := newPlaybackLifecycleServer()
	configureTestUpstream(store, backend.URL+"/emby")
	olderActivity := time.Now().UTC().Add(-2 * time.Hour)
	newerActivity := olderActivity.Add(time.Hour)
	for _, state := range []domain.PlaybackState{
		{GatewayUserID: "u1", ItemID: "older", Played: true, PlaybackPositionTicks: 100, UpdatedAt: olderActivity},
		{GatewayUserID: "u1", ItemID: "newer", PlaybackPositionTicks: 100, LastPlayedDate: &newerActivity},
	} {
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}

	for _, edit := range []struct {
		path, body string
		favorite   bool
	}{
		{path: "/Users/gateway-user/FavoriteItems/older", favorite: true},
		{path: "/Users/gateway-user/Items/older/UserData", body: `{"IsFavorite":false,"Played":true}`},
	} {
		playbackLifecycleRequest(t, server, http.MethodPost, edit.path, edit.body, http.StatusOK)
		response := playbackLifecycleRequest(t, server, http.MethodGet, "/Users/gateway-user/Items/Resume", "", http.StatusOK)
		var result struct {
			Items []struct {
				ID       string         `json:"Id"`
				UserData map[string]any `json:"UserData"`
			}
		}
		decodeJSON(t, response.Body, &result)
		if len(result.Items) != 2 || result.Items[0].ID != "newer" || result.Items[1].ID != "older" {
			t.Fatalf("resume after %s = %+v, want newer then older", edit.path, result.Items)
		}
		if data := result.Items[1].UserData; data["IsFavorite"] != edit.favorite || data["Played"] != true || data["PlaybackPositionTicks"] != float64(100) {
			t.Fatalf("older UserData = %+v, want favorite=%v, watched and resumable", data, edit.favorite)
		}
	}
}

func TestPlaybackLifecycleUserDataPositionReplacesStalePercentage(t *testing.T) {
	t.Parallel()
	server, store := newPlaybackLifecycleServer()
	if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
		GatewayUserID:    "u1",
		ItemID:           "movie",
		RunTimeTicks:     lifecycleMovieRuntime,
		Played:           true,
		PlayedPercentage: floatPtr(100),
	}); err != nil {
		t.Fatal(err)
	}
	playbackLifecycleRequest(t, server, http.MethodPost, "/Users/gateway-user/Items/movie/UserData", `{"Played":false,"PlaybackPositionTicks":9000000000,"PlayedPercentage":100}`, http.StatusOK)
	state := playbackLifecycleState(t, store, "movie")
	if state.Played || state.PlaybackPositionTicks != lifecycleMovieRuntime/2 || state.PlayedPercentage == nil || *state.PlayedPercentage != 50 {
		t.Fatalf("UserData state = %+v, want unwatched halfway with 50%% played", state)
	}
}

func newPlaybackLifecycleServer() (*Server, *MemoryStore) {
	store := NewMemoryStore()
	store.Sessions[HashToken("gateway-token")] = testSession()
	return NewServer(Config{GatewayBasePath: "/emby"}, store), store
}

func playbackLifecycleRequest(t *testing.T, server *Server, method, path, body string, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "http://gateway/emby"+path, strings.NewReader(body))
	query := req.URL.Query()
	if !query.Has("api_key") {
		query.Set("api_key", "gateway-token")
	}
	req.URL.RawQuery = query.Encode()
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	if response.Code != wantStatus {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, response.Code, wantStatus, response.Body)
	}
	return response
}

func playbackLifecycleState(t *testing.T, store *MemoryStore, itemID string) *domain.PlaybackState {
	t.Helper()
	state, err := store.FindPlaybackState(t.Context(), "u1", itemID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}
