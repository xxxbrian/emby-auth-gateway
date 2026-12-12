package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
)

func seedPersonalState(t *testing.T, store *pbstore.Store, user personalDataUser, state domain.PlaybackState) {
	t.Helper()
	state.GatewayUserID, state.SyntheticUserID = user.id, user.syntheticID
	if _, err := store.UpdatePlaybackState(t.Context(), user.id, state.ItemID, func(current *domain.PlaybackState) { *current = state }); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayPersonalPageBatchesOverlayWithPBStore(t *testing.T) {
	t.Parallel()
	items := []map[string]any{
		{"Id": "stable", "Name": "Stable", "Type": "Series", "RecursiveItemCount": 3},
		{"Id": "changed", "Name": "Changed", "Type": "Series", "RecursiveItemCount": 3},
		{"Id": "unseen", "Type": "Series", "UserData": map[string]any{"Played": true}},
	}
	for index := range 6 {
		items = append(items, map[string]any{"Id": "show-" + strconv.Itoa(index), "Type": "Series"})
	}
	var lookups atomic.Int32
	h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if parent := query.Get("ParentId"); parent != "" {
			lookups.Add(1)
			if parent == "unseen" {
				t.Error("requested an episode count for the unseen series")
			}
			_, _ = fmt.Fprint(w, `{"Items":[],"TotalRecordCount":4}`)
			return
		}
		limit, err := strconv.Atoi(query.Get("Limit"))
		if !strings.HasSuffix(r.URL.Path, "/Items/Latest") || err != nil || limit < 1 {
			t.Errorf("unexpected upstream request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		if query.Has("SeedCounts") {
			_ = json.NewEncoder(w).Encode([]map[string]any{items[0], {"Id": "changed", "Type": "Series", "RecursiveItemCount": 2}})
			return
		}
		_ = json.NewEncoder(w).Encode(items[:min(limit, len(items))])
	}))
	user := h.loginUser(t, "alice", "syn-alice")
	h.do(t, user, http.MethodGet, "/emby/Users/syn-alice/Items/Latest?IsPlayed=false&Limit=2&SeedCounts=1", "", http.StatusOK)
	store := pbstore.New(h.app)
	seenAt := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, state := range []domain.PlaybackState{
		{ItemID: "stable", ItemName: "Stable", ItemType: "Series", Fingerprint: "v1:type=series", LastSeenAt: &seenAt, IsFavorite: true},
		{ItemID: "changed", ItemName: "Old title", ItemType: "Series", Fingerprint: "v1:type=series", LastSeenAt: &seenAt, IsFavorite: true},
	} {
		seedPersonalState(t, store, user, state)
	}
	for index := range 6 {
		id := "show-" + strconv.Itoa(index)
		seedPersonalState(t, store, user, domain.PlaybackState{ItemID: id + "-episode", ItemType: "Episode", SeriesID: id})
	}
	for _, statement := range []string{
		`CREATE TABLE page_writes (entry TEXT NOT NULL)`,
		`CREATE TRIGGER track_playback_update AFTER UPDATE ON user_item_data
		 BEGIN INSERT INTO page_writes VALUES ('playback:' || NEW.item_id); END`,
		`CREATE TRIGGER track_count_update AFTER UPDATE ON item_child_counts
		 BEGIN INSERT INTO page_writes VALUES ('count:update'); END`,
		`CREATE TRIGGER track_count_insert AFTER INSERT ON item_child_counts
		 BEGIN INSERT INTO page_writes VALUES ('count:insert'); END`,
	} {
		if _, err := h.app.DB().NewQuery(statement).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	var stateReads, aggregateReads, countReads atomic.Int32
	h.app.ConcurrentDB().(*dbx.DB).QueryLogFunc = func(_ context.Context, _ time.Duration, query string, _ *sql.Rows, _ error) {
		query = strings.ToLower(query)
		switch {
		case strings.Contains(query, "user_item_data") && strings.Contains(query, "group by"):
			aggregateReads.Add(1)
		case strings.Contains(query, "user_item_data"):
			stateReads.Add(1)
		case strings.Contains(query, "item_child_counts"):
			countReads.Add(1)
		}
	}

	path := "/emby/Users/syn-alice/Items/Latest?IsPlayed=false&Limit="
	payload := h.do(t, user, http.MethodGet, path+"20", "", http.StatusOK)
	if stateReads.Load() != 1 || aggregateReads.Load() != 1 || countReads.Load() != 1 {
		t.Errorf("page SELECTs: playback=%d grouped=%d counts=%d, want one each", stateReads.Load(), aggregateReads.Load(), countReads.Load())
	}
	if lookups.Load() != 5 {
		t.Errorf("upstream count lookups = %d, want page budget of 5", lookups.Load())
	}
	var page []struct{ UserData map[string]any }
	if err := json.Unmarshal(payload, &page); err != nil || len(page) != len(items) {
		t.Fatalf("latest page = %s, err = %v, want %d items", payload, err, len(items))
	}
	if page[0].UserData["IsFavorite"] != true || page[1].UserData["IsFavorite"] != true ||
		page[2].UserData["Played"] != false || page[2].UserData["UnplayedItemCount"] != nil ||
		page[3].UserData["UnplayedItemCount"] != float64(4) {
		t.Errorf("page overlays = %#v", page[:4])
	}
	checkWrites := func(want []string) {
		t.Helper()
		var writes []string
		if err := h.app.DB().NewQuery("SELECT entry FROM page_writes ORDER BY entry").Column(&writes); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, want) {
			t.Errorf("writes = %v, want %v", writes, want)
		}
	}
	checkWrites([]string{"count:insert", "count:insert", "count:insert", "count:insert", "count:insert", "count:update", "playback:changed"})
	for _, item := range items[:2] {
		id := item["Id"].(string)
		state, err := store.FindPlaybackState(t.Context(), user.id, id)
		if err != nil || state.ItemName != item["Name"] || state.LastSeenAt == nil || state.LastSeenAt.Equal(seenAt) != (id == "stable") {
			t.Errorf("state %s = %+v, err = %v", id, state, err)
		}
	}
	if _, err := h.app.DB().NewQuery("DELETE FROM page_writes").Execute(); err != nil {
		t.Fatal(err)
	}
	h.do(t, user, http.MethodGet, path+"2", "", http.StatusOK)
	checkWrites(nil)
}

func TestGatewayPersonalResolutionBatchWithPBStore(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, target string
		rollback     bool
		paged        bool
	}{
		{"commit", "Items/Resume", false, false},
		{"rollback", "Items/Resume", true, false},
		{"resume backfill", "Items/Resume?ParentId=library&Limit=1", false, true},
		{"favorites backfill", "Items?IsFavorite=true&ParentId=library&Limit=1", false, true},
		{"off-page favorite removed", "Items?IsFavorite=true&ParentId=library&Limit=1", false, true},
		{"resume reordered", "Items/Resume?ParentId=library&Limit=1", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			requested, reply := make(chan struct{}), make(chan struct{})
			h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if !test.paged || (query.Get("Ids") == "first" && query.Get("EnableUserData") != "false") {
					close(requested)
					select {
					case <-reply:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				items := []map[string]any{}
				for id := range strings.SplitSeq(query.Get("Ids"), ",") {
					name := "First"
					if id == "second" {
						name = "Second"
					}
					items = append(items, map[string]any{"Id": id, "Name": name, "Type": "Movie"})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items)})
			}))
			user := h.loginUser(t, "alice", "syn-alice")
			store := pbstore.New(h.app)
			for index, id := range []string{"first", "second"} {
				name := "Old"
				if test.paged && index == 0 {
					name = "First"
				}
				seedPersonalState(t, store, user, domain.PlaybackState{
					ItemID: id, ItemName: name, ItemType: "Movie", PlaybackPositionTicks: 100, IsFavorite: true, Fingerprint: "v1:type=movie",
					UpdatedAt: time.Date(2024, 1, 2-index, 0, 0, 0, 0, time.UTC),
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/emby/Users/syn-alice/"+test.target, nil)
			request.Header.Set("X-Emby-Token", user.token)
			response, done := httptest.NewRecorder(), make(chan struct{})
			go func() {
				defer close(done)
				h.handler.ServeHTTP(response, request)
			}()
			defer func() {
				cancel()
				<-done
			}()
			select {
			case <-requested:
			case <-done:
				t.Fatalf("personal page returned before hydration: %d %s", response.Code, response.Body)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			updated := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
			changedID, remainingID := "first", "second"
			reordered := test.name == "resume reordered"
			if test.name == "off-page favorite removed" || reordered {
				changedID, remainingID = remainingID, changedID
			}
			wantFavorite, wantPosition := !test.paged || reordered, int64(200)
			if !wantFavorite {
				wantPosition = 0
			}
			_, err := store.UpdatePlaybackState(ctx, user.id, changedID, func(state *domain.PlaybackState) {
				disliked := false
				state.IsFavorite, state.Likes, state.PlayCount = wantFavorite, &disliked, 2
				state.PlaybackPositionTicks, state.UpdatedAt = wantPosition, updated
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.app.DB().NewQuery(`CREATE TRIGGER resolution_owns_metadata
				BEFORE UPDATE OF is_favorite, likes, likes_set, play_count, playback_position_ticks, updated ON user_item_data
				BEGIN SELECT RAISE(ABORT, 'resolution updated playback columns'); END`).Execute(); err != nil {
				t.Fatal(err)
			}
			if test.rollback {
				if _, err := h.app.DB().NewQuery(`CREATE TRIGGER reject_second_resolution BEFORE UPDATE ON user_item_data
					WHEN NEW.item_id = 'second' BEGIN SELECT RAISE(ABORT, 'failed second resolution'); END`).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			close(reply)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			wantStatus, wantTitle := http.StatusOK, "First"
			if test.rollback {
				wantStatus, wantTitle = http.StatusInternalServerError, "Old"
			}
			if response.Code != wantStatus {
				t.Fatalf("personal page status = %d, want %d: %s", response.Code, wantStatus, response.Body)
			}
			changed, err := store.FindPlaybackState(ctx, user.id, changedID)
			if changedID == "second" {
				wantTitle = "Old"
			}
			if reordered {
				wantTitle = "Second"
			}
			if err != nil || changed.ItemName != wantTitle || changed.IsFavorite != wantFavorite || changed.Likes == nil || *changed.Likes ||
				changed.PlayCount != 2 || changed.PlaybackPositionTicks != wantPosition || !changed.UpdatedAt.Equal(updated) {
				t.Errorf("state after batch = %+v, err = %v, want title %q with concurrent playback and flags", changed, err, wantTitle)
			}
			if test.paged {
				wantTotal, visiblePosition := 1, float64(100)
				if reordered {
					remainingID, wantTotal, visiblePosition = changedID, 2, float64(wantPosition)
				}
				data := itemUserData(t, response.Body.Bytes(), remainingID)
				var page struct{ TotalRecordCount int }
				if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || page.TotalRecordCount != wantTotal ||
					data["IsFavorite"] != true || data["PlaybackPositionTicks"] != visiblePosition {
					t.Errorf("backfilled page = %s, err = %v", response.Body, err)
				}
			} else if !test.rollback {
				data := itemUserData(t, response.Body.Bytes(), "first")
				if data["IsFavorite"] != true || data["Likes"] != false || data["PlaybackPositionTicks"] != float64(200) {
					t.Errorf("Resume returned stale playback data: %#v", data)
				}
			}
		})
	}
}

func TestGatewayPersonalPageTotalsWithPBStore(t *testing.T) {
	t.Parallel()
	const webFields = "PrimaryImageAspectRatio,CanDelete,MediaSourceCount"
	defaultField := func(id, field string) bool {
		return id != "17" && slices.Contains([]string{"SeriesId", "SeasonId", "MediaType"}, field)
	}
	wantUserData := func(id string) map[string]any {
		return map[string]any{"Played": false, "PlaybackPositionTicks": float64(100), "PlayedPercentage": float64(20),
			"PlayCount": float64(0), "IsFavorite": true, "ItemId": id, "Key": id}
	}
	projection := map[string]any{
		"Overview": "Episode overview", "PrimaryImageAspectRatio": 1.5, "CanDelete": true, "MediaSourceCount": float64(1),
		"Path": "/library/current.mkv", "PremiereDate": "2024-01-01T00:00:00Z", "RunTimeTicks": float64(500),
		"ImageTags": map[string]any{"Primary": "poster"}, "ProviderIds": map[string]any{"Imdb": "tt-synthetic"},
		"MediaType": "Video", "SeasonId": "season", "SortName": "Episode", "ChildCount": float64(2), "RecursiveItemCount": float64(3),
	}
	series := map[string]string{"0": "show-a", "5": "", "17": "show-a", "19": "show-drifted", "42": "show-b"}
	oldPath := sha256.Sum256([]byte("/library/replaced.mkv"))
	fingerprints := map[string]string{"19": "v1:path=" + base64.RawURLEncoding.EncodeToString(oldPath[:16])}
	var swapOnHydration atomic.Bool
	var hydrations atomic.Int32
	h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		fields := strings.Split(strings.ToLower(query.Get("Fields")), ",")
		if swapOnHydration.Load() && query.Get("EnableUserData") != "false" {
			hydrations.Add(1)
		}
		items := []map[string]any{}
		for id := range strings.SplitSeq(query.Get("Ids"), ",") {
			seriesID, exists := series[id]
			if !exists {
				continue
			}
			item := maps.Clone(projection)
			item["Id"], item["Type"], item["SeriesId"] = id, "Episode", seriesID
			if seriesID == "" {
				item["Type"] = "Movie"
			}
			if query.Get("Fields") != "" && query.Get("Fields") != "*" {
				maps.DeleteFunc(item, func(field string, _ any) bool {
					return field != "Id" && field != "Type" && !defaultField(id, field) && !slices.Contains(fields, strings.ToLower(field))
				})
			} else if query.Get("Fields") != "*" && id != "42" {
				delete(item, "Path")
				delete(item, "ProviderIds")
			}
			if slices.Contains(fields, "datecreated") {
				item["DateCreated"] = fmt.Sprintf("2024-01-%02dT00:00:00Z", len(id)*10+int(id[0]-'0'))
			}
			if swapOnHydration.Load() && hydrations.Load() > 0 {
				if _, ok := item["Path"]; ok {
					item["Path"] = "/library/moved.mkv"
					item["ProviderIds"] = map[string]any{"Imdb": "tt-replaced"}
				}
			}
			items = append(items, item)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	user := h.loginUser(t, "alice", "syn-alice")
	store := pbstore.New(h.app)
	for index := range 60 {
		id := strconv.Itoa(index)
		seedPersonalState(t, store, user, domain.PlaybackState{
			ItemID: id, IsFavorite: true, PlaybackPositionTicks: 100, UpdatedAt: time.Unix(int64(60-index), 0), Fingerprint: fingerprints[id],
		})
	}
	for _, test := range []struct {
		endpoint string
		want     []string
	}{
		{"Items/Resume?", []string{"0", "42"}},
		{"Items?IsFavorite=true&", []string{"0", "17", "42"}},
	} {
		for _, params := range []string{"", "&Fields=", "&Fields=*", "&Fields=Overview", "&fields=path,providerIDs,childCount,mediaType,seasonID,seriesID,sortName,recursiveItemCount",
			"&ParentId=library&Recursive=true", "&ParentId=library&Recursive=true&Fields=", "&ParentId=library&Recursive=true&Fields=Overview",
			"&ParentId=library&Recursive=true&Fields=" + webFields} {
			_, fields, _ := strings.Cut(strings.Replace(params, "fields=", "Fields=", 1), "Fields=")
			for _, page := range [][2]int{{1, 0}, {1, 1}, {1, 3}, {2, 0}, {3, 0}, {3, 1}, {20, 0}, {20, 1}} {
				limit, start := page[0], page[1]
				path := fmt.Sprintf("/emby/Users/syn-alice/%sIncludeItemTypes=Episode%s&Limit=%d&StartIndex=%d", test.endpoint, params, limit, start)
				var result struct {
					Items            []map[string]any
					TotalRecordCount int
				}
				if err := json.Unmarshal(h.do(t, user, http.MethodGet, path, "", http.StatusOK), &result); err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, item := range result.Items {
					id := item["Id"].(string)
					ids = append(ids, id)
					want := maps.Clone(projection)
					want["SeriesId"] = series[id]
					switch fields {
					case "":
						if id != "42" {
							delete(want, "Path")
							delete(want, "ProviderIds")
						}
					case "*":
					default:
						requested := strings.Split(strings.ToLower(fields), ",")
						maps.DeleteFunc(want, func(field string, _ any) bool {
							return !defaultField(id, field) && !slices.Contains(requested, strings.ToLower(field))
						})
					}
					want["Id"], want["Type"] = id, "Episode"
					if fields == "Overview" && strings.Contains(params, "ParentId=") {
						want["UserData"] = wantUserData(id)
					} else {
						delete(item, "UserData")
					}
					if !reflect.DeepEqual(item, want) {
						t.Errorf("%s item %s: projection keys = %v, want %v", path, id, slices.Sorted(maps.Keys(item)), slices.Sorted(maps.Keys(want)))
					}
				}
				want := test.want[min(start, len(test.want)):min(start+limit, len(test.want))]
				if !slices.Equal(ids, want) || result.TotalRecordCount != len(test.want) {
					t.Errorf("%s: page = %v, total = %d, want %v, %d", path, ids, result.TotalRecordCount, want, len(test.want))
				}
			}
		}
		if test.endpoint == "Items/Resume?" {
			offPage, err := store.FindPlaybackState(t.Context(), user.id, "17")
			if err != nil || offPage.SeriesID != "" || offPage.LastSeenAt != nil {
				t.Errorf("verification repaired off-page episode: %+v, err = %v", offPage, err)
			}
		}
	}
	const sorted = "/emby/Users/syn-alice/Items?IsFavorite=true&ParentId=library&IncludeItemTypes=Episode&SortBy=DateCreated&SortOrder=Descending&Limit=1"
	for _, fields := range []string{"", "&Fields=Overview", "&Fields=Overview,DateCreated"} {
		want := map[string]any{"Overview": projection["Overview"], "SeriesId": "show-b", "SeasonId": "season", "MediaType": "Video"}
		if fields == "" {
			want = maps.Clone(projection)
			want["SeriesId"] = "show-b"
		} else if fields == "&Fields=Overview,DateCreated" {
			want["DateCreated"] = "2024-01-24T00:00:00Z"
		}
		want["Id"], want["Type"] = "42", "Episode"
		want["UserData"] = wantUserData("42")
		var result struct {
			Items            []map[string]any
			TotalRecordCount int
		}
		body := h.do(t, user, http.MethodGet, sorted+fields, "", http.StatusOK)
		if err := json.Unmarshal(body, &result); err != nil || result.TotalRecordCount != 3 || !reflect.DeepEqual(result.Items, []map[string]any{want}) {
			t.Errorf("sorted %q: got %s, want item %v and total 3, decode err = %v", fields, body, want, err)
		}
	}
	swapOnHydration.Store(true)
	for _, fields := range []string{"", "&Fields=Overview"} {
		hydrations.Store(0)
		h.do(t, user, http.MethodGet, sorted+"&StartIndex=1"+fields, "", http.StatusBadGateway)
		if hydrations.Load() != 1 {
			t.Errorf("identity changed across %d hydration requests with %q, want 1", hydrations.Load(), fields)
		}
	}
}

func TestGatewayPlayedPageRefreshWithPBStore(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, query, changedID string
		played                 bool
		total                  int
	}{
		{"negative repairs and resumes from refreshed checkpoint", "IsPlayed=false&IncludeItemTypes=Movie", "first", false, 2},
		{"derived membership changes during count lookup", "IsPlayed=true&IncludeItemTypes=Series", "first-episode", true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			requested, reply := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			var bulkCalls, scanCalls, lastStart atomic.Int32
			h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				bulk := q.Get("Fields") == "RecursiveItemCount,ChildCount"
				if bulk {
					bulkCalls.Add(1)
				}
				if (!test.played || bulk) && blocked.CompareAndSwap(false, true) {
					close(requested)
					select {
					case <-reply:
					case <-r.Context().Done():
						return
					}
				}
				var items []map[string]any
				total := 3
				if test.played {
					for id := range strings.SplitSeq(q.Get("Ids"), ",") {
						item := map[string]any{"Id": id, "Type": "Series", "Name": id}
						if bulk {
							item["RecursiveItemCount"] = 1
						}
						items = append(items, item)
					}
					total = len(items)
				} else {
					start, _ := strconv.Atoi(q.Get("StartIndex"))
					scanCalls.Add(1)
					lastStart.Store(int32(start))
					for _, id := range []string{"first", "second", "third"}[min(start, total):] {
						items = append(items, map[string]any{"Id": id, "Type": "Movie", "Name": id})
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": total})
			}))
			user := h.loginUser(t, "alice", "syn-alice")
			store := pbstore.New(h.app)
			if test.played {
				for index, id := range []string{"first", "second"} {
					seedPersonalState(t, store, user, domain.PlaybackState{ItemID: id + "-episode", ItemType: "Episode", SeriesID: id,
						Played: true, UpdatedAt: time.Unix(int64(200-index), 0)})
				}
			} else {
				seedPersonalState(t, store, user, domain.PlaybackState{ItemID: "first", ItemType: "Movie", ItemName: "Old", Fingerprint: "v1:type=movie"})
			}
			target := "/emby/Users/syn-alice/Items?Limit=1&" + test.query
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			request.Header.Set("X-Emby-Token", user.token)
			response, done := httptest.NewRecorder(), make(chan struct{})
			go func() {
				defer close(done)
				h.handler.ServeHTTP(response, request)
			}()
			defer func() {
				cancel()
				<-done
			}()
			select {
			case <-requested:
			case <-done:
				t.Fatalf("request completed before the origin paused: %d %s", response.Code, response.Body)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err := store.UpdatePlaybackState(ctx, user.id, test.changedID, func(state *domain.PlaybackState) { state.Played = !test.played }); err != nil {
				t.Fatal(err)
			}
			close(reply)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			assertPage := func(body []byte, wantID string, start int) {
				t.Helper()
				var page struct {
					Items []struct {
						ID       string
						UserData struct{ Played bool }
					}
					TotalRecordCount, StartIndex int
				}
				if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 1 ||
					page.Items[0].ID != wantID || page.Items[0].UserData.Played != test.played ||
					page.TotalRecordCount != test.total || page.StartIndex != start {
					t.Errorf("got %s, want item %s (Played=%t), total %d at %d, decode err = %v", body, wantID, test.played, test.total, start, err)
				}
			}
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
			}
			assertPage(response.Body.Bytes(), "second", 0)
			if test.played {
				if bulkCalls.Load() != 1 {
					t.Errorf("bulk count calls = %d, want 1", bulkCalls.Load())
				}
			} else {
				state, err := store.FindPlaybackState(ctx, user.id, "first")
				if err != nil || !state.Played || state.ItemName != "first" {
					t.Errorf("repaired state = %+v, err = %v, want renamed and played", state, err)
				}
				assertPage(h.do(t, user, http.MethodGet, target+"&StartIndex=1", "", http.StatusOK), "third", 1)
				if calls, start := scanCalls.Load(), lastStart.Load(); calls != 2 || start != 2 {
					t.Errorf("origin scan made %d fetches and resumed at %d, want 2 fetches and offset 2", calls, start)
				}
			}
		})
	}
}

func TestGatewayDerivedPlayedContainersWithPBStore(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"Series", "Season"} {
		for _, played := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/played=%t", kind, played), func(t *testing.T) {
				t.Parallel()
				playedContainers := 7
				if kind == "Series" && played {
					playedContainers = 107
				}
				withHistory := 2 * playedContainers
				items := make([]map[string]any, withHistory+1)
				var bulkCalls, bulkIDs, episodePages, episodeRows, lookups atomic.Int32
				var inventorySize, pageSize atomic.Int32
				var omitCounts atomic.Bool
				const largeInventorySize = 2101
				episodes := make([]map[string]any, 0, largeInventorySize)
				for index := range items {
					id := strconv.Itoa(index)
					items[index] = map[string]any{"Id": id, "Type": kind, "Name": fmt.Sprintf("%s %d", kind, index)}
					seriesID, seasonID := "other-series", "other-season"
					if kind == "Series" {
						seriesID = id
					} else {
						seasonID = id
					}
					for number := range 1 + index/playedContainers {
						episodes = append(episodes, map[string]any{"Id": fmt.Sprintf("episode-%s-%d", id, number), "Type": "Episode", "SeriesId": seriesID, "SeasonId": seasonID})
					}
				}
				smallInventorySize := max(len(episodes), 102)
				for index := len(episodes); index < largeInventorySize; index++ {
					episodes = append(episodes, map[string]any{"Id": "outside-" + strconv.Itoa(index), "Type": "Episode", "SeriesId": "outside", "SeasonId": "outside-season"})
				}
				h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					w.Header().Set("Content-Type", "application/json")
					if parent := q.Get("ParentId"); parent != "" {
						lookups.Add(1)
						if q.Get("Recursive") != "true" || q.Get("IncludeItemTypes") != "Episode" || q.Get("Limit") != "0" {
							t.Errorf("scoped count query = %s", r.URL)
						}
						index, _ := strconv.Atoi(parent)
						_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 1 + index/playedContainers, "Items": []any{}})
						return
					}
					bulk := q.Has("Ids") && q.Get("EnableUserData") == "true" && q.Get("Fields") == "RecursiveItemCount,ChildCount"
					start, _ := strconv.Atoi(q.Get("StartIndex"))
					limit, _ := strconv.Atoi(q.Get("Limit"))
					source := items
					isInventory := q.Get("IncludeItemTypes") == "Episode"
					switch {
					case isInventory:
						episodePages.Add(1)
						if q.Get("Recursive") != "true" || limit != 100 || start != int(episodeRows.Load()) {
							t.Errorf("episode inventory query = %s", r.URL)
						}
						source, limit = episodes[:inventorySize.Load()], int(pageSize.Load())
					case q.Has("Ids"):
						ids := strings.Split(q.Get("Ids"), ",")
						if bulk {
							bulkCalls.Add(1)
							bulkIDs.Add(int32(len(ids)))
						}
						source = make([]map[string]any, 0, len(ids))
						for _, id := range ids {
							index, err := strconv.Atoi(id)
							if err != nil || index < 0 || index >= len(items) {
								continue
							}
							item := items[index]
							if bulk && !omitCounts.Load() {
								item = maps.Clone(item)
								item["RecursiveItemCount"], item["ChildCount"] = 1+index/playedContainers, 1+index/playedContainers
								if kind == "Series" {
									item["ChildCount"] = 1
								}
								item["UserData"] = map[string]any{"Played": index >= playedContainers, "UnplayedItemCount": 0}
							}
							source = append(source, item)
						}
					}
					rows := source[min(start, len(source)):min(start+limit, len(source))]
					if isInventory {
						episodeRows.Add(int32(len(rows)))
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Items": rows, "TotalRecordCount": len(source)})
				}))
				user := h.loginUser(t, "alice", "syn-alice")
				store := pbstore.New(h.app)
				var want []string
				for index := range items {
					id := strconv.Itoa(index)
					if (index < playedContainers) == played {
						want = append(want, id)
					}
					if index >= withHistory {
						continue
					}
					state := domain.PlaybackState{ItemID: "episode-" + id + "-0", ItemType: "Episode", Played: true,
						UpdatedAt: time.Unix(int64(100-index), 0)}
					if kind == "Series" {
						state.SeriesID = id
					} else {
						state.SeasonID = id
					}
					seedPersonalState(t, store, user, state)
				}
				path := fmt.Sprintf("/emby/Users/syn-alice/Items?IsPlayed=%t&IncludeItemTypes=%s", played, kind)
				reset := func(t *testing.T, size, rowsPerPage int, omit bool) {
					t.Helper()
					if _, err := h.app.DB().NewQuery("DELETE FROM item_child_counts").Execute(); err != nil {
						t.Fatal(err)
					}
					bulkCalls.Store(0)
					bulkIDs.Store(0)
					episodePages.Store(0)
					episodeRows.Store(0)
					lookups.Store(0)
					inventorySize.Store(int32(size))
					pageSize.Store(int32(rowsPerPage))
					omitCounts.Store(omit)
				}
				for pageIndex, page := range [][2]int{{playedContainers - 1, 1}, {playedContainers - 1, 1}, {0, 7}, {0, 7}, {0, 1}, {0, 0}} {
					size, rowsPerPage, omit := smallInventorySize, 100, pageIndex%2 == 0
					if pageIndex == 2 {
						rowsPerPage = 20
					} else if !omit {
						size = largeInventorySize
					}
					reset(t, size, rowsPerPage, omit)
					start, limit := page[0], page[1]
					target, end := path, len(want)
					if limit > 0 {
						target, end = fmt.Sprintf("%s&StartIndex=%d&Limit=%d", path, start, limit), start+limit
					}
					var result struct {
						Items []struct {
							ID       string
							UserData struct{ Played bool }
						}
						TotalRecordCount int
						StartIndex       int
					}
					if err := json.Unmarshal(h.do(t, user, http.MethodGet, target, "", http.StatusOK), &result); err != nil {
						t.Fatal(err)
					}
					got := make([]string, 0, len(result.Items))
					for _, item := range result.Items {
						got = append(got, item.ID)
						if item.UserData.Played != played {
							t.Errorf("%s Played = %t, want %t", item.ID, item.UserData.Played, played)
						}
					}
					if !slices.Equal(got, want[start:end]) || result.TotalRecordCount != len(want) || result.StartIndex != start {
						t.Errorf("%s: IDs = %v, total = %d, start = %d, want %v, %d, %d", target, got, result.TotalRecordCount, result.StartIndex, want[start:end], len(want), start)
					}
					var wantPages, wantRows int32
					if omit {
						wantPages, wantRows = int32((size+rowsPerPage-1)/rowsPerPage), int32(size)
					}
					wantBulk := int32((withHistory + 199) / 200)
					if bulkCalls.Load() != wantBulk || bulkIDs.Load() > int32(withHistory) || episodePages.Load() != wantPages || episodeRows.Load() != wantRows || lookups.Load() != 0 {
						t.Errorf("%s: bulk calls = %d, IDs = %d, episode pages = %d, rows = %d, probes = %d, want %d, <=%d, %d, %d, 0",
							target, bulkCalls.Load(), bulkIDs.Load(), episodePages.Load(), episodeRows.Load(), lookups.Load(), wantBulk, withHistory, wantPages, wantRows)
					}
				}
				if kind == "Series" && played {
					for _, test := range []struct {
						name, scope         string
						size, rowsPerPage   int
						pages, rows, probes int32
						total               int
					}{
						{"oversized inventory", "", largeInventorySize, 100, 1, 100, 0, 0},
						{"short pages exhaust calls", "", smallInventorySize, 1, 20, 20, 0, 0},
						{"single scoped count", "&Ids=0", largeInventorySize, 100, 0, 0, 1, 1},
						{"scoped counts after oversized inventory", "&Ids=0,1,2,3,4,5,6,7,8,9,10,11,12,13", largeInventorySize, 100, 1, 100, 14, 14},
					} {
						t.Run(test.name, func(t *testing.T) {
							reset(t, test.size, test.rowsPerPage, true)
							defer func() {
								if episodePages.Load() != test.pages || episodeRows.Load() != test.rows || lookups.Load() != test.probes {
									t.Errorf("inventory pages, rows, scoped counts = %d, %d, %d, want %d, %d, %d",
										episodePages.Load(), episodeRows.Load(), lookups.Load(), test.pages, test.rows, test.probes)
								}
							}()
							target := path + "&Limit=1" + test.scope
							if test.total == 0 {
								if body := h.do(t, user, http.MethodGet, target, "", http.StatusBadGateway); string(body) != "backend unavailable\n" {
									t.Errorf("got error %q, want backend unavailable", body)
								}
								return
							}
							body := h.do(t, user, http.MethodGet, target, "", http.StatusOK)
							var result struct{ TotalRecordCount int }
							if err := json.Unmarshal(body, &result); err != nil || result.TotalRecordCount != test.total || itemUserData(t, body, "0")["Played"] != true {
								t.Errorf("scoped page = %s, want total %d and played item 0, decode err = %v", body, test.total, err)
							}
						})
					}
				}
				states, err := store.ListPlaybackStates(t.Context(), user.id, domain.PlaybackStateFilter{IncludeOrphaned: true})
				if err != nil || len(states) != withHistory {
					t.Errorf("episode rows = %d, err = %v, want %d and no container rows", len(states), err, withHistory)
				}
			})
		}
	}
}

// negativeContainerFixture serves a Series or Season catalog where every
// container owns one played episode and containers before unplayedCount own an
// unplayed episode too, so only the trailing containers are fully played.
type negativeContainerFixture struct {
	kind     string
	unplayed int
	ids      []string
	items    []map[string]any
	episodes []map[string]any
	counts   map[string]int

	parentID string
	// failConfirmation and omitConfirmationCounts model an origin that cannot
	// prove derived-container totals: the page must stay 200 and keep the
	// scan-based total instead of failing or over-subtracting.
	failConfirmation       atomic.Bool
	omitConfirmationCounts atomic.Bool
	listCalls              atomic.Int32
	idCalls                atomic.Int32
	probeCalls             atomic.Int32
	inventoryCalls         atomic.Int32
}

func newNegativeContainerFixture(kind string, total, unplayedCount int) *negativeContainerFixture {
	f := &negativeContainerFixture{kind: kind, unplayed: unplayedCount, counts: map[string]int{}}
	for index := range total {
		id := fmt.Sprintf("%s-%04d", strings.ToLower(kind), index)
		episodeCount := 1
		if index < unplayedCount {
			episodeCount = 2
		}
		f.ids = append(f.ids, id)
		f.counts[id] = episodeCount
		item := map[string]any{"Id": id, "Name": id, "Type": kind}
		if kind == "Series" {
			item["RecursiveItemCount"] = episodeCount
		} else {
			item["SeriesId"] = "show"
			item["ChildCount"] = episodeCount
		}
		f.items = append(f.items, item)
		for number := range episodeCount {
			episode := map[string]any{"Id": fmt.Sprintf("ep-%s-%d", id, number), "Type": "Episode", "SeriesId": "show", "SeasonId": id}
			if kind == "Series" {
				episode["SeriesId"], episode["SeasonId"] = id, "season-"+id
			}
			f.episodes = append(f.episodes, episode)
		}
	}
	return f
}

func (f *negativeContainerFixture) states() []domain.PlaybackState {
	states := make([]domain.PlaybackState, 0, len(f.episodes))
	for index, episode := range f.episodes {
		id, _ := episode["Id"].(string)
		seriesID, _ := episode["SeriesId"].(string)
		seasonID, _ := episode["SeasonId"].(string)
		states = append(states, domain.PlaybackState{ItemID: id, ItemType: "Episode", SeriesID: seriesID, SeasonID: seasonID,
			Played: strings.HasSuffix(id, "-0"), UpdatedAt: time.Unix(int64(2000-index), 0)})
	}
	return states
}

func (f *negativeContainerFixture) upstream() http.Handler {
	byID := make(map[string]map[string]any, len(f.items))
	for _, item := range f.items {
		byID[item["Id"].(string)] = item
	}
	withCount := func(item map[string]any, id string) map[string]any {
		item = maps.Clone(item)
		if f.kind == "Series" {
			item["RecursiveItemCount"] = f.counts[id]
		} else {
			item["ChildCount"] = f.counts[id]
		}
		return item
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		start, _ := strconv.Atoi(q.Get("StartIndex"))
		limit, _ := strconv.Atoi(q.Get("Limit"))
		switch {
		case strings.EqualFold(q.Get("IncludeItemTypes"), "Episode") && q.Get("ParentId") != "" && limit == 0:
			f.probeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": f.counts[q.Get("ParentId")]})
		case strings.EqualFold(q.Get("IncludeItemTypes"), "Episode"):
			f.inventoryCalls.Add(1)
			rows := f.episodes[min(start, len(f.episodes)):min(start+limit, len(f.episodes))]
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": rows, "TotalRecordCount": len(f.episodes)})
		case q.Has("Ids"):
			// The confirmation pass asks for the caller's scope with user data
			// off; the scan's count lookup keeps user data on.
			confirmation := q.Get("EnableUserData") == "false"
			if confirmation && f.failConfirmation.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			f.idCalls.Add(1)
			rows := make([]map[string]any, 0, limit)
			for id := range strings.SplitSeq(q.Get("Ids"), ",") {
				item, ok := byID[id]
				if f.parentID != "" && (q.Get("ParentId") != f.parentID || q.Get("Recursive") != "true") && id == "oob-"+strings.ToLower(f.kind) {
					rows = append(rows, map[string]any{"Id": id, "Type": f.kind, "RecursiveItemCount": 25, "ChildCount": 25})
					continue
				}
				if !ok {
					continue
				}
				if confirmation && f.omitConfirmationCounts.Load() {
					item = maps.Clone(item)
					delete(item, "RecursiveItemCount")
					delete(item, "ChildCount")
				} else {
					item = withCount(item, id)
				}
				rows = append(rows, item)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": rows, "TotalRecordCount": len(rows)})
		case q.Get("ParentId") != "" && f.parentID != "" && q.Get("ParentId") != f.parentID:
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		default:
			f.listCalls.Add(1)
			items := f.items
			if term := q.Get("SearchTerm"); term != "" {
				// Model an origin that applies search only to list requests.
				items = slices.DeleteFunc(slices.Clone(items), func(item map[string]any) bool {
					return !strings.Contains(item["Name"].(string), term)
				})
			}
			rows := make([]map[string]any, 0, limit)
			for _, item := range items[min(start, len(items)):min(start+limit, len(items))] {
				rows = append(rows, withCount(item, item["Id"].(string)))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": rows, "TotalRecordCount": len(items)})
		}
	})
}

func (f *negativeContainerFixture) target(shape string, start, limit int) string {
	query := "IsPlayed=false"
	itemTypes, extra := f.kind, ""
	switch shape {
	case "unplayed-alias":
		query = "Filters=IsUnplayed"
	case "untyped":
		itemTypes = ""
	case "mixed-types":
		itemTypes += ",Episode"
	case "library-scope":
		extra = "&ParentId=library-a&Recursive=true"
	}
	if itemTypes != "" {
		query += "&IncludeItemTypes=" + itemTypes
	}
	return fmt.Sprintf("/emby/Users/syn-alice/Items?%s&StartIndex=%d&Limit=%d%s", query, start, limit, extra)
}

func (f *negativeContainerFixture) wantIDs(start, limit int) []string {
	ids := make([]string, 0, min(limit, f.unplayed))
	for index := start; index < min(start+limit, f.unplayed); index++ {
		ids = append(ids, f.ids[index])
	}
	return ids
}

func (f *negativeContainerFixture) reset() {
	f.listCalls.Store(0)
	f.idCalls.Store(0)
	f.probeCalls.Store(0)
	f.inventoryCalls.Store(0)
}

// checkNegativeContainerPage asserts one IsPlayed=false page and its total.
func checkNegativeContainerPage(t *testing.T, h *personalDataHarness, user personalDataUser, target string, start, wantTotal int) []string {
	t.Helper()
	var result struct {
		Items []struct {
			ID       string
			UserData struct{ Played bool }
		}
		TotalRecordCount int
		StartIndex       int
	}
	body := h.do(t, user, http.MethodGet, target, "", http.StatusOK)
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("%s: decode %s: %v", target, body, err)
	}
	got := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		got = append(got, item.ID)
		if item.UserData.Played {
			t.Errorf("%s: page returned played container %s", target, item.ID)
		}
	}
	if result.TotalRecordCount != wantTotal || result.StartIndex != start {
		t.Errorf("%s: total = %d, start = %d, want %d, %d (body %s)", target, result.TotalRecordCount, result.StartIndex, wantTotal, start, body)
	}
	return got
}

func newNegativeContainerHarness(t *testing.T, fixture *negativeContainerFixture, ghosts bool) (*personalDataHarness, personalDataUser) {
	t.Helper()
	h := newPersonalDataHarnessWithUpstream(t, fixture.upstream())
	user := h.loginUser(t, "alice", "syn-alice")
	store := pbstore.New(h.app)
	states := fixture.states()
	if ghosts {
		// Local playback rows without an upstream catalog entry, including
		// episodes that belong to another library, must not lower the total.
		played := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		states = append(states,
			domain.PlaybackState{ItemID: "ghost-series", ItemType: "Series", Played: true, LastPlayedDate: &played},
			domain.PlaybackState{ItemID: "ghost-season", ItemType: "Season", SeriesID: "ghost-series", Played: true, LastPlayedDate: &played},
			domain.PlaybackState{ItemID: "ghost-episode", ItemType: "Episode", SeriesID: "ghost-series", SeasonID: "ghost-season", Played: true, LastPlayedDate: &played})
		for index := range 25 {
			states = append(states, domain.PlaybackState{ItemID: fmt.Sprintf("oob-episode-%02d", index), ItemType: "Episode",
				SeriesID: "oob-series", SeasonID: "oob-season", Played: true, LastPlayedDate: &played})
		}
	}
	for _, state := range states {
		seedPersonalState(t, store, user, state)
	}
	return h, user
}

func TestGatewayNegativeContainerTotalsWithPBStore(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"Series", "Season"} {
		for _, test := range []struct {
			shape  string
			ghosts bool
		}{{"default", false}, {"unplayed-alias", false}, {"untyped", false}, {"mixed-types", false}, {"library-scope", true}} {
			t.Run(kind+"/"+test.shape, func(t *testing.T) {
				t.Parallel()
				const total, unplayed = 120, 110
				fixture := newNegativeContainerFixture(kind, total, unplayed)
				if test.shape == "library-scope" {
					fixture.parentID = "library-a"
				}
				h, user := newNegativeContainerHarness(t, fixture, test.ghosts)
				clearCounts := func(t *testing.T) {
					t.Helper()
					if _, err := h.app.DB().NewQuery("DELETE FROM item_child_counts").Execute(); err != nil {
						t.Fatal(err)
					}
				}
				pages := [][2]int{{0, 1}, {0, 5}, {0, 110}, {0, 120}, {100, 1}, {109, 1}, {110, 1}}
				for _, cold := range []bool{true, false} {
					for _, page := range pages {
						if cold {
							clearCounts(t)
						}
						start, limit := page[0], page[1]
						target := fixture.target(test.shape, start, limit)
						got := checkNegativeContainerPage(t, h, user, target, start, unplayed)
						if want := fixture.wantIDs(start, limit); !slices.Equal(got, want) {
							t.Errorf("%s: ids = %v, want %v", target, got, want)
						}
					}
				}
				fixture.reset()
				clearCounts(t)
				checkNegativeContainerPage(t, h, user, fixture.target(test.shape, 0, 1), 0, unplayed)
				// Mixed queries can also include individual episodes and seasons.
				if fixture.listCalls.Load() != 1 || fixture.idCalls.Load() > 2 || fixture.probeCalls.Load() != 0 || fixture.inventoryCalls.Load() != 0 {
					t.Errorf("%s cold limit=1 requests: list=%d ids=%d probes=%d inventory=%d, want one page fetch, at most two ID batches, no probes or inventory",
						test.shape, fixture.listCalls.Load(), fixture.idCalls.Load(), fixture.probeCalls.Load(), fixture.inventoryCalls.Load())
				}
			})
		}
	}
}

func TestGatewayUnplayedMixedCatalogWithPBStore(t *testing.T) {
	t.Parallel()
	fixture := newNegativeContainerFixture("Series", 120, 110)
	// Only ten episodes are in the listing. Five are played.
	fixture.items = append(fixture.items, fixture.episodes[:10]...)
	h, user := newNegativeContainerHarness(t, fixture, true)
	want := slices.Clone(fixture.ids[:110])
	for i := 1; i < 10; i += 2 {
		want = append(want, fixture.episodes[i]["Id"].(string))
	}
	for _, shape := range []string{"mixed-types", "untyped"} {
		for _, page := range [][2]int{{0, 1}, {0, 5}, {109, 3}, {112, 5}, {115, 1}, {0, 130}} {
			start, limit := page[0], page[1]
			got := checkNegativeContainerPage(t, h, user, fixture.target(shape, start, limit), start, len(want))
			expected := want[start:min(start+limit, len(want))]
			if !slices.Equal(got, expected) {
				t.Errorf("%s page %v returned %v, want %v", shape, page, got, expected)
			}
		}
	}
}

func TestGatewayUnplayedSearchSkipsUnscopedIDLookups(t *testing.T) {
	t.Parallel()
	fixture := newNegativeContainerFixture("Series", 120, 110)
	for _, item := range fixture.items[:110] {
		item["Name"] = "Matching series"
	}
	h, user := newNegativeContainerHarness(t, fixture, false)
	target := fixture.target("default", 0, 1) + "&SearchTerm=Matching"
	checkNegativeContainerPage(t, h, user, target, 0, 110)
	if got := fixture.idCalls.Load(); got != 0 {
		t.Errorf("search made %d ID lookups, want none", got)
	}
}

func TestGatewayNegativeContainerTotalsScaleWithPBStore(t *testing.T) {
	t.Parallel()
	const total, unplayed = 2100, 2000
	fixture := newNegativeContainerFixture("Series", total, unplayed)
	h, user := newNegativeContainerHarness(t, fixture, false)
	for _, page := range [][2]int{{0, 1}, {unplayed - 1, 1}, {unplayed, 1}, {0, 1}} {
		start, limit := page[0], page[1]
		target := fixture.target("default", start, limit)
		got := checkNegativeContainerPage(t, h, user, target, start, unplayed)
		if want := fixture.wantIDs(start, limit); !slices.Equal(got, want) {
			t.Errorf("%s: ids = %v, want %v", target, got, want)
		}
	}
	// Confirmation batches stay inside the negative scan's request
	// budget (personalNegativeMaxFetches) for 2,100 containers.
	if list, ids := fixture.listCalls.Load(), fixture.idCalls.Load(); list > 12 || ids > 60 {
		t.Errorf("upstream list=%d ids=%d, want <=12 and <=60", list, ids)
	}
}

func TestGatewayNegativeContainerTotalsStayBoundedWithPBStore(t *testing.T) {
	t.Parallel()
	const total, unplayed = 120, 110
	fixture := newNegativeContainerFixture("Series", total, unplayed)
	h, user := newNegativeContainerHarness(t, fixture, false)
	store := pbstore.New(h.app)
	cold := func(t *testing.T) {
		t.Helper()
		if _, err := h.app.DB().NewQuery("DELETE FROM item_child_counts").Execute(); err != nil {
			t.Fatal(err)
		}
		fixture.reset()
	}
	// An origin that cannot answer the confirmation pass keeps the scan-based
	// total and still serves the page.
	for _, test := range []struct {
		name  string
		apply func()
	}{
		{"confirmation failure", func() { fixture.failConfirmation.Store(true) }},
		{"confirmation without counts", func() { fixture.omitConfirmationCounts.Store(true) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture.failConfirmation.Store(false)
			fixture.omitConfirmationCounts.Store(false)
			test.apply()
			defer func() { fixture.failConfirmation.Store(false); fixture.omitConfirmationCounts.Store(false) }()
			cold(t)
			if got := checkNegativeContainerPage(t, h, user, fixture.target("default", 0, 1), 0, total); !slices.Equal(got, fixture.wantIDs(0, 1)) {
				t.Errorf("ids = %v, want %v", got, fixture.wantIDs(0, 1))
			}
			if fixture.listCalls.Load() != 1 {
				t.Errorf("list requests = %d, want 1", fixture.listCalls.Load())
			}
		})
	}
	// Proving the total must not write playback rows or off-page counts.
	if fixture.failConfirmation.Load() || fixture.omitConfirmationCounts.Load() {
		t.Fatal("confirmation flags leaked")
	}
	cold(t)
	checkNegativeContainerPage(t, h, user, fixture.target("default", 0, 1), 0, unplayed)
	states, err := store.ListPlaybackStates(t.Context(), user.id, domain.PlaybackStateFilter{IncludeOrphaned: true})
	if want := len(fixture.episodes); err != nil || len(states) != want {
		t.Errorf("playback rows = %d, err = %v, want %d", len(states), err, want)
	}
	var rows int
	if err := h.app.DB().NewQuery("SELECT count(*) FROM item_child_counts").Row(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("child count rows = %d, want 0 when list counts are explicit", rows)
	}
}
