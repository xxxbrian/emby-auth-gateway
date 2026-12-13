package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/embyweb"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"

	"github.com/pocketbase/pocketbase/core"
)

type personalDataUser struct{ id, syntheticID, token string }

type personalDataHarness struct {
	app     core.App
	handler http.Handler
}

func newPersonalDataHarness(t *testing.T, extraFixtures map[string]string) *personalDataHarness {
	t.Helper()
	return newPersonalDataHarnessWithUpstream(t, newFixtureUpstream(t, extraFixtures))
}

func newTestAppWithUpstream(t *testing.T, upstreamHandler http.Handler) (core.App, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)
	app := newTestApp(t)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	now := time.Now().UTC()
	src := fixtureRecord(t, app, "upstream_sources", map[string]any{
		"key": "default", "server_id": "server-capture", "server_name": "Synthetic Emby", "server_version": "4.9.5.0",
		"backend_username": "backend", "backend_password": "backend-password", "backend_user_id": "backend-user",
		"backend_token": "backend-token", "token_updated_at": now, "last_login_at": now, "auth_generation_id": "gen-1",
		"backend_user_agent": "emby-auth-gateway-test", "backend_authorization_client": "EmbyAuthGateway",
		"backend_authorization_device": "Test", "backend_authorization_device_id": "device-backend", "backend_authorization_version": "1.0",
	})
	saveFixtureRecord(t, app, src)
	saveFixtureRecord(t, app, fixtureRecord(t, app, "upstream_endpoints", map[string]any{
		"source": src.Id, "key": "primary", "base_url": upstream.URL + "/emby", "enabled": true, "is_default": true,
	}))
	return app, upstream
}

func newPersonalDataHarnessWithUpstream(t *testing.T, upstreamHandler http.Handler) *personalDataHarness {
	t.Helper()
	app, upstream := newTestAppWithUpstream(t, upstreamHandler)
	store := pbstore.New(app)
	t.Cleanup(func() { store.CloseAudits(context.Background()) })
	gw := gateway.NewServer(gateway.Config{GatewayBasePath: fixedGatewayBasePath, GatewayServerID: "gateway-test", HTTPClient: upstream.Client()}, store)
	r := newTestRouter(t, app, false)
	mountGatewayRoutes(r, http.NotFoundHandler(), gw, false)
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatalf("BuildMux: %v", err)
	}
	return &personalDataHarness{app: app, handler: embyweb.GuardHandler(mux)}
}

func (h *personalDataHarness) loginUser(t *testing.T, username, syntheticID string) personalDataUser {
	t.Helper()
	uid := createTestUserWithName(t, h.app, username, syntheticID)
	req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"`+username+`","Pw":"test-pass"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", `Emby Client="emby", Device="Test", DeviceId="dev-`+username+`", Version="1.0"`)
	rr := httptest.NewRecorder()
	h.handler.ServeHTTP(rr, req)
	var auth struct{ AccessToken string }
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &auth) != nil || auth.AccessToken == "" {
		t.Fatalf("authenticate %s: status=%d body=%s", username, rr.Code, rr.Body.String())
	}
	return personalDataUser{id: uid, syntheticID: syntheticID, token: auth.AccessToken}
}

func (h *personalDataHarness) do(t *testing.T, user personalDataUser, method, target, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Emby-Token", user.token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.handler.ServeHTTP(rr, req)
	if rr.Code != want {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, target, rr.Code, want, rr.Body.String())
	}
	return rr.Body.Bytes()
}

func loadEmbyFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "gateway", "testdata", "emby", name))
	if err != nil {
		t.Fatalf("read emby fixture %s: %v", name, err)
	}
	return data
}

func newFixtureUpstream(t *testing.T, extraFixtures map[string]string) http.Handler {
	t.Helper()
	raw := loadEmbyFixture(t, "items_query.json")
	var doc struct{ Items []map[string]any }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode items_query.json: %v", err)
	}
	byID, extras := map[string]map[string]any{}, map[string][]byte{}
	for _, item := range doc.Items {
		if id, _ := item["Id"].(string); id != "" {
			byID[id] = item
		}
	}
	for route, name := range extraFixtures {
		extras[route] = loadEmbyFixture(t, name)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if body, ok := extras[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		const itemsPrefix = "/emby/Users/backend-user/Items"
		if r.URL.Path == itemsPrefix {
			query := r.URL.Query()
			if parentID := query.Get("ParentId"); parentID != "" && query.Get("Recursive") == "true" &&
				query.Get("IncludeItemTypes") == "Episode" && query.Get("Limit") == "0" {
				total := 0
				for _, item := range doc.Items {
					if item["Type"] == "Episode" && (item["SeriesId"] == parentID || item["SeasonId"] == parentID) {
						total++
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": total})
				return
			}
			if ids := strings.TrimSpace(query.Get("Ids")); ids != "" {
				filtered := make([]map[string]any, 0)
				for _, id := range strings.Split(ids, ",") {
					if item := byID[strings.TrimSpace(id)]; item != nil {
						filtered = append(filtered, item)
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": filtered, "TotalRecordCount": len(filtered)})
				return
			}
			_, _ = w.Write(raw)
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, itemsPrefix+"/"); ok && !strings.Contains(id, "/") && byID[id] != nil {
			item := byID[id]
			if item["Type"] == "Series" || item["Type"] == "Season" {
				item = maps.Clone(item)
				delete(item, "RecursiveItemCount")
				delete(item, "ChildCount")
			}
			_ = json.NewEncoder(w).Encode(item)
			return
		}
		http.NotFound(w, r)
	})
}

func itemUserData(t *testing.T, payload []byte, id string) map[string]any {
	t.Helper()
	var doc struct{ Items []map[string]any }
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("decode item list: %v body=%s", err, string(payload))
	}
	for _, item := range doc.Items {
		if item["Id"] == id {
			ud, _ := item["UserData"].(map[string]any)
			return ud
		}
	}
	t.Fatalf("item %q not found in %s", id, string(payload))
	return nil
}

func TestGatewayPersonalDataWithPBStore(t *testing.T) {
	t.Parallel()
	t.Run("nullable_rating_resume_resolution_and_display_preferences", func(t *testing.T) {
		t.Parallel()
		h := newPersonalDataHarness(t, nil)
		alice, bob := h.loginUser(t, "alice", "syn-alice"), h.loginUser(t, "bob", "syn-bob")
		store := pbstore.New(h.app)

		// Partial progress lacks metadata; Resume enriches the SQLite row via pbstore.SavePlaybackResolution.
		h.do(t, alice, http.MethodPost, "/emby/Sessions/Playing/Progress", `{"ItemId":"9","PositionTicks":40000000}`, http.StatusNoContent)
		if before, err := store.FindPlaybackState(t.Context(), alice.id, "9"); err != nil || before.ItemName != "" ||
			before.RunTimeTicks != 0 || before.LastSeenAt != nil {
			t.Fatalf("state before Resume = %+v, err = %v, want unresolved metadata", before, err)
		}
		resumePath := "/emby/Users/" + alice.syntheticID + "/Items/Resume"
		h.do(t, alice, http.MethodGet, resumePath, "", http.StatusOK)
		if after, err := store.FindPlaybackState(t.Context(), alice.id, "9"); err != nil || after.ItemName != "Synthetic Movie" ||
			after.RunTimeTicks != 100000000 || after.LastSeenAt == nil {
			t.Fatalf("state after Resume = %+v, err = %v, want Synthetic Movie, runtime 100000000 and last_seen_at", after, err)
		}

		// Explicit dislike and favorite must survive a subsequent Resume resolution write.
		h.do(t, alice, http.MethodPost, "/emby/Users/"+alice.syntheticID+"/Items/9/Rating?Likes=false", "", http.StatusOK)
		h.do(t, alice, http.MethodPost, "/emby/Users/"+alice.syntheticID+"/FavoriteItems/9", "", http.StatusOK)
		if ud := itemUserData(t, h.do(t, alice, http.MethodGet, resumePath, "", http.StatusOK), "9"); ud["Played"] != false || ud["IsFavorite"] != true || ud["Likes"] != false || ud["PlaybackPositionTicks"] != float64(40000000) {
			t.Fatalf("alice resume UserData = %#v", ud)
		}
		if saved, err := store.FindPlaybackState(t.Context(), alice.id, "9"); err != nil || saved.Likes == nil || *saved.Likes {
			t.Fatalf("persisted rating after Resume = %+v, err = %v, want explicit dislike", saved, err)
		}

		bobUD := itemUserData(t, h.do(t, bob, http.MethodGet, "/emby/Users/"+bob.syntheticID+"/Items", "", http.StatusOK), "9")
		if _, hasLikes := bobUD["Likes"]; hasLikes || bobUD["Played"] != false || bobUD["IsFavorite"] != false || bobUD["PlaybackPositionTicks"] != float64(0) {
			t.Fatalf("bob UserData leaked backend or alice state: %#v", bobUD)
		}
		h.do(t, alice, http.MethodDelete, "/emby/Users/"+alice.syntheticID+"/Items/9/Rating", "", http.StatusOK)
		aliceUD := itemUserData(t, h.do(t, alice, http.MethodGet, "/emby/Users/"+alice.syntheticID+"/Items", "", http.StatusOK), "9")
		if _, hasLikes := aliceUD["Likes"]; hasLikes {
			t.Fatalf("cleared rating still exposed Likes: %#v", aliceUD)
		}

		// DisplayPreferences round-trip using the sanitized fixture stays isolated by user and client.
		pref := strings.TrimSpace(string(loadEmbyFixture(t, "display_preferences.json")))
		h.do(t, alice, http.MethodPost, "/emby/DisplayPreferences/usersettings?Client=emby", pref, http.StatusOK)
		if got := strings.TrimSpace(string(h.do(t, alice, http.MethodGet, "/emby/DisplayPreferences/usersettings?Client=emby", "", http.StatusOK))); got != pref {
			t.Fatalf("alice display preference = %s, want %s", got, pref)
		}
		if got := strings.TrimSpace(string(h.do(t, bob, http.MethodGet, "/emby/DisplayPreferences/usersettings?Client=emby", "", http.StatusOK))); got != "{}" {
			t.Fatalf("bob display preference = %s, want {}", got)
		}
		if got := strings.TrimSpace(string(h.do(t, alice, http.MethodGet, "/emby/DisplayPreferences/usersettings?Client=ios", "", http.StatusOK))); got != "{}" {
			t.Fatalf("alice ios preference = %s, want {}", got)
		}
	})

	t.Run("series_and_season_episode_totals", func(t *testing.T) {
		t.Parallel()
		h := newPersonalDataHarness(t, nil)
		user := h.loginUser(t, "alice", "syn-alice")
		userPath := "/emby/Users/" + user.syntheticID
		for _, id := range []string{"16", "18"} {
			h.do(t, user, http.MethodDelete, userPath+"/PlayedItems/"+id, "", http.StatusOK)
		}
		totals := []struct {
			id   string
			want int
		}{{"13", 3}, {"14", 2}, {"15", 1}}
		for _, total := range totals {
			var detail struct {
				UserData struct{ UnplayedItemCount int }
			}
			payload := h.do(t, user, http.MethodGet, userPath+"/Items/"+total.id, "", http.StatusOK)
			if err := json.Unmarshal(payload, &detail); err != nil || detail.UserData.UnplayedItemCount != total.want {
				t.Errorf("fallback episode total for %s = %d, err = %v, want %d", total.id, detail.UserData.UnplayedItemCount, err, total.want)
			}
		}
		payload := h.do(t, user, http.MethodGet, userPath+"/Items", "", http.StatusOK)
		for _, total := range totals {
			if got := itemUserData(t, payload, total.id)["UnplayedItemCount"]; got != float64(total.want) {
				t.Errorf("list episode total for %s = %v, want %d", total.id, got, total.want)
			}
		}
	})

	t.Run("captured_responses", func(t *testing.T) {
		t.Parallel()
		h := newPersonalDataHarness(t, map[string]string{
			"/emby/Shows/13/Episodes":               "shows_episodes.json",
			"/emby/Users/backend-user/Items/Latest": "items_latest.json",
			"/emby/Movies/Recommendations":          "movies_recommendations.json",
			"/emby/Sessions":                        "sessions.json",
		})
		user := h.loginUser(t, "alice", "syn-alice")
		userPath := "/emby/Users/" + user.syntheticID
		h.do(t, user, http.MethodPost, userPath+"/PlayedItems/16", "", http.StatusOK)
		h.do(t, user, http.MethodPost, userPath+"/PlayedItems/9", "", http.StatusOK)

		type item struct{ ID string }
		type itemList struct{ Items []item }
		var nextUp itemList
		payload := h.do(t, user, http.MethodGet, "/emby/Shows/NextUp?SeriesId=13&UserId="+user.syntheticID, "", http.StatusOK)
		if err := json.Unmarshal(payload, &nextUp); err != nil || len(nextUp.Items) != 1 || nextUp.Items[0].ID != "17" {
			t.Errorf("Next Up = %s, want episode 17", payload)
		}

		var latest []item
		payload = h.do(t, user, http.MethodGet, userPath+"/Items/Latest", "", http.StatusOK)
		if err := json.Unmarshal(payload, &latest); err != nil || len(latest) != 2 ||
			!slices.Contains(latest, item{ID: "10"}) || !slices.Contains(latest, item{ID: "13"}) {
			t.Errorf("Latest = %s, want sequel 10 and series 13", payload)
		}

		var recommendations []itemList
		payload = h.do(t, user, http.MethodGet, "/emby/Movies/Recommendations?UserId="+user.syntheticID, "", http.StatusOK)
		if err := json.Unmarshal(payload, &recommendations); err != nil || len(recommendations) != 1 || !slices.Contains(recommendations[0].Items, item{ID: "10"}) {
			t.Errorf("Recommendations = %s, want one group including movie 10", payload)
		}

		var sessions []struct {
			DeviceID       string
			NowPlayingItem item
		}
		payload = h.do(t, user, http.MethodGet, "/emby/Sessions", "", http.StatusOK)
		if err := json.Unmarshal(payload, &sessions); err != nil || len(sessions) != 1 ||
			sessions[0].DeviceID != "device-backend" || sessions[0].NowPlayingItem.ID != "9" {
			t.Errorf("Sessions = %s, want only device-backend playing movie 9", payload)
		}
	})

	t.Run("grouped_latest_played_filters", func(t *testing.T) {
		t.Parallel()
		h := newPersonalDataHarness(t, map[string]string{
			"/emby/Users/backend-user/Items/Latest": "items_latest.json",
		})
		user := h.loginUser(t, "alice", "syn-alice")
		userPath := "/emby/Users/" + user.syntheticID
		for _, id := range []string{"16", "17", "18"} {
			h.do(t, user, http.MethodPost, userPath+"/PlayedItems/"+id, "", http.StatusOK)
		}

		for _, test := range []struct {
			name  string
			query string
			ids   []string
		}{
			{name: "played", query: "?isplayed=true", ids: []string{"13"}},
			{name: "unplayed", query: "?Filters=IsUnplayed", ids: []string{"10", "9"}},
			{name: "default", ids: []string{"10", "9", "13"}},
		} {
			t.Run(test.name, func(t *testing.T) {
				payload := h.do(t, user, http.MethodGet, userPath+"/Items/Latest"+test.query, "", http.StatusOK)
				var items []struct {
					ID       string
					UserData struct{ Played bool }
				}
				if err := json.Unmarshal(payload, &items); err != nil {
					t.Fatal(err)
				}
				ids := make([]string, 0, len(items))
				for _, item := range items {
					ids = append(ids, item.ID)
					if item.UserData.Played != (item.ID == "13") {
						t.Errorf("Latest item %s Played = %t, want %t", item.ID, item.UserData.Played, item.ID == "13")
					}
				}
				if !slices.Equal(ids, test.ids) {
					t.Errorf("Latest item IDs = %v, want %v", ids, test.ids)
				}
			})
		}
	})
}

func TestGatewayPersonalReadCompatibilityWithPBStore(t *testing.T) {
	t.Parallel()
	const (
		itemsPath   = "/emby/Users/syn-alice/Items"
		backendPath = "/emby/Users/backend-user/Items"
		seasonsPath = "/emby/Shows/show/Seasons"
		show        = `{"Id":"show","Type":"Series","RecursiveItemCount":1}`
		episode     = `{"Id":"episode","Type":"Episode","SeriesId":"show","Name":"New title"}`
		movie       = `{"Id":"movie","Type":"Movie"}`
		fingerprint = "v1:seriesid=show&type=episode"
		minimal     = `{"Id":"season-minimal","Type":"Season","ChildCount":1,"Path":"/library/season-minimal"}`
		explicit    = `{"Id":"season-explicit","Type":"Season","SeriesId":"show","ChildCount":1}`
		other       = `{"Id":"other","Type":"Season","SeriesId":"other-show","ChildCount":1}`
	)
	for _, test := range []struct {
		name, target, upstream, ids, response, wantTitle, seasonID string
		favoriteSeasons                                            []string
		favoriteSeries, favoriteFingerprint                        string
		wantIDs                                                    []string
		wantTotal                                                  int
	}{
		{
			name: "scoped seasons", target: seasonsPath + "?IsFavorite=false", upstream: seasonsPath,
			response:        `{"Items":[{"Id":"season","Type":"Season","ChildCount":1},` + minimal + `,` + explicit + `,` + other + `,{"Id":"wrong-type","Type":"Movie"}],"TotalRecordCount":5}`,
			favoriteSeasons: []string{"season-minimal", "season-explicit"}, favoriteSeries: "old-show",
			favoriteFingerprint: "v1:path=2nREd139CQPOH0Z6qNPiGw&seriesid=old-show&type=season",
			wantIDs:             []string{"season", "season-minimal", "season-explicit"},
		},
		{
			name: "generic Ids require season scope evidence", target: seasonsPath + "?IsFavorite=true", upstream: backendPath,
			ids: "season-minimal,season-explicit,other", response: `{"Items":[` + minimal + `,` + explicit + `,` + other + `],"TotalRecordCount":3}`,
			favoriteSeasons: []string{"season-minimal", "season-explicit", "other"}, wantIDs: []string{"season-explicit"},
		},
		{
			name: "played container first", target: itemsPath + "?IsPlayed=true", upstream: backendPath, ids: "show,episode",
			response: `{"Items":[` + show + `,` + episode + `],"TotalRecordCount":2}`, wantTitle: "New title", wantIDs: []string{"show", "episode"},
		},
		{
			name: "played container first page", target: itemsPath + "?IsPlayed=true&Limit=1", upstream: backendPath, ids: "show,episode",
			response: `{"Items":[` + show + `,` + episode + `],"TotalRecordCount":2}`, wantTitle: "New title", wantIDs: []string{"show"}, wantTotal: 2,
		},
		{
			name: "unplayed container first", target: itemsPath + "?IsPlayed=false", upstream: backendPath,
			response: `{"Items":[` + show + `,` + episode + `],"TotalRecordCount":2}`, wantTitle: "New title",
		},
		{
			name: "episode repair after aggregate load", target: itemsPath + "?IsUnplayed=true", upstream: backendPath,
			response:  `{"Items":[{"Id":"other-show","Type":"Series","RecursiveItemCount":1},` + episode + `,` + show + `],"TotalRecordCount":3}`,
			wantTitle: "New title", wantIDs: []string{"other-show"},
		},
		{
			name: "off page title", target: itemsPath + "?IsPlayed=false&Limit=1", upstream: backendPath,
			response: `{"Items":[` + movie + `,` + show + `,` + episode + `],"TotalRecordCount":3}`, wantTitle: "Old title", wantIDs: []string{"movie"},
		},
		{
			name: "off page season change", target: itemsPath + "?IsPlayed=false&Limit=1", upstream: backendPath,
			response:  `{"Items":[` + movie + `,{"Id":"old-season","Type":"Season","ChildCount":1},{"Id":"new-season","Type":"Season","ChildCount":2},{"Id":"episode","Type":"Episode","SeriesId":"show","SeasonId":"new-season","Name":"New title"}],"TotalRecordCount":4}`,
			wantTitle: "Old title", seasonID: "old-season", wantIDs: []string{"movie"}, wantTotal: 3,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				ids, response := test.ids, test.response
				if test.name == "played container first page" && query.Get("EnableImages") != "false" {
					ids, response = "show", `{"Items":[`+show+`],"TotalRecordCount":1}`
				}
				if r.URL.Path != test.upstream || query.Get("Ids") != ids || query.Has("ParentId") {
					t.Errorf("upstream request = %q, want %s with Ids=%q", r.URL, test.upstream, ids)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			}))
			user := h.loginUser(t, "alice", "syn-alice")
			store := pbstore.New(h.app)
			for index, id := range test.favoriteSeasons {
				playedAt := time.Unix(1000-int64(index), 0).UTC()
				state := domain.PlaybackState{GatewayUserID: user.id, SyntheticUserID: user.syntheticID, ItemID: id,
					ItemType: "Season", SeriesID: test.favoriteSeries, Fingerprint: test.favoriteFingerprint,
					IsFavorite: true, LastPlayedDate: &playedAt}
				if _, err := store.UpdatePlaybackState(t.Context(), user.id, id, func(current *domain.PlaybackState) { *current = state }); err != nil {
					t.Fatal(err)
				}
			}
			if test.wantTitle != "" {
				playedAt := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
				showPlayedAt := playedAt.Add(time.Second)
				episodeState := domain.PlaybackState{
					GatewayUserID: user.id, SyntheticUserID: user.syntheticID, ItemID: "episode",
					ItemType: "Episode", SeriesID: "show", SeasonID: test.seasonID, ItemName: "Old title", Fingerprint: fingerprint,
					Played: true, IsFavorite: true, PlayCount: 2, LastPlayedDate: &playedAt,
				}
				if test.wantTitle == "New title" {
					episodeState.OrphanedAt, episodeState.Fingerprint = &playedAt, "type=Episode|name=Old title|seriesid=show"
				}
				for _, state := range []domain.PlaybackState{
					{GatewayUserID: user.id, SyntheticUserID: user.syntheticID, ItemID: "show", ItemType: "Series", LastPlayedDate: &showPlayedAt},
					episodeState,
				} {
					if _, err := store.UpdatePlaybackState(t.Context(), user.id, state.ItemID, func(current *domain.PlaybackState) { *current = state }); err != nil {
						t.Fatal(err)
					}
				}
			}
			payload := h.do(t, user, http.MethodGet, test.target, "", http.StatusOK)
			var page struct {
				Items            []struct{ ID string }
				TotalRecordCount int
			}
			if err := json.Unmarshal(payload, &page); err != nil {
				t.Fatal(err)
			}
			ids := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				ids = append(ids, item.ID)
			}
			wantTotal := max(len(test.wantIDs), test.wantTotal)
			if !slices.Equal(ids, test.wantIDs) || page.TotalRecordCount != wantTotal {
				t.Errorf("page = %v with total %d, want %v with total %d", ids, page.TotalRecordCount, test.wantIDs, wantTotal)
			}
			if test.favoriteSeries != "" && itemUserData(t, payload, "season-minimal")["IsFavorite"] != false {
				t.Error("season-minimal inherited a favorite from old-show")
			}
			if test.wantTitle != "" {
				state, err := store.FindPlaybackState(t.Context(), user.id, "episode")
				if err != nil || state.ItemName != test.wantTitle || state.OrphanedAt != nil || !state.Played || !state.IsFavorite ||
					state.PlayCount != 2 || state.Fingerprint != fingerprint || state.SeasonID != test.seasonID ||
					(state.LastSeenAt != nil) != (test.wantTitle == "New title") {
					t.Errorf("persisted episode = %+v, err = %v, want title %q with playback and identity preserved", state, err, test.wantTitle)
				}
			}
		})
	}
}
