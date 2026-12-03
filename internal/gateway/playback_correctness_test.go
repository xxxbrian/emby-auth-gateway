package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type faultInjectPlaybackStore struct {
	*MemoryStore
	findErr         error
	saveErr         error
	eventErr        error
	resolutionErr   error
	findCalls       int
	saveCalls       int
	resolutionCalls int
}

func (f *faultInjectPlaybackStore) FindPlaybackState(ctx context.Context, gatewayUserID, itemID string) (*PlaybackState, error) {
	f.findCalls++
	if f.findErr != nil {
		return nil, f.findErr
	}
	return f.MemoryStore.FindPlaybackState(ctx, gatewayUserID, itemID)
}

func (f *faultInjectPlaybackStore) SavePlaybackState(ctx context.Context, state PlaybackState) error {
	f.saveCalls++
	if f.saveErr != nil {
		return f.saveErr
	}
	return f.MemoryStore.SavePlaybackState(ctx, state)
}

func (f *faultInjectPlaybackStore) RecordPlaybackEvent(ctx context.Context, event PlaybackEvent) error {
	if f.eventErr != nil {
		return f.eventErr
	}
	return f.MemoryStore.RecordPlaybackEvent(ctx, event)
}

func (f *faultInjectPlaybackStore) SavePlaybackResolution(ctx context.Context, state PlaybackState) error {
	f.resolutionCalls++
	if f.resolutionErr != nil {
		return f.resolutionErr
	}
	return f.MemoryStore.SavePlaybackResolution(ctx, state)
}

func TestPersonalStateWriteDoesNotBlankOnFindStoreOutage(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), findErr: ErrStoreUnavailable}
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Users/gateway-user/FavoriteItems/item-1?api_key=gateway-token", nil)
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s, want 500", resp.StatusCode, body)
	}
	if store.saveCalls != 0 || len(store.PlaybackStates) != 0 {
		t.Fatalf("saveCalls=%d states=%d, want no blank state created", store.saveCalls, len(store.PlaybackStates))
	}
}

func TestPersonalStateWriteCreatesStateOnNotFound(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), findErr: ErrNotFound}
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Users/gateway-user/FavoriteItems/item-1?api_key=gateway-token", nil)
	resp := do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	state, err := store.MemoryStore.FindPlaybackState(context.Background(), "u1", "item-1")
	if err != nil || state == nil || !state.IsFavorite {
		t.Fatalf("expected favorite state, got %#v err=%v", state, err)
	}
}

func TestPlaybackReportSaveFailureReturns500(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), saveErr: errors.New("save failed")}
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Sessions/Playing/Progress?api_key=gateway-token", strings.NewReader(`{"ItemId":"item-1","PlaybackPositionTicks":250}`))
	req.Header.Set("Content-Type", "application/json")
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s, want 500", resp.StatusCode, body)
	}
	if _, err := store.MemoryStore.FindPlaybackState(context.Background(), "u1", "item-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected no persisted state, err=%v", err)
	}
}

func TestPlaybackReportFindStoreOutageReturns500WithoutBlankState(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), findErr: ErrStoreUnavailable}
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Sessions/Playing/Progress?api_key=gateway-token", strings.NewReader(`{"ItemId":"item-1","PlaybackPositionTicks":250}`))
	req.Header.Set("Content-Type", "application/json")
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s, want 500", resp.StatusCode, body)
	}
	if store.saveCalls != 0 || len(store.PlaybackStates) != 0 {
		t.Fatalf("saveCalls=%d states=%d, want no blank state", store.saveCalls, len(store.PlaybackStates))
	}
}

func TestPlaybackReportEventFailureStillSucceedsWhenSaveWorks(t *testing.T) {
	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), eventErr: errors.New("event write failed")}
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Sessions/Playing/Progress?api_key=gateway-token", strings.NewReader(`{"ItemId":"item-1","PlaybackPositionTicks":420}`))
	req.Header.Set("Content-Type", "application/json")
	resp := do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	state, err := store.MemoryStore.FindPlaybackState(context.Background(), "u1", "item-1")
	if err != nil || state.PlaybackPositionTicks != 420 {
		t.Fatalf("state = %#v err=%v", state, err)
	}
	if !hasAuditEvent(store.MemoryStore, "playback_event_persist_failed") {
		t.Fatal("expected playback_event_persist_failed audit event")
	}
	if len(store.PlaybackEvents) != 0 {
		t.Fatalf("events = %d, want 0 after event write failure", len(store.PlaybackEvents))
	}
}

func TestSavePlaybackResolutionDoesNotClobberUserData(t *testing.T) {
	store := NewMemoryStore()
	orphanedAt := time.Date(2026, 7, 17, 1, 0, 0, 0, time.UTC)
	if err := store.SavePlaybackState(context.Background(), PlaybackState{
		GatewayUserID:         "u1",
		SyntheticUserID:       "gateway-user",
		ItemID:                "item-1",
		ItemName:              "Old Name",
		ItemType:              "Movie",
		PlaybackPositionTicks: 999,
		Played:                true,
		IsFavorite:            true,
		HideFromResume:        true,
		PlayCount:             4,
		Fingerprint:           "type=Movie|name=Old Name",
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	if err := store.SavePlaybackResolution(context.Background(), PlaybackState{
		GatewayUserID:         "u1",
		SyntheticUserID:       "gateway-user",
		ItemID:                "item-1",
		ItemName:              "New Name",
		ItemType:              "Movie",
		SeriesID:              "series-1",
		SeriesName:            "Show",
		SeasonID:              "season-1",
		IndexNumber:           2,
		ParentIndexNumber:     1,
		RunTimeTicks:          5000,
		Fingerprint:           "type=Movie|name=New Name",
		OrphanedAt:            &orphanedAt,
		PlaybackPositionTicks: 0,
		Played:                false,
		IsFavorite:            false,
		PlayCount:             0,
	}); err != nil {
		t.Fatalf("SavePlaybackResolution: %v", err)
	}

	state, err := store.FindPlaybackState(context.Background(), "u1", "item-1")
	if err != nil {
		t.Fatalf("FindPlaybackState: %v", err)
	}
	if !state.IsFavorite || !state.Played || state.PlaybackPositionTicks != 999 || state.PlayCount != 4 || !state.HideFromResume {
		t.Fatalf("user data clobbered: %#v", state)
	}
	if state.ItemName != "New Name" || state.SeriesID != "series-1" || state.SeasonID != "season-1" || state.RunTimeTicks != 5000 || state.Fingerprint != "type=Movie|name=New Name" {
		t.Fatalf("metadata not updated: %#v", state)
	}
	if state.OrphanedAt == nil || !state.OrphanedAt.Equal(orphanedAt) {
		t.Fatalf("orphaned_at not updated: %#v", state.OrphanedAt)
	}
}

func TestSavePlaybackResolutionCreatesMissingRow(t *testing.T) {
	store := NewMemoryStore()
	if err := store.SavePlaybackResolution(context.Background(), PlaybackState{
		GatewayUserID:   "u1",
		SyntheticUserID: "gateway-user",
		ItemID:          "item-new",
		ItemName:        "Fresh",
		ItemType:        "Movie",
		Fingerprint:     "type=Movie|name=Fresh",
	}); err != nil {
		t.Fatalf("SavePlaybackResolution: %v", err)
	}
	state, err := store.FindPlaybackState(context.Background(), "u1", "item-new")
	if err != nil || state.ItemName != "Fresh" || state.IsFavorite || state.Played {
		t.Fatalf("unexpected new state: %#v err=%v", state, err)
	}
}

func TestReconcileResolvedItem(t *testing.T) {
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)

	t.Run("missing", func(t *testing.T) {
		state := &PlaybackState{ItemID: "item-1", PlaybackPositionTicks: 100, IsFavorite: true}
		outcome := reconcileResolvedItem(state, nil, false, now)
		if outcome != resolutionMissing {
			t.Fatalf("outcome = %v, want missing", outcome)
		}
		if state.OrphanedAt == nil || !state.OrphanedAt.Equal(now) {
			t.Fatalf("OrphanedAt = %#v", state.OrphanedAt)
		}
		if state.PlaybackPositionTicks != 100 || !state.IsFavorite {
			t.Fatalf("user data mutated on missing: %#v", state)
		}
	})

	t.Run("fingerprint mismatch", func(t *testing.T) {
		state := &PlaybackState{ItemID: "item-1", Fingerprint: "type=Episode|name=A|seriesid=s1", PlaybackPositionTicks: 50}
		item := map[string]any{"Id": "item-1", "Type": "Movie", "Name": "B"}
		outcome := reconcileResolvedItem(state, item, true, now)
		if outcome != resolutionFingerprintMismatch {
			t.Fatalf("outcome = %v, want mismatch", outcome)
		}
		if state.OrphanedAt == nil || !state.OrphanedAt.Equal(now) {
			t.Fatalf("OrphanedAt = %#v", state.OrphanedAt)
		}
		if state.PlaybackPositionTicks != 50 {
			t.Fatalf("position mutated on mismatch: %#v", state)
		}
	})

	t.Run("keep merges metadata", func(t *testing.T) {
		state := &PlaybackState{ItemID: "item-1", Fingerprint: "type=Episode", PlaybackPositionTicks: 77, IsFavorite: true}
		item := map[string]any{
			"Id": "item-1", "Type": "Episode", "Name": "Ep 1", "SeriesId": "show-1", "SeriesName": "Show",
			"SeasonId": "season-1", "IndexNumber": float64(3), "ParentIndexNumber": float64(1), "RunTimeTicks": float64(9000),
		}
		outcome := reconcileResolvedItem(state, item, true, now)
		if outcome != resolutionKeep {
			t.Fatalf("outcome = %v, want keep", outcome)
		}
		if state.OrphanedAt != nil {
			t.Fatalf("OrphanedAt should be cleared, got %#v", state.OrphanedAt)
		}
		if state.LastSeenAt == nil || !state.LastSeenAt.Equal(now) {
			t.Fatalf("LastSeenAt = %#v", state.LastSeenAt)
		}
		if state.ItemName != "Ep 1" || state.SeriesID != "show-1" || state.SeasonID != "season-1" || state.IndexNumber != 3 || state.RunTimeTicks != 9000 {
			t.Fatalf("metadata not merged: %#v", state)
		}
		if state.PlaybackPositionTicks != 77 || !state.IsFavorite {
			t.Fatalf("user data mutated on keep: %#v", state)
		}
	})

	t.Run("partial fingerprint compatible", func(t *testing.T) {
		state := &PlaybackState{ItemID: "item-1", Fingerprint: "type=Episode"}
		item := map[string]any{"Id": "item-1", "Type": "Episode", "Name": "Ep 2", "SeriesId": "show-2"}
		outcome := reconcileResolvedItem(state, item, true, now)
		if outcome != resolutionKeep {
			t.Fatalf("outcome = %v, want keep for partial fingerprint", outcome)
		}
		if !strings.HasPrefix(state.Fingerprint, "v1:") || !fingerprintsCompatible(state.Fingerprint, "type=Episode|seriesid=show-2") {
			t.Fatalf("fingerprint not updated: %q", state.Fingerprint)
		}
	})

	t.Run("series marker belongs to legacy title", func(t *testing.T) {
		state := &PlaybackState{
			ItemID: "episode", ItemType: "Episode", ItemName: "Pilot|seriesid=restored",
			Fingerprint: "type=Episode|name=Pilot|seriesid=restored", OrphanedAt: &now,
		}
		item := map[string]any{"Id": "episode", "Type": "Episode", "Name": "Pilot", "SeriesId": "show-1"}
		if outcome := reconcileResolvedItem(state, item, true, now); outcome != resolutionKeep || state.OrphanedAt != nil {
			t.Fatalf("legacy rename resolution = %v, state = %#v, want recovered episode", outcome, state)
		}
	})

	t.Run("an omitted path cannot clear a conflict", func(t *testing.T) {
		original := map[string]any{"Id": "movie", "Type": "Movie", "Path": "/library/original.mkv"}
		state := &PlaybackState{ItemID: "movie", Fingerprint: itemFingerprint(original)}
		replacement := map[string]any{"Id": "movie", "Type": "Movie", "Path": "/library/replacement.mkv"}
		if outcome := reconcileResolvedItem(state, replacement, true, now); outcome != resolutionFingerprintMismatch {
			t.Fatalf("replacement resolution = %v, want mismatch", outcome)
		}
		partial := map[string]any{"Id": "movie", "Type": "Movie", "Name": "Renamed"}
		if outcome := reconcileResolvedItem(state, partial, true, now.Add(time.Hour)); outcome == resolutionKeep ||
			state.OrphanedAt == nil || !state.OrphanedAt.Equal(now) || state.Fingerprint != itemFingerprint(original) {
			t.Fatalf("partial resolution = %v, state = %#v, want original conflict preserved", outcome, state)
		}
		if outcome := reconcileResolvedItem(state, original, true, now.Add(time.Hour)); outcome != resolutionKeep || state.OrphanedAt != nil {
			t.Fatalf("original resolution = %v, state = %#v, want recovered movie", outcome, state)
		}
	})
}

func TestItemIdentityUsesSharedStableMetadata(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	original := map[string]any{
		"Type": "Episode", "Name": "Pilot", "SeriesId": "show-1", "Path": "/library/episode.mkv",
		"ProviderIds": map[string]any{"Tvdb": "1234", "Imdb": "tt1234"},
	}
	fingerprint := itemFingerprint(original)
	cases := []struct {
		name string
		item map[string]any
		want resolutionOutcome
	}{
		{"renamed", map[string]any{"Name": "Pilot | seriesid=subtitle", "Type": "Episode", "SeriesId": "show-1"}, resolutionKeep},
		{"partial", map[string]any{"Name": "Pilot", "Type": "Episode", "SeriesId": "", "ProviderIds": map[string]any{"Tvdb": "", "Tmdb": "1234"}}, resolutionKeep},
		{"different type", map[string]any{"Type": "Movie"}, resolutionFingerprintMismatch},
		{"different series", map[string]any{"SeriesId": "show-2"}, resolutionFingerprintMismatch},
		{"different path", map[string]any{"Path": "/library/other.mkv"}, resolutionFingerprintMismatch},
		{"different shared provider", map[string]any{"ProviderIds": map[string]any{"TVDB": "5678"}}, resolutionFingerprintMismatch},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			state := PlaybackState{ItemType: "Episode", SeriesID: "show-1", Fingerprint: fingerprint}
			if got := reconcileResolvedItem(&state, test.item, true, now); got != test.want {
				t.Fatalf("resolution = %v, want %v", got, test.want)
			}
			if state.SeriesID != "show-1" || fingerprintsCompatible(state.Fingerprint, itemFingerprint(map[string]any{"Path": "/library/other.mkv"})) {
				t.Fatalf("stable metadata lost: %#v", state)
			}
		})
	}
}

func TestItemIdentityRecoversCorroboratedMetadataChanges(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	original := map[string]any{
		"Type": "Episode", "SeriesId": "show", "Path": "/library/old.mkv", "ProviderIds": map[string]any{"Tvdb": "23"},
	}
	for _, test := range []struct {
		name, path, provider, wantPath, wantProvider string
	}{
		{"moved with same provider", "/library/new.mkv", "23", "/library/new.mkv", "23"},
		{"rescraped with same path", "/library/old.mkv", "42", "/library/old.mkv", "42"},
		{"partial with same provider", "", "23", "/library/old.mkv", "23"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := &PlaybackState{ItemID: "episode", Fingerprint: itemFingerprint(original), OrphanedAt: &now}
			item := map[string]any{
				"Type": "Episode", "SeriesId": "show", "Path": test.path, "ProviderIds": map[string]any{"Tvdb": test.provider},
			}
			want := itemFingerprint(map[string]any{
				"Type": "Episode", "SeriesId": "show", "Path": test.wantPath, "ProviderIds": map[string]any{"Tvdb": test.wantProvider},
			})
			if outcome := reconcileResolvedItem(state, item, true, now); outcome != resolutionKeep ||
				state.OrphanedAt != nil || state.Fingerprint != want {
				t.Fatalf("resolution = %v, fingerprint = %q, orphaned = %v, want %q and active", outcome, state.Fingerprint, state.OrphanedAt, want)
			}
		})
	}
}

func TestPersonalIDResolutionRequiresCompleteResultToOrphan(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/Users/gateway-user/Items/Resume?api_key=gateway-token",
		"/Users/gateway-user/Items?api_key=gateway-token&IsFavorite=true",
	} {
		for _, test := range []struct {
			name  string
			total int
		}{{"incomplete", 2}, {"unknown total", -1}, {"complete", 1}} {
			t.Run(path+"/"+test.name, func(t *testing.T) {
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body := map[string]any{"Items": []any{map[string]any{"Id": "found", "Type": "Movie"}}}
					if test.total >= 0 {
						body["TotalRecordCount"] = test.total
					}
					writeTestJSON(w, body)
				}))
				defer backend.Close()
				store := NewMemoryStore()
				configureTestUpstream(store, backend.URL+"/emby")
				store.Sessions[HashToken("gateway-token")] = testSession()
				seenAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
				for _, id := range []string{"found", "absent"} {
					if err := store.SavePlaybackState(t.Context(), PlaybackState{
						GatewayUserID: "u1", ItemID: id, ItemType: "Movie", IsFavorite: true,
						PlaybackPositionTicks: 1200, LastSeenAt: &seenAt,
					}); err != nil {
						t.Fatal(err)
					}
				}
				gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
				defer gateway.Close()
				resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby"+path, nil))
				defer resp.Body.Close()
				var body struct{ Items []struct{ ID string } }
				decodeJSON(t, resp.Body, &body)
				if resp.StatusCode != http.StatusOK || len(body.Items) != 1 || body.Items[0].ID != "found" {
					t.Fatalf("response = %d %#v, want only the returned item", resp.StatusCode, body)
				}
				absent, err := store.FindPlaybackState(t.Context(), "u1", "absent")
				if err != nil || (absent.OrphanedAt != nil) != (test.total == 1) ||
					absent.LastSeenAt == nil || !absent.LastSeenAt.Equal(seenAt) {
					t.Fatalf("absent state = %#v, err = %v, want orphaned = %v", absent, err, test.total == 1)
				}
			})
		}
	}
}

func TestCatalogReadsRestoreRenamedPlaybackState(t *testing.T) {
	t.Parallel()
	movie := map[string]any{"Id": "movie", "Type": "Movie", "Name": "New title", "Path": "/library/backend-user/movie.mkv"}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/movie") {
			writeTestJSON(w, movie)
			return
		}
		writeTestJSON(w, map[string]any{"TotalRecordCount": 1, "Items": []any{movie}})
	}))
	defer backend.Close()

	for _, test := range []struct{ name, path string }{
		{"detail", "/Items/movie?api_key=gateway-token"},
		{"list", "/Users/gateway-user/Items?api_key=gateway-token"},
		{"unplayed", "/Users/gateway-user/Items?api_key=gateway-token&Filters=IsUnplayed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
			if err := store.SavePlaybackState(t.Context(), PlaybackState{
				GatewayUserID: "u1", ItemID: "movie", ItemType: "Movie", ItemName: "Old title", Played: true,
				PlayCount: 2, Fingerprint: "type=Movie|name=Old title", OrphanedAt: &orphanedAt,
			}); err != nil {
				t.Fatal(err)
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby"+test.path, nil))
			defer resp.Body.Close()
			var body map[string]any
			decodeJSON(t, resp.Body, &body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if test.name == "unplayed" {
				if len(extractItems(body)) != 0 || body["TotalRecordCount"] != float64(0) {
					t.Errorf("unplayed list includes a recovered watched movie: %#v", body)
				}
			} else {
				items := selectBaseItems(body)
				if len(items) != 1 {
					t.Fatalf("items = %#v, want one movie", items)
				}
				data, _ := mapField(items[0], "UserData")
				if data["Played"] != true || data["PlayCount"] != float64(2) {
					t.Errorf("UserData = %#v, want recovered watched state", data)
				}
			}
			state, err := store.FindPlaybackState(t.Context(), "u1", "movie")
			if err != nil || state.OrphanedAt != nil || state.ItemName != "New title" || state.Fingerprint != itemFingerprint(movie) {
				t.Errorf("persisted rename = %#v, err = %v", state, err)
			}
		})
	}
}

func TestNameOnlyPlaybackReportPreservesLegacyIdentity(t *testing.T) {
	t.Parallel()
	item := map[string]any{"Id": "episode", "Name": "New title", "Type": "Episode", "SeriesId": "show"}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, item)
	}))
	defer backend.Close()
	orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name       string
		orphanedAt *time.Time
	}{{"active", nil}, {"orphaned", &orphanedAt}} {
		t.Run(test.name, func(t *testing.T) {
			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			if err := store.SavePlaybackState(t.Context(), PlaybackState{
				GatewayUserID: "u1", ItemID: "episode", ItemType: "Episode", ItemName: "Old title|seriesid=subtitle",
				Fingerprint: "type=Episode|name=Old title|seriesid=subtitle", OrphanedAt: test.orphanedAt,
			}); err != nil {
				t.Fatal(err)
			}
			gateway := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gateway.Close()
			resp := do(t, mustRequest(t, http.MethodPost, gateway.URL+"/emby/Sessions/Playing/Progress?api_key=gateway-token",
				strings.NewReader(`{"ItemId":"episode","Item":{"Name":"New title"},"PositionTicks":1200}`)))
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("progress status = %d, want 204", resp.StatusCode)
			}
			before, err := store.FindPlaybackState(t.Context(), "u1", "episode")
			if err != nil || (before.OrphanedAt == nil) != (test.orphanedAt == nil) {
				t.Fatalf("state after partial report = %#v, err = %v, want prior orphan status", before, err)
			}
			resp = do(t, mustRequest(t, http.MethodGet, gateway.URL+"/emby/Items/episode?api_key=gateway-token", nil))
			_ = resp.Body.Close()
			state, err := store.FindPlaybackState(t.Context(), "u1", "episode")
			if resp.StatusCode != http.StatusOK || err != nil || state.OrphanedAt != nil || state.SeriesID != "show" ||
				state.Fingerprint != itemFingerprint(item) || state.PlaybackPositionTicks != 1200 {
				t.Fatalf("detail status = %d, state = %#v, err = %v, want recovered metadata and position", resp.StatusCode, state, err)
			}
		})
	}
}

func TestResumeFindStoreOutageReturns500(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{
			map[string]any{"Id": "item-1", "Name": "Movie", "Type": "Movie", "UserData": map[string]any{}},
		}})
	}))
	defer backend.Close()

	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), findErr: ErrStoreUnavailable}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	_ = store.MemoryStore.SavePlaybackState(context.Background(), PlaybackState{
		GatewayUserID: "u1", SyntheticUserID: "gateway-user", ItemID: "item-1", PlaybackPositionTicks: 1200,
	})
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Items/Resume?api_key=gateway-token", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("resume status = %d body=%s, want 500", resp.StatusCode, body)
	}
}

func TestPersonalFilterFindStoreOutageReturns500(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{
			map[string]any{"Id": "fav-1", "Name": "Favorite", "Type": "Movie", "UserData": map[string]any{}},
		}, "TotalRecordCount": 1})
	}))
	defer backend.Close()

	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), findErr: ErrStoreUnavailable}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	_ = store.MemoryStore.SavePlaybackState(context.Background(), PlaybackState{
		GatewayUserID: "u1", SyntheticUserID: "gateway-user", ItemID: "fav-1", IsFavorite: true, ItemType: "Movie",
	})
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token&Filters=IsFavorite", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("personal filter status = %d body=%s, want 500 not 502", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "backend unavailable") {
		t.Fatalf("store outage should not report backend unavailable: %s", body)
	}
}

func TestSavePlaybackResolutionFailureFailsClosedOnResume(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{
			map[string]any{"Id": "item-1", "Name": "Movie", "Type": "Movie", "UserData": map[string]any{}},
		}, "TotalRecordCount": 1})
	}))
	defer backend.Close()

	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), resolutionErr: errors.New("resolution write failed")}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	_ = store.MemoryStore.SavePlaybackState(context.Background(), PlaybackState{
		GatewayUserID: "u1", SyntheticUserID: "gateway-user", ItemID: "item-1", PlaybackPositionTicks: 1200,
	})
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Items/Resume?api_key=gateway-token", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("resume status = %d body=%s, want 500 (fail closed, not partial success)", resp.StatusCode, body)
	}
	if store.resolutionCalls == 0 {
		t.Fatal("expected SavePlaybackResolution to be attempted")
	}
}

func TestSavePlaybackResolutionFailureFailsClosedOnPersonalFavorite(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"Items": []any{
			map[string]any{"Id": "fav-1", "Name": "Favorite", "Type": "Movie", "UserData": map[string]any{}},
		}, "TotalRecordCount": 1})
	}))
	defer backend.Close()

	store := &faultInjectPlaybackStore{MemoryStore: NewMemoryStore(), resolutionErr: errors.New("resolution write failed")}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	_ = store.MemoryStore.SavePlaybackState(context.Background(), PlaybackState{
		GatewayUserID: "u1", SyntheticUserID: "gateway-user", ItemID: "fav-1", IsFavorite: true, ItemType: "Movie",
	})
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	resp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Items?api_key=gateway-token&Filters=IsFavorite", nil))
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("personal favorite status = %d body=%s, want 500 (fail closed, not partial success)", resp.StatusCode, body)
	}
	if store.resolutionCalls == 0 {
		t.Fatal("expected SavePlaybackResolution to be attempted")
	}
	if strings.Contains(string(body), "backend unavailable") {
		t.Fatalf("store resolution failure should not report backend unavailable: %s", body)
	}
}

func TestPlaybackReportPartialItemKeepsFullFingerprint(t *testing.T) {
	store := NewMemoryStore()
	store.Sessions[HashToken("gateway-token")] = testSession()
	const full = "type=Episode|name=Pilot|seriesid=series-1"
	orphanedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	if err := store.SavePlaybackState(context.Background(), PlaybackState{GatewayUserID: "u1", ItemID: "item-1", ItemName: "Pilot", ItemType: "Episode", SeriesID: "series-1", Fingerprint: full, OrphanedAt: &orphanedAt}); err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
	defer gw.Close()

	report := func(body string) *PlaybackState {
		t.Helper()
		req := mustRequest(t, http.MethodPost, gw.URL+"/emby/Sessions/Playing/Progress?api_key=gateway-token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, req)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", resp.StatusCode)
		}
		state, err := store.FindPlaybackState(context.Background(), "u1", "item-1")
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	state := report(`{"ItemId":"item-1","PositionTicks":100,"Item":{"Id":"item-1","Name":"Pilot (Director's Cut)"}}`)
	wantFingerprint := itemFingerprint(map[string]any{"Type": "Episode", "SeriesId": "series-1"})
	if state.Fingerprint != wantFingerprint || state.OrphanedAt == nil {
		t.Fatalf("partial report downgraded fingerprint to %q", state.Fingerprint)
	}
	if state.ItemName != "Pilot (Director's Cut)" || state.PlaybackPositionTicks != 100 {
		t.Fatalf("partial report fields not applied: %#v", state)
	}

	state = report(`{"ItemId":"item-1","PositionTicks":200,"Item":{"Id":"item-1","Type":"Episode","Name":"Pilot (Director's Cut)","SeriesId":"series-1"}}`)
	if state.OrphanedAt != nil || state.PlaybackPositionTicks != 200 || !strings.HasPrefix(state.Fingerprint, "v1:") {
		t.Fatalf("compatible report did not repair the legacy state: %#v", state)
	}

	state = report(`{"ItemId":"item-1","PositionTicks":300,"Item":{"Id":"item-1","Type":"Episode","SeriesId":"series-2"}}`)
	if state.OrphanedAt != nil || state.SeriesID != "series-1" || state.PlaybackPositionTicks != 200 {
		t.Fatalf("conflicting report changed the existing state: %#v", state)
	}
}
