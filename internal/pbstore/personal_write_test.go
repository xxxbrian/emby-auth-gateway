package pbstore

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

type firstPersonalWriteApp struct {
	core.App
	ctx        context.Context
	collection string
	misses     atomic.Int32
	bothMissed chan struct{}
}

func (a *firstPersonalWriteApp) FindRecordsByFilter(collection any, filter, order string, limit, offset int, params ...dbx.Params) ([]*core.Record, error) {
	records, err := a.App.FindRecordsByFilter(collection, filter, order, limit, offset, params...)
	if err != nil || collection != a.collection || len(records) != 0 {
		return records, err
	}
	if a.misses.Add(1) == 2 {
		close(a.bothMissed)
	}
	select {
	case <-a.bothMissed:
		return records, nil
	case <-a.ctx.Done():
		return nil, a.ctx.Err()
	}
}

func TestConcurrentFirstPersonalWrites(t *testing.T) {
	for _, collection := range []string{"user_item_data", "display_preferences"} {
		t.Run(collection, func(t *testing.T) {
			app := newTestApp(t)
			userID := createGatewayUser(t, app, "alice", "personal-user")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := New(&firstPersonalWriteApp{App: app, ctx: ctx, collection: collection, bothMissed: make(chan struct{})})
			start := make(chan struct{})
			results := make(chan error, 2)
			for range 2 {
				go func() {
					<-start
					if collection == "user_item_data" {
						results <- store.SavePlaybackState(ctx, domain.PlaybackState{GatewayUserID: userID, ItemID: "item-1", PlaybackPositionTicks: 100})
					} else {
						results <- store.SaveDisplayPreference(ctx, domain.DisplayPreference{GatewayUserID: userID, PreferenceID: "home", Client: "web", PayloadJSON: `{}`})
					}
				}()
			}
			close(start)
			for range 2 {
				if err := <-results; err != nil {
					t.Errorf("upsert %s: %v", collection, err)
				}
			}
			records, err := app.FindAllRecords(collection)
			if err != nil || len(records) != 1 {
				t.Fatalf("stored rows = %d, err = %v, want 1 row", len(records), err)
			}
		})
	}
}

func TestConcurrentPersonalWritesPreserveProgressAndEnrichment(t *testing.T) {
	metadataRequested := make(chan struct{})
	releaseMetadata := make(chan struct{})
	var stagedLookup atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/Users/backend-user/Items/item-1" {
			t.Errorf("unexpected metadata path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !stagedLookup.Swap(true) {
			close(metadataRequested)
			select {
			case <-releaseMetadata:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Id":"item-1"}`)
	}))
	defer backend.Close()

	app := personalWriteUpstream(t, backend.URL)
	store, handler, userID := personalWriteHandler(t, app)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	favorite := make(chan *httptest.ResponseRecorder, 1)
	favoriteDone := make(chan struct{})
	go func() {
		defer close(favoriteDone)
		favorite <- postPersonalData(ctx, handler, "/Users/personal-user/FavoriteItems/item-1", nil)
	}()
	defer func() {
		cancel()
		select {
		case <-releaseMetadata:
		default:
			close(releaseMetadata)
		}
		<-favoriteDone
	}()
	select {
	case <-metadataRequested:
	case response := <-favorite:
		t.Fatalf("favorite returned before metadata lookup: %d %s", response.Code, response.Body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := store.FindPlaybackState(ctx, userID, "item-1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("state while metadata is pending: %v, want ErrNotFound", err)
	}
	progress := postPersonalData(ctx, handler, "/Sessions/Playing/Progress", strings.NewReader(`{
		"ItemId":"item-1","PositionTicks":120000,"PlayedPercentage":20,
		"Item":{"Id":"item-1","Name":"Episode one","Type":"Episode","SeriesId":"series-1","RunTimeTicks":600000}
	}`))
	if progress.Code != http.StatusNoContent {
		t.Fatalf("progress status = %d, body = %s", progress.Code, progress.Body)
	}
	rating := postPersonalData(ctx, handler, "/Users/personal-user/Items/item-1/Rating", strings.NewReader(`{"Likes":false}`))
	if rating.Code != http.StatusOK {
		t.Fatalf("rating status = %d, body = %s", rating.Code, rating.Body)
	}
	_, err := app.DB().NewQuery(`CREATE TRIGGER favorite_owns_its_columns
		BEFORE UPDATE OF playback_position_ticks, played_percentage, played_percentage_set, likes, likes_set, item_name ON user_item_data
		BEGIN SELECT RAISE(ABORT, 'unowned columns in favorite write'); END`).Execute()
	if err != nil {
		t.Fatal(err)
	}
	close(releaseMetadata)
	select {
	case response := <-favorite:
		if response.Code != http.StatusOK {
			t.Fatalf("favorite status = %d, body = %s", response.Code, response.Body)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	state, err := store.FindPlaybackState(ctx, userID, "item-1")
	if err != nil {
		t.Fatal(err)
	}
	if !state.IsFavorite || state.PlaybackPositionTicks != 120000 || state.PlayedPercentage == nil || *state.PlayedPercentage != 20 {
		t.Errorf("favorite or progress was lost: %#v", state)
	}
	if state.Likes == nil || *state.Likes {
		t.Errorf("explicit dislike was lost: %v", state.Likes)
	}
	if state.ItemName != "Episode one" || state.SeriesID != "series-1" || state.RunTimeTicks != 600000 || state.Fingerprint == "" {
		t.Errorf("metadata was lost: %#v", state)
	}
}

func TestConcurrentStoppedPlaybackUsesCurrentEffectiveRuntime(t *testing.T) {
	metadataRequested := make(chan struct{})
	releaseMetadata := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(metadataRequested)
		select {
		case <-releaseMetadata:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Id":"item-1","Type":"Movie","RunTimeTicks":10000000}`)
	}))
	defer backend.Close()
	store, handler, userID := personalWriteHandler(t, personalWriteUpstream(t, backend.URL))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	stopped := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		stopped <- postPersonalData(ctx, handler, "/Sessions/Playing/Stopped", strings.NewReader(`{"ItemId":"item-1"}`))
	}()
	select {
	case <-metadataRequested:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	progress := postPersonalData(ctx, handler, "/Sessions/Playing/Progress", strings.NewReader(`{
		"ItemId":"item-1", "PositionTicks":6000000000,
		"Item":{"Id":"item-1","Name":"Movie","Type":"Movie","RunTimeTicks":6000000000}
	}`))
	if progress.Code != http.StatusNoContent {
		t.Fatalf("progress status = %d, body = %s", progress.Code, progress.Body)
	}
	close(releaseMetadata)
	select {
	case response := <-stopped:
		if response.Code != http.StatusNoContent {
			t.Fatalf("stop status = %d, body = %s", response.Code, response.Body)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	state, err := store.FindPlaybackState(ctx, userID, "item-1")
	if err != nil || !state.Played || state.PlayCount != 1 || state.PlaybackPositionTicks != 0 ||
		state.PlayedPercentage == nil || *state.PlayedPercentage != 100 || state.RunTimeTicks != 6000000000 {
		t.Fatalf("stopped state = %#v, err = %v, want one completion using current runtime", state, err)
	}
}

func TestPersonalWriteBoundsUnicodeMetadata(t *testing.T) {
	store, handler, userID := personalWriteHandler(t, newTestApp(t))
	title := strings.Repeat("映", 255)
	series := strings.Repeat("画", 255)
	body := fmt.Sprintf(`{"ItemId":"item-1","PositionTicks":100,"Item":{"Name":%q,"Type":"Episode","SeriesId":"series-1","SeriesName":%q}}`, title+"題", series+"題")
	response := postPersonalData(t.Context(), handler, "/Sessions/Playing/Progress", strings.NewReader(body))
	if response.Code != http.StatusNoContent {
		t.Fatalf("progress status = %d, body = %s", response.Code, response.Body)
	}
	state, err := store.FindPlaybackState(t.Context(), userID, "item-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.ItemName != title || state.SeriesName != series {
		t.Errorf("stored name lengths = (%d, %d), want the first 255 runes of each", utf8.RuneCountInString(state.ItemName), utf8.RuneCountInString(state.SeriesName))
	}
	if state.Fingerprint == "" || !utf8.ValidString(state.Fingerprint) || len(state.Fingerprint) > 255 ||
		!gateway.MediaFingerprintMatches(state.Fingerprint, "Episode", title+"題", "series-1") ||
		gateway.MediaFingerprintMatches(state.Fingerprint, "Episode", title+"題", "series-2") {
		t.Errorf("stored fingerprint does not preserve item identity: %q", state.Fingerprint)
	}
}

func TestPersonalReadSkipsUnchangedBoundedMetadata(t *testing.T) {
	t.Parallel()
	title := strings.Repeat("映", 255)
	series := strings.Repeat("画", 255)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/Users/backend-user/Items/item-1" {
			t.Errorf("unexpected metadata path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Id":"item-1","Name":%q,"Type":"Episode","SeriesId":"series-1","SeriesName":%q}`, title+"題", series+"題")
	}))
	defer backend.Close()

	app := personalWriteUpstream(t, backend.URL)
	store, handler, userID := personalWriteHandler(t, app)
	seed := postPersonalData(t.Context(), handler, "/Sessions/Playing/Progress", strings.NewReader(`{
		"ItemId":"item-1","PositionTicks":120000,
		"Item":{"Id":"item-1","Name":"Initial title","Type":"Episode","SeriesId":"series-1","SeriesName":"Initial series"}
	}`))
	if seed.Code != http.StatusNoContent {
		t.Fatalf("seed status = %d, body = %s", seed.Code, seed.Body)
	}
	load := func() {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/emby/Users/personal-user/Items/item-1?api_key=personal-token", nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET status = %d, body = %s", response.Code, response.Body)
		}
		var item struct {
			Name       string `json:"Name"`
			SeriesName string `json:"SeriesName"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil {
			t.Fatal(err)
		}
		if item.Name != title+"題" || item.SeriesName != series+"題" {
			t.Fatalf("GET returned %d item and %d series name runes, want both full upstream names", utf8.RuneCountInString(item.Name), utf8.RuneCountInString(item.SeriesName))
		}
	}
	load()
	state, err := store.FindPlaybackState(t.Context(), userID, "item-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.ItemName != title || state.SeriesName != series {
		t.Fatal("first GET did not persist both bounded names")
	}

	updates := trackPersonalRowUpdates(t, app)
	load()
	load()
	if count := updates(); count != 0 {
		t.Fatalf("two unchanged GETs updated %d personal rows, want zero", count)
	}
}

func trackPersonalRowUpdates(t *testing.T, app core.App) func() int {
	t.Helper()
	for _, query := range []string{
		`CREATE TABLE personal_row_updates (item_id TEXT NOT NULL)`,
		`CREATE TRIGGER track_personal_updates AFTER UPDATE ON user_item_data
		BEGIN INSERT INTO personal_row_updates VALUES (NEW.item_id); END`,
	} {
		if _, err := app.DB().NewQuery(query).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	return func() int {
		t.Helper()
		var count int
		if err := app.DB().NewQuery("SELECT count(*) FROM personal_row_updates").Row(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
}

func TestDisplayPreferenceHandlerSizeBoundary(t *testing.T) {
	store, handler, userID := personalWriteHandler(t, newTestApp(t))
	const limit = 1 << 20
	const path = "/DisplayPreferences/home"
	payload := `"` + strings.Repeat("a", limit-2) + `"`
	response := postPersonalData(t.Context(), handler, path, strings.NewReader(payload))
	if response.Code != http.StatusOK {
		t.Fatalf("status at limit = %d, want 200", response.Code)
	}

	oversized := `"` + strings.Repeat("b", limit-1) + `"`
	for _, test := range []struct {
		name string
		body io.Reader
	}{
		{name: "declared length", body: strings.NewReader(oversized)},
		{name: "unknown length", body: io.NopCloser(strings.NewReader(oversized))},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := postPersonalData(t.Context(), handler, path, test.body)
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("oversized preference status = %d, want 413", response.Code)
			}
		})
	}
	preference, err := store.FindDisplayPreference(t.Context(), userID, "home", "web")
	if err != nil || preference.PayloadJSON != payload {
		t.Fatalf("preference at the limit did not survive rejected writes: %v", err)
	}
}

func personalWriteHandler(t *testing.T, app core.App) (*Store, http.Handler, string) {
	t.Helper()
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "personal-user")
	user, err := store.AuthenticateGatewayUser(t.Context(), "alice", "test-pass")
	if err != nil {
		t.Fatal(err)
	}
	err = store.SaveSession(t.Context(), &domain.Session{
		GatewayTokenHash: gateway.HashToken("personal-token"), GatewayUserID: userID,
		SyntheticUserID: "personal-user", Client: "web", ExpiresAt: time.Now().Add(time.Hour),
	}, user.AuthFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return store, gateway.NewServer(gateway.Config{}, store), userID
}

func personalWriteUpstream(t *testing.T, baseURL string) core.App {
	t.Helper()
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	source.Set("backend_user_id", "backend-user")
	source.Set("backend_token", "backend-token")
	source.Set("auth_generation_id", "test-generation")
	now := time.Now().UTC()
	source.Set("token_updated_at", now)
	source.Set("last_login_at", now)
	if err := app.Save(source); err != nil {
		t.Fatal(err)
	}
	createUpstreamEndpoint(t, app, source.Id, "primary", baseURL+"/emby", true)
	return app
}

func postPersonalData(ctx context.Context, handler http.Handler, path string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/emby"+path+"?api_key=personal-token", body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
