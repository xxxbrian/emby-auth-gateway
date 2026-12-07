package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

var (
	_ Store = (*pbstore.Store)(nil)
	_ Store = (*MemoryStore)(nil)
)

type storeContractFixture struct {
	store          Store
	aliceID, bobID string
	seedUpstream   func(t *testing.T) string
	disableUser    func(t *testing.T, id string)
	addRouteRule   func(t *testing.T, r routepolicy.Rule)
}

func TestStoreContractParity(t *testing.T) {
	t.Parallel()
	for _, b := range []struct {
		name string
		open func(t *testing.T) storeContractFixture
	}{{"memory", newMemoryStoreContractFixture}, {"pbstore", newPBStoreContractFixture}} {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			runStoreContractSuite(t, b.open)
		})
	}
}

func newMemoryStoreContractFixture(t *testing.T) storeContractFixture {
	t.Helper()
	s := NewMemoryStore()
	s.Users["alice"] = MemoryUser{GatewayUser: domain.GatewayUser{ID: "alice", Username: "alice", SyntheticUserID: "syn-alice", Enabled: true, AuthFingerprint: "fp-alice"}, Password: "test-pass"}
	s.Users["bob"] = MemoryUser{GatewayUser: domain.GatewayUser{ID: "bob", Username: "bob", SyntheticUserID: "syn-bob", Enabled: true, AuthFingerprint: "fp-bob"}, Password: "test-pass"}
	return storeContractFixture{
		store: s, aliceID: "alice", bobID: "bob",
		seedUpstream: func(*testing.T) string {
			source := validMemoryUpstreamSource()
			source.ServerName, source.ServerVersion = "old name", "old version"
			s.UpstreamSources[source.ID] = source
			s.UpstreamEndpoints["active"] = domain.UpstreamEndpoint{ID: "active", SourceID: "source", Key: "primary", BaseURL: "https://emby.example", Enabled: true, Default: true}
			s.UpstreamEndpoints["inactive"] = domain.UpstreamEndpoint{ID: "inactive", SourceID: "source", Key: "backup", BaseURL: "http://backup.example/base", Enabled: false}
			return source.ID
		},
		disableUser: func(t *testing.T, id string) {
			u := s.Users[id]
			u.Enabled = false
			s.Users[id] = u
		},
		addRouteRule: func(t *testing.T, r routepolicy.Rule) {
			s.RouteRules = append(s.RouteRules, r)
		},
	}
}

func newPBStoreContractFixture(t *testing.T) storeContractFixture {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{DataDir: t.TempDir(), EncryptionEnv: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatal(err)
	}
	saveRec := func(colName string, fields map[string]any, password string) *core.Record {
		t.Helper()
		col, err := app.FindCollectionByNameOrId(colName)
		if err != nil {
			t.Fatal(err)
		}
		rec := core.NewRecord(col)
		for k, v := range fields {
			rec.Set(k, v)
		}
		if password != "" {
			rec.SetPassword(password)
		}
		if err := app.Save(rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	alice := saveRec("users", map[string]any{"username": "alice", "email": "alice@example.test", "synthetic_user_id": "syn-alice", "enabled": true}, "test-pass").Id
	bob := saveRec("users", map[string]any{"username": "bob", "email": "bob@example.test", "synthetic_user_id": "syn-bob", "enabled": true}, "test-pass").Id
	s := pbstore.New(app)
	t.Cleanup(func() { _ = s.CloseAudits(context.Background()) })
	return storeContractFixture{
		store: s, aliceID: alice, bobID: bob,
		seedUpstream: func(t *testing.T) string {
			src := saveRec("upstream_sources", map[string]any{
				"key": "default", "server_id": "server", "server_name": "old name", "server_version": "old version",
				"backend_username": "backend", "backend_password": "password", "backend_user_agent": "agent",
				"backend_authorization_client": "client", "backend_authorization_device": "device",
				"backend_authorization_device_id": "device-id", "backend_authorization_version": "1.0",
			}, "")
			saveRec("upstream_endpoints", map[string]any{"source": src.Id, "key": "primary", "base_url": "https://emby.example", "enabled": true, "is_default": true}, "")
			saveRec("upstream_endpoints", map[string]any{"source": src.Id, "key": "backup", "base_url": "http://backup.example/base", "enabled": false, "is_default": false}, "")
			return src.Id
		},
		disableUser: func(t *testing.T, id string) {
			rec, err := app.FindRecordById("users", id)
			if err != nil {
				t.Fatal(err)
			}
			rec.Set("enabled", false)
			if err := app.Save(rec); err != nil {
				t.Fatal(err)
			}
		},
		addRouteRule: func(t *testing.T, r routepolicy.Rule) {
			saveRec("route_rules", map[string]any{"method": r.Method, "path": r.Path, "transport": r.Transport, "target": r.Target, "priority": r.Priority, "enabled": r.Enabled, "reason": r.Reason}, "")
		},
	}
}

func runStoreContractSuite(t *testing.T, open func(t *testing.T) storeContractFixture) {
	t.Run("personal_nullable_isolation_and_prefs", func(t *testing.T) {
		f, ctx := open(t), t.Context()
		dislike, zeroPct := false, 0.0
		playedAt := time.Date(2026, 7, 17, 12, 30, 0, 123000000, time.UTC)
		seenAt := playedAt.Add(time.Minute)
		if _, err := f.store.UpdatePlaybackState(ctx, f.aliceID, "null-1", func(s *domain.PlaybackState) {
			s.SyntheticUserID, s.PlaybackPositionTicks = "syn-alice", 40000000
			s.PlayedPercentage, s.LastPlayedDate, s.Likes, s.LastSeenAt = &zeroPct, &playedAt, &dislike, &seenAt
		}); err != nil {
			t.Fatal(err)
		}
		got, err := f.store.FindPlaybackState(ctx, f.aliceID, "null-1")
		if err != nil || got.Likes == nil || *got.Likes || got.PlayedPercentage == nil || *got.PlayedPercentage != 0 ||
			got.LastPlayedDate == nil || !got.LastPlayedDate.Equal(playedAt) || got.LastSeenAt == nil || !got.LastSeenAt.Equal(seenAt) {
			t.Fatalf("saved nullable = %+v, err=%v", got, err)
		}
		*got.PlayedPercentage = 99
		if check, err := f.store.FindPlaybackState(ctx, f.aliceID, "null-1"); err != nil || check.PlayedPercentage == nil || *check.PlayedPercentage != 0 {
			t.Fatalf("pointer mutation leaked: %+v, err=%v", check, err)
		}
		if _, err := f.store.UpdatePlaybackState(ctx, f.aliceID, "null-1", func(s *domain.PlaybackState) {
			s.PlaybackPositionTicks, s.PlayedPercentage, s.LastPlayedDate, s.Likes, s.LastSeenAt = 0, nil, nil, nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if cleared, err := f.store.FindPlaybackState(ctx, f.aliceID, "null-1"); err != nil || cleared.Likes != nil || cleared.PlayedPercentage != nil || cleared.LastPlayedDate != nil || cleared.LastSeenAt != nil {
			t.Fatalf("cleared nullable = %+v, err=%v", cleared, err)
		}
		if _, err := f.store.FindPlaybackState(ctx, f.bobID, "null-1"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("bob find err = %v", err)
		}
		if byID, err := f.store.ListPlaybackStatesByItemIDs(ctx, f.bobID, []string{"null-1"}); err != nil || len(byID) != 0 {
			t.Fatalf("bob batch = %+v, err=%v", byID, err)
		}
		if _, err := f.store.FindDisplayPreference(ctx, f.aliceID, "usersettings", "emby"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing pref err = %v", err)
		}
		for _, pref := range []domain.DisplayPreference{
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "emby", PayloadJSON: `{"a":1}`},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "emby", PayloadJSON: `{"a":2}`},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", PreferenceID: "usersettings", Client: "", PayloadJSON: `{"a":0}`},
		} {
			if err := f.store.SaveDisplayPreference(ctx, pref); err != nil {
				t.Fatal(err)
			}
		}
		if p, err := f.store.FindDisplayPreference(ctx, f.aliceID, "usersettings", "emby"); err != nil || p.PayloadJSON != `{"a":2}` {
			t.Fatalf("emby pref = %+v, err=%v", p, err)
		}
		if p, err := f.store.FindDisplayPreference(ctx, f.aliceID, "usersettings", ""); err != nil || p.PayloadJSON != `{"a":0}` {
			t.Fatalf("empty pref = %+v, err=%v", p, err)
		}
		if _, err := f.store.FindDisplayPreference(ctx, f.bobID, "usersettings", "emby"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("bob pref err = %v", err)
		}
	})

	t.Run("playback_filter_order_aggregates_and_writes", func(t *testing.T) {
		f, ctx := open(t), t.Context()
		t1 := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)
		t2, t3 := t1.Add(time.Minute), t1.Add(2*time.Minute)
		ids := map[string]string{}
		for _, seed := range []domain.PlaybackState{
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "legacy", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 10, LastPlayedDate: &t1, UpdatedAt: t1},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "hidden", ItemType: "EPISODE", SeriesID: "s1", SeasonID: "se1", PlaybackPositionTicks: 20, HideFromResume: true, UpdatedAt: t2},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "orphan", ItemType: "Episode", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 30, OrphanedAt: &t1, LastPlayedDate: &t3, UpdatedAt: t1},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "container", ItemType: "sErIeS", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 40, LastPlayedDate: &t3, UpdatedAt: t3},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "container-only", ItemType: "Series", SeriesID: "s-only", Played: true, UpdatedAt: t1},
			{GatewayUserID: f.aliceID, SyntheticUserID: "syn-alice", ItemID: "unscoped", ItemType: "Episode", Played: true, UpdatedAt: t1.Add(-time.Minute)},
			{GatewayUserID: f.bobID, SyntheticUserID: "syn-bob", ItemID: "bob-ep", ItemType: "Episode", SeriesID: "s1", SeasonID: "se1", Played: true, IsFavorite: true, PlaybackPositionTicks: 50, UpdatedAt: t3},
		} {
			state, err := f.store.UpdatePlaybackState(ctx, seed.GatewayUserID, seed.ItemID, func(current *domain.PlaybackState) { *current = seed })
			if err != nil {
				t.Fatal(err)
			}
			ids[seed.ItemID] = state.ID
		}
		orphans := []string{"legacy", "orphan"}
		if ids["legacy"] < ids["orphan"] {
			slices.Reverse(orphans)
		}
		yes, no := true, false
		for _, tc := range []struct {
			name   string
			filter domain.PlaybackStateFilter
			want   []string
		}{
			{"scoped", domain.PlaybackStateFilter{SeriesID: "s1", SeasonID: "se1"}, []string{"container", "hidden", "legacy"}},
			{"resumable", domain.PlaybackStateFilter{Resumable: &yes, Played: &yes, Favorite: &yes, SeriesID: "s1", SeasonID: "se1"}, []string{"legacy"}},
			{"orphans", domain.PlaybackStateFilter{Resumable: &yes, IncludeOrphaned: true}, orphans},
			{"non_resumable", domain.PlaybackStateFilter{Resumable: &no, SeriesID: "s1", SeasonID: "se1"}, []string{"container", "hidden"}},
			{"containers", domain.PlaybackStateFilter{Played: &no, IncludeContainerCandidates: true, SeriesID: "s1"}, []string{"container", "hidden", "legacy"}},
			{"unscoped", domain.PlaybackStateFilter{Played: &yes, SeriesID: "s1", SeasonID: "se1", IncludeUnscoped: true}, []string{"container", "legacy", "unscoped"}},
		} {
			rows, err := f.store.ListPlaybackStates(ctx, f.aliceID, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(rows))
			for _, r := range rows {
				got = append(got, r.ItemID)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
			}
		}
		agg, err := f.store.ListPlaybackAggregates(ctx, f.aliceID, []string{"s1", "s-only", ""}, []string{"se1", "missing"})
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := agg.Series["s-only"]; exists {
			t.Fatalf("non-episode created aggregate: %+v", agg.Series["s-only"])
		}
		if s1 := agg.Series["s1"]; s1.KnownItemCount != 2 || s1.PlayedCount != 1 || s1.LastPlayedDate == nil || !s1.LastPlayedDate.Equal(t1) || s1.LastActivityDate == nil || !s1.LastActivityDate.Equal(t2) {
			t.Fatalf("s1 aggregate = %+v", s1)
		}
		boundedName := strings.Repeat("映", 255)
		longName := boundedName + "映"
		if err := f.store.UpdatePlaybackResolutions(ctx, f.aliceID, []string{"legacy", "missing-row"}, func(s *domain.PlaybackState) {
			s.ItemName, s.ItemType, s.Played, s.UpdatedAt = longName, "Episode", false, t3
		}); err != nil {
			t.Fatal(err)
		}
		if after, err := f.store.FindPlaybackState(ctx, f.aliceID, "legacy"); err != nil || after.ItemName != boundedName || !after.Played || !after.IsFavorite || !after.UpdatedAt.Equal(t1) {
			t.Fatalf("after resolution = %+v, err=%v", after, err)
		}
		if _, err := f.store.FindPlaybackState(ctx, f.aliceID, "missing-row"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("resolution created missing row: err=%v", err)
		}
		itemIDs := []string{"legacy", "hidden"}
		for _, batch := range []struct {
			name  string
			write func(context.Context, func(*domain.PlaybackState)) error
		}{
			{"resolve", func(ctx context.Context, resolve func(*domain.PlaybackState)) error {
				return f.store.UpdatePlaybackResolutions(ctx, f.aliceID, itemIDs, resolve)
			}},
			{"mark_played", func(ctx context.Context, resolve func(*domain.PlaybackState)) error {
				return f.store.SetEpisodesPlayed(ctx, f.aliceID, itemIDs, true, func(state *domain.PlaybackState) error {
					resolve(state)
					return nil
				})
			}},
		} {
			t.Run(batch.name+"_rolls_back_on_cancel", func(t *testing.T) {
				canceled, cancel := context.WithCancel(t.Context())
				defer cancel()
				err := batch.write(canceled, func(state *domain.PlaybackState) {
					state.ItemName = "canceled"
					if state.ItemID == "hidden" {
						cancel()
					}
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("batch error = %v, want context.Canceled", err)
				}
				for itemID, wantName := range map[string]string{"legacy": boundedName, "hidden": ""} {
					state, err := f.store.FindPlaybackState(t.Context(), f.aliceID, itemID)
					if err != nil || state == nil || state.ItemName != wantName || state.Played != (itemID == "legacy") {
						t.Fatalf("item %q after canceled batch = %+v, err=%v", itemID, state, err)
					}
				}
			})
		}
		if err := f.store.SetEpisodesPlayed(ctx, f.aliceID, []string{"hidden", "fresh-ep"}, true, func(s *domain.PlaybackState) error {
			s.SyntheticUserID, s.ItemType, s.ItemName = "syn-alice", "Episode", longName
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h, err := f.store.FindPlaybackState(ctx, f.aliceID, "hidden")
		if err != nil || !h.Played || !h.HideFromResume || h.PlayCount != 1 || h.ItemName != boundedName || h.PlayedPercentage == nil || *h.PlayedPercentage != 100 {
			t.Fatalf("SetEpisodesPlayed(true) = %+v, err=%v", h, err)
		}
		if err := f.store.SetEpisodesPlayed(ctx, f.aliceID, []string{"hidden"}, false, func(s *domain.PlaybackState) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if h2, err := f.store.FindPlaybackState(ctx, f.aliceID, "hidden"); err != nil || h2.Played || h2.PlayedPercentage != nil || h2.LastPlayedDate == nil || !h2.LastPlayedDate.Equal(*h.LastPlayedDate) {
			t.Fatalf("SetEpisodesPlayed(false) = %+v, err=%v", h2, err)
		}
		if err := f.store.SaveItemChildCounts(ctx, []domain.ItemChildCount{
			{ItemID: strings.Repeat("a", 81), ChildCount: 1}, {ItemID: "show-1", ChildCount: 10},
			{ItemID: "", ChildCount: 1}, {ItemID: "bad", ChildCount: 0}, {ItemID: "show-1", ChildCount: 15},
		}); err == nil {
			t.Fatal("overlong item_id SaveItemChildCounts returned nil")
		}
		if counts, err := f.store.ListItemChildCounts(ctx, []string{"show-1", "bad"}); err != nil || len(counts) != 1 || counts["show-1"].ChildCount != 15 {
			t.Fatalf("child counts = %+v, err=%v", counts, err)
		}
	})

	t.Run("upstream_auth_sessions_and_routes", func(t *testing.T) {
		f, ctx := open(t), t.Context()
		if _, err := f.store.LoadDefaultUpstreamRuntime(ctx); !errors.Is(err, domain.ErrUpstreamNotFound) {
			t.Fatalf("empty runtime err = %v", err)
		}
		sourceID := f.seedUpstream(t)
		rt, err := f.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil || rt.Source.ID != sourceID || rt.Source.AuthGenerationID != "" {
			t.Fatalf("runtime = %+v, err=%v", rt, err)
		}
		defaultEndpoint, err := rt.DefaultEndpoint()
		if err != nil || defaultEndpoint.Key != "primary" {
			t.Fatalf("default endpoint = %+v, err=%v", defaultEndpoint, err)
		}
		at := time.Date(2026, 7, 17, 12, 0, 0, 123000000, time.UTC)
		if err := f.store.RecordUpstreamAuthFailure(ctx, nil, at, "fail"); !errors.Is(err, domain.ErrBadRequest) {
			t.Fatalf("nil expected err = %v", err)
		}
		if err := f.store.RecordUpstreamAuthFailure(ctx, rt, at, "status 401"); err != nil {
			t.Fatal(err)
		}
		if err := f.store.RecordUpstreamAuthFailure(ctx, rt, at.Add(-time.Millisecond), "stale"); !errors.Is(err, domain.ErrUpstreamAuthConflict) {
			t.Fatalf("stale failure err = %v", err)
		}
		authenticatedAt := at.Add(time.Minute).In(time.FixedZone("offset", 3600))
		results := make(chan error, 2)
		for _, gen := range []string{"gen-a", "gen-b"} {
			go func() {
				results <- f.store.CompareAndSwapUpstreamAuth(ctx, domain.UpstreamAuthUpdate{
					SourceID: sourceID, GenerationID: gen, DeviceID: "dev-2", BackendUserID: "bu", BackendToken: "tok", AuthenticatedAt: authenticatedAt,
				})
			}()
		}
		first, second := <-results, <-results
		if first == nil {
			first, second = second, first
		}
		if !errors.Is(first, domain.ErrUpstreamAuthConflict) || second != nil {
			t.Fatalf("CAS results = (%v, %v), want one success and one conflict", first, second)
		}
		if err := f.store.UpdateUpstreamServerInfo(ctx, domain.UpstreamServerInfoUpdate{SourceID: sourceID, ServerID: "server", ServerName: "new name", CheckedAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpdateUpstreamServerInfo(ctx, domain.UpstreamServerInfoUpdate{SourceID: sourceID, ServerID: "other", CheckedAt: at}); !errors.Is(err, domain.ErrUpstreamServerInfoConflict) {
			t.Fatalf("mismatch err = %v", err)
		}
		updated, err := f.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			t.Fatal(err)
		}
		source := updated.Source
		if (source.AuthGenerationID != "gen-a" && source.AuthGenerationID != "gen-b") ||
			source.ClientIdentity.DeviceID != "dev-2" || source.BackendToken != "tok" ||
			source.TokenUpdatedAt == nil || !source.TokenUpdatedAt.Equal(authenticatedAt) || source.LastLoginError != "" ||
			source.ServerName != "new name" || source.ServerVersion != "old version" {
			t.Fatalf("updated source = %+v", source)
		}
		if backup := updated.Endpoints.ByKey("backup"); backup == nil || backup.BaseURL != "http://backup.example/base" {
			t.Fatalf("updated backup = %+v", backup)
		}
		user, err := f.store.AuthenticateGatewayUser(ctx, "alice", "test-pass")
		if err != nil || user.ID != f.aliceID {
			t.Fatalf("auth = %+v, err=%v", user, err)
		}
		if _, err := f.store.AuthenticateGatewayUser(ctx, "alice", "wrong"); !errors.Is(err, domain.ErrInvalidCredentials) {
			t.Fatalf("bad password err = %v", err)
		}
		tokenHash := HashToken("contract-token")
		if err := f.store.SaveSession(ctx, &domain.Session{
			GatewayTokenHash: tokenHash, GatewayUserID: f.aliceID, GatewayUsername: "alice",
			SyntheticUserID: "syn-alice", ExpiresAt: time.Now().UTC().Add(time.Hour),
		}, user.AuthFingerprint); err != nil {
			t.Fatal(err)
		}
		if err := f.store.RevokeSession(ctx, tokenHash); err != nil {
			t.Fatal(err)
		}
		if s, err := f.store.FindSessionByTokenHash(ctx, tokenHash); err != nil || s.RevokedAt == nil {
			t.Fatalf("revoked session = %+v, err=%v", s, err)
		}
		if err := f.store.RevokeSession(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing revoke err = %v", err)
		}
		f.disableUser(t, f.aliceID)
		if public, err := f.store.ListPublicUsers(ctx); err != nil || len(public) != 1 || public[0].Username != "bob" {
			t.Fatalf("ListPublicUsers = %+v, err=%v", public, err)
		}
		if s, err := f.store.FindSessionByTokenHash(ctx, tokenHash); s != nil || !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("disabled session = (%+v, %v)", s, err)
		}
		if exists, err := f.store.SessionTokenExists(ctx, tokenHash); err != nil || !exists {
			t.Fatalf("disabled SessionTokenExists = (%v, %v)", exists, err)
		}
		f.addRouteRule(t, routepolicy.Rule{Path: "/low", Target: "a", Priority: 1, Enabled: true})
		f.addRouteRule(t, routepolicy.Rule{Path: "/off", Target: "b", Priority: 99, Enabled: false})
		f.addRouteRule(t, routepolicy.Rule{Path: "/high", Target: "c", Priority: 50, Enabled: true})
		if rules, err := f.store.ListRouteRules(ctx); err != nil || len(rules) != 2 || rules[0].Path != "/high" || rules[1].Path != "/low" {
			t.Fatalf("ListRouteRules = %+v, err=%v", rules, err)
		}
	})
}
