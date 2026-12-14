package pbstore

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func TestPersonalCandidateQueriesAndAggregates(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	store := New(app)
	alice := createGatewayUser(t, app, "alice", "syn-alice")
	bob := createGatewayUser(t, app, "bob", "syn-bob")
	early := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	for _, state := range []domain.PlaybackState{
		{ItemID: "legacy", SeriesID: "series", SeasonID: "season", Played: true, IsFavorite: true, PlaybackPositionTicks: 10, LastPlayedDate: &early},
		{ItemID: "hidden", ItemType: "EPISODE", SeriesID: "series", SeasonID: "season", PlaybackPositionTicks: 20, HideFromResume: true, UpdatedAt: late},
		{ItemID: "orphan", ItemType: "Episode", SeriesID: "series", SeasonID: "season", Played: true, IsFavorite: true, PlaybackPositionTicks: 30, OrphanedAt: &early, LastPlayedDate: &late},
		{ItemID: "container", ItemType: "sErIeS", SeriesID: "series", SeasonID: "season", Played: true, IsFavorite: true, PlaybackPositionTicks: 40, LastPlayedDate: &late},
		{ItemID: "another-season", ItemType: "Episode", SeriesID: "series", SeasonID: "other-season", Played: true, LastPlayedDate: &late},
		{ItemID: "another-series", ItemType: "Episode", SeriesID: "other-series", SeasonID: "other-season", Played: true},
		{ItemID: "watched-film", ItemType: "Movie", Played: true},
		{ItemID: "saved-film", ItemType: "Movie", IsFavorite: true},
		{ItemID: "hidden-season", ItemType: "Season", HideFromResume: true},
		{ItemID: "in-progress", ItemType: "Movie", PlaybackPositionTicks: 10},
		{ItemID: "bob", GatewayUserID: bob, ItemType: "Episode", SeriesID: "series", SeasonID: "season", Played: true, IsFavorite: true, PlaybackPositionTicks: 50},
	} {
		state.GatewayUserID = cmp.Or(state.GatewayUserID, alice)
		if state.UpdatedAt.IsZero() {
			state.UpdatedAt = early
		}
		if _, err := store.UpdatePlaybackState(t.Context(), state.GatewayUserID, state.ItemID, func(current *domain.PlaybackState) {
			*current = state
		}); err != nil {
			t.Fatal(err)
		}
	}
	var queries []string
	app.ConcurrentDB().(*dbx.DB).QueryLogFunc = func(_ context.Context, _ time.Duration, query string, _ *sql.Rows, _ error) {
		if strings.Contains(query, "user_item_data") {
			queries = append(queries, strings.ToLower(query))
		}
	}
	yes, no := true, false
	for _, test := range []struct {
		name   string
		filter domain.PlaybackStateFilter
		want   []string
	}{
		{"resumable", domain.PlaybackStateFilter{Resumable: &yes, Played: &yes, Favorite: &yes, SeriesID: "series", SeasonID: "season"}, []string{"legacy"}},
		{"orphan repair candidates", domain.PlaybackStateFilter{Resumable: &yes, IncludeOrphaned: true}, []string{"in-progress", "legacy", "orphan"}},
		{"non-resumable", domain.PlaybackStateFilter{Resumable: &no, SeriesID: "series", SeasonID: "season"}, []string{"container", "hidden"}},
		{"unplayed", domain.PlaybackStateFilter{Played: &no, Favorite: &no, SeriesID: "series"}, []string{"hidden"}},
		{"resume with recommendations", domain.PlaybackStateFilter{Resumable: &yes, IncludeNextUpCandidates: true}, []string{"another-season", "another-series", "hidden", "hidden-season", "in-progress", "legacy"}},
	} {
		states, err := store.ListPlaybackStates(t.Context(), alice, test.filter)
		got := make([]string, 0, len(states))
		for _, state := range states {
			if !test.filter.Matches(state) {
				t.Errorf("%s: unexpected SQL match for %s", test.name, state.ItemID)
			}
			got = append(got, state.ItemID)
		}
		slices.Sort(got)
		if err != nil || !slices.Equal(got, test.want) {
			t.Errorf("%s candidates = %v, err = %v, want %v", test.name, got, err, test.want)
		}
	}
	if len(queries) != 5 {
		t.Fatalf("candidate queries = %v, want one per list", queries)
	}
	from, where, _ := strings.Cut(queries[0], " where ")
	for _, field := range []string{"gateway_user", "series_id", "season_id", "orphaned_at", "played", "is_favorite", "hide_from_resume", "playback_position_ticks"} {
		if !strings.Contains(where, field) {
			t.Errorf("candidate SQL WHERE omitted %s: %s", field, where)
		}
	}
	if strings.Contains(from, "*") {
		t.Errorf("candidate SQL hydrated a full record: %s", from)
	}

	queries = nil
	aggregates, err := store.ListPlaybackAggregates(t.Context(), alice, []string{"series", "series", ""}, []string{"season", "no-episodes"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(aggregates.Series)), []string{"series"}) ||
		!slices.Equal(slices.Sorted(maps.Keys(aggregates.Seasons)), []string{"season"}) {
		t.Errorf("aggregate scope = %+v", aggregates)
	}
	for _, want := range []struct {
		got                  domain.PlaybackAggregate
		known, played        int
		lastPlayed, activity time.Time
	}{
		{aggregates.Series["series"], 3, 2, late, late},
		{aggregates.Seasons["season"], 2, 1, early, late},
	} {
		if got := want.got; got.KnownItemCount != want.known || got.PlayedCount != want.played ||
			got.LastPlayedDate == nil || !got.LastPlayedDate.Equal(want.lastPlayed) ||
			got.LastActivityDate == nil || !got.LastActivityDate.Equal(want.activity) {
			t.Errorf("aggregate = %+v, want known=%d played=%d last played=%v activity=%v", got, want.known, want.played, want.lastPlayed, want.activity)
		}
	}
	if len(queries) != 2 || !strings.Contains(queries[0], "group by") || !strings.Contains(queries[1], "group by") {
		t.Errorf("aggregate queries = %v, want grouped series and season reads", queries)
	}
}
