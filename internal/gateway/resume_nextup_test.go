package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type resumeNextUpCatalog struct {
	items    map[string]map[string]any
	episodes map[string][]map[string]any
	fail     map[string]bool
}

func newResumeNextUpCatalog() *resumeNextUpCatalog {
	return &resumeNextUpCatalog{items: map[string]map[string]any{}, episodes: map[string][]map[string]any{}, fail: map[string]bool{}}
}

func (c *resumeNextUpCatalog) add(item map[string]any) map[string]any {
	id, _ := stringField(item, "Id")
	c.items[id] = item
	return item
}

func (c *resumeNextUpCatalog) series(seriesID string, episodes ...map[string]any) {
	c.episodes[seriesID] = episodes
	for _, episode := range episodes {
		c.add(episode)
	}
}

func (c *resumeNextUpCatalog) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/emby/Users/backend-user/Items":
			ids := splitFilterValues([]string{r.URL.Query().Get("Ids")})
			items := make([]any, 0, len(ids))
			for _, id := range ids {
				if item := c.items[id]; item != nil {
					items = append(items, item)
				}
			}
			writeTestJSON(w, map[string]any{"Items": items})
		case strings.HasPrefix(path, "/emby/Shows/") && strings.HasSuffix(path, "/Episodes"):
			seriesID := strings.TrimSuffix(strings.TrimPrefix(path, "/emby/Shows/"), "/Episodes")
			if c.fail[seriesID] {
				http.Error(w, "unavailable", http.StatusBadGateway)
				return
			}
			episodes := c.episodes[seriesID]
			items := make([]any, len(episodes))
			for index, episode := range episodes {
				items[index] = episode
			}
			writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
		default:
			t.Errorf("unexpected upstream request %s", r.URL.String())
			http.NotFound(w, r)
		}
	}
}

func resumeNextUpEpisode(seriesID, itemID string, season, index int) map[string]any {
	return map[string]any{
		"Id": itemID, "Name": itemID, "Type": "Episode", "MediaType": "Video", "SeriesId": seriesID,
		"ParentIndexNumber": season, "IndexNumber": index, "UserData": map[string]any{},
	}
}

func resumeNextUpMovie(itemID string) map[string]any {
	return map[string]any{"Id": itemID, "Name": itemID, "Type": "Movie", "MediaType": "Video", "UserData": map[string]any{}}
}

func resumeNextUpState(itemID, itemType, seriesID string, watchedAt time.Time, played bool, ticks int64) domain.PlaybackState {
	state := domain.PlaybackState{
		ItemID: itemID, ItemType: itemType, SeriesID: seriesID, Played: played,
		LastPlayedDate: &watchedAt, UpdatedAt: watchedAt,
	}
	if played {
		state.PlayCount = 1
	} else {
		state.PlaybackPositionTicks = ticks
	}
	return state
}

func getResumeNextUp(t *testing.T, server *Server, query string) ([]string, int) {
	t.Helper()
	items, total, _ := getPersonalPage(t, server, "/Users/gateway-user/Items/Resume?"+query)
	return itemIDsFromResponse(items), total
}

func TestResumeIncludeNextUpMergesAndPrefersResume(t *testing.T) {
	base := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	catalog := newResumeNextUpCatalog()
	catalog.add(resumeNextUpMovie("movie-late"))
	catalog.add(resumeNextUpMovie("movie-early"))
	catalog.series("show-1",
		resumeNextUpEpisode("show-1", "show-1-played", 1, 1),
		resumeNextUpEpisode("show-1", "show-1-next", 1, 2),
	)
	catalog.series("show-2",
		resumeNextUpEpisode("show-2", "show-2-resume", 1, 1),
		resumeNextUpEpisode("show-2", "show-2-next", 1, 2),
	)
	server := newPersonalTestServer(t, catalog.handler(t),
		resumeNextUpState("movie-late", "Movie", "", base.Add(4*time.Hour), false, 900),
		resumeNextUpState("show-1-played", "Episode", "show-1", base.Add(3*time.Hour), true, 0),
		resumeNextUpState("show-2-resume", "Episode", "show-2", base.Add(2*time.Hour), false, 500),
		resumeNextUpState("movie-early", "Movie", "", base.Add(time.Hour), false, 700),
	)

	want := []string{"movie-late", "show-1-next", "show-2-resume", "movie-early"}
	for _, extra := range []string{"", "&IncludeNextUp=true"} {
		ids, total := getResumeNextUp(t, server, "MediaTypes=Video&Recursive=true&Limit=30"+extra)
		if !slices.Equal(ids, want) || total != len(want) {
			t.Errorf("IncludeNextUp%s ids = %v, total = %d, want %v with total %d", extra, ids, total, want, len(want))
		}
	}
}

func TestResumeIncludeNextUpPagesMergedTotalWithoutDuplicates(t *testing.T) {
	base := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	catalog := newResumeNextUpCatalog()
	catalog.add(resumeNextUpMovie("movie-6"))
	catalog.add(resumeNextUpMovie("movie-3"))
	catalog.add(resumeNextUpMovie("movie-1"))
	catalog.series("show-a",
		resumeNextUpEpisode("show-a", "show-a-played", 1, 1),
		resumeNextUpEpisode("show-a", "show-a-next", 1, 2),
	)
	catalog.series("show-b",
		resumeNextUpEpisode("show-b", "show-b-played", 1, 1),
		resumeNextUpEpisode("show-b", "show-b-next", 1, 2),
	)
	catalog.series("show-c",
		resumeNextUpEpisode("show-c", "show-c-played", 1, 1),
		resumeNextUpEpisode("show-c", "show-c-next", 1, 2),
	)
	server := newPersonalTestServer(t, catalog.handler(t),
		resumeNextUpState("movie-6", "Movie", "", base.Add(6*time.Hour), false, 600),
		resumeNextUpState("show-a-played", "Episode", "show-a", base.Add(5*time.Hour), true, 0),
		resumeNextUpState("show-b-played", "Episode", "show-b", base.Add(4*time.Hour), true, 0),
		resumeNextUpState("movie-3", "Movie", "", base.Add(3*time.Hour), false, 300),
		resumeNextUpState("show-c-played", "Episode", "show-c", base.Add(2*time.Hour), true, 0),
		resumeNextUpState("movie-1", "Movie", "", base.Add(time.Hour), false, 100),
	)

	want := []string{"movie-6", "show-a-next", "show-b-next", "movie-3", "show-c-next", "movie-1"}
	got := make([]string, 0, len(want))
	for start := 0; start < len(want); start += 2 {
		ids, total := getResumeNextUp(t, server, fmt.Sprintf("MediaTypes=Video&Recursive=true&StartIndex=%d&Limit=2", start))
		if total != len(want) {
			t.Errorf("StartIndex=%d total = %d, want merged total %d", start, total, len(want))
		}
		got = append(got, ids...)
	}
	if !slices.Equal(got, want) {
		t.Errorf("paged ids = %v, want %v (no duplicates)", got, want)
	}
	if ids, total := getResumeNextUp(t, server, "MediaTypes=Video&Recursive=true&StartIndex=5&Limit=200"); !slices.Equal(ids, want[5:]) || total != len(want) {
		t.Errorf("deep page ids = %v, total = %d, want %v with total %d", ids, total, want[5:], len(want))
	}
}

func TestResumeIncludeNextUpOffAudioAndExcludedEpisodes(t *testing.T) {
	base := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	catalog := newResumeNextUpCatalog()
	catalog.add(resumeNextUpMovie("movie"))
	catalog.add(map[string]any{"Id": "audio", "Name": "audio", "Type": "Audio", "MediaType": "Audio", "UserData": map[string]any{}})
	catalog.series("show-1",
		resumeNextUpEpisode("show-1", "show-1-played", 1, 1),
		resumeNextUpEpisode("show-1", "show-1-next", 1, 2),
	)
	server := newPersonalTestServer(t, catalog.handler(t),
		resumeNextUpState("audio", "Audio", "", base.Add(3*time.Hour), false, 300),
		resumeNextUpState("movie", "Movie", "", base.Add(2*time.Hour), false, 200),
		resumeNextUpState("show-1-played", "Episode", "show-1", base.Add(time.Hour), true, 0),
	)

	cases := []struct {
		name, query string
		want        []string
	}{
		{"disabled", "MediaTypes=Video&Recursive=true&Limit=30&IncludeNextUp=false", []string{"movie"}},
		{"audio", "MediaTypes=Audio&Recursive=true&Limit=30", []string{"audio"}},
		{"excluded episodes", "MediaTypes=Video&Recursive=true&Limit=30&ExcludeItemTypes=Episode", []string{"movie"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ids, total := getResumeNextUp(t, server, test.query)
			if !slices.Equal(ids, test.want) || total != len(test.want) {
				t.Errorf("ids = %v, total = %d, want %v with total %d", ids, total, test.want, len(test.want))
			}
		})
	}
}

func TestResumeIncludeNextUpSeriesFailureKeepsResume(t *testing.T) {
	base := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	catalog := newResumeNextUpCatalog()
	catalog.add(resumeNextUpMovie("movie"))
	catalog.series("show-1",
		resumeNextUpEpisode("show-1", "show-1-played", 1, 1),
		resumeNextUpEpisode("show-1", "show-1-next", 1, 2),
	)
	catalog.fail["show-1"] = true
	server := newPersonalTestServer(t, catalog.handler(t),
		resumeNextUpState("movie", "Movie", "", base.Add(2*time.Hour), false, 200),
		resumeNextUpState("show-1-played", "Episode", "show-1", base.Add(time.Hour), true, 0),
	)

	ids, total := getResumeNextUp(t, server, "MediaTypes=Video&Recursive=true&Limit=30")
	if !slices.Equal(ids, []string{"movie"}) || total != 1 {
		t.Errorf("ids = %v, total = %d, want normal resume [movie] with total 1", ids, total)
	}
}

func TestResumeNextUpAfterPlaybackStopsNearEnd(t *testing.T) {
	catalog := newResumeNextUpCatalog()
	first := resumeNextUpEpisode("show", "one", 1, 1)
	first["RunTimeTicks"] = int64(18_000_000_000)
	second := resumeNextUpEpisode("show", "two", 1, 2)
	catalog.series("show", first, second, resumeNextUpEpisode("show", "three", 1, 3))
	serve := catalog.handler(t)
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/backend-user/Items/one":
			writeTestJSON(w, first)
		case "/emby/Users/backend-user/Items/two":
			writeTestJSON(w, second)
		default:
			serve(w, r)
		}
	})
	check := func(query string, want ...string) {
		t.Helper()
		ids, total := getResumeNextUp(t, server, "MediaTypes=Video&Limit=1&Recursive=true"+query)
		if !slices.Equal(ids, want) || total != len(want) {
			t.Fatalf("query %q got %v, total %d, want %v", query, ids, total, want)
		}
	}
	// A stop report alone can establish completion. The client supplies no
	// series metadata, so the gateway has to resolve it from the episode.
	playbackLifecycleRequest(t, server, http.MethodPost, "/Sessions/Playing/Stopped",
		`{"ItemId":"one","PositionTicks":17500000000}`, http.StatusNoContent)
	check("", "two")
	check("&IncludeNextUp=invalid", "two")
	check("&ParentId=show&IncludeItemTypes=Episode", "two")
	check("&SeriesId=other")
	check("&includenextup=false")
	const hidePath = "/Users/gateway-user/Items/two/HideFromResume?Hide="
	playbackLifecycleRequest(t, server, http.MethodPost, hidePath+"true", "", http.StatusOK)
	check("")
	playbackLifecycleRequest(t, server, http.MethodPost, hidePath+"false", "", http.StatusOK)
	check("", "two")
}

func TestResumeNextUpWarmPagesRespectCurrentSeasonVisibility(t *testing.T) {
	const shows = 120
	catalog := newResumeNextUpCatalog()
	states := make([]domain.PlaybackState, 0, shows)
	now := time.Now()
	for i := range shows {
		name := fmt.Sprintf("show-%03d", i)
		next := resumeNextUpEpisode(name, name+"-next", 1, 2)
		next["SeasonId"] = name + "-season"
		catalog.series(name, resumeNextUpEpisode(name, name+"-watched", 1, 1), next)
		states = append(states, nextUpTestState(name, now.Add(-time.Duration(i)*time.Minute)))
	}
	var calls atomic.Int32
	serve := catalog.handler(t)
	store := newPersonalTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Episodes") {
			calls.Add(1)
		}
		serve(w, r)
	}, states...)
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	const path = "/Users/gateway-user/Items/Resume?MediaTypes=Video&Recursive=true&Limit=1"
	requireNextUpPage(t, server, path, 0, shows, "show-000-next")
	requireNextUpPage(t, server, path+"&StartIndex=119", 119, shows, "show-119-next")
	_, err := store.UpdatePlaybackState(t.Context(), testSession().GatewayUserID, "show-000-season", func(state *domain.PlaybackState) {
		state.ItemType = "Season"
		state.HideFromResume = true
	})
	if err != nil {
		t.Fatal(err)
	}
	requireNextUpPage(t, server, path, 0, shows-1, "show-001-next")
	if got := calls.Load(); got != shows {
		t.Fatalf("episode catalog requests = %d, want %d across all three reads", got, shows)
	}
}

func TestResumeNextUpInterruptedScanRestartsFromVerifiedCatalogs(t *testing.T) {
	t.Parallel()
	// Interrupt a partially completed batch. Its successful lookup should
	// be reusable along with those from the first batch.
	const shows = nextUpFetchConcurrency + 2
	catalog := newResumeNextUpCatalog()
	catalog.add(resumeNextUpMovie("film"))
	now := time.Now()
	states := []domain.PlaybackState{resumeNextUpState("film", "Movie", "", now, false, 100)}
	for i := range shows {
		id := fmt.Sprintf("show-%d", i)
		catalog.series(id, resumeNextUpEpisode(id, id+"-watched", 1, 1), resumeNextUpEpisode(id, id+"-next", 1, 2))
		states = append(states, nextUpTestState(id, now.Add(-time.Duration(i+1)*time.Hour)))
	}
	var calls atomic.Int32
	serve := catalog.handler(t)
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Episodes") && calls.Add(1) == shows {
			<-r.Context().Done()
			return
		}
		serve(w, r)
	}, states...)

	const path = "/Users/gateway-user/Items/Resume?MediaTypes=Video&Limit=30"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/emby"+path, nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	var page struct {
		Items            []any
		TotalRecordCount int
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil ||
		page.TotalRecordCount != 1 || !slices.Equal(itemIDsFromResponse(page.Items), []string{"film"}) {
		t.Fatalf("interrupted scan returned %d, %s", rec.Code, rec.Body.String())
	}
	if got := calls.Swap(0); got != shows {
		t.Fatalf("first request made %d catalog calls, want %d", got, shows)
	}
	ids, total := getResumeNextUp(t, server, "MediaTypes=Video&Limit=30")
	if total != len(states) || len(ids) != total || calls.Load() != 1 {
		t.Fatalf("retry returned %v, total %d, with %d catalog requests", ids, total, calls.Load())
	}
}

func TestResumeNextUpVerifiesLibraryBeforePaging(t *testing.T) {
	catalog := newResumeNextUpCatalog()
	for _, id := range []string{"a", "b"} {
		catalog.series(id, resumeNextUpEpisode(id, id+"1", 1, 1), resumeNextUpEpisode(id, id+"2", 1, 2))
	}
	serve := catalog.handler(t)
	now := time.Now()
	server := newPersonalTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// The episode catalog ignores ParentId. Only the Items endpoint
		// knows that the requested library contains show b alone.
		if r.URL.Path == "/emby/Users/backend-user/Items" {
			q := r.URL.Query()
			if q.Get("ParentId") != "library" || q.Get("Recursive") != "true" {
				t.Errorf("lost library scope on %s", q.Get("Ids"))
			}
			var items []any
			for _, id := range strings.Split(q.Get("Ids"), ",") {
				if id == "b1" || id == "b2" {
					items = append(items, catalog.items[id])
				}
			}
			writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
			return
		}
		serve(w, r)
	}, resumeNextUpState("a1", "Episode", "a", now, true, 0),
		resumeNextUpState("b1", "Episode", "b", now.Add(-time.Hour), true, 0))

	ids, total := getResumeNextUp(t, server, "ParentId=library&Recursive=true&Limit=1")
	if !slices.Equal(ids, []string{"b2"}) || total != 1 {
		t.Fatalf("got %v with total %d, want only b2", ids, total)
	}
}
