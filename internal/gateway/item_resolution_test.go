package gateway

import (
	"context"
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

func newPersonalTestStore(t *testing.T, handler http.HandlerFunc, states ...domain.PlaybackState) *MemoryStore {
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

func newPersonalTestServer(t *testing.T, handler http.HandlerFunc, states ...domain.PlaybackState) *Server {
	t.Helper()
	return NewServer(Config{GatewayBasePath: "/emby"}, newPersonalTestStore(t, handler, states...))
}

func getPersonalPage(t *testing.T, server *Server, path string) ([]any, int, int) {
	t.Helper()
	resp := playbackLifecycleRequest(t, server, http.MethodGet, path, "", http.StatusOK)
	var body struct {
		Items            []any
		TotalRecordCount int
		StartIndex       int
	}
	decodeJSON(t, resp.Body, &body)
	return body.Items, body.TotalRecordCount, body.StartIndex
}

func checkPersonalPage(t *testing.T, server *Server, path string, start, wantCount, wantTotal int) {
	t.Helper()
	items, total, gotStart := getPersonalPage(t, server, path+strconv.Itoa(start))
	if gotStart != start || len(items) != wantCount || total != wantTotal {
		t.Errorf("StartIndex=%d: start=%d items=%v total=%d, want start=%d, %d items, total=%d",
			start, gotStart, itemIDsFromResponse(items), total, start, wantCount, wantTotal)
	}
}

func newPersonalPagingTestServer(t *testing.T, catalog func() []map[string]any, states ...domain.PlaybackState) (*Server, *MemoryStore, func() []int) {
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

func TestFullLibraryPersonalListsResolveByID(t *testing.T) {
	t.Parallel()
	upstream := func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("Ids") != "film" || query.Has("Filters") || query.Has("IsFavorite") || query.Has("IsPlayed") {
			t.Errorf("unexpected upstream query %v", query)
		}
		items := []map[string]any{{"Id": "film", "Type": "Movie", "Name": "film"}}
		// The observed origin returns an empty page for untyped recursive ID lookups.
		if strings.EqualFold(firstQueryValueFold(query, "Recursive"), "true") &&
			firstQueryValueFold(query, "IncludeItemTypes") == "" {
			items = items[:0]
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}
	for _, tc := range []struct {
		path  string
		state domain.PlaybackState
	}{
		{"Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&Fields=Overview&Limit=24", domain.PlaybackState{IsFavorite: true}},
		{"Items?IsFavorite=true&recursive=True&SearchTerm=film", domain.PlaybackState{IsFavorite: true}},
		{"Items?IsPlayed=true&IncludeItemTypes=Movie&Recursive=true", domain.PlaybackState{Played: true}},
		{"Items/Resume?Recursive=true", domain.PlaybackState{PlaybackPositionTicks: 200000000}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			tc.state.ItemID, tc.state.ItemType = "film", "Movie"
			server := newPersonalTestServer(t, upstream, tc.state)
			items, total, _ := getPersonalPage(t, server, "/Users/gateway-user/"+tc.path)
			if total != 1 || !slices.Equal(itemIDsFromResponse(items), []string{"film"}) {
				t.Errorf("returned %v, total %d", items, total)
			}
		})
	}
}

func TestPositiveBackendFilterPreservesProjectionAndDateCreatedSort(t *testing.T) {
	t.Parallel()

	var projectionCalls, membershipCalls, projectedIDs atomic.Int32
	createdDates := map[string]string{
		"alpha":   "2023-01-01T00:00:00Z",
		"bravo":   "2024-01-01T00:00:00Z",
		"charlie": "2022-01-01T00:00:00Z",
		"outside": "2025-01-01T00:00:00Z",
	}
	states := make([]domain.PlaybackState, 0, len(createdDates))
	for id := range createdDates {
		states = append(states, domain.PlaybackState{ItemID: id, ItemType: "Movie", IsFavorite: true})
	}
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ids := splitFilterValues([]string{q.Get("Ids")})
		membership := q.Get("SearchTerm") != ""
		if membership {
			membershipCalls.Add(1)
			if q.Get("Fields") != "" || q.Get("EnableImages") != "false" || q.Get("EnableUserData") != "false" {
				t.Errorf("membership query not minimized: %s", r.URL.RawQuery)
			}
		} else if q.Get("EnableImages") != "false" {
			projectionCalls.Add(1)
			projectedIDs.Add(int32(len(ids)))
		}
		fields := lowerSet(splitFilterValues(q["Fields"]))
		items := make([]any, 0, len(ids))
		for _, id := range ids {
			if membership && id == "outside" {
				continue
			}
			row := map[string]any{"Id": id, "Name": id, "Type": "Movie"}
			if fields["datecreated"] {
				row["DateCreated"] = createdDates[id]
			}
			if len(fields) == 0 || fields["overview"] {
				row["Overview"] = id + " overview"
			}
			items = append(items, row)
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}, states...)

	const path = "/Users/gateway-user/Items?Filters=IsFavorite&IncludeItemTypes=Movie&SearchTerm=match&SortBy=DateCreated&SortOrder=Descending"
	items, total, _ := getPersonalPage(t, server, path)
	if ids := itemIDsFromResponse(items); !slices.Equal(ids, []string{"bravo", "alpha", "charlie"}) || total != 3 {
		t.Fatalf("items = %v, total = %d, want [bravo alpha charlie] and 3", ids, total)
	}
	for _, value := range items {
		item := value.(map[string]any)
		if item["Overview"] == nil || item["Overview"] == "" {
			t.Errorf("item %v lost original Overview projection", item["Id"])
		}
	}
	if projectionCalls.Load() != 1 || membershipCalls.Load() != 1 {
		t.Fatalf("projectionCalls=%d membershipCalls=%d, want 1 and 1", projectionCalls.Load(), membershipCalls.Load())
	}
	items, total, _ = getPersonalPage(t, server, path+"&fields=Overview&StartIndex=1&Limit=1")
	if ids := itemIDsFromResponse(items); !slices.Equal(ids, []string{"alpha"}) || total != 3 || projectedIDs.Load() != 4 {
		t.Errorf("page = %v, total = %d, projected IDs = %d, want [alpha], 3, 4", ids, total, projectedIDs.Load())
	}
}

func TestPersonalLocalPageBackfillsWithinResolutionWindow(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"/Items?IsFavorite=true&", "/Items/Resume?"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			var requested atomic.Int32
			states := make([]domain.PlaybackState, personalIDBatchLimit+20)
			seenAt := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			for index := range states {
				states[index] = domain.PlaybackState{
					ItemID: strconv.Itoa(index), ItemType: "Movie", ItemName: "Stored title", Fingerprint: "v1:type=movie",
					PlaybackPositionTicks: 10, IsFavorite: true, LastSeenAt: &seenAt, UpdatedAt: seenAt.Add(-time.Duration(index) * time.Second),
				}
			}
			states[2].Fingerprint += "&provider.imdb=" + identityDigest("tt-original")
			store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if query.Get("ParentId") != "library" || query.Get("Recursive") != "true" {
					t.Errorf("missing library scope: %s", r.URL)
				}
				var matched []map[string]any
				for id := range strings.SplitSeq(query.Get("Ids"), ",") {
					if query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" {
						requested.Add(1)
					}
					if id == "0" {
						continue
					}
					item := map[string]any{"Id": id, "Type": "Movie", "Name": "Current title"}
					if fields := query.Get("Fields"); id == "2" && (fields == "" || strings.Contains(fields, "ProviderIds")) {
						item["ProviderIds"] = map[string]any{"Imdb": "tt-replacement"}
					}
					matched = append(matched, item)
				}
				writeTestJSON(w, map[string]any{"Items": matched, "TotalRecordCount": len(matched)})
			}, states...)
			server := NewServer(Config{GatewayBasePath: "/emby"}, store)
			path := "/Users/gateway-user" + endpoint + "ParentId=library&Recursive=true&"
			for start, want := range [][]string{{"1"}, {"3", "4"}} {
				page, total, gotStart := getPersonalPage(t, server, path+"StartIndex="+strconv.Itoa(start)+"&Limit="+strconv.Itoa(len(want)))
				if ids := itemIDsFromResponse(page); !slices.Equal(ids, want) || total != len(states)-2 || gotStart != start {
					t.Errorf("StartIndex=%d: got start=%d, page=%v, total=%d, want %v, %d", start, gotStart, ids, total, want, len(states)-2)
				}
			}
			if count := requested.Load(); count != 3 {
				t.Errorf("fully projected %d IDs, want 3 across two pages", count)
			}
			for _, original := range []domain.PlaybackState{states[0], states[2], states[len(states)-1]} {
				after, err := store.FindPlaybackState(t.Context(), "u1", original.ItemID)
				if err != nil || after.OrphanedAt != nil || after.ItemName != original.ItemName || !after.LastSeenAt.Equal(seenAt) {
					t.Errorf("out-of-scope row %s was modified: %+v, err = %v", original.ItemID, after, err)
				}
			}
		})
	}
}

func TestPersonalPageResolutionWork(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		endpoint         string
		candidates, live int
		limit            int
	}{
		{"Items?Filters=IsFavorite&", 60, 60, 20}, {"Items/Resume?", 60, 60, 20},
		{"Items?Filters=IsFavorite&", 2000, 2000, 20}, {"Items/Resume?", 2000, 2000, 20},
		{"Items/Resume?", 2000, 0, 1}, {"Items/Resume?", 2000, 1, 1},
	} {
		t.Run(test.endpoint+strconv.Itoa(test.candidates)+"/live="+strconv.Itoa(test.live), func(t *testing.T) {
			t.Parallel()
			var calls, requested, projected atomic.Int32
			states := make([]domain.PlaybackState, test.candidates)
			for index := range states {
				states[index] = domain.PlaybackState{
					ItemID: strconv.Itoa(index), ItemType: "Movie", PlaybackPositionTicks: 100, IsFavorite: true,
					UpdatedAt: time.Unix(int64(test.candidates-index), 0),
				}
			}
			first := test.candidates - test.live
			server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				query := r.URL.Query()
				ids := strings.Split(query.Get("Ids"), ",")
				requested.Add(int32(len(ids)))
				if query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" {
					projected.Add(int32(len(ids)))
				}
				items := []map[string]any{}
				for _, id := range ids {
					if index, err := strconv.Atoi(id); err == nil && index >= first {
						items = append(items, map[string]any{"Id": id, "Type": "Movie"})
					}
				}
				writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
			}, states...)
			items, total, _ := getPersonalPage(t, server, "/Users/gateway-user/"+test.endpoint+"Limit="+strconv.Itoa(test.limit))
			wantIDs := playbackStateIDs(states[first : first+min(test.live, test.limit)])
			if ids := itemIDsFromResponse(items); !slices.Equal(ids, wantIDs) || total != test.live {
				t.Errorf("page = %v, total = %d, want %v, %d", ids, total, wantIDs, test.live)
			}
			maxCalls := (test.candidates + personalIDBatchLimit - 1) / personalIDBatchLimit
			maxIDs, maxProjected := test.candidates, min(test.candidates, personalIDBatchLimit)
			if first > 0 && test.live > 0 {
				maxCalls++
				maxIDs += test.limit
				maxProjected += test.limit
			}
			t.Logf("upstream calls = %d, requested IDs = %d, fully projected IDs = %d", calls.Load(), requested.Load(), projected.Load())
			if int(calls.Load()) > maxCalls || int(requested.Load()) > maxIDs || int(projected.Load()) > maxProjected {
				t.Errorf("work exceeded bounds of %d calls, %d requested IDs, %d fully projected IDs", maxCalls, maxIDs, maxProjected)
			}
		})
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
	states := make([]domain.PlaybackState, playedCount)
	for i := range playedCount {
		states[i] = domain.PlaybackState{ItemID: "movie-" + strconv.Itoa(i), ItemType: "Movie", Played: true}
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
		ids := itemIDsFromResponse(items)
		if gotStart != start || total != int(catalogTotal.Load())-exclusions || len(ids) != 100 || ids[0] != wantFirst || ids[99] != wantLast {
			t.Fatalf("page at %d: start=%d total=%d ids=%v, want 100 rows from %s through %s", start, gotStart, total, ids, wantFirst, wantLast)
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
	if _, err := store.UpdatePlaybackState(t.Context(), "u1", "movie-0", func(state *domain.PlaybackState) {
		state.Fingerprint = "v1:path=" + identityDigest("/replaced-movie-0") + "&type=movie"
	}); err != nil {
		t.Fatal(err)
	}
	if nextStarts := checkPage(2100, playedCount-1, "movie-2199", "movie-2298"); len(nextStarts) == 0 || nextStarts[0] != 0 {
		t.Fatalf("backend starts after local fingerprint change = %v, want restart", nextStarts)
	}

	const searchPath = "/Users/gateway-user/Items?IsUnplayed=true&SearchTerm=movie&Limit=100&StartIndex="
	t.Run("cursor discovers trailing exclusions", func(t *testing.T) {
		const unplayedMatches, playedMatches = 310, 10
		matches := append(slices.Clone(all[playedCount:playedCount+unplayedMatches]), all[:playedMatches]...)
		server, _, requestedStarts := newPersonalPagingTestServer(t, func() []map[string]any { return matches }, states[:playedMatches]...)
		checkPersonalPage(t, server, searchPath, 0, 100, unplayedMatches+playedMatches)
		checkPersonalPage(t, server, searchPath, 300, 10, unplayedMatches)
		checkPersonalPage(t, server, searchPath, 320, 0, unplayedMatches)
		if starts := requestedStarts(); !slices.Equal(starts, []int{0, 100, 320}) {
			t.Errorf("backend starts = %v, want [0 100 320]", starts)
		}
	})
	t.Run("direct skip beyond upstream total", func(t *testing.T) {
		server, _, requestedStarts := newPersonalPagingTestServer(t, func() []map[string]any { return all[:3] })
		checkPersonalPage(t, server, searchPath, 10, 0, 3)
		if starts := requestedStarts(); !slices.Equal(starts, []int{10}) {
			t.Errorf("backend starts = %v, want [10]", starts)
		}
	})
}

func TestNegativeUnplayedTotalAcrossCursorPages(t *testing.T) {
	t.Parallel()

	const movies, series = 5, 3
	catalog := make([]map[string]any, movies+series)
	states := make([]domain.PlaybackState, series)
	for index := range movies {
		catalog[index] = map[string]any{"Id": "movie-" + strconv.Itoa(index), "Type": "Movie"}
	}
	for index := range series {
		showID := "show-" + strconv.Itoa(index)
		catalog[movies+index] = map[string]any{"Id": showID, "Type": "Series", "RecursiveItemCount": 1}
		states[index] = domain.PlaybackState{ItemID: "episode-" + showID, ItemType: "Episode", SeriesID: showID, Played: true}
	}
	server, _, requestedStarts := newPersonalPagingTestServer(t, func() []map[string]any { return catalog }, states...)
	const path = "/Users/gateway-user/Items?IsUnplayed=true&IncludeItemTypes=Movie,Series&Limit=5&StartIndex="
	for _, start := range []int{0, 5, 10} {
		checkPersonalPage(t, server, path, start, max(movies-start, 0), movies)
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
			}, domain.PlaybackState{ItemID: "0", ItemType: "Movie", Played: true})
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

	var calls atomic.Int32
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "backend boom", http.StatusInternalServerError)
		case 2:
			writeTestJSON(w, map[string]any{"TotalRecordCount": 0})
		default:
			writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		}
	}, domain.PlaybackState{ItemID: "missing-1", ItemType: "Movie", PlaybackPositionTicks: 1200})
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)

	const path = "/Users/gateway-user/Items/Resume"
	for range 2 {
		playbackLifecycleRequest(t, server, http.MethodGet, path, "", http.StatusBadGateway)
		if state := playbackLifecycleState(t, store, "missing-1"); state.OrphanedAt != nil {
			t.Fatalf("upstream failure orphaned missing-1: %+v", state)
		}
	}
	items, total, _ := getPersonalPage(t, server, path)
	if len(items) != 0 || total != 0 {
		t.Fatalf("items = %v, total = %d, want empty page", items, total)
	}
	if state := playbackLifecycleState(t, store, "missing-1"); state.OrphanedAt == nil {
		t.Fatalf("complete empty response should orphan missing-1: %+v", state)
	}
}
