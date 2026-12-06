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
			states := []PlaybackState{nextUpTestState("active", watchedAt)}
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
	states := make([]PlaybackState, 0, activeSeries)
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
	if warm := episodeCalls.Load() - cold; cold != activeSeries || warm > activeSeries-nextUpCacheEntries {
		t.Errorf("episode fetches cold/warm = %d/%d, want %d/at most %d", cold, warm, activeSeries, activeSeries-nextUpCacheEntries)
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
	const fields = "Overview,MediaSources,ParentId,Path"
	playedAt := time.Now()
	active := nextUpTestState("show-b", playedAt)
	var memory atomic.Pointer[MemoryStore]
	var hydrateCalls atomic.Int32
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info" {
			w.WriteHeader(http.StatusOK)
			return
		}
		query := r.URL.Query()
		old := ExtractToken(r) == "backend-token"
		if query.Get("ParentId") != "library" || query.Get("Recursive") != "true" {
			t.Errorf("upstream request lost library scope: %v", query)
		}
		if r.URL.Path == "/emby/Users/backend-user/Items" {
			hydrateCalls.Add(1)
			if query.Get("Ids") != "show-b-next" || query.Get("Fields") != fields ||
				query.Get("EnableImages") != "false" || query.Get("EnableImageTypes") != "Primary" ||
				query.Get("ImageTypeLimit") != "1" || query.Get("EnableUserData") != "false" || query.Has("StartIndex") {
				t.Errorf("unexpected hydration query %v", query)
			}
			if old {
				rotateNextUpTestUpstream(t, r.Context(), memory.Load())
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			item := nextUpTestEpisode("show-b", "show-b-next", 1, 2)
			item["Overview"], item["ParentId"], item["Path"] = "Projected overview", "season-b", "/catalog/requested.mkv"
			item["MediaSources"] = []any{map[string]any{"Id": "media-b"}}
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
		watched := nextUpTestEpisode(seriesID, seriesID+"-watched", 1, 1)
		if old {
			watched["Path"] = "/old-generation/watched.mkv"
		}
		if !old && seriesID == "show-c" {
			writeNextUpTestEpisodes(w, watched)
			return
		}
		writeNextUpTestEpisodes(w, watched, nextUpTestEpisode(seriesID, seriesID+"-next", 1, 2))
	}, nextUpTestState("show-a", playedAt), active, nextUpTestState("show-c", playedAt), PlaybackState{ItemID: "show-b-next", SeriesID: "show-b", IsFavorite: true})
	memory.Store(store)
	path := nextUpPagePath + "&StartIndex=1&Limit=1&parentid=library&recursive=true&enableimagetypes=Primary&imagetypelimit=1&fields=" + fields
	item := requireNextUpPage(t, NewServer(Config{}, store), path, 1, 2, "show-b-next")[0].(map[string]any)
	if got := hydrateCalls.Load(); got != 3 {
		t.Errorf("hydration calls = %d, want 3 (401, retry, and refreshed page)", got)
	}
	if images, _ := mapField(item, "ImageTags"); item["Overview"] != "Projected overview" || images["Primary"] != "image-tag" ||
		item["Path"] != "/catalog/requested.mkv" || item["ParentId"] != "season-b" || item["MediaSources"] == nil {
		t.Errorf("response did not preserve the requested projection: %v", item)
	}
	if data, _ := mapField(item, "UserData"); data["IsFavorite"] != true || data["Played"] != false || data["UnplayedItemCount"] != nil {
		t.Errorf("response did not use gateway UserData: %v", data)
	}
	if state := playbackLifecycleState(t, store, active.ItemID); state.Fingerprint != active.Fingerprint {
		t.Errorf("persisted old generation identity: %+v", state)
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
	watched, next := capture.Items[0], capture.Items[1]
	next["Path"] = "/catalog/identity-only.mkv"
	candidate := maps.Clone(next)
	delete(candidate, "ImageTags")
	delete(candidate, "BackdropImageTags")
	candidate["ProviderIds"] = map[string]any{"Imdb": "candidate-only"}
	var hydrationCalls atomic.Int32
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch r.URL.Path {
		case "/emby/Shows/13/Episodes":
			writeNextUpTestEpisodes(w, watched, candidate)
		case "/emby/Users/backend-user/Items":
			hydrationCalls.Add(1)
			if query.Has("Fields") || query.Get("EnableImages") != "false" || query.Get("EnableUserData") != "false" ||
				query.Get("Ids") != "17" || query.Get("Limit") != "1" || query.Has("StartIndex") {
				t.Errorf("unexpected hydration query %v", query)
			}
			writeNextUpTestEpisodes(w, next)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, PlaybackState{ItemID: "16", SeriesID: "13", Played: true, Fingerprint: itemFingerprint(watched)},
		PlaybackState{ItemID: "17", SeriesID: "13", IsFavorite: true})
	source := store.UpstreamSources["source"]
	source.ServerID = "server-capture"
	store.UpstreamSources["source"] = source
	item := requireNextUpPage(t, NewServer(Config{GatewayServerID: "gateway-test"}, store), nextUpPagePath+"&SeriesId=13&Limit=1", 0, 1, "17")[0].(map[string]any)
	if got := hydrationCalls.Load(); got != 1 {
		t.Errorf("hydration calls = %d, want 1", got)
	}
	if data, _ := mapField(item, "UserData"); data["IsFavorite"] != true || data["Played"] != false {
		t.Errorf("UserData = %v, want local favorite and unwatched", data)
	}
	want := maps.Clone(next)
	want["ServerId"] = "gateway-test"
	delete(want, "Path")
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
	rotateNextUpTestUpstream(t, t.Context(), store)
	requireNextUpPage(t, server, scoped, 0, 1, "library-a-rotated")
	if calls.Load() != 5 {
		t.Errorf("episode fetches after generation change = %d, want 5", calls.Load())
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

func rotateNextUpTestUpstream(t *testing.T, ctx context.Context, store *MemoryStore) {
	t.Helper()
	if err := store.CompareAndSwapUpstreamAuth(ctx, UpstreamAuthUpdate{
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
	if _, ok := cache.snapshot(now)[key]; ok {
		t.Fatal("oversize episode list was cached")
	}
	cache.remember(key, nil, now)
	if _, ok := cache.snapshot(now.Add(nextUpEpisodeCacheTTL - time.Millisecond))[key]; !ok {
		t.Fatal("complete empty episode list was not cached")
	}
	if _, ok := cache.snapshot(now.Add(nextUpEpisodeCacheTTL))[key]; ok {
		t.Fatal("episode list survived its expiration")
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
