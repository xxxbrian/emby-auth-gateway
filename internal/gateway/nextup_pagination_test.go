package gateway

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const nextUpPagePath = "/Shows/NextUp?EnableImages=false"

func nextUpTestEpisode(seriesID, itemID string, season, index int) map[string]any {
	return map[string]any{
		"Id": itemID, "Name": itemID, "Type": "Episode", "SeriesId": seriesID,
		"ParentIndexNumber": season, "IndexNumber": index,
	}
}

func nextUpTestState(seriesID string, playedAt time.Time) PlaybackState {
	return PlaybackState{
		ItemID: seriesID + "-watched", ItemName: seriesID + "-watched", ItemType: "Episode",
		SeriesID: seriesID, Played: true, LastPlayedDate: &playedAt, UpdatedAt: playedAt,
		Fingerprint: itemFingerprint(nextUpTestEpisode(seriesID, "", 1, 1)),
	}
}

func writeNextUpTestEpisodes(w http.ResponseWriter, episodes ...map[string]any) {
	writeTestJSON(w, map[string]any{"Items": episodes, "TotalRecordCount": len(episodes)})
}

func requireNextUpPage(t *testing.T, server *Server, path string, start, total int, wantIDs ...string) []any {
	t.Helper()
	items, gotTotal, gotStart := getPersonalPage(t, server, path)
	if ids := itemIDsFromResponse(items); items == nil || !slices.Equal(ids, wantIDs) || gotStart != start || gotTotal != total {
		t.Fatalf("Next Up %s = %v, start %d, total %d, want %v, start %d, total %d", path, ids, gotStart, gotTotal, wantIDs, start, total)
	}
	return items
}

func TestNextUpNonActiveSeriesDoNotUseEpisodeFetches(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"unconfirmed orphans", "favorites only", "hidden progress"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			watchedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
			states := []PlaybackState{nextUpTestState("active", watchedAt)}
			states[0].Played, states[0].PlaybackPositionTicks = false, 500
			for offset := range 21 {
				state := nextUpTestState("new-"+strconv.Itoa(offset), watchedAt.Add(time.Duration(offset+1)*time.Minute))
				switch reason {
				case "unconfirmed orphans":
					state.OrphanedAt = state.LastPlayedDate
				case "favorites only":
					state.Played, state.IsFavorite = false, true
				case "hidden progress":
					state.Played, state.HideFromResume, state.PlaybackPositionTicks = false, true, 500
				}
				states = append(states, state)
			}
			var repairCalls, activeLookups, extraLookups atomic.Int32
			store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/emby/Users/backend-user/Items":
					if r.URL.Query().Get("Ids") == "active-next" {
						writeNextUpTestEpisodes(w, nextUpTestEpisode("active", "active-next", 1, 2))
						return
					}
					repairCalls.Add(1)
					if ids := strings.Split(r.URL.Query().Get("Ids"), ","); len(ids) != 21 {
						t.Errorf("orphan repair requested %d IDs, want 21", len(ids))
					}
					writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
				case "/emby/Shows/active/Episodes":
					activeLookups.Add(1)
					writeNextUpTestEpisodes(w, nextUpTestEpisode("active", "active-watched", 1, 1), nextUpTestEpisode("active", "active-next", 1, 2))
				default:
					extraLookups.Add(1)
					http.NotFound(w, r)
				}
			}, states...)
			server := NewServer(Config{}, store)

			requireNextUpPage(t, server, nextUpPagePath+"&Limit=1", 0, 1, "active-next")
			if activeLookups.Load() != 1 || extraLookups.Load() != 0 {
				t.Errorf("episode fetches for active/other series = %d/%d, want 1/0", activeLookups.Load(), extraLookups.Load())
			}
			wantRepairs := int32(0)
			if reason == "unconfirmed orphans" {
				wantRepairs = 1
				state := playbackLifecycleState(t, store, "new-0-watched")
				if state.OrphanedAt == nil || !state.Played {
					t.Errorf("unconfirmed state changed: %+v", state)
				}
			}
			if got := repairCalls.Load(); got != wantRepairs {
				t.Errorf("repair calls = %d, want %d", got, wantRepairs)
			}
		})
	}
}

func TestNextUpAdmitsOnlyConfirmedOrphanRepairs(t *testing.T) {
	t.Parallel()
	playedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	renamed := nextUpTestState("renamed", playedAt)
	renamed.OrphanedAt, renamed.IsFavorite, renamed.PlayCount = &playedAt, true, 3
	renamed.Fingerprint = "type=Episode|name=renamed-watched|seriesid=renamed"
	replaced := nextUpTestState("replaced", playedAt)
	replaced.OrphanedAt = &playedAt
	rename := nextUpTestEpisode("renamed", renamed.ItemID, 1, 1)
	rename["Name"] = "New title"
	var repairCalls atomic.Int32
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/backend-user/Items":
			if r.URL.Query().Get("Ids") == "renamed-next" {
				writeNextUpTestEpisodes(w, nextUpTestEpisode("renamed", "renamed-next", 1, 2))
				return
			}
			repairCalls.Add(1)
			if got := r.URL.Query().Get("Ids"); got != "renamed-watched,replaced-watched" {
				t.Errorf("repair IDs = %q, want both orphans in a single batch", got)
			}
			writeNextUpTestEpisodes(w, rename, nextUpTestEpisode("different-series", replaced.ItemID, 1, 1))
		case "/emby/Shows/renamed/Episodes":
			writeNextUpTestEpisodes(w, rename, nextUpTestEpisode("renamed", "renamed-next", 1, 2))
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, renamed, replaced)
	server := NewServer(Config{}, store)
	requireNextUpPage(t, server, nextUpPagePath+"&Limit=1", 0, 1, "renamed-next")
	if got := repairCalls.Load(); got != 1 {
		t.Errorf("repair batches = %d, want 1", got)
	}
	repaired := playbackLifecycleState(t, store, renamed.ItemID)
	if repaired.OrphanedAt != nil || repaired.ItemName != "New title" || !repaired.Played || !repaired.IsFavorite || repaired.PlayCount != 3 {
		t.Errorf("rename was not repaired with its state intact: %+v", repaired)
	}
	if rejected := playbackLifecycleState(t, store, replaced.ItemID); rejected.OrphanedAt == nil || rejected.SeriesID != "replaced" {
		t.Errorf("contradictory replacement changed orphan: %+v", rejected)
	}
}

func TestNextUpDeepPagesCountEligibleEpisodesAndBreakTies(t *testing.T) {
	t.Parallel()
	const activeSeries = 105
	playedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	states := make([]PlaybackState, 0, activeSeries)
	want := make([]string, 0, activeSeries)
	for index := range activeSeries {
		seriesID := fmt.Sprintf("series-%03d", index)
		states = append(states, nextUpTestState(seriesID, playedAt))
		if index > 1 {
			want = append(want, seriesID+"-next")
		}
	}
	server := newPersonalTestServer(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		_, seriesID, found := strings.Cut(r.URL.Path, "/emby/Shows/")
		seriesID, episodeRoute := strings.CutSuffix(seriesID, "/Episodes")
		if !found || !episodeRoute {
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		watched := nextUpTestEpisode(seriesID, seriesID+"-watched", 1, 1)
		switch seriesID {
		case "series-000":
			writeNextUpTestEpisodes(w, watched)
		case "series-001":
			http.Error(w, "episodes unavailable", http.StatusServiceUnavailable)
		default:
			writeNextUpTestEpisodes(w, nextUpTestEpisode(seriesID, seriesID+"-next", 1, 2), watched)
		}
	}), states...)

	requireNextUpPage(t, server, nextUpPagePath+"&Limit=1", 0, len(want), want[0])
	requireNextUpPage(t, server, nextUpPagePath+"&startindex=27&limit=3", 27, len(want), want[27:30]...)
	requireNextUpPage(t, server, nextUpPagePath+"&StartIndex=30&Limit=3", 30, len(want), want[30:33]...)
	requireNextUpPage(t, server, nextUpPagePath+"&StartIndex=27&Limit=3", 27, len(want), want[27:30]...)
	requireNextUpPage(t, server, nextUpPagePath+"&StartIndex=-8&Limit=5000", 0, len(want), want[:100]...)
	requireNextUpPage(t, server, nextUpPagePath+"&Limit=bogus", 0, len(want), want[:20]...)
	maxInt := int(^uint(0) >> 1)
	requireNextUpPage(t, server, nextUpPagePath+"&StartIndex="+strconv.Itoa(maxInt)+"&Limit=5", maxInt, len(want))
}

func TestNextUpSpecialsRequireViewingHistory(t *testing.T) {
	t.Parallel()
	episodes := []map[string]any{
		nextUpTestEpisode("show", "special-zero", 0, 0),
		nextUpTestEpisode("show", "special-one", 0, 1),
		nextUpTestEpisode("show", "regular-one", 1, 1),
	}
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/Shows/show/Episodes" {
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		writeNextUpTestEpisodes(w, episodes...)
	}))
	server := NewServer(Config{}, store)
	path := nextUpPagePath + "&SeriesId=show&Limit=1"
	requireNextUpPage(t, server, path, 0, 1, "regular-one")
	for _, test := range []struct {
		name           string
		position       int64
		played, hidden bool
		want           string
	}{
		{name: "favorite only", want: "regular-one"},
		{name: "hidden progress", position: 500, hidden: true, want: "regular-one"},
		{name: "resumable", position: 500, want: "special-one"},
		{name: "watched", played: true, want: "special-one"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := PlaybackState{
				GatewayUserID: "u1", SyntheticUserID: "gateway-user", ItemID: "special-zero", ItemName: "special-zero",
				ItemType: "Episode", SeriesID: "show", IsFavorite: true, PlaybackPositionTicks: test.position,
				HideFromResume: test.hidden, Played: test.played,
			}
			if err := store.SavePlaybackState(t.Context(), state); err != nil {
				t.Fatal(err)
			}
			requireNextUpPage(t, server, path, 0, 1, test.want)
		})
	}
}

func TestNextUpProjectsCandidatesAndHydratesOnlyThePage(t *testing.T) {
	t.Parallel()
	playedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	favorite := PlaybackState{ItemID: "show-b-next", ItemName: "show-b-next", ItemType: "Episode", SeriesID: "show-b", IsFavorite: true}
	var hydrateCalls atomic.Int32
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("ParentId") != "library" || query.Get("Recursive") != "true" {
			t.Errorf("upstream request lost library scope: %v", query)
		}
		if r.URL.Path == "/emby/Users/backend-user/Items" {
			hydrateCalls.Add(1)
			if query.Get("Ids") != "show-b-next" || query.Get("Fields") != "Overview,MediaSources,Path" ||
				query.Get("EnableImages") != "true" || query.Get("EnableImageTypes") != "Primary" ||
				query.Get("ImageTypeLimit") != "1" || query.Get("EnableUserData") != "false" || query.Has("StartIndex") {
				t.Errorf("unexpected hydration query %v", query)
			}
			item := nextUpTestEpisode("show-b", "show-b-next", 1, 2)
			item["Overview"] = "Projected overview"
			item["Path"] = "/catalog/requested.mkv"
			item["ImageTags"] = map[string]any{"Primary": "image-tag"}
			item["UserData"] = map[string]any{"Played": true, "UnplayedItemCount": 99}
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show-a", "show-a-next", 1, 2), item)
			return
		}
		seriesID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/emby/Shows/"), "/Episodes")
		if query.Get("Fields") != "Path,ProviderIds" || query.Get("EnableImages") != "false" ||
			query.Get("EnableUserData") != "false" || query.Get("UserId") != "backend-user" || query.Has("EnableImageTypes") ||
			query.Has("ImageTypeLimit") || query.Get("StartIndex") != "0" || query.Get("Limit") != "100" {
			t.Errorf("unexpected candidate query %v", query)
		}
		writeNextUpTestEpisodes(w, nextUpTestEpisode(seriesID, seriesID+"-watched", 1, 1), nextUpTestEpisode(seriesID, seriesID+"-next", 1, 2))
	}, nextUpTestState("show-a", playedAt), nextUpTestState("show-b", playedAt), favorite)

	items := requireNextUpPage(t, server, "/Shows/NextUp?StartIndex=1&Limit=1&parentid=library&recursive=true&fields=Overview,MediaSources,Path&enableimages=true&enableimagetypes=Primary&imagetypelimit=1", 1, 2, "show-b-next")
	item := items[0].(map[string]any)
	if got := hydrateCalls.Load(); got != 1 {
		t.Errorf("hydration calls = %d, want 1", got)
	}
	if images, _ := mapField(item, "ImageTags"); item["Overview"] != "Projected overview" || images["Primary"] != "image-tag" || item["Path"] != "/catalog/requested.mkv" {
		t.Errorf("response did not preserve the requested projection: %v", item)
	}
	if data, _ := mapField(item, "UserData"); data["IsFavorite"] != true || data["Played"] != false || data["UnplayedItemCount"] != nil {
		t.Errorf("response did not use gateway UserData: %v", data)
	}
}

func TestNextUpPreservesDefaultFieldsWithImagesDisabled(t *testing.T) {
	t.Parallel()
	fixture, err := os.Open("testdata/emby/shows_episodes.json")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	var capture struct{ Items []map[string]any }
	decodeJSON(t, fixture, &capture)
	catalog := resolvedItemsByID(capture.Items)
	watched, next := catalog["16"], catalog["17"]
	if watched == nil || next == nil {
		t.Fatal("capture is missing episode 16 or 17")
	}
	const identityPath = "/catalog/identity-only.mkv"
	candidates := make([]map[string]any, 0, len(capture.Items))
	for _, episode := range capture.Items {
		item := maps.Clone(episode)
		delete(item, "ImageTags")
		delete(item, "BackdropImageTags")
		delete(item, "UserData")
		item["Path"] = identityPath
		item["ProviderIds"] = map[string]any{"Imdb": "candidate-only"}
		candidates = append(candidates, item)
	}
	var hydrationCalls atomic.Int32
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch r.URL.Path {
		case "/emby/Shows/13/Episodes":
			if query.Get("Fields") != "Path,ProviderIds" || query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" {
				t.Errorf("unexpected candidate query %v", query)
			}
			writeNextUpTestEpisodes(w, candidates...)
		case "/emby/Users/backend-user/Items":
			hydrationCalls.Add(1)
			if query.Has("Fields") || query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" ||
				query.Get("Ids") != "17" || query.Get("Limit") != "1" || query.Has("StartIndex") {
				t.Errorf("unexpected hydration query %v", query)
			}
			item := maps.Clone(next)
			item["Path"] = identityPath
			writeNextUpTestEpisodes(w, item)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, PlaybackState{ItemID: "16", SeriesID: "13", Played: true, Fingerprint: itemFingerprint(watched)},
		PlaybackState{ItemID: "17", SeriesID: "13", IsFavorite: true})
	source := store.UpstreamSources["source"]
	source.ServerID = "server-capture"
	store.UpstreamSources["source"] = source
	server := NewServer(Config{GatewayServerID: "gateway-test"}, store)

	item := requireNextUpPage(t, server, nextUpPagePath+"&SeriesId=13&Limit=1", 0, 1, "17")[0].(map[string]any)
	if got := hydrationCalls.Load(); got != 1 {
		t.Errorf("hydration calls = %d, want 1", got)
	}
	if data, _ := mapField(item, "UserData"); data["IsFavorite"] != true || data["Played"] != false {
		t.Errorf("UserData = %v, want local favorite and unwatched", data)
	}
	want := maps.Clone(next)
	want["ServerId"] = "gateway-test"
	delete(want, "UserData")
	delete(item, "UserData")
	if !reflect.DeepEqual(item, want) {
		t.Errorf("images-disabled episode = %v, want captured fields %v", item, want)
	}
}

func TestNextUpCacheSeparatesScopeAndUpstreamGeneration(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var label atomic.Value
	label.Store("initial")
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/emby/Shows/show/Episodes" {
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		switch query.Get("ParentId") {
		case "library-a":
			if query.Get("Recursive") == "true" {
				writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "show-watched", 1, 1), nextUpTestEpisode("show", "library-a-"+label.Load().(string), 1, 2))
				return
			}
		case "library-b":
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "other-season", 2, 1))
			return
		case "":
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "show-watched", 1, 1), nextUpTestEpisode("show", "unscoped", 1, 2))
			return
		}
		writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
	}), nextUpTestState("show", time.Now()))
	server := NewServer(Config{}, store)
	scoped := nextUpPagePath + "&parentid=library-a&recursive=true"
	requireNextUpPage(t, server, scoped, 0, 1, "library-a-initial")
	label.Store("rotated")
	requireNextUpPage(t, server, scoped+"&seriesid=show&Limit=1", 0, 1, "library-a-initial")
	requireNextUpPage(t, server, nextUpPagePath+"&ParentId=library-a&Recursive=false", 0, 0)
	requireNextUpPage(t, server, nextUpPagePath+"&ParentId=library-b&Recursive=true", 0, 0)
	requireNextUpPage(t, server, nextUpPagePath+"&ParentId=library-b&Recursive=true&SeriesId=show", 0, 1, "other-season")
	if counts, err := store.ListItemChildCounts(t.Context(), []string{episodeCountKey("Series", "show")}); err != nil || len(counts) != 0 {
		t.Fatalf("scoped episode counts = %v, want no series-wide counts (err %v)", counts, err)
	}
	requireNextUpPage(t, server, nextUpPagePath, 0, 1, "unscoped")
	if got := calls.Load(); got != 4 {
		t.Fatalf("episode fetches after six requests = %d, want 4", got)
	}
	if err := store.CompareAndSwapUpstreamAuth(t.Context(), UpstreamAuthUpdate{
		SourceID: "source", ExpectedGenerationID: "generation", GenerationID: "next-generation",
		BackendUserID: "backend-user", BackendToken: "backend-token", DeviceID: "backend-device", AuthenticatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	requireNextUpPage(t, server, scoped, 0, 1, "library-a-rotated")
	if got := calls.Load(); got != 5 {
		t.Errorf("episode fetches after generation change = %d, want 5", got)
	}
}

func TestNextUpDoesNotCacheIncompleteEpisodeLists(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := newPersonalTestServer(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		watched := nextUpTestEpisode("show", "show-watched", 1, 1)
		switch call := calls.Add(1); call {
		case 1:
			writeTestJSON(w, map[string]any{"Items": []any{watched}, "TotalRecordCount": 2})
		case 2:
			if got := r.URL.Query().Get("StartIndex"); got != "1" {
				t.Errorf("second episode page started at %s, want 1", got)
			}
			writeTestJSON(w, map[string]any{"Items": []any{}, "TotalRecordCount": 2})
		default:
			writeNextUpTestEpisodes(w, watched, nextUpTestEpisode("show", "show-next", 1, 2))
		}
	}), nextUpTestState("show", time.Now()))
	requireNextUpPage(t, server, nextUpPagePath, 0, 0)
	requireNextUpPage(t, server, nextUpPagePath, 0, 1, "show-next")
	requireNextUpPage(t, server, nextUpPagePath, 0, 1, "show-next")
	if got := calls.Load(); got != 3 {
		t.Errorf("episode pages = %d, want 3 (incomplete pages, retry, then cache hit)", got)
	}
}

func TestNextUpDoesNotCombineEpisodeGenerations(t *testing.T) {
	t.Parallel()
	var memory atomic.Pointer[MemoryStore]
	var episodeCalls atomic.Int32
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			w.WriteHeader(http.StatusOK)
		case "/emby/Shows/show/Episodes":
			episodeCalls.Add(1)
			start := r.URL.Query().Get("StartIndex")
			watched := nextUpTestEpisode("show", "show-watched", 1, 1)
			switch {
			case ExtractToken(r) == "backend-token" && start == "0":
				err := memory.Load().CompareAndSwapUpstreamAuth(r.Context(), UpstreamAuthUpdate{
					SourceID: "source", ExpectedGenerationID: "generation", GenerationID: "replacement",
					BackendUserID: "backend-user", BackendToken: "replacement-token", DeviceID: "replacement-device", AuthenticatedAt: time.Now().UTC(),
				})
				if err != nil {
					t.Errorf("rotate test upstream credentials: %v", err)
					http.Error(w, "rotate failed", http.StatusInternalServerError)
					return
				}
				writeTestJSON(w, map[string]any{"Items": []any{watched}, "TotalRecordCount": 2})
			case ExtractToken(r) == "backend-token":
				w.WriteHeader(http.StatusUnauthorized)
			case start == "1":
				next := nextUpTestEpisode("show", "new-second-page", 1, 2)
				writeTestJSON(w, map[string]any{"Items": []any{next}, "TotalRecordCount": 2})
			default:
				writeNextUpTestEpisodes(w, watched, nextUpTestEpisode("show", "new-complete-list", 1, 2))
			}
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}), nextUpTestState("show", time.Now()))
	memory.Store(store)
	server := NewServer(Config{}, store)
	requireNextUpPage(t, server, nextUpPagePath, 0, 0)
	requireNextUpPage(t, server, nextUpPagePath, 0, 1, "new-complete-list")
	requireNextUpPage(t, server, nextUpPagePath, 0, 1, "new-complete-list")
	if got := episodeCalls.Load(); got != 4 {
		t.Errorf("episode requests = %d, want 4", got)
	}
}

func TestNextUpEpisodeCacheExpiresAndEvicts(t *testing.T) {
	t.Parallel()
	cache := nextUpEpisodeCache{}
	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	key := nextUpEpisodeKey{seriesID: "large"}
	cache.remember(key, make([]map[string]any, nextUpCacheListLimit+1), now)
	if _, ok := cache.lookup(key, now); ok {
		t.Fatal("oversize episode list was cached")
	}

	key.seriesID = "empty"
	cache.remember(key, nil, now)
	if _, ok := cache.lookup(key, now.Add(nextUpEpisodeCacheTTL-time.Millisecond)); !ok {
		t.Fatal("complete empty episode list was not cached")
	}
	if _, ok := cache.lookup(key, now.Add(nextUpEpisodeCacheTTL)); ok {
		t.Fatal("episode list survived its expiration")
	}

	for index := range nextUpCacheEntries + 1 {
		key.seriesID = strconv.Itoa(index)
		cache.remember(key, nil, now.Add(time.Duration(index)*time.Millisecond))
	}
	if got := len(cache.entries); got != nextUpCacheEntries {
		t.Errorf("cache entries = %d, want %d", got, nextUpCacheEntries)
	}
	if _, ok := cache.lookup(nextUpEpisodeKey{seriesID: "0"}, now.Add(time.Second)); ok {
		t.Error("the oldest episode list survived eviction")
	}
	if _, ok := cache.lookup(key, now.Add(time.Second)); !ok {
		t.Error("the newest episode list was evicted")
	}
}

func TestNextUpEpisodeFetchConcurrencyAndCancellation(t *testing.T) {
	t.Parallel()
	started, canceled := make(chan struct{}, 16), make(chan struct{}, 16)
	states := make([]PlaybackState, 0, 8)
	now := time.Now()
	for index := range 8 {
		states = append(states, nextUpTestState("show-"+strconv.Itoa(index), now))
	}
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		canceled <- struct{}{}
	}, states...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{}, 2)
	request := func() {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/emby"+nextUpPagePath+"&api_key=gateway-token", nil)
		server.ServeHTTP(httptest.NewRecorder(), req)
		done <- struct{}{}
	}
	deadline := time.After(3 * time.Second)
	go request()
	for index := range 4 {
		select {
		case <-started:
		case <-deadline:
			t.Fatalf("started %d episode fetches, want 4 overlapping fetches", index)
		}
	}
	go request()
	select {
	case <-started:
		t.Fatal("more than four episode fetches ran concurrently across two requests")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	for range 4 {
		select {
		case <-canceled:
		case <-deadline:
			t.Fatal("an in-flight episode fetch did not observe cancellation")
		}
	}
	for range 2 {
		select {
		case <-done:
		case <-deadline:
			t.Fatal("Next Up did not return after cancellation")
		}
	}
	select {
	case <-started:
		t.Fatal("queued episode fetch started after cancellation")
	default:
	}
}
