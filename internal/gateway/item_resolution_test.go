package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newPersonalTestServer(t *testing.T, handler http.HandlerFunc, states ...PlaybackState) (*Server, *MemoryStore) {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	store := testStore(backend.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	for _, st := range states {
		if st.GatewayUserID == "" {
			st.GatewayUserID = session.GatewayUserID
		}
		if st.SyntheticUserID == "" {
			st.SyntheticUserID = session.SyntheticUserID
		}
		if err := store.SavePlaybackState(t.Context(), st); err != nil {
			t.Fatal(err)
		}
	}
	return NewServer(Config{GatewayBasePath: "/emby"}, store), store
}

func getPersonalPage(t *testing.T, server *Server, target string) (int, []map[string]any, int, int) {
	t.Helper()
	resp := httptest.NewRecorder()
	server.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, target, nil))
	if resp.Code != http.StatusOK {
		return resp.Code, nil, 0, 0
	}
	var body struct {
		Items            []map[string]any
		TotalRecordCount int
		StartIndex       int
	}
	decodeJSON(t, resp.Body, &body)
	return resp.Code, body.Items, body.TotalRecordCount, body.StartIndex
}

func mapItemIDs(items []map[string]any) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if id, ok := item["Id"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func newPersonalPagingTestServer(t *testing.T, catalog func() []map[string]any, states ...PlaybackState) (*Server, *MemoryStore, func() []int) {
	t.Helper()
	var startsMu sync.Mutex
	var starts []int
	server, store := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		page := localPageFromQuery(r.URL.Query())
		startsMu.Lock()
		starts = append(starts, page.start)
		startsMu.Unlock()
		items, total := pageSlice(catalog(), page)
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": page.start})
	}, states...)
	return server, store, func() []int {
		startsMu.Lock()
		defer startsMu.Unlock()
		return slices.Clone(starts)
	}
}

func TestScopedSeasonProjectionsAndContradictions(t *testing.T) {
	t.Parallel()

	t.Run("explicit season route allows omitted SeriesId and excludes contradictions", func(t *testing.T) {
		t.Parallel()
		server, _ := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/emby/Shows/show-1/Seasons" {
				t.Errorf("unexpected backend path %s", r.URL.Path)
			}
			writeTestJSON(w, map[string]any{
				"Items": []any{
					map[string]any{"Id": "season-minimal", "Type": "Season", "ChildCount": 3},
					map[string]any{"Id": "season-other-show", "Type": "Season", "SeriesId": "show-2", "ChildCount": 3},
					map[string]any{"Id": "wrong-type", "Type": "Movie"},
				},
				"TotalRecordCount": 3,
			})
		})
		code, items, total, _ := getPersonalPage(t, server, "/emby/Shows/show-1/Seasons?api_key=gateway-token&IsFavorite=false")
		if code != http.StatusOK || !slices.Equal(mapItemIDs(items), []string{"season-minimal"}) || total != 1 {
			t.Fatalf("status=%d items=%v total=%d, want 200 [season-minimal] total 1", code, mapItemIDs(items), total)
		}
	})

	t.Run("generic Ids resolution requires independent scope evidence", func(t *testing.T) {
		t.Parallel()
		server, _ := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/emby/Users/backend-user/Items" {
				t.Errorf("unexpected backend path %s", r.URL.Path)
			}
			writeTestJSON(w, map[string]any{
				"Items": []any{
					map[string]any{"Id": "season-no-series", "Type": "Season", "ChildCount": 3},
					map[string]any{"Id": "season-with-series", "Type": "Season", "SeriesId": "show-1", "ChildCount": 3},
					map[string]any{"Id": "season-other-series", "Type": "Season", "SeriesId": "show-2", "ChildCount": 3},
				},
				"TotalRecordCount": 3,
			})
		},
			PlaybackState{ItemID: "season-no-series", ItemType: "Season", IsFavorite: true},
			PlaybackState{ItemID: "season-with-series", ItemType: "Season", IsFavorite: true},
			PlaybackState{ItemID: "season-other-series", ItemType: "Season", IsFavorite: true},
		)
		code, items, total, _ := getPersonalPage(t, server, "/emby/Shows/show-1/Seasons?api_key=gateway-token&IsFavorite=true")
		if code != http.StatusOK || !slices.Equal(mapItemIDs(items), []string{"season-with-series"}) || total != 1 {
			t.Fatalf("status=%d items=%v total=%d, want 200 [season-with-series] total 1", code, mapItemIDs(items), total)
		}
	})
}

func TestPositiveBackendFilterPreservesProjectionAndDateCreatedSort(t *testing.T) {
	t.Parallel()

	var projectionCalls, membershipCalls atomic.Int32
	catalog := map[string]map[string]any{
		"alpha":   {"Id": "alpha", "Name": "Alpha", "Type": "Movie", "DateCreated": "2023-01-01T00:00:00Z", "Overview": "Alpha overview"},
		"bravo":   {"Id": "bravo", "Name": "Bravo", "Type": "Movie", "DateCreated": "2024-01-01T00:00:00Z", "Overview": "Bravo overview"},
		"charlie": {"Id": "charlie", "Name": "Charlie", "Type": "Movie", "DateCreated": "2022-01-01T00:00:00Z", "Overview": "Charlie overview"},
		"outside": {"Id": "outside", "Name": "Outside", "Type": "Movie", "DateCreated": "2025-01-01T00:00:00Z", "Overview": "Outside overview"},
	}
	server, _ := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ids := splitFilterValues([]string{q.Get("Ids")})
		if q.Get("SearchTerm") != "" {
			membershipCalls.Add(1)
			if q.Get("Fields") != "" || q.Get("EnableImages") != "false" || q.Get("EnableUserData") != "false" {
				t.Errorf("membership query not minimized: %s", r.URL.RawQuery)
			}
			items := make([]any, 0, len(ids))
			for _, id := range ids {
				if id != "outside" {
					items = append(items, map[string]any{"Id": id, "Name": catalog[id]["Name"], "Type": "Movie"})
				}
			}
			writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
			return
		}
		projectionCalls.Add(1)
		fields := lowerSet(splitFilterValues(q["Fields"]))
		items := make([]any, 0, len(ids))
		for _, id := range ids {
			src := catalog[id]
			row := map[string]any{"Id": src["Id"], "Name": src["Name"], "Type": src["Type"]}
			if fields["datecreated"] {
				row["DateCreated"] = src["DateCreated"]
			}
			if fields["overview"] {
				row["Overview"] = src["Overview"]
			}
			items = append(items, row)
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	},
		PlaybackState{ItemID: "alpha", ItemType: "Movie", IsFavorite: true},
		PlaybackState{ItemID: "bravo", ItemType: "Movie", IsFavorite: true},
		PlaybackState{ItemID: "charlie", ItemType: "Movie", IsFavorite: true},
		PlaybackState{ItemID: "outside", ItemType: "Movie", IsFavorite: true},
	)

	code, items, total, _ := getPersonalPage(t, server,
		"/emby/Users/gateway-user/Items?api_key=gateway-token&Filters=IsFavorite&IncludeItemTypes=Movie&fields=Overview&SearchTerm=match&SortBy=DateCreated&SortOrder=Descending")
	if code != http.StatusOK || !slices.Equal(mapItemIDs(items), []string{"bravo", "alpha", "charlie"}) || total != 3 {
		t.Fatalf("status=%d items=%v total=%d, want 200 [bravo alpha charlie] total 3", code, mapItemIDs(items), total)
	}
	for _, item := range items {
		if item["Overview"] == nil || item["Overview"] == "" {
			t.Errorf("item %v lost original Overview projection", item["Id"])
		}
	}
	if projectionCalls.Load() != 1 || membershipCalls.Load() != 1 {
		t.Fatalf("projectionCalls=%d membershipCalls=%d, want 1 and 1", projectionCalls.Load(), membershipCalls.Load())
	}
}

func TestNegativeDeepPageAndCursorSkipKnownExclusions(t *testing.T) {
	t.Parallel()

	const totalMovies, playedCount = 3200, 100
	all := make([]map[string]any, totalMovies)
	for i := range all {
		all[i] = map[string]any{"Id": "movie-" + strconv.Itoa(i), "Name": "Movie " + strconv.Itoa(i), "Type": "Movie"}
	}
	all[0]["Path"] = "/movie-0"
	states := make([]PlaybackState, playedCount)
	for i := range playedCount {
		states[i] = PlaybackState{ItemID: "movie-" + strconv.Itoa(i), ItemType: "Movie", Played: true}
	}
	var catalogTotal atomic.Int32
	catalogTotal.Store(totalMovies)
	server, store, requestedStarts := newPersonalPagingTestServer(t, func() []map[string]any {
		return all[:catalogTotal.Load()]
	}, states...)

	checkPage := func(start, exclusions int, wantFirst, wantLast string) []int {
		t.Helper()
		before := len(requestedStarts())
		code, items, total, gotStart := getPersonalPage(t, server,
			"/emby/Users/gateway-user/Items?api_key=gateway-token&Filters=IsUnplayed&Recursive=true&StartIndex="+strconv.Itoa(start)+"&Limit=100")
		ids := mapItemIDs(items)
		if code != http.StatusOK || gotStart != start || total != int(catalogTotal.Load())-exclusions || len(ids) != 100 || ids[0] != wantFirst || ids[99] != wantLast {
			t.Fatalf("start=%d: code=%d gotStart=%d total=%d len=%d first/last=%v", start, code, gotStart, total, len(ids), firstLast(ids))
		}
		return requestedStarts()[before:]
	}

	_ = checkPage(2000, playedCount, "movie-2100", "movie-2199")
	if nextStarts := checkPage(2100, playedCount, "movie-2200", "movie-2299"); !slices.Equal(nextStarts, []int{2200}) {
		t.Fatalf("subsequent page backend starts = %v, want [2200] via cursor", nextStarts)
	}
	_ = checkPage(3000, playedCount, "movie-3100", "movie-3199")

	catalogTotal.Add(-1)
	if nextStarts := checkPage(2100, playedCount, "movie-2200", "movie-2299"); len(nextStarts) < 2 || nextStarts[0] != 2200 || nextStarts[1] != 0 {
		t.Fatalf("backend starts after upstream total change = %v, want cursor probe followed by restart", nextStarts)
	}
	if _, err := store.UpdatePlaybackState(t.Context(), "u1", "movie-0", func(state *PlaybackState) {
		state.Fingerprint = "v1:path=" + identityDigest("/replaced-movie-0") + "&type=movie"
	}); err != nil {
		t.Fatal(err)
	}
	if nextStarts := checkPage(2100, playedCount-1, "movie-2199", "movie-2298"); len(nextStarts) == 0 || nextStarts[0] != 0 {
		t.Fatalf("backend starts after local fingerprint change = %v, want restart", nextStarts)
	}
}

func TestNegativeUnplayedTotalAcrossCursorPages(t *testing.T) {
	t.Parallel()

	const movies, series = 5, 3
	catalog := make([]map[string]any, movies+series)
	states := make([]PlaybackState, series)
	for index := range movies {
		catalog[index] = map[string]any{"Id": "movie-" + strconv.Itoa(index), "Type": "Movie"}
	}
	for index := range series {
		showID := "show-" + strconv.Itoa(index)
		catalog[movies+index] = map[string]any{"Id": showID, "Type": "Series", "RecursiveItemCount": 1}
		states[index] = PlaybackState{ItemID: "episode-" + showID, ItemType: "Episode", SeriesID: showID, Played: true}
	}
	server, _, requestedStarts := newPersonalPagingTestServer(t, func() []map[string]any { return catalog }, states...)
	const target = "/emby/Users/gateway-user/Items?api_key=gateway-token&IsUnplayed=true&IncludeItemTypes=Movie,Series&Limit=5&StartIndex="
	for _, start := range []int{0, 5, 10} {
		code, items, total, gotStart := getPersonalPage(t, server, target+strconv.Itoa(start))
		wantItems := max(movies-start, 0)
		if code != http.StatusOK || gotStart != start || len(items) != wantItems || total != movies {
			t.Errorf("StartIndex=%d: status=%d start=%d items=%v total=%d, want 200 start=%d %d items total=%d",
				start, code, gotStart, mapItemIDs(items), total, start, wantItems, movies)
		}
	}
	if starts := requestedStarts(); !slices.Equal(starts, []int{0, movies, movies + series}) {
		t.Errorf("backend starts = %v, want initial fetch and two cursor resumes at [0 5 8]", starts)
	}
}

func TestNegativeScanStopsAtFetchBoundOrCancellation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		cancelAfter int32
		status      int
		calls       int32
	}{
		{name: "short pages", status: http.StatusOK, calls: personalNegativeMaxFetches},
		{name: "canceled", cancelAfter: 2, status: http.StatusBadGateway, calls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			server, _ := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == test.cancelAfter {
					cancel()
					return
				}
				q := r.URL.Query()
				if limit := intQuery(q, "Limit", 0); limit <= 0 || limit > personalNegativeMaxBatchLimit {
					t.Errorf("upstream Limit = %d, want 1 through %d", limit, personalNegativeMaxBatchLimit)
				}
				writeTestJSON(w, map[string]any{
					"Items": []any{map[string]any{"Id": q.Get("StartIndex"), "Type": "Movie"}}, "TotalRecordCount": 6000,
				})
			}, PlaybackState{ItemID: "0", ItemType: "Movie", Played: true})
			resp := httptest.NewRecorder()
			const target = "/emby/Users/gateway-user/Items?api_key=gateway-token&IsPlayed=false&StartIndex=5000&Limit=1"
			server.ServeHTTP(resp, httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil))
			if resp.Code != test.status || calls.Load() != test.calls {
				t.Errorf("status = %d, fetches = %d, want %d and %d", resp.Code, calls.Load(), test.status, test.calls)
			}
		})
	}
}

func TestNegativePageStopsPostPageWritesForOffPageOrphanedEpisode(t *testing.T) {
	t.Parallel()

	orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{
			"Items": []any{
				map[string]any{"Id": "movie", "Type": "Movie"},
				map[string]any{"Id": "show", "Type": "Series", "RecursiveItemCount": 1},
				map[string]any{"Id": "episode", "Name": "New title", "Type": "Episode", "SeriesId": "show"},
			},
			"TotalRecordCount": 3,
		})
	}))
	defer backend.Close()

	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), saveErr: ErrStoreUnavailable}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	if err := store.SavePlaybackState(t.Context(), PlaybackState{
		GatewayUserID: "u1", ItemID: "episode", ItemName: "Old title", ItemType: "Episode",
		SeriesID: "show", Played: true, OrphanedAt: &orphanedAt,
		Fingerprint: "type=Episode|name=Old title|seriesid=show",
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	code, items, total, _ := getPersonalPage(t, server, "/emby/Users/gateway-user/Items?api_key=gateway-token&IsPlayed=false&Limit=1")
	if code != http.StatusOK || store.saveCalls != 0 || !slices.Equal(mapItemIDs(items), []string{"movie"}) || total != 1 {
		t.Fatalf("code=%d saveCalls=%d items=%v total=%d, want 200 saveCalls=0 [movie] total 1", code, store.saveCalls, mapItemIDs(items), total)
	}
}

func TestResumeDistinguishesUpstreamFailureFromEmptyResult(t *testing.T) {
	t.Parallel()

	t.Run("upstream 500 returns 502 without orphaning", func(t *testing.T) {
		t.Parallel()
		server, store := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "backend boom", http.StatusInternalServerError)
		}, PlaybackState{ItemID: "movie-1", ItemType: "Movie", PlaybackPositionTicks: 1200})

		code, _, _, _ := getPersonalPage(t, server, "/emby/Users/gateway-user/Items/Resume?api_key=gateway-token")
		if code != http.StatusBadGateway {
			t.Fatalf("resume upstream failure status = %d, want 502", code)
		}
		if st, err := store.FindPlaybackState(context.Background(), "u1", "movie-1"); err != nil || st.OrphanedAt != nil {
			t.Fatalf("upstream failure mutated state: %#v err=%v", st, err)
		}
	})

	t.Run("successful empty response returns 200 and orphans missing item", func(t *testing.T) {
		t.Parallel()
		server, store := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		}, PlaybackState{ItemID: "missing-1", ItemType: "Movie", PlaybackPositionTicks: 1200})

		code, items, total, _ := getPersonalPage(t, server, "/emby/Users/gateway-user/Items/Resume?api_key=gateway-token")
		if code != http.StatusOK || len(items) != 0 || total != 0 {
			t.Fatalf("code=%d items=%v total=%d, want empty 200", code, items, total)
		}
		if st, err := store.FindPlaybackState(context.Background(), "u1", "missing-1"); err != nil || st.OrphanedAt == nil {
			t.Fatalf("complete empty response should orphan missing-1: %#v err=%v", st, err)
		}
	})
}

func firstLast(ids []string) []string {
	if len(ids) <= 2 {
		return ids
	}
	return []string{ids[0], ids[len(ids)-1]}
}
