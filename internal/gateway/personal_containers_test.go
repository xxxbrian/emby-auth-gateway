package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPersonalFiltersUseRecursiveLibraryMembership(t *testing.T) {
	t.Parallel()
	libraryItems := []map[string]any{
		{"Id": "resume", "Type": "Episode", "SeriesId": "show-1", "ParentId": "season-1"},
		{"Id": "played", "Type": "Episode", "SeriesId": "show-1", "ParentId": "season-1"},
		{"Id": "other-show", "Name": "Updated title", "Type": "Episode", "SeriesId": "show-2", "ParentId": "season-2"},
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("Filters") != "" || query.Get("IsPlayed") != "" {
			t.Errorf("personal filters reached upstream: %s", r.URL.RawQuery)
		}
		if query.Get("ParentId") != "library-1" || query.Get("Recursive") != "true" {
			writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
			return
		}
		items := make([]map[string]any, 0, len(libraryItems))
		ids := strings.Split(query.Get("Ids"), ",")
		for _, item := range libraryItems {
			if query.Get("Ids") == "" || slices.Contains(ids, item["Id"].(string)) {
				items = append(items, item)
			}
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	for _, state := range []PlaybackState{
		{ItemID: "resume", SeriesID: "show-1", SeasonID: "season-1", IsFavorite: true, PlaybackPositionTicks: 1200},
		{ItemID: "played", SeriesID: "show-1", SeasonID: "season-1", Played: true},
		{ItemID: "other-show", SeriesID: "show-2", SeasonID: "season-2", IsFavorite: true,
			OrphanedAt: &orphanedAt, Fingerprint: "type=Episode|name=Old title|seriesid=show-2"},
		{ItemID: "outside-library", SeriesID: "show-3", SeasonID: "season-3", IsFavorite: true, PlaybackPositionTicks: 1200},
		{ItemID: "played-outside", SeriesID: "show-3", SeasonID: "season-3", Played: true},
	} {
		state.GatewayUserID, state.ItemType = "u1", "Episode"
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}
	gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gateway.Close()

	cases := []struct {
		name, path, filter string
		want               []string
		total              int
	}{
		{"resume", "/Users/gateway-user/Items/Resume", "", []string{"resume"}, 1},
		{"favorite", "/Users/gateway-user/Items", "&Filters=IsFavorite&SortBy=Id", []string{"other-show", "resume"}, 2},
		{"unplayed", "/Users/gateway-user/Items", "&Filters=IsUnplayed", []string{"resume", "other-show"}, 2},
		{"unplayed page", "/Users/gateway-user/Items", "&IsPlayed=false&Limit=1", []string{"resume"}, 2},
		{"episodes route", "/Shows/show-1/Episodes", "&Filters=IsFavorite", []string{"resume"}, 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby"+test.path+"?api_key=gateway-token&ParentId=library-1&Recursive=true"+test.filter, nil))
			defer resp.Body.Close()
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			ids := itemIDsFromResponse(body["Items"].([]any))
			if resp.StatusCode != http.StatusOK || !slices.Equal(ids, test.want) || body["TotalRecordCount"] != float64(test.total) {
				t.Fatalf("status = %d, items = %v, total = %v, want %v with total %d", resp.StatusCode, ids, body["TotalRecordCount"], test.want, test.total)
			}
		})
	}
	outside, err := store.FindPlaybackState(context.Background(), "u1", "outside-library")
	if err != nil || outside.OrphanedAt != nil {
		t.Fatalf("scoped resolution marked an out-of-library item missing: %#v, %v", outside, err)
	}
}

func TestContainerEpisodeTotalsAndPlayedMembership(t *testing.T) {
	t.Parallel()
	show := map[string]any{"Id": "show", "Name": "Show", "Type": "Series", "ChildCount": 2}
	unwatched := map[string]any{"Id": "unwatched", "Name": "Unwatched", "Type": "Series", "ChildCount": 1, "RecursiveItemCount": 4}
	season := map[string]any{"Id": "season-a", "Type": "Season", "SeriesId": "show", "ChildCount": 2, "RecursiveItemCount": 9}
	episodes := []map[string]any{
		{"Id": "ep-1", "Type": "Episode", "SeriesId": "show", "SeasonId": "season-a"},
		{"Id": "ep-2", "Type": "Episode", "SeriesId": "show", "SeasonId": "season-a"},
		{"Id": "ep-3", "Type": "Episode", "SeriesId": "show", "SeasonId": "season-b"},
	}
	all := append([]map[string]any{show, unwatched, season}, episodes...)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("personal write reached upstream: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		if parent := query.Get("ParentId"); parent != "" {
			if query.Get("IncludeItemTypes") != "Episode" || query.Get("Recursive") != "true" {
				t.Errorf("expected recursive episode query, got %s", r.URL.RawQuery)
			}
			items := episodes
			if parent == "season-a" {
				items = episodes[:2]
			}
			if parent == "unwatched" {
				writeTestJSON(w, map[string]any{"Items": episodes[:1], "TotalRecordCount": 4})
				return
			}
			if query.Get("Limit") == "0" {
				writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": len(items)})
				return
			}
			writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
			return
		}
		if itemID, ok := strings.CutPrefix(r.URL.Path, "/emby/Users/backend-user/Items/"); ok {
			for _, item := range all {
				if item["Id"] == itemID {
					writeTestJSON(w, item)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		items := make([]map[string]any, 0, len(all))
		for _, item := range all {
			if query.Has("Ids") && !slices.Contains(strings.Split(query.Get("Ids"), ","), item["Id"].(string)) {
				continue
			}
			if query.Has("IncludeItemTypes") && query.Get("IncludeItemTypes") != item["Type"] {
				continue
			}
			items = append(items, item)
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	if err := store.SaveItemChildCount(t.Context(), ItemChildCount{ItemID: "show", ChildCount: 2}); err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gateway.Close()

	request := func(t *testing.T, method, path string) map[string]any {
		t.Helper()
		resp := do(t, mustRequest(t, method, gateway.URL+"/emby/Users/gateway-user/"+path, nil))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s status = %d, want 200", method, path, resp.StatusCode)
		}
		var body map[string]any
		decodeJSON(t, resp.Body, &body)
		return body
	}
	query := func(t *testing.T, filter string) map[string]any {
		t.Helper()
		return request(t, http.MethodGet, "Items?api_key=gateway-token"+filter)
	}
	mark := func(t *testing.T, method, id string) map[string]any {
		t.Helper()
		return request(t, method, "PlayedItems/"+id+"?api_key=gateway-token")
	}

	t.Run("episode totals with no history", func(t *testing.T) {
		body := query(t, "&IncludeItemTypes=Series")
		for index, want := range []float64{3, 4} {
			item := body["Items"].([]any)[index].(map[string]any)
			userData := item["UserData"].(map[string]any)
			if userData["Played"] != false || userData["UnplayedItemCount"] != want {
				t.Errorf("%v UserData = %#v, want %v unwatched episodes", item["Id"], userData, want)
			}
		}
	})
	t.Run("incomplete listing leaves playback untouched", func(t *testing.T) {
		resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Users/gateway-user/PlayedItems/unwatched?api_key=gateway-token", nil))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("incomplete listing status = %d, want 502", resp.StatusCode)
		}
		for _, id := range []string{"unwatched", "ep-1"} {
			if state, err := store.FindPlaybackState(t.Context(), "u1", id); !errors.Is(err, ErrNotFound) {
				t.Errorf("incomplete listing changed %s: %#v, %v", id, state, err)
			}
		}
	})
	t.Run("individual episodes drive played membership", func(t *testing.T) {
		mark(t, http.MethodPost, "ep-1")
		mark(t, http.MethodPost, "ep-2")
		body := query(t, "&IncludeItemTypes=Series&Filters=IsUnplayed")
		series := body["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)
		if series["Played"] != false || series["UnplayedItemCount"] != float64(1) {
			t.Errorf("series UserData = %#v, want 1 unwatched episode", series)
		}
		body = query(t, "&IncludeItemTypes=Season&IsPlayed=true")
		if ids := itemIDsFromResponse(body["Items"].([]any)); !slices.Equal(ids, []string{"season-a"}) {
			t.Errorf("played seasons = %v, want season-a", ids)
		}
	})
	t.Run("watch series and unwatch season", func(t *testing.T) {
		mark(t, http.MethodPost, "show")
		mark(t, http.MethodPost, "show")
		episode, err := store.FindPlaybackState(t.Context(), "u1", "ep-3")
		if err != nil || !episode.Played || episode.PlayCount != 1 || episode.SeasonID != "season-b" {
			t.Errorf("series watch episode = %#v, %v", episode, err)
		}
		played := query(t, "&IncludeItemTypes=Series&IsPlayed=true")
		unplayed := query(t, "&IncludeItemTypes=Series&IsPlayed=false")
		if ids := itemIDsFromResponse(played["Items"].([]any)); !slices.Equal(ids, []string{"show"}) {
			t.Errorf("played series = %v, want show", ids)
		}
		if ids := itemIDsFromResponse(unplayed["Items"].([]any)); !slices.Equal(ids, []string{"unwatched"}) || unplayed["TotalRecordCount"] != float64(1) {
			t.Errorf("unplayed series = %v, total = %v, want unwatched only", ids, unplayed["TotalRecordCount"])
		}
		mark(t, http.MethodDelete, "season-a")
		for _, id := range []string{"ep-1", "ep-2", "ep-3"} {
			episode, err := store.FindPlaybackState(t.Context(), "u1", id)
			if err != nil || episode.Played != (id == "ep-3") {
				t.Errorf("season unwatch changed episode %s incorrectly: %#v, %v", id, episode, err)
			}
		}
		if body := query(t, "&IncludeItemTypes=Series&IsPlayed=true"); len(body["Items"].([]any)) != 0 {
			t.Errorf("played series after season unwatch = %v, want none", body["Items"])
		}
	})
}
