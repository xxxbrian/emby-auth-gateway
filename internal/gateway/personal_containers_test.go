package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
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
		if (query.Get("ParentId") != "library-1" && query.Get("parentId") != "library-1") ||
			(query.Get("Recursive") != "true" && query.Get("recursive") != "true") {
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
	for _, state := range []domain.PlaybackState{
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
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby"+test.path+"?api_key=gateway-token&parentId=library-1&recursive=true"+test.filter, nil))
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
			start, err := strconv.Atoi(query.Get("StartIndex"))
			if err != nil || start < 0 || start >= len(items) {
				t.Errorf("episode StartIndex = %q, want an index in %d episodes", query.Get("StartIndex"), len(items))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeTestJSON(w, map[string]any{"Items": items[start : start+1], "TotalRecordCount": len(items)})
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
	if err := store.SaveItemChildCount(t.Context(), domain.ItemChildCount{ItemID: "show", ChildCount: 2}); err != nil {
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
		showData, _ := mapField(extractItems(body)[0], "UserData")
		if showData["Played"] != false || showData["UnplayedItemCount"] != nil {
			t.Errorf("show UserData with no trusted total = %#v", showData)
		}
		if err := store.SaveItemChildCount(t.Context(), domain.ItemChildCount{ItemID: episodeCountKey("Series", "show"), ChildCount: 3}); err != nil {
			t.Fatal(err)
		}
		withTotals := extractItems(query(t, "&IncludeItemTypes=Series"))
		for index, want := range []float64{3, 4} {
			item := withTotals[index]
			userData, _ := mapField(item, "UserData")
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
			if state, err := store.FindPlaybackState(t.Context(), "u1", id); !errors.Is(err, domain.ErrNotFound) {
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

func TestContainerWatchRejectsUnconfirmedIdentityAndAncestry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, kind string
		detail     map[string]any
		ancestry   map[string]any
	}{
		{"replaced container", "Series", map[string]any{"Id": "container", "Type": "Movie"}, nil},
		{"missing container id", "Series", map[string]any{"Type": "Series"}, nil},
		{"wrong container id", "Series", map[string]any{"Id": "other", "Type": "Series"}, nil},
		{"missing container type", "Series", map[string]any{"Id": "container"}, nil},
		{"foreign series episode", "Series", map[string]any{"Id": "container", "Type": "Series"}, map[string]any{"SeriesId": "other"}},
		{"foreign season episode", "Season", map[string]any{"Id": "container", "Type": "Season", "SeriesId": "show"}, map[string]any{"SeasonId": "other"}},
		{"foreign series within season", "Season", map[string]any{"Id": "container", "Type": "Season", "SeriesId": "show"}, map[string]any{"SeriesId": "other", "SeasonId": "container"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			episodes := []map[string]any{{"Id": "ep-1", "Type": "Episode"}, {"Id": "ep-2", "Type": "Episode"}}
			for key, value := range test.ancestry {
				episodes[1][key] = value
			}
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("ParentId") == "container" {
					if test.ancestry == nil {
						t.Error("episodes queried for an unconfirmed container")
					}
					writeTestJSON(w, map[string]any{"Items": episodes, "TotalRecordCount": len(episodes)})
					return
				}
				writeTestJSON(w, test.detail)
			}))
			defer backend.Close()
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID: "u1", ItemID: "container", ItemType: test.kind, Fingerprint: "type=" + test.kind,
			}); err != nil {
				t.Fatal(err)
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Users/gateway-user/PlayedItems/container?api_key=gateway-token", nil))
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Errorf("status = %d, want 502", resp.StatusCode)
			}
			for _, id := range []string{"ep-1", "ep-2"} {
				if state, err := store.FindPlaybackState(t.Context(), "u1", id); !errors.Is(err, domain.ErrNotFound) {
					t.Errorf("failed validation wrote episode %s: %#v, %v", id, state, err)
				}
			}
			state, err := store.FindPlaybackState(t.Context(), "u1", "container")
			if err != nil || state.Played || state.OrphanedAt != nil {
				t.Errorf("failed validation changed container: %#v, %v", state, err)
			}
		})
	}
}

type interleavedEpisodeStore struct {
	*MemoryStore
	once sync.Once
}

func (s *interleavedEpisodeStore) ListPlaybackStatesByItemIDs(ctx context.Context, userID string, itemIDs []string) (map[string]*domain.PlaybackState, error) {
	states, err := s.MemoryStore.ListPlaybackStatesByItemIDs(ctx, userID, itemIDs)
	if state := states["episode"]; err == nil && state != nil {
		s.once.Do(func() {
			updated := *state
			updated.IsFavorite = true
			updated.HideFromResume = true
			likes := false
			updated.Likes = &likes
			updated.PlayCount = 5
			err = s.MemoryStore.SavePlaybackState(ctx, updated)
		})
	}
	return states, err
}

func TestContainerWatchKeepsConcurrentEpisodeUpdates(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ParentId") == "show" {
			episode := map[string]any{"Id": "episode", "Type": "Episode", "SeriesId": "show"}
			writeTestJSON(w, map[string]any{"Items": []any{episode}, "TotalRecordCount": 1})
			return
		}
		writeTestJSON(w, map[string]any{"Id": "show", "Type": "Series"})
	}))
	defer backend.Close()
	store := &interleavedEpisodeStore{MemoryStore: NewMemoryStore()}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
		GatewayUserID: "u1", ItemID: "episode", ItemType: "Episode", PlaybackPositionTicks: 1200, PlayCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gateway.Close()
	for range 2 {
		resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Users/gateway-user/PlayedItems/show?api_key=gateway-token", nil))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		state, err := store.MemoryStore.FindPlaybackState(t.Context(), "u1", "episode")
		if err != nil || !state.Played || !state.IsFavorite || !state.HideFromResume || state.Likes == nil || *state.Likes ||
			state.PlaybackPositionTicks != 0 || state.PlayCount != 6 {
			t.Fatalf("episode state = %#v, err = %v, want one played transition and concurrent changes preserved", state, err)
		}
	}
}

func TestLegacyContainerWatchSurvivesUntilEpisodeStateExists(t *testing.T) {
	t.Parallel()
	show := map[string]any{"Id": "show", "Type": "Series", "RecursiveItemCount": 6}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{show}, "TotalRecordCount": 1})
	}))
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
		GatewayUserID: "u1", ItemID: "show", ItemType: "Series", Played: true, PlayCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gateway.Close()

	check := func(wantPlayed bool, wantUnplayed int) {
		t.Helper()
		for _, filter := range []string{"", "&IsPlayed=true", "&Filters=IsUnplayed"} {
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token"+filter, nil))
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			_ = resp.Body.Close()
			items := extractItems(body)
			wantItem := filter == "" || (filter == "&IsPlayed=true") == wantPlayed
			if resp.StatusCode != http.StatusOK || (len(items) == 1) != wantItem {
				t.Errorf("filter %q status = %d, items = %#v, want present = %v", filter, resp.StatusCode, items, wantItem)
			}
			if len(items) == 1 && wantItem {
				data, _ := mapField(items[0], "UserData")
				if data["Played"] != wantPlayed || data["UnplayedItemCount"] != float64(wantUnplayed) {
					t.Errorf("filter %q UserData = %#v, want played = %v with %d unwatched", filter, data, wantPlayed, wantUnplayed)
				}
			}
		}
	}
	check(true, 0)
	if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{GatewayUserID: "u1", ItemID: "ep", ItemType: "Episode", SeriesID: "show"}); err != nil {
		t.Fatal(err)
	}
	check(false, 6)
}

func TestNegativeContainerMembershipUsesReconciledEpisodeState(t *testing.T) {
	t.Parallel()
	episode := map[string]any{"Id": "episode", "Name": "New title", "Type": "Episode", "SeriesId": "show"}
	show := map[string]any{"Id": "show", "Type": "Series", "RecursiveItemCount": 1}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{episode, show}, "TotalRecordCount": 2})
	}))
	defer backend.Close()

	for _, test := range []struct {
		filter string
		want   []string
	}{
		{"IsPlayed=false", nil},
		{"IsResumable=false", []string{"episode", "show"}},
	} {
		t.Run(test.filter, func(t *testing.T) {
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
			for _, state := range []domain.PlaybackState{
				{GatewayUserID: "u1", ItemID: "episode", ItemType: "Episode", SeriesID: "show", ItemName: "Old title",
					Fingerprint: "type=Episode|name=Old title|seriesid=show", Played: true, OrphanedAt: &orphanedAt},
				{GatewayUserID: "u1", ItemID: "show", ItemType: "Series", PlaybackPositionTicks: 1200},
			} {
				if err := store.SavePlaybackState(t.Context(), state); err != nil {
					t.Fatal(err)
				}
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token&"+test.filter, nil))
			defer resp.Body.Close()
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			ids := itemIDsFromResponse(body["Items"].([]any))
			if resp.StatusCode != http.StatusOK || !slices.Equal(ids, test.want) || body["TotalRecordCount"] != float64(len(test.want)) {
				t.Errorf("status = %d, ids = %v, total = %v, want %v", resp.StatusCode, ids, body["TotalRecordCount"], test.want)
			}
		})
	}
}

type failingAggregateStore struct{ *MemoryStore }

func (*failingAggregateStore) ListPlaybackAggregates(context.Context, string, []string, []string) (domain.PlaybackAggregates, error) {
	return domain.PlaybackAggregates{}, errors.New("aggregate lookup failed")
}

func TestPlayedContainerMembershipWithSeriesFirst(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		filter       string
		requestedIDs string
		want         []string
	}{
		{"IsPlayed=true", "show,episode", []string{"show", "episode"}},
		{"IsPlayed=false", "", nil},
	} {
		t.Run(test.filter, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if ids := r.URL.Query().Get("Ids"); ids != test.requestedIDs {
					t.Errorf("upstream Ids = %q, want %q", ids, test.requestedIDs)
				}
				writeTestJSON(w, map[string]any{"Items": []any{
					map[string]any{"Id": "show", "Type": "Series", "RecursiveItemCount": 1},
					map[string]any{"Id": "episode", "Name": "New title", "Type": "Episode", "SeriesId": "show"},
				}, "TotalRecordCount": 2})
			}))
			defer backend.Close()
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
			for _, state := range []domain.PlaybackState{
				{GatewayUserID: "u1", ItemID: "show", ItemType: "Series", UpdatedAt: orphanedAt.Add(time.Hour)},
				{GatewayUserID: "u1", ItemID: "episode", ItemType: "Episode", ItemName: "Old title", SeriesID: "show",
					Played: true, OrphanedAt: &orphanedAt, UpdatedAt: orphanedAt, Fingerprint: "type=Episode|name=Old title|seriesid=show"},
			} {
				if err := store.SavePlaybackState(t.Context(), state); err != nil {
					t.Fatal(err)
				}
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token&"+test.filter, nil))
			defer resp.Body.Close()
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			ids := itemIDsFromResponse(body["Items"].([]any))
			if resp.StatusCode != http.StatusOK || !slices.Equal(ids, test.want) || body["TotalRecordCount"] != float64(len(test.want)) {
				t.Errorf("first response status = %d, ids = %v, total = %v, want 200, %v, %d", resp.StatusCode, ids, body["TotalRecordCount"], test.want, len(test.want))
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("upstream requests = %d, want 1", got)
			}
			server := NewServer(Config{GatewayBasePath: "/emby"}, &failingAggregateStore{store})
			playbackLifecycleRequest(t, server, http.MethodGet, "/Users/gateway-user/Items?"+test.filter, "", http.StatusInternalServerError)
			if test.requestedIDs == "" {
				items, total, _ := getPersonalPage(t, server, "/Users/gateway-user/Items?IsFavorite=false")
				if ids := itemIDsFromResponse(items); !slices.Equal(ids, []string{"show", "episode"}) || total != 2 {
					t.Errorf("favorite filter with unavailable aggregates = %v, total = %d, want [show episode], 2", ids, total)
				}
			}
		})
	}
}

func TestNegativePlayedPageSkipsOffPageTitleWrite(t *testing.T) {
	t.Parallel()
	checkNegativePlayedPageSkipsOffPageWrite(t, nil)
}

func TestNegativePageStopsPostPageWritesForOffPageOrphanedEpisode(t *testing.T) {
	t.Parallel()
	orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	checkNegativePlayedPageSkipsOffPageWrite(t, &orphanedAt)
}

func checkNegativePlayedPageSkipsOffPageWrite(t *testing.T, orphanedAt *time.Time) {
	t.Helper()
	episode := map[string]any{"Id": "episode", "Name": "New title", "Type": "Episode", "SeriesId": "show"}
	var requests atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		writeTestJSON(w, map[string]any{"Items": []any{
			map[string]any{"Id": "movie", "Type": "Movie"},
			map[string]any{"Id": "show", "Type": "Series", "RecursiveItemCount": 1},
			episode,
		}, "TotalRecordCount": 3})
	}))
	defer backend.Close()
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), saveErr: domain.ErrStoreUnavailable}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	fingerprint := itemFingerprint(episode)
	if orphanedAt != nil {
		fingerprint = "type=Episode|name=Old title|seriesid=show"
	}
	if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
		GatewayUserID: "u1", ItemID: "episode", ItemName: "Old title", ItemType: "Episode", SeriesID: "show",
		Played: true, Fingerprint: fingerprint, OrphanedAt: orphanedAt,
	}); err != nil {
		t.Fatal(err)
	}
	gateway := NewServer(Config{GatewayBasePath: "/emby"}, store)
	req := httptest.NewRequest(http.MethodGet, "/emby/Users/gateway-user/Items?api_key=gateway-token&IsPlayed=false&Limit=1", nil)
	resp := httptest.NewRecorder()
	gateway.ServeHTTP(resp, req)

	if got := requests.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1", got)
	}
	if store.saveCalls != 0 {
		t.Errorf("resolution write attempts = %d, want 0", store.saveCalls)
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q, want 200", resp.Code, resp.Body.String())
	}
	var body map[string]any
	decodeJSON(t, resp.Body, &body)
	ids := itemIDsFromResponse(body["Items"].([]any))
	if !slices.Equal(ids, []string{"movie"}) || body["TotalRecordCount"] != float64(1) {
		t.Errorf("ids = %v, total = %v, want [movie], 1", ids, body["TotalRecordCount"])
	}
}

func TestNegativeContainerFiltersOnlyFetchCountsForVisibleItems(t *testing.T) {
	t.Parallel()
	const total = 12
	items := make([]map[string]any, 0, total)
	for number := range total {
		items = append(items, map[string]any{"Id": strconv.Itoa(number), "Type": "Series", "ChildCount": 1})
	}
	for _, filter := range []string{"IsFavorite=false", "IsPlayed=false"} {
		t.Run(filter, func(t *testing.T) {
			var countLookups, bulkLookups atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Has("Ids") {
					bulkLookups.Add(1)
					rows := []map[string]any{}
					for id := range strings.SplitSeq(query.Get("Ids"), ",") {
						rows = append(rows, map[string]any{"Id": id, "Type": "Series", "RecursiveItemCount": 2})
					}
					writeTestJSON(w, map[string]any{"TotalRecordCount": len(rows), "Items": rows})
					return
				}
				if query.Get("ParentId") != "" {
					countLookups.Add(1)
					writeTestJSON(w, map[string]any{"TotalRecordCount": 2, "Items": []any{}})
					return
				}
				writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": total})
			}))
			defer backend.Close()
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			lastID := strconv.Itoa(total - 1)
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID: "u1", ItemID: lastID, ItemType: "Series", IsFavorite: true,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
				GatewayUserID: "u1", ItemID: "last-episode", ItemType: "Episode", SeriesID: lastID, Played: true,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveItemChildCount(t.Context(), domain.ItemChildCount{ItemID: episodeCountKey("Series", lastID), ChildCount: 1}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"2", "3", "4"} {
				if err := store.SavePlaybackState(t.Context(), domain.PlaybackState{
					GatewayUserID: "u1", ItemID: "episode-" + id, ItemType: "Episode", SeriesID: id, Played: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token&StartIndex=2&Limit=3&"+filter, nil))
			defer resp.Body.Close()
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			if resp.StatusCode != http.StatusOK || body["TotalRecordCount"] != float64(total-1) ||
				!slices.Equal(itemIDsFromResponse(body["Items"].([]any)), []string{"2", "3", "4"}) {
				t.Fatalf("filter %q status = %d, body = %#v, want requested page and full total", filter, resp.StatusCode, body)
			}
			wantBulk, wantIndividual := int32(0), int32(3)
			if filter == "IsPlayed=false" {
				wantBulk, wantIndividual = 1, 0
			}
			if bulkLookups.Load() != wantBulk || countLookups.Load() != wantIndividual {
				t.Fatalf("bulk lookups = %d, individual lookups = %d, want %d, %d", bulkLookups.Load(), countLookups.Load(), wantBulk, wantIndividual)
			}
		})
	}
}

func TestContainerWatchRejectsOverLimitEpisodeList(t *testing.T) {
	t.Parallel()
	const total = personalScanItemLimit + 1
	items := make([]map[string]any, 0, total)
	for number := range total {
		items = append(items, map[string]any{"Id": strconv.Itoa(number), "Type": "Episode", "SeriesId": "show"})
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ParentId") == "show" {
			writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": total})
			return
		}
		writeTestJSON(w, map[string]any{"Id": "show", "Type": "Series"})
	}))
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gateway.Close()
	resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Users/gateway-user/PlayedItems/show?api_key=gateway-token", nil))
	_ = resp.Body.Close()
	states, err := store.ListPlaybackStates(t.Context(), "u1", domain.PlaybackStateFilter{IncludeOrphaned: true})
	if resp.StatusCode != http.StatusBadGateway || err != nil || len(states) != 0 {
		t.Fatalf("status = %d, saved rows = %d, err = %v, want 502 with no writes", resp.StatusCode, len(states), err)
	}
}

func TestContainerWatchRejectsInconsistentEpisodePages(t *testing.T) {
	t.Parallel()
	first := map[string]any{"Id": "ep-1", "Type": "Episode", "SeriesId": "show"}
	second := map[string]any{"Id": "ep-2", "Type": "Episode", "SeriesId": "show"}
	for _, test := range []struct {
		name  string
		items []any
		total int
	}{
		{"conflicting duplicate", []any{second, map[string]any{"Id": "ep-1", "Type": "Episode", "SeriesId": "other"}}, 2},
		{"missing id", []any{second, map[string]any{"Type": "Episode"}}, 2},
		{"non-item row", []any{second, nil}, 2},
		{"changed total", []any{second}, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("ParentId") != "show" {
					writeTestJSON(w, map[string]any{"Id": "show", "Type": "Series"})
					return
				}
				switch query.Get("StartIndex") {
				case "0":
					writeTestJSON(w, map[string]any{"Items": []any{first}, "TotalRecordCount": 2})
				case "1":
					writeTestJSON(w, map[string]any{"Items": test.items, "TotalRecordCount": test.total})
				default:
					t.Errorf("unexpected episode query %s", query.Encode())
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer backend.Close()
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Users/gateway-user/PlayedItems/show?api_key=gateway-token", nil))
			_ = resp.Body.Close()
			states, err := store.ListPlaybackStates(t.Context(), "u1", domain.PlaybackStateFilter{IncludeOrphaned: true})
			if resp.StatusCode != http.StatusBadGateway || err != nil || len(states) != 0 {
				t.Fatalf("status = %d, saved rows = %d, err = %v, want 502 with no writes", resp.StatusCode, len(states), err)
			}
		})
	}
}
