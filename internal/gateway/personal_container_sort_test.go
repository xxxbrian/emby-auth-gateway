package gateway

import (
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// A May favorite edit must not put the January viewing ahead of March.
func TestExplicitDatePlayedSortFollowsReportedContainerDate(t *testing.T) {
	t.Parallel()
	playedA := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	playedB := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	favorited := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	movieA := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	movieB := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	catalog := []map[string]any{
		{"Id": "series-a", "Name": "Series A", "SortName": "Zulu", "Type": "Series", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "series-b", "Name": "Series B", "SortName": "Alpha", "Type": "Series", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "season-a1", "Name": "Season 1", "Type": "Season", "SeriesId": "series-a", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "season-b1", "Name": "Season 1", "Type": "Season", "SeriesId": "series-b", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "ep-a1", "Name": "Pilot", "Type": "Episode", "SeriesId": "series-a", "SeasonId": "season-a1"},
		{"Id": "ep-b1", "Name": "Pilot", "Type": "Episode", "SeriesId": "series-b", "SeasonId": "season-b1"},
		{"Id": "movie-a", "Name": "Movie A", "Type": "Movie", "MediaType": "Video"},
		{"Id": "movie-b", "Name": "Movie B", "Type": "Movie", "MediaType": "Video"},
	}
	store := newPersonalTestStore(t, idCatalogBackend(catalog),
		domain.PlaybackState{ItemID: "ep-a1", ItemType: "Episode", SeriesID: "series-a", SeasonID: "season-a1", Played: true, LastPlayedDate: &playedA},
		domain.PlaybackState{ItemID: "ep-b1", ItemType: "Episode", SeriesID: "series-b", SeasonID: "season-b1", Played: true, LastPlayedDate: &playedB},
		domain.PlaybackState{ItemID: "series-a", ItemType: "Series", IsFavorite: true, UpdatedAt: favorited},
		domain.PlaybackState{ItemID: "season-a1", ItemType: "Season", SeriesID: "series-a", IsFavorite: true, UpdatedAt: favorited},
		domain.PlaybackState{ItemID: "movie-a", ItemType: "Movie", Played: true, LastPlayedDate: &movieA},
		domain.PlaybackState{ItemID: "movie-b", ItemType: "Movie", Played: true, LastPlayedDate: &movieB},
	)
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	const scope = "&parentId=library-1&recursive=true"

	descDates := []string{"2026-03-01", "2026-01-01"}
	ascDates := []string{"2026-01-01", "2026-03-01"}
	for _, test := range []struct {
		name, types, order string
		want, wantDates    []string
	}{
		{"series desc", "Series", "Descending", []string{"series-b", "series-a"}, descDates},
		{"series asc", "Series", "Ascending", []string{"series-a", "series-b"}, ascDates},
		{"season desc", "Season", "Descending", []string{"season-b1", "season-a1"}, descDates},
		{"season asc", "Season", "Ascending", []string{"season-a1", "season-b1"}, ascDates},
		{"single items desc", "Movie", "Descending", []string{"movie-b", "movie-a"}, []string{"2026-04-01", "2026-02-01"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := "/Users/gateway-user/Items?Filters=IsPlayed&SortBy=DatePlayed&SortOrder=" + test.order +
				"&IncludeItemTypes=" + test.types + scope
			assertPersonalOrder(t, server, path, test.want, test.wantDates)
		})
	}

	t.Run("last played date alias", func(t *testing.T) {
		assertPersonalOrder(t, server,
			"/Users/gateway-user/Items?Filters=IsPlayed&SortBy=LastPlayedDate&SortOrder=Descending&IncludeItemTypes=Series"+scope,
			[]string{"series-b", "series-a"}, descDates)
	})

	t.Run("Emby Web series date with secondary name sort", func(t *testing.T) {
		assertPersonalOrder(t, server,
			"/Users/gateway-user/Items?Filters=IsPlayed&SortBy=SeriesDatePlayed,SortName&SortOrder=Descending&IncludeItemTypes=Series"+scope,
			[]string{"series-b", "series-a"}, descDates)
	})

	t.Run("stable pagination", func(t *testing.T) {
		base := "/Users/gateway-user/Items?Filters=IsPlayed&SortBy=DatePlayed&SortOrder=Descending&IncludeItemTypes=Series" + scope
		for start, want := range []string{"series-b", "series-a"} {
			items, total, gotStart := getPersonalPage(t, server, base+"&StartIndex="+strconv.Itoa(start)+"&Limit=1")
			if total != 2 || gotStart != start || !slices.Equal(itemIDsFromResponse(items), []string{want}) {
				t.Fatalf("StartIndex=%d returned %v (start %d, total %d), want [%s]", start, itemIDsFromResponse(items), gotStart, total, want)
			}
		}
	})

	t.Run("no explicit sort keeps recency order", func(t *testing.T) {
		// The favorite-only container state still leads the implicit order; only
		// the explicit DatePlayed sorts follow the reported date.
		assertPersonalOrder(t, server,
			"/Users/gateway-user/Items?Filters=IsPlayed&IncludeItemTypes=Series"+scope,
			[]string{"series-a", "series-b"}, []string{"2026-01-01", "2026-03-01"})
	})
}

func TestFavoriteDatePlayedSortUsesEpisodeDates(t *testing.T) {
	t.Parallel()
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mar := jan.AddDate(0, 2, 0)
	server := newPersonalTestServer(t, idCatalogBackend([]map[string]any{
		{"Id": "a", "Type": "Series", "RecursiveItemCount": 1},
		{"Id": "b", "Type": "Series", "RecursiveItemCount": 1},
	}),
		domain.PlaybackState{ItemID: "a", ItemType: "Series", IsFavorite: true, UpdatedAt: mar},
		domain.PlaybackState{ItemID: "b", ItemType: "Series", IsFavorite: true, UpdatedAt: jan},
		domain.PlaybackState{ItemID: "ea", ItemType: "Episode", SeriesID: "a", LastPlayedDate: &jan},
		domain.PlaybackState{ItemID: "eb", ItemType: "Episode", SeriesID: "b", LastPlayedDate: &mar},
	)
	assertPersonalOrder(t, server, "/Users/gateway-user/Items?Filters=IsFavorite&SortBy=DatePlayed&SortOrder=Descending",
		[]string{"b", "a"}, []string{"2026-03-01", "2026-01-01"})
}

// A rewatch moves the container to its new reported date, and a repeated
// response keeps the same order.
func TestExplicitDatePlayedSortFollowsRewatch(t *testing.T) {
	t.Parallel()
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	second := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	rewatched := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	favorited := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	catalog := []map[string]any{
		{"Id": "series-a", "Name": "Series A", "Type": "Series", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "series-b", "Name": "Series B", "Type": "Series", "RecursiveItemCount": 1, "ChildCount": 1},
		{"Id": "ep-a1", "Name": "Pilot", "Type": "Episode", "SeriesId": "series-a"},
		{"Id": "ep-b1", "Name": "Pilot", "Type": "Episode", "SeriesId": "series-b"},
	}
	store := newPersonalTestStore(t, idCatalogBackend(catalog),
		domain.PlaybackState{ItemID: "ep-a1", ItemType: "Episode", SeriesID: "series-a", Played: true, LastPlayedDate: &first},
		domain.PlaybackState{ItemID: "ep-b1", ItemType: "Episode", SeriesID: "series-b", Played: true, LastPlayedDate: &second},
		domain.PlaybackState{ItemID: "series-b", ItemType: "Series", IsFavorite: true, UpdatedAt: favorited},
	)
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	path := "/Users/gateway-user/Items?Filters=IsPlayed&SortBy=DatePlayed&SortOrder=Descending&IncludeItemTypes=Series&parentId=library-1&recursive=true"
	assertPersonalOrder(t, server, path, []string{"series-b", "series-a"}, []string{"2026-03-01", "2026-01-01"})

	rewatch := domain.PlaybackState{ItemID: "ep-a1", ItemType: "Episode", SeriesID: "series-a", Played: true, LastPlayedDate: &rewatched, UpdatedAt: rewatched}
	rewatch.GatewayUserID, rewatch.SyntheticUserID = "u1", "gateway-user"
	if err := store.SavePlaybackState(t.Context(), rewatch); err != nil {
		t.Fatal(err)
	}
	assertPersonalOrder(t, server, path, []string{"series-a", "series-b"}, []string{"2026-06-01", "2026-03-01"})
}

func idCatalogBackend(catalog []map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ids := splitFilterValues([]string{r.URL.Query().Get("Ids")})
		items := make([]map[string]any, 0, len(catalog))
		for _, item := range catalog {
			if len(ids) == 0 || slices.Contains(ids, item["Id"].(string)) {
				items = append(items, item)
			}
		}
		writeTestJSON(w, map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}
}

// assertPersonalOrder checks the returned order and that each Series/Season
// entry is ordered by the LastPlayedDate the response actually reports.
func assertPersonalOrder(t *testing.T, server *Server, path string, want, wantDates []string) {
	t.Helper()
	items, total, _ := getPersonalPage(t, server, path)
	if got := itemIDsFromResponse(items); !slices.Equal(got, want) || total != len(want) {
		t.Fatalf("%s returned %v (total %d), want %v", path, got, total, want)
	}
	dates := make([]string, 0, len(items))
	for _, item := range items {
		entry, _ := item.(map[string]any)
		userData, _ := entry["UserData"].(map[string]any)
		date, _ := userData["LastPlayedDate"].(string)
		if len(date) >= 10 {
			date = date[:10]
		}
		dates = append(dates, date)
	}
	if !slices.Equal(dates, wantDates) {
		t.Fatalf("%s reported LastPlayedDate %v, want %v", path, dates, wantDates)
	}
}
