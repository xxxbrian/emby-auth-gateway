package pbstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"

	"github.com/pocketbase/dbx"
)

func TestPersonalDataStoreContract(t *testing.T) {
	t.Parallel()
	app, ctx := newTestApp(t), context.Background()
	store := New(app)
	alice := createGatewayUser(t, app, "alice", "syn-alice")
	bob := createGatewayUser(t, app, "bob", "syn-bob")
	dislike, zeroPct := false, 0.0
	playedAt := time.Date(2026, 7, 17, 12, 30, 0, 123000000, time.UTC)

	t.Run("nullable_state_round_trip", func(t *testing.T) {
		seenAt := playedAt.Add(time.Minute)
		if err := store.SavePlaybackState(ctx, gateway.PlaybackState{
			GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "null-1", PlaybackPositionTicks: 40000000,
			PlayedPercentage: &zeroPct, LastPlayedDate: &playedAt, Likes: &dislike, LastSeenAt: &seenAt,
		}); err != nil {
			t.Fatalf("save nullable state: %v", err)
		}
		if got, err := store.FindPlaybackState(ctx, alice, "null-1"); err != nil ||
			got.Likes == nil || *got.Likes || got.PlayedPercentage == nil || *got.PlayedPercentage != 0 ||
			got.LastPlayedDate == nil || !got.LastPlayedDate.Equal(playedAt) || got.LastSeenAt == nil || !got.LastSeenAt.Equal(seenAt) {
			t.Fatalf("saved nullable state = %+v, err=%v", got, err)
		}
		if raw, err := app.FindRecordsByFilter("user_item_data", "gateway_user = {:u} && item_id = 'null-1'", "", 0, 0, dbx.Params{"u": alice}); err != nil || len(raw) != 1 || !raw[0].GetBool("likes_set") || raw[0].GetBool("likes") || !raw[0].GetBool("played_percentage_set") {
			t.Fatalf("companion flags wrong: rows=%d err=%v", len(raw), err)
		}
		// Clearing to nil must unset PocketBase companion flags rather than reading back false/0.
		if err := store.SavePlaybackState(ctx, gateway.PlaybackState{GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "null-1"}); err != nil {
			t.Fatalf("clear nullable state: %v", err)
		}
		if got, err := store.FindPlaybackState(ctx, alice, "null-1"); err != nil || got.Likes != nil || got.PlayedPercentage != nil || got.LastPlayedDate != nil || got.LastSeenAt != nil {
			t.Fatalf("cleared nullable state = %+v, err=%v", got, err)
		}
		if raw, err := app.FindRecordsByFilter("user_item_data", "gateway_user = {:u} && item_id = 'null-1'", "", 0, 0, dbx.Params{"u": alice}); err != nil || len(raw) != 1 || raw[0].GetBool("likes_set") || raw[0].GetBool("played_percentage_set") {
			t.Fatalf("cleared companion flags remained true: rows=%d err=%v", len(raw), err)
		}
	})

	t.Run("metadata_only_resolution_preserves_user_state", func(t *testing.T) {
		orphanedAt, seenAt := playedAt.Add(time.Hour), playedAt.Add(2*time.Hour)
		for _, state := range []gateway.PlaybackState{
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "res-1", ItemName: "Old", PlaybackPositionTicks: 500, PlayedPercentage: &zeroPct, LastPlayedDate: &playedAt, PlayCount: 2, IsFavorite: true, Likes: &dislike, HideFromResume: true},
			{GatewayUserID: bob, SyntheticUserID: "syn-bob", ItemID: "res-1", ItemName: "Bob Title"},
		} {
			if err := store.SavePlaybackState(ctx, state); err != nil {
				t.Fatalf("seed state: %v", err)
			}
		}
		before, err := store.FindPlaybackState(ctx, alice, "res-1")
		if err != nil {
			t.Fatalf("find before resolution: %v", err)
		}
		for _, res := range []gateway.PlaybackState{
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "res-1", ItemName: "Resolved", ItemType: "Movie", RunTimeTicks: 100000000, Fingerprint: "type=Movie|name=Resolved", OrphanedAt: &orphanedAt},
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "res-1", ItemName: "Resolved", ItemType: "Movie", RunTimeTicks: 100000000, Fingerprint: "type=Movie|name=Resolved", LastSeenAt: &seenAt},
		} {
			if err := store.SavePlaybackResolution(ctx, res); err != nil {
				t.Fatalf("SavePlaybackResolution: %v", err)
			}
		}
		if got, err := store.FindPlaybackState(ctx, alice, "res-1"); err != nil || got.ItemName != "Resolved" || got.RunTimeTicks != 100000000 ||
			got.OrphanedAt != nil || got.LastSeenAt == nil || !got.LastSeenAt.Equal(seenAt) || !got.IsFavorite ||
			got.Likes == nil || *got.Likes || got.PlayedPercentage == nil || *got.PlayedPercentage != 0 ||
			got.LastPlayedDate == nil || !got.LastPlayedDate.Equal(playedAt) || got.PlaybackPositionTicks != 500 ||
			got.PlayCount != 2 || !got.HideFromResume || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("post-resolution state = %+v, before.UpdatedAt=%v, err=%v", got, before.UpdatedAt, err)
		}
		if bobState, err := store.FindPlaybackState(ctx, bob, "res-1"); err != nil || bobState.ItemName != "Bob Title" || bobState.OrphanedAt != nil {
			t.Fatalf("bob row affected: %+v err=%v", bobState, err)
		}
	})

	t.Run("per_user_isolation", func(t *testing.T) {
		if err := store.SavePlaybackState(ctx, gateway.PlaybackState{GatewayUserID: alice, SyntheticUserID: "syn-alice", ItemID: "iso-ep-1", SeriesID: "iso-series", SeasonID: "iso-season", Played: true, IsFavorite: true}); err != nil {
			t.Fatalf("save alice state: %v", err)
		}
		if _, err := store.FindPlaybackState(ctx, bob, "iso-ep-1"); !errors.Is(err, gateway.ErrNotFound) {
			t.Fatalf("bob FindPlaybackState err = %v, want ErrNotFound", err)
		}
		if byID, err := store.ListPlaybackStatesByItemIDs(ctx, bob, []string{"iso-ep-1"}); err != nil || len(byID) != 0 {
			t.Fatalf("bob ListPlaybackStatesByItemIDs = %+v, %v", byID, err)
		}
		if agg, err := store.ListPlaybackAggregates(ctx, bob, []string{"iso-series"}, []string{"iso-season"}); err != nil || len(agg.Series) != 0 || len(agg.Seasons) != 0 {
			t.Fatalf("bob ListPlaybackAggregates = %+v, %v", agg, err)
		}
		if err := store.SavePlaybackState(ctx, gateway.PlaybackState{GatewayUserID: "missing-user", SyntheticUserID: "syn-missing", ItemID: "iso-ep-1"}); err == nil {
			t.Fatal("SavePlaybackState accepted nonexistent gateway_user relation")
		}
	})

	t.Run("display_preference_round_trip", func(t *testing.T) {
		if _, err := store.FindDisplayPreference(ctx, alice, "usersettings", "emby"); !errors.Is(err, gateway.ErrNotFound) {
			t.Fatalf("missing FindDisplayPreference err = %v, want ErrNotFound", err)
		}
		for _, pref := range []gateway.DisplayPreference{
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "emby", PayloadJSON: `{"SortOrder":"Ascending"}`},
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "emby", PayloadJSON: `{"SortOrder":"Descending"}`},
			{GatewayUserID: alice, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "", PayloadJSON: `{"SortOrder":"Default"}`},
		} {
			if err := store.SaveDisplayPreference(ctx, pref); err != nil {
				t.Fatalf("SaveDisplayPreference(%q): %v", pref.Client, err)
			}
		}
		if got, err := store.FindDisplayPreference(ctx, alice, "usersettings", "emby"); err != nil || got.PayloadJSON != `{"SortOrder":"Descending"}` {
			t.Fatalf("alice emby pref = %+v, %v", got, err)
		}
		if got, err := store.FindDisplayPreference(ctx, alice, "usersettings", ""); err != nil || got.PayloadJSON != `{"SortOrder":"Default"}` {
			t.Fatalf("alice empty-client pref = %+v, %v", got, err)
		}
		if _, err := store.FindDisplayPreference(ctx, bob, "usersettings", "emby"); !errors.Is(err, gateway.ErrNotFound) {
			t.Fatalf("bob FindDisplayPreference err = %v, want ErrNotFound", err)
		}
		if rows, err := app.FindRecordsByFilter("display_preferences", "gateway_user = {:u} && preference_id = 'usersettings' && client = 'emby'", "", 0, 0, dbx.Params{"u": alice}); err != nil || len(rows) != 1 {
			t.Fatalf("display_preferences rows = %d, err = %v, want 1", len(rows), err)
		}
	})
}
