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
)

func newPersonalTestStore(t *testing.T, handler http.HandlerFunc, states ...PlaybackState) *MemoryStore {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	store := testStore(backend.URL + "/emby")
	session := testSession()
	store.Sessions[session.GatewayTokenHash] = session
	for _, state := range states {
		state.GatewayUserID, state.SyntheticUserID = session.GatewayUserID, session.SyntheticUserID
		if err := store.SavePlaybackState(t.Context(), state); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func newPersonalTestServer(t *testing.T, handler http.HandlerFunc, states ...PlaybackState) *Server {
	t.Helper()
	return NewServer(Config{GatewayBasePath: "/emby"}, newPersonalTestStore(t, handler, states...))
}

func getPersonalPage(t *testing.T, server *Server, path string) ([]map[string]any, int, int) {
	t.Helper()
	resp := playbackLifecycleRequest(t, server, http.MethodGet, path, "", http.StatusOK)
	var body struct {
		Items            []map[string]any
		TotalRecordCount int
		StartIndex       int
	}
	decodeJSON(t, resp.Body, &body)
	return body.Items, body.TotalRecordCount, body.StartIndex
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
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		page := localPageFromQuery(r.URL.Query())
		startsMu.Lock()
		starts = append(starts, page.start)
		startsMu.Unlock()
		items, total := pageSlice(catalog(), page)
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": page.start})
	}, states...)
	return NewServer(Config{GatewayBasePath: "/emby"}, store), store, func() []int {
		startsMu.Lock()
		defer startsMu.Unlock()
		return slices.Clone(starts)
	}
}

func TestScopedSeasonProjectionsAndContradictions(t *testing.T) {
	t.Parallel()

	const path = "/Shows/show-1/Seasons"
	omittedSeries := map[string]any{"Id": "season-minimal", "Type": "Season", "ChildCount": 3}
	otherSeries := map[string]any{"Id": "season-other-show", "Type": "Season", "SeriesId": "show-2", "ChildCount": 3}
	for _, test := range []struct {
		name, filter, upstream, wantID string
		items                          []map[string]any
		states                         []PlaybackState
	}{
		{
			name:   "explicit season route allows omitted SeriesId and excludes contradictions",
			filter: "IsFavorite=false", upstream: "/emby" + path, wantID: "season-minimal",
			items: []map[string]any{omittedSeries, otherSeries, {"Id": "wrong-type", "Type": "Movie"}},
		},
		{
			name:   "generic Ids resolution requires independent scope evidence",
			filter: "IsFavorite=true", upstream: "/emby/Users/backend-user/Items", wantID: "season-with-series",
			items: []map[string]any{
				omittedSeries,
				{"Id": "season-with-series", "Type": "Season", "SeriesId": "show-1", "ChildCount": 3},
				otherSeries,
			},
			states: []PlaybackState{
				{ItemID: "season-minimal", ItemType: "Season", IsFavorite: true},
				{ItemID: "season-with-series", ItemType: "Season", IsFavorite: true},
				{ItemID: "season-other-show", ItemType: "Season", IsFavorite: true},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != test.upstream {
					t.Errorf("backend path = %s, want %s", r.URL.Path, test.upstream)
				}
				writeTestJSON(w, map[string]any{"Items": test.items, "TotalRecordCount": len(test.items)})
			}, test.states...)
			items, total, _ := getPersonalPage(t, server, path+"?"+test.filter)
			if ids := mapItemIDs(items); !slices.Equal(ids, []string{test.wantID}) || total != 1 {
				t.Fatalf("items = %v, total = %d, want [%s] and 1", ids, total, test.wantID)
			}
		})
	}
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
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ids := splitFilterValues([]string{q.Get("Ids")})
		membership := q.Get("SearchTerm") != ""
		var fields map[string]bool
		if membership {
			membershipCalls.Add(1)
			if q.Get("Fields") != "" || q.Get("EnableImages") != "false" || q.Get("EnableUserData") != "false" {
				t.Errorf("membership query not minimized: %s", r.URL.RawQuery)
			}
		} else {
			projectionCalls.Add(1)
			fields = lowerSet(splitFilterValues(q["Fields"]))
		}
		items := make([]any, 0, len(ids))
		for _, id := range ids {
			if membership && id == "outside" {
				continue
			}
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

	items, total, _ := getPersonalPage(t, server,
		"/Users/gateway-user/Items?Filters=IsFavorite&IncludeItemTypes=Movie&fields=Overview&SearchTerm=match&SortBy=DateCreated&SortOrder=Descending")
	if ids := mapItemIDs(items); !slices.Equal(ids, []string{"bravo", "alpha", "charlie"}) || total != 3 {
		t.Fatalf("items = %v, total = %d, want [bravo alpha charlie] and 3", ids, total)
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
		items, total, gotStart := getPersonalPage(t, server,
			"/Users/gateway-user/Items?Filters=IsUnplayed&Recursive=true&StartIndex="+strconv.Itoa(start)+"&Limit=100")
		ids := mapItemIDs(items)
		if gotStart != start || total != int(catalogTotal.Load())-exclusions || len(ids) != 100 || ids[0] != wantFirst || ids[99] != wantLast {
			t.Fatalf("start=%d: gotStart=%d total=%d len=%d first/last=%v", start, gotStart, total, len(ids), firstLast(ids))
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
	const path = "/Users/gateway-user/Items?IsUnplayed=true&IncludeItemTypes=Movie,Series&Limit=5&StartIndex="
	for _, start := range []int{0, 5, 10} {
		items, total, gotStart := getPersonalPage(t, server, path+strconv.Itoa(start))
		wantItems := max(movies-start, 0)
		if gotStart != start || len(items) != wantItems || total != movies {
			t.Errorf("StartIndex=%d: start=%d items=%v total=%d, want start=%d, %d items, total=%d",
				start, gotStart, mapItemIDs(items), total, start, wantItems, movies)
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
			server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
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

func TestResumeDistinguishesUpstreamFailureFromEmptyResult(t *testing.T) {
	t.Parallel()

	var recovered atomic.Bool
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if !recovered.Load() {
			http.Error(w, "backend boom", http.StatusInternalServerError)
			return
		}
		writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
	}, PlaybackState{ItemID: "missing-1", ItemType: "Movie", PlaybackPositionTicks: 1200})
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	const path = "/Users/gateway-user/Items/Resume"
	playbackLifecycleRequest(t, server, http.MethodGet, path, "", http.StatusBadGateway)
	if state := playbackLifecycleState(t, store, "missing-1"); state.OrphanedAt != nil {
		t.Fatalf("upstream failure orphaned missing-1: %+v", state)
	}
	recovered.Store(true)
	items, total, _ := getPersonalPage(t, server, path)
	if len(items) != 0 || total != 0 {
		t.Fatalf("items = %v, total = %d, want empty page", items, total)
	}
	if state := playbackLifecycleState(t, store, "missing-1"); state.OrphanedAt == nil {
		t.Fatalf("complete empty response should orphan missing-1: %+v", state)
	}
}

func firstLast(ids []string) []string {
	if len(ids) <= 2 {
		return ids
	}
	return []string{ids[0], ids[len(ids)-1]}
}
