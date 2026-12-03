package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const lifecycleMovieRuntime = 30 * 60 * embyTicksPerSecond

func TestPlaybackLifecycleWatchedRewatchStaysResumable(t *testing.T) {
	t.Parallel()
	server, store := newPlaybackLifecycleServer()
	previousPlay := time.Now().UTC().Add(-time.Hour)
	if err := store.SavePlaybackState(t.Context(), PlaybackState{
		GatewayUserID:    "u1",
		ItemID:           "movie",
		ItemName:         "Movie",
		ItemType:         "Movie",
		RunTimeTicks:     lifecycleMovieRuntime,
		Played:           true,
		PlayCount:        2,
		PlayedPercentage: floatPtr(100),
		LastPlayedDate:   &previousPlay,
	}); err != nil {
		t.Fatal(err)
	}

	playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Progress", `{"ItemId":"movie","PositionTicks":9000000000,"Played":false}`, http.StatusNoContent)
	playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Stopped", `{"ItemId":"movie"}`, http.StatusNoContent)

	state := playbackLifecycleState(t, store, "movie")
	if !state.Played || state.PlayCount != 2 || state.PlaybackPositionTicks != lifecycleMovieRuntime/2 || !state.IsResumable() {
		t.Errorf("rewatch state = %+v, want watched and resumable halfway", state)
	}
	if state.PlayedPercentage == nil || *state.PlayedPercentage != 50 {
		t.Errorf("rewatch state = %+v, want 50%% played", state)
	}
	if state.LastPlayedDate == nil || !state.LastPlayedDate.After(previousPlay) {
		t.Errorf("last played = %v, want date after %v", state.LastPlayedDate, previousPlay)
	}
}

func TestPlaybackLifecycleStartAndProgressRestoreHiddenResume(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/Sessions/Playing", "/Sessions/Playing/Progress"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			server, store := newPlaybackLifecycleServer()
			oldActivity := time.Now().UTC().Add(-time.Hour)
			if err := store.SavePlaybackState(t.Context(), PlaybackState{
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
	for _, test := range []struct {
		name           string
		runtime        int64
		body           string
		wantPosition   int64
		wantPercentage *float64
		wantPlayed     bool
	}{
		{
			name:           "stale stored percentage after seek",
			runtime:        lifecycleMovieRuntime,
			body:           `{"ItemId":"movie","PositionTicks":4500000000}`,
			wantPosition:   lifecycleMovieRuntime / 4,
			wantPercentage: floatPtr(25),
		},
		{
			name:           "stop falls back to saved position",
			runtime:        lifecycleMovieRuntime,
			body:           `{"ItemId":"movie","PlayedPercentage":100}`,
			wantPosition:   lifecycleMovieRuntime / 2,
			wantPercentage: floatPtr(50),
		},
		{
			name:         "unknown runtime despite reported completion",
			body:         `{"ItemId":"movie","PositionTicks":9000000000,"PlayedPercentage":100,"Played":true}`,
			wantPosition: lifecycleMovieRuntime / 2,
		},
		{
			name:           "short video remains complete above minimum percentage",
			runtime:        240 * embyTicksPerSecond,
			body:           `{"ItemId":"movie","PositionTicks":240000000}`,
			wantPercentage: floatPtr(100),
			wantPlayed:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server, store := newPlaybackLifecycleServer()
			if err := store.SavePlaybackState(t.Context(), PlaybackState{
				GatewayUserID:         "u1",
				ItemID:                "movie",
				ItemName:              "Movie",
				ItemType:              "Movie",
				RunTimeTicks:          test.runtime,
				PlaybackPositionTicks: lifecycleMovieRuntime / 2,
				PlayedPercentage:      floatPtr(100),
			}); err != nil {
				t.Fatal(err)
			}
			playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Stopped", test.body, http.StatusNoContent)

			state := playbackLifecycleState(t, store, "movie")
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
	for _, state := range []PlaybackState{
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
	if err := store.SavePlaybackState(t.Context(), PlaybackState{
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
	req := httptest.NewRequest(method, "http://gateway/emby"+path, strings.NewReader(body))
	query := req.URL.Query()
	query.Set("api_key", "gateway-token")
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

func playbackLifecycleState(t *testing.T, store *MemoryStore, itemID string) *PlaybackState {
	t.Helper()
	state, err := store.FindPlaybackState(t.Context(), "u1", itemID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}
