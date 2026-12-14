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

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

const nextUpPagePath = "/Shows/NextUp?EnableImages=false"

func nextUpTestEpisode(seriesID, itemID string, season, index int) map[string]any {
	return map[string]any{
		"Id": itemID, "Name": itemID, "Type": "Episode", "SeriesId": seriesID,
		"ParentIndexNumber": season, "IndexNumber": index,
	}
}

func nextUpTestState(seriesID string, playedAt time.Time) domain.PlaybackState {
	return domain.PlaybackState{
		ItemID: seriesID + "-watched", ItemName: seriesID + "-watched", ItemType: "Episode",
		SeriesID: seriesID, Played: true, LastPlayedDate: &playedAt, UpdatedAt: playedAt,
		Fingerprint: itemFingerprint(nextUpTestEpisode(seriesID, "", 1, 1)),
	}
}

func writeNextUpTestEpisodes(w http.ResponseWriter, episodes ...map[string]any) {
	writeTestJSON(w, map[string]any{"Items": append([]map[string]any{}, episodes...), "TotalRecordCount": len(episodes)})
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
			states := []domain.PlaybackState{nextUpTestState("active", watchedAt)}
			states[0].Played, states[0].PlaybackPositionTicks = false, 500
			newer := 21
			var wantRepairs int32
			if reason == "unconfirmed orphans" {
				states[0].SeriesID, newer, wantRepairs = "", personalIDBatchLimit, 1
			}
			for offset := range newer {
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
			var repairCalls atomic.Int32
			server := newPersonalTestServer(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/emby/Users/backend-user/Items":
					if r.URL.Query().Get("Ids") == "active-watched" {
						writeNextUpTestEpisodes(w, nextUpTestEpisode("active", "active-watched", 1, 1))
						return
					}
					repairCalls.Add(1)
					if ids := strings.Split(r.URL.Query().Get("Ids"), ","); len(ids) != newer {
						t.Errorf("orphan repair requested %d IDs, want %d", len(ids), newer)
					}
					writeNextUpTestEpisodes(w)
				case "/emby/Shows/active/Episodes":
					writeNextUpTestEpisodes(w, nextUpTestEpisode("active", "active-watched", 1, 1), nextUpTestEpisode("active", "active-next", 1, 2))
				default:
					t.Errorf("unexpected upstream request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}), states...)

			requireNextUpPage(t, server, nextUpPagePath+"&Limit=1", 0, 1, "active-next")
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
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/backend-user/Items":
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
	}), renamed, replaced)
	requireNextUpPage(t, NewServer(Config{}, store), nextUpPagePath+"&Limit=1", 0, 1, "renamed-next")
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
	states := make([]domain.PlaybackState, 0, activeSeries)
	want := make([]string, 0, activeSeries)
	for index := range activeSeries {
		seriesID := fmt.Sprintf("series-%03d", index)
		states = append(states, nextUpTestState(seriesID, playedAt))
		if index > 1 {
			want = append(want, seriesID+"-next")
		}
	}
	var episodeCalls atomic.Int32
	server := newPersonalTestServer(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		episodeCalls.Add(1)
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
	cold := episodeCalls.Load()
	requireNextUpPage(t, server, nextUpPagePath+"&startindex=27&limit=3", 27, len(want), want[27:30]...)
	// Only the failed lookup for series-001 should be retried.
	if warm := episodeCalls.Load() - cold; cold != activeSeries || warm != 1 {
		t.Errorf("episode fetches cold/warm = %d/%d, want %d/1", cold, warm, activeSeries)
	}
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
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, _ *http.Request) {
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
			state := domain.PlaybackState{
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
	fixture, err := os.Open("testdata/emby/shows_episodes.json")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	var capture struct{ Items []map[string]any }
	decodeJSON(t, fixture, &capture)
	watched, next := capture.Items[0], capture.Items[1]
	next["Path"], next["ServerId"] = "/catalog/identity-only.mkv", "backend-server"
	candidate := maps.Clone(next)
	delete(candidate, "ImageTags")
	delete(candidate, "BackdropImageTags")
	candidate["ProviderIds"] = map[string]any{"Imdb": "candidate-only"}
	const explicit = "Overview,MediaSources,ProviderIds,ParentId,Path"
	for _, test := range []struct {
		name, fields            string
		refresh, fail, mismatch bool
		total                   int
		hydrations              int32
	}{
		{name: "default", total: 3, hydrations: 1},
		{name: "refresh during hydration", fields: explicit, refresh: true, total: 2, hydrations: 3},
		{name: "default after 503", fail: true, total: 3, hydrations: 1},
		{name: "explicit after 503", fields: explicit, fail: true, total: 3, hydrations: 1},
		{name: "incompatible fallback", fail: true, mismatch: true, total: 3, hydrations: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fallbackFields := "Path,ProviderIds,ParentId"
			projected := maps.Clone(next)
			projected["UserData"] = map[string]any{"Played": true, "UnplayedItemCount": 99}
			if test.fields != "" {
				fallbackFields = test.fields
				projected["Overview"] = "Synthetic episode overview"
				projected["MediaSources"] = []any{map[string]any{"Id": "captured-source"}}
			}
			playedAt := time.Now()
			active := nextUpTestState("13", playedAt)
			active.ItemID, active.Fingerprint = "16", itemFingerprint(watched)
			var hydration, fallback atomic.Int32
			var memory atomic.Pointer[MemoryStore]
			store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/emby/System/Info" {
					w.WriteHeader(http.StatusOK)
					return
				}
				query := r.URL.Query()
				old := ExtractToken(r) == "backend-token"
				pageProjection := r.URL.Path == "/emby/Users/backend-user/Items" || query.Has("StartItemId")
				if query.Get("ParentId") != "library" || query.Get("Recursive") != "true" ||
					query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" ||
					(pageProjection && (query.Get("EnableImageTypes") != "Primary" || query.Get("ImageTypeLimit") != "1")) ||
					(!pageProjection && (query.Has("EnableImageTypes") || query.Has("ImageTypeLimit"))) {
					t.Errorf("unexpected scope or response options: %v", query)
				}
				if r.URL.Path == "/emby/Users/backend-user/Items" {
					hydration.Add(1)
					if query.Get("Fields") != test.fields || query.Get("Ids") != "17" || query.Get("Limit") != "1" || query.Has("StartIndex") {
						t.Errorf("unexpected hydration query %v", query)
					}
					switch {
					case test.refresh && old:
						rotateNextUpTestUpstream(t, r.Context(), memory.Load())
						w.WriteHeader(http.StatusUnauthorized)
					case test.fail:
						w.WriteHeader(http.StatusServiceUnavailable)
					default:
						writeNextUpTestEpisodes(w, projected)
					}
					return
				}
				seriesID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/emby/Shows/"), "/Episodes")
				if query.Has("StartItemId") {
					fallback.Add(1)
					if seriesID != "13" || query.Get("StartItemId") != "17" || query.Get("Limit") != "1" || query.Get("UserId") != "backend-user" ||
						query.Has("StartIndex") || query.Has("Ids") || query.Get("Fields") != fallbackFields {
						t.Errorf("unexpected fallback query %v", query)
					}
					row := maps.Clone(projected)
					if test.mismatch {
						row["Name"], row["Path"] = "Reused ID", "/catalog/replacement.mkv"
					}
					writeNextUpTestEpisodes(w, row)
					return
				}
				if query.Get("Fields") != "Path,ProviderIds" || query.Get("UserId") != "backend-user" ||
					query.Get("StartIndex") != "0" || query.Get("Limit") != "100" {
					t.Errorf("unexpected candidate query %v", query)
				}
				switch seriesID {
				case "13":
					anchor := maps.Clone(watched)
					if test.refresh && old {
						anchor["Path"] = "/old-generation/watched.mkv"
					}
					writeNextUpTestEpisodes(w, anchor, candidate, capture.Items[2])
				case "12", "14":
					anchor := nextUpTestEpisode(seriesID, seriesID+"-watched", 1, 1)
					episodes := []map[string]any{anchor}
					if old || seriesID != "14" {
						episodes = append(episodes, nextUpTestEpisode(seriesID, seriesID+"-next", 1, 2))
					}
					writeNextUpTestEpisodes(w, episodes...)
				default:
					t.Errorf("unexpected upstream request %s", r.URL.Path)
				}
			}, nextUpTestState("12", playedAt), active, nextUpTestState("14", playedAt),
				domain.PlaybackState{ItemID: "17", SeriesID: "13", IsFavorite: true})
			memory.Store(store)
			path := nextUpPagePath + "&StartIndex=1&Limit=1&parentid=library&recursive=true&enableimagetypes=Primary&imagetypelimit=1"
			if test.fields != "" {
				path += "&fields=" + test.fields
			}
			item := requireNextUpPage(t, NewServer(Config{GatewayServerID: "gateway-test"}, store), path, 1, test.total, "17")[0].(map[string]any)
			if hydration.Load() != test.hydrations || (fallback.Load() == 1) != test.fail || fallback.Load() > 1 {
				t.Errorf("hydration/fallback calls = %d/%d", hydration.Load(), fallback.Load())
			}
			if data, _ := mapField(item, "UserData"); data["IsFavorite"] != true || data["Played"] != false || data["UnplayedItemCount"] != nil {
				t.Errorf("response did not use gateway UserData: %v", data)
			}
			if state := playbackLifecycleState(t, store, "16"); state.Fingerprint != active.Fingerprint {
				t.Errorf("persisted old generation identity: %+v", state)
			}
			want := maps.Clone(projected)
			if test.mismatch {
				want = maps.Clone(candidate)
			}
			want["ServerId"] = "gateway-test"
			delete(want, "UserData")
			delete(item, "UserData")
			if test.fields == "" {
				delete(want, "Path")
			}
			if !reflect.DeepEqual(item, want) {
				t.Errorf("episode = %v, want captured fields %v", item, want)
			}
		})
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
		switch parent := query.Get("ParentId"); {
		case parent == "library-a" && query.Get("Recursive") == "true":
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "show-watched", 1, 1), nextUpTestEpisode("show", "library-a-"+label.Load().(string), 1, 2))
		case parent == "library-b":
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "other-season", 2, 1))
		case parent == "":
			writeNextUpTestEpisodes(w, nextUpTestEpisode("show", "show-watched", 1, 1), nextUpTestEpisode("show", "unscoped", 1, 2))
		default:
			writeNextUpTestEpisodes(w)
		}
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
	rotateNextUpTestUpstream(t, t.Context(), store)
	requireNextUpPage(t, server, scoped, 0, 1, "library-a-rotated")
	if calls.Load() != 5 {
		t.Errorf("episode fetches after generation change = %d, want 5", calls.Load())
	}
}

func rotateNextUpTestUpstream(t *testing.T, ctx context.Context, store *MemoryStore) {
	t.Helper()
	if err := store.CompareAndSwapUpstreamAuth(ctx, domain.UpstreamAuthUpdate{
		SourceID: "source", ExpectedGenerationID: "generation", GenerationID: "replacement",
		BackendUserID: "backend-user", BackendToken: "replacement-token", DeviceID: "replacement-device", AuthenticatedAt: time.Now(),
	}); err != nil {
		t.Errorf("rotate test upstream credentials: %v", err)
	}
}

func TestNextUpDoesNotCombineEpisodeGenerations(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"between series", "between episode pages"} {
		t.Run(phase, func(t *testing.T) {
			var memory atomic.Pointer[MemoryStore]
			stamp := time.Now()
			a, b := nextUpTestState("a", stamp), nextUpTestState("b", stamp)
			store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
				old := ExtractToken(r) == "backend-token"
				start := r.URL.Query().Get("StartIndex")
				switch r.URL.Path {
				case "/emby/System/Info":
					w.WriteHeader(http.StatusOK)
				case "/emby/Shows/a/Episodes":
					episodes := []map[string]any{nextUpTestEpisode("a", a.ItemID, 1, 1)}
					if old {
						episodes = append(episodes, nextUpTestEpisode("a", "old-next", 1, 2))
					}
					writeNextUpTestEpisodes(w, episodes...)
				case "/emby/Shows/b/Episodes":
					watched := nextUpTestEpisode("b", b.ItemID, 1, 1)
					switch {
					case old && start == "0" && phase == "between episode pages":
						writeTestJSON(w, map[string]any{"Items": []any{watched}, "TotalRecordCount": 2})
					case old:
						rotateNextUpTestUpstream(t, r.Context(), memory.Load())
						w.WriteHeader(http.StatusUnauthorized)
					case start == "1":
						writeTestJSON(w, map[string]any{"Items": []any{nextUpTestEpisode("b", "spliced-next", 1, 2)}, "TotalRecordCount": 2})
					default:
						writeNextUpTestEpisodes(w, watched, nextUpTestEpisode("b", "new-next", 1, 2))
					}
				default:
					t.Errorf("unexpected upstream request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}), a, b)
			memory.Store(store)
			server := NewServer(Config{}, store)
			requireNextUpPage(t, server, nextUpPagePath+"&SeriesId=a", 0, 1, "old-next")
			requireNextUpPage(t, server, nextUpPagePath, 0, 1, "new-next")
		})
	}
}

func TestNextUpCachedEpisodesCannotRepairReusedID(t *testing.T) {
	t.Parallel()
	watched := nextUpTestState("show", time.Now())
	episode := nextUpTestEpisode("show", watched.ItemID, 1, 1)
	episode["Path"] = "/catalog/old.mkv"
	watched.Fingerprint = itemFingerprint(episode)
	replacement := maps.Clone(episode)
	replacement["Path"], replacement["Name"] = "/catalog/reused.mkv", "Replacement episode"
	var reused atomic.Bool
	store := newPersonalTestStore(t, withoutNextUpPageDetails(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/emby/Users/backend-user/Items/"+watched.ItemID:
			writeTestJSON(w, replacement)
		case reused.Load():
			writeNextUpTestEpisodes(w, replacement)
		default:
			writeNextUpTestEpisodes(w, episode, nextUpTestEpisode("show", "old-next", 1, 2))
		}
	}), watched)
	server := NewServer(Config{}, store)
	path := nextUpPagePath + "&SeriesId=show"
	requireNextUpPage(t, server, path, 0, 1, "old-next")
	reused.Store(true)
	playbackLifecycleRequest(t, server, http.MethodGet, "/Users/gateway-user/Items/"+watched.ItemID, "", http.StatusOK)
	if state := playbackLifecycleState(t, store, watched.ItemID); state.OrphanedAt == nil {
		t.Fatal("detail did not orphan the reused ID")
	}
	item := requireNextUpPage(t, server, path, 0, 1, watched.ItemID)[0].(map[string]any)
	if item["Name"] != replacement["Name"] {
		t.Errorf("episode name = %v, want freshly fetched %v", item["Name"], replacement["Name"])
	}
	if state := playbackLifecycleState(t, store, watched.ItemID); state.OrphanedAt == nil || state.Fingerprint != watched.Fingerprint {
		t.Errorf("cached episode identity changed orphaned state: %+v", state)
	}
}

func TestNextUpEpisodeCacheExpiresAndEvicts(t *testing.T) {
	t.Parallel()
	cache := nextUpEpisodeCache{}
	now := time.Now()
	key := nextUpEpisodeKey{seriesID: "large"}
	cache.remember(key, make([]map[string]any, nextUpCacheListLimit+1), now)
	_, oversized := cache.snapshot(now)[key]
	cache.remember(key, nil, now)
	_, live := cache.snapshot(now.Add(nextUpEpisodeCacheTTL - time.Millisecond))[key]
	_, expired := cache.snapshot(now.Add(nextUpEpisodeCacheTTL))[key]
	if oversized || !live || expired {
		t.Errorf("retained oversized/live/expired episode lists = %v/%v/%v, want false/true/false", oversized, live, expired)
	}
	for index := range nextUpCacheEntries + 1 {
		key.seriesID = strconv.Itoa(index)
		cache.remember(key, nil, now.Add(time.Duration(index)*time.Millisecond))
	}
	retained := cache.snapshot(now.Add(time.Second))
	if _, oldest := retained[nextUpEpisodeKey{seriesID: "0"}]; oldest || len(retained) != nextUpCacheEntries {
		t.Errorf("cache entries = %d, oldest retained = %v, want %d and false", len(retained), oldest, nextUpCacheEntries)
	}
}

func TestNextUpCacheSharesEpisodeBudgetAcrossSeries(t *testing.T) {
	var cache nextUpEpisodeCache
	now := time.Now()
	const fullLists = nextUpCacheEpisodes / nextUpCacheListLimit
	for i := range fullLists + 1 {
		key := nextUpEpisodeKey{seriesID: strconv.Itoa(i)}
		cache.remember(key, make([]map[string]any, nextUpCacheListLimit), now.Add(time.Duration(i)*time.Millisecond))
	}
	retained := cache.snapshot(now.Add(time.Second))
	if _, oldest := retained[nextUpEpisodeKey{seriesID: "0"}]; oldest || len(retained) != fullLists {
		t.Fatalf("oldest retained = %v, entries = %d, want false and %d", oldest, len(retained), fullLists)
	}
}

func TestNextUpEpisodeFetchConcurrencyAndCancellation(t *testing.T) {
	t.Parallel()
	started, canceled := make(chan struct{}, 16), make(chan struct{}, 16)
	states := make([]domain.PlaybackState, 0, 8)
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
	await := func(events <-chan struct{}, count int, event string) {
		for index := range count {
			select {
			case <-events:
			case <-deadline:
				t.Fatalf("%s events = %d, want %d", event, index, count)
			}
		}
	}
	go request()
	await(started, 4, "fetch start")
	go request()
	select {
	case <-started:
		t.Fatal("more than four episode fetches ran concurrently across two requests")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	await(canceled, 4, "fetch cancellation")
	await(done, 2, "Next Up return")
	select {
	case <-started:
		t.Fatal("queued episode fetch started after cancellation")
	default:
	}
}
