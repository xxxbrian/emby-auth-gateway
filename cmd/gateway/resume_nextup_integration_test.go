package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
)

// senPlayerResumeQuery is the exact query SenPlayer sends for Continue Watching.
const senPlayerResumeQuery = "EnableImageTypes=Primary%2CBackdrop%2CThumb%2CLogo" +
	"&Fields=BasicSyncInfo%2COverview%2CContainer%2CCanDelete%2CProviderIds%2CProductionYear%2CGenres%2CDateCreated%2CUserDataLastPlayedDate%2CParentId%2CPeople%2CProductionYear%2CMediaSources%2CMediaStreams" +
	"&Limit=30&MediaTypes=Video&Recursive=true&StartIndex=0"

func TestResumeIncludeNextUpWithPBStore(t *testing.T) {
	t.Parallel()
	h := newPersonalDataHarness(t, map[string]string{
		"/emby/Shows/13/Episodes": "shows_episodes.json",
	})
	alice, bob := h.loginUser(t, "alice", "syn-alice"), h.loginUser(t, "bob", "syn-bob")
	store := pbstore.New(h.app)

	resume := func(user personalDataUser, includeNextUp string) []byte {
		query := senPlayerResumeQuery
		if includeNextUp != "" {
			query += "&IncludeNextUp=" + includeNextUp
		}
		return h.do(t, user, http.MethodGet, "/emby/Users/"+user.syntheticID+"/Items/Resume?"+query, "", http.StatusOK)
	}
	pageIDs := func(payload []byte) ([]string, int) {
		var page struct {
			Items            []struct{ ID string }
			TotalRecordCount int
		}
		if err := json.Unmarshal(payload, &page); err != nil {
			t.Fatalf("decode resume page: %v body=%s", err, string(payload))
		}
		got := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			got = append(got, item.ID)
		}
		return got, page.TotalRecordCount
	}
	requireIDs := func(payload []byte, want ...string) {
		got, total := pageIDs(payload)
		if !slices.Equal(got, want) || total != len(want) {
			t.Fatalf("resume item IDs = %v with total %d, want %v with total %d, body=%s", got, total, want, len(want), string(payload))
		}
	}
	requireNextUpUserData := func(payload []byte, id string) {
		ud := itemUserData(t, payload, id)
		if ud["Played"] != false || ud["PlaybackPositionTicks"] != float64(0) ||
			ud["PlayCount"] != float64(0) || ud["IsFavorite"] != false {
			t.Fatalf("next-up item %s UserData = %#v, want unplayed with no progress or favorite", id, ud)
		}
	}
	rows := func(user personalDataUser) []domain.PlaybackState {
		states, err := store.ListPlaybackStates(t.Context(), user.id, domain.PlaybackStateFilter{})
		if err != nil {
			t.Fatalf("list playback states for %s: %v", user.syntheticID, err)
		}
		return states
	}
	requireNoState := func(user personalDataUser, id string) {
		if _, err := store.FindPlaybackState(t.Context(), user.id, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("FindPlaybackState(%s, %s) err = %v, want ErrNotFound", user.syntheticID, id, err)
		}
	}

	// A started S01E01 but has not finished it: only the in-progress episode may
	// appear. NextUp for the same series must not duplicate it.
	h.do(t, alice, http.MethodPost, "/emby/Sessions/Playing/Progress", `{"ItemId":"16","PositionTicks":40000000}`, http.StatusNoContent)
	for _, includeNextUp := range []string{"", "true"} {
		payload := resume(alice, includeNextUp)
		requireIDs(payload, "16")
		ud := itemUserData(t, payload, "16")
		if ud["Played"] != false || ud["PlaybackPositionTicks"] != float64(40000000) ||
			ud["PlayCount"] != float64(0) || ud["IsFavorite"] != false {
			t.Fatalf("resume item 16 UserData = %#v with IncludeNextUp=%q", ud, includeNextUp)
		}
	}
	requireIDs(resume(alice, "false"), "16")

	// Finished S01E01. Continue Watching falls through to S01E02, served as
	// NextUp without synthesizing a playback row.
	h.do(t, alice, http.MethodPost, "/emby/Users/"+alice.syntheticID+"/PlayedItems/16", "", http.StatusOK)
	for _, includeNextUp := range []string{"", "true"} {
		payload := resume(alice, includeNextUp)
		requireIDs(payload, "17")
		requireNextUpUserData(payload, "17")
	}
	requireIDs(resume(alice, "false"))
	if got := rows(alice); len(got) != 1 || got[0].ItemID != "16" {
		t.Fatalf("alice playback rows = %+v, want only finished episode 16", got)
	}
	requireNoState(alice, "17")
	if got, total := pageIDs(resume(bob, "")); len(got) != 0 || total != 0 {
		t.Fatalf("bob resume items = %v with total %d, want none", got, total)
	}
	if got := rows(bob); len(got) != 0 {
		t.Fatalf("bob playback rows = %+v, want none", got)
	}

	// Finished S01E02. NextUp crosses the season boundary to S02E01.
	h.do(t, alice, http.MethodPost, "/emby/Users/"+alice.syntheticID+"/PlayedItems/17", "", http.StatusOK)
	payload := resume(alice, "")
	requireIDs(payload, "18")
	requireNextUpUserData(payload, "18")
	requireIDs(resume(alice, "false"))
	if got := rows(alice); len(got) != 2 {
		t.Fatalf("alice playback rows = %+v, want only the two finished episodes", got)
	}
	requireNoState(alice, "18")

	// Finished the series: nothing is left to continue.
	h.do(t, alice, http.MethodPost, "/emby/Users/"+alice.syntheticID+"/PlayedItems/18", "", http.StatusOK)
	requireIDs(resume(alice, ""))
	requireIDs(resume(alice, "true"))

	// Unmark S02E01 as watched: it becomes the next episode again. Its own
	// history stays intact, but it is no longer played and has no resume point.
	h.do(t, alice, http.MethodDelete, "/emby/Users/"+alice.syntheticID+"/PlayedItems/18", "", http.StatusOK)
	payload = resume(alice, "")
	requireIDs(payload, "18")
	if ud := itemUserData(t, payload, "18"); ud["Played"] != false || ud["PlaybackPositionTicks"] != float64(0) || ud["IsFavorite"] != false {
		t.Fatalf("restored item 18 UserData = %#v, want unplayed with no progress", ud)
	}
	requireIDs(resume(alice, "false"))
	if got := rows(alice); len(got) != 3 {
		t.Fatalf("alice playback rows = %+v, want the three visited episodes", got)
	}
	if got, total := pageIDs(resume(bob, "")); len(got) != 0 || total != 0 {
		t.Fatalf("bob resume after alice history items = %v with total %d, want none", got, total)
	}
	if got := rows(bob); len(got) != 0 {
		t.Fatalf("bob playback rows after alice history = %+v, want none", got)
	}
}
