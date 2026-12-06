package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
)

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
	for _, state := range []gateway.PlaybackState{
		{ItemID: "stable", ItemName: "Stable", ItemType: "Series", Fingerprint: "v1:type=series", LastSeenAt: &seenAt, IsFavorite: true},
		{ItemID: "changed", ItemName: "Old title", ItemType: "Series", Fingerprint: "v1:type=series", LastSeenAt: &seenAt, IsFavorite: true},
	} {
		if _, err := store.UpdatePlaybackState(t.Context(), user.id, state.ItemID, func(current *gateway.PlaybackState) {
			state.GatewayUserID, state.SyntheticUserID = user.id, user.syntheticID
			*current = state
		}); err != nil {
			t.Fatal(err)
		}
	}
	for index := range 6 {
		id := "show-" + strconv.Itoa(index)
		if _, err := store.UpdatePlaybackState(t.Context(), user.id, id+"-episode", func(state *gateway.PlaybackState) {
			state.ItemType, state.SeriesID, state.Played = "Episode", id, true
		}); err != nil {
			t.Fatal(err)
		}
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
	var page []struct {
		ID       string
		UserData map[string]any
	}
	if err := json.Unmarshal(payload, &page); err != nil || len(page) != len(items) {
		t.Fatalf("latest page = %s, err = %v, want %d items", payload, err, len(items))
	}
	if page[0].UserData["IsFavorite"] != true || page[1].UserData["IsFavorite"] != true ||
		page[2].UserData["Played"] != false || page[2].UserData["UnplayedItemCount"] != nil ||
		page[3].UserData["UnplayedItemCount"] != float64(3) {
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
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			t.Parallel()
			requested, reply := make(chan struct{}), make(chan struct{})
			h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(requested)
				select {
				case <-reply:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"Items":[{"Id":"first","Name":"First","Type":"Movie"},{"Id":"second","Name":"Second","Type":"Movie"}],"TotalRecordCount":2}`)
			}))
			user := h.loginUser(t, "alice", "syn-alice")
			store := pbstore.New(h.app)
			for index, id := range []string{"first", "second"} {
				if _, err := store.UpdatePlaybackState(t.Context(), user.id, id, func(state *gateway.PlaybackState) {
					state.ItemName, state.ItemType, state.PlaybackPositionTicks = "Old", "Movie", 100
					state.SyntheticUserID = user.syntheticID
					state.UpdatedAt = time.Date(2024, 1, 2-index, 0, 0, 0, 0, time.UTC)
				}); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/emby/Users/syn-alice/Items/Resume", nil)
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
				t.Fatalf("Resume returned before resolving: %d %s", response.Code, response.Body)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			updated := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
			_, err := store.UpdatePlaybackState(ctx, user.id, "first", func(state *gateway.PlaybackState) {
				disliked := false
				state.IsFavorite, state.Likes, state.PlayCount = true, &disliked, 2
				state.PlaybackPositionTicks, state.UpdatedAt = 200, updated
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.app.DB().NewQuery(`CREATE TRIGGER resolution_owns_metadata
				BEFORE UPDATE OF is_favorite, likes, likes_set, play_count, playback_position_ticks, updated ON user_item_data
				BEGIN SELECT RAISE(ABORT, 'resolution updated playback columns'); END`).Execute(); err != nil {
				t.Fatal(err)
			}
			if rollback {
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
			if rollback {
				wantStatus, wantTitle = http.StatusInternalServerError, "Old"
			}
			if response.Code != wantStatus {
				t.Fatalf("Resume status = %d, want %d: %s", response.Code, wantStatus, response.Body)
			}
			first, err := store.FindPlaybackState(ctx, user.id, "first")
			if err != nil || first.ItemName != wantTitle || !first.IsFavorite || first.Likes == nil || *first.Likes ||
				first.PlayCount != 2 || first.PlaybackPositionTicks != 200 || !first.UpdatedAt.Equal(updated) {
				t.Errorf("state after batch = %+v, err = %v, want title %q with concurrent playback and flags", first, err, wantTitle)
			}
			if !rollback {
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
	projection := map[string]any{"Overview": "Requested projection", "PrimaryImageAspectRatio": 1.5, "CanDelete": true, "MediaSourceCount": float64(1)}
	series := map[string]string{"0": "show-a", "5": "", "17": "show-a", "42": "show-b"}
	h := newPersonalDataHarnessWithUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("ParentId") != "library" || query.Get("Recursive") != "true" {
			t.Errorf("upstream missing library scope: %s", r.URL)
		}
		items := []map[string]any{}
		for _, id := range strings.Split(query.Get("Ids"), ",") {
			if seriesID, exists := series[id]; exists {
				item := map[string]any{"Id": id}
				fields := query.Get("Fields")
				if fields == "" || slices.Contains(strings.Split(fields, ","), "Type") {
					item["Type"] = "Episode"
					if seriesID == "" {
						item["Type"] = "Movie"
					}
				}
				if (fields == "" || strings.Contains(fields, "SeriesId")) && seriesID != "" {
					item["SeriesId"] = seriesID
				}
				for field, value := range projection {
					if strings.Contains(fields, field) {
						item[field] = value
					}
				}
				items = append(items, item)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items)})
	}))
	user := h.loginUser(t, "alice", "syn-alice")
	store := pbstore.New(h.app)
	for index := range 60 {
		if _, err := store.UpdatePlaybackState(t.Context(), user.id, strconv.Itoa(index), func(state *gateway.PlaybackState) {
			state.IsFavorite, state.PlaybackPositionTicks = true, 100
			state.UpdatedAt = time.Unix(int64(60-index), 0)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		endpoint, fields string
		want             []string
	}{
		{"Items/Resume?", "Overview", []string{"0", "42"}},
		{"Items/Resume?", webFields, []string{"0", "42"}},
		{"Items?IsFavorite=true&", "Overview", []string{"0", "17", "42"}},
		{"Items?IsFavorite=true&", webFields, []string{"0", "17", "42"}},
	} {
		for _, page := range [][2]int{{1, 0}, {1, 1}, {1, 2}, {2, 0}, {2, 2}, {5, 0}, {20, 0}, {100, 0}} {
			limit, start := page[0], page[1]
			path := fmt.Sprintf("/emby/Users/syn-alice/%sParentId=library&Recursive=true&IncludeItemTypes=Episode&Fields=%s&Limit=%d&StartIndex=%d", test.endpoint, test.fields, limit, start)
			var result struct {
				Items            []map[string]any
				TotalRecordCount int
			}
			if err := json.Unmarshal(h.do(t, user, http.MethodGet, path, "", http.StatusOK), &result); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range result.Items {
				id, _ := item["Id"].(string)
				ids = append(ids, id)
				if slices.ContainsFunc(strings.Split(test.fields, ","), func(field string) bool { return item[field] != projection[field] }) {
					t.Errorf("%s item %s lost its projection: %v", path, id, item)
				}
			}
			want := test.want[min(start, len(test.want)):min(start+limit, len(test.want))]
			if !slices.Equal(ids, want) || result.TotalRecordCount != len(test.want) {
				t.Errorf("%s: page = %v, total = %d, want %v, %d", path, ids, result.TotalRecordCount, want, len(test.want))
			}
			if test.endpoint == "Items/Resume?" && page == [2]int{1, 0} {
				offPage, err := store.FindPlaybackState(t.Context(), user.id, "17")
				if err != nil || offPage.SeriesID != "" || offPage.LastSeenAt != nil {
					t.Errorf("verification repaired off-page episode: %+v, err = %v", offPage, err)
				}
			}
		}
	}
}
