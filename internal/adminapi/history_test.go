package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

type fakeHistory struct {
	from, to time.Time
	step     time.Duration
	pq       history.PlaybackQuery
	sq       history.StreamQuery
	err      error
}

func (f *fakeHistory) Metrics(_ context.Context, from, to time.Time, step time.Duration) (history.MetricsResult, error) {
	f.from, f.to, f.step = from, to, step
	return history.MetricsResult{StepSeconds: 60, T: []int64{1}}, f.err
}
func (f *fakeHistory) PlaybackSummary(_ context.Context, from, to time.Time) (history.PlaybackSummary, error) {
	f.from, f.to = from, to
	return history.PlaybackSummary{Playbacks: 3}, f.err
}
func (f *fakeHistory) Playbacks(_ context.Context, q history.PlaybackQuery) (history.PlaybackPage, error) {
	f.pq = q
	return history.PlaybackPage{Items: []history.PlaybackRow{}}, f.err
}
func (f *fakeHistory) Playback(_ context.Context, id string) (history.PlaybackDetail, error) {
	if id == "missing" {
		return history.PlaybackDetail{}, history.ErrNotFound
	}
	return history.PlaybackDetail{Playback: history.PlaybackRow{ID: id}}, f.err
}
func (f *fakeHistory) Streams(_ context.Context, q history.StreamQuery) (history.StreamPage, error) {
	f.sq = q
	return history.StreamPage{Items: []history.StreamRow{}}, f.err
}

func historyHandler(t *testing.T, h HistoryReader, reg *telemetry.Registry) (http.Handler, *http.Cookie, *adminauth.Store) {
	t.Helper()
	app := newTestApp(t)
	superuser := createSuperuser(t, app, "history@example.test", "SuperSecret1!")
	token, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	sessions := adminauth.NewStore(10)
	server, err := New(Config{App: app, AcquireReconfigure: noMediaGate, Sessions: sessions, Query: adminquery.New(app, 2), History: h, Telemetry: reg,
		HistoryStatus: func() history.Status { return history.Status{Running: true, BootID: "b"} }})
	if err != nil {
		t.Fatal(err)
	}
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	server.Mount(r)
	handler, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"token": token})
	rec := httptest.NewRecorder()
	req := withSameOrigin(httptest.NewRequest(http.MethodPost, "/admin/api/v1/session", bytes.NewReader(body)))
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminauth.CookieDev || c.Name == adminauth.CookieSecure {
			return handler, c, sessions
		}
	}
	t.Fatalf("no session cookie: %d %s", rec.Code, rec.Body.String())
	return nil, nil, nil
}

func get(t *testing.T, h http.Handler, c *http.Cookie, url string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	req.AddCookie(c)
	h.ServeHTTP(rec, req)
	return rec
}

func TestHistoryRoutesValidateAndForward(t *testing.T) {
	fake := &fakeHistory{}
	h, cookie, _ := historyHandler(t, fake, nil)

	rec := get(t, h, cookie, "/admin/api/v1/history/metrics?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z&step=300")
	if rec.Code != 200 || !fake.from.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || fake.step != 5*time.Minute {
		t.Fatalf("metrics code=%d from=%v step=%v body=%s", rec.Code, fake.from, fake.step, rec.Body.String())
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/metrics?from=nope"); rec.Code != 400 {
		t.Fatalf("bad from code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/metrics?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z"); rec.Code != 400 {
		t.Fatalf("reversed range code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/metrics"); rec.Code != 200 || fake.to.Sub(fake.from) != 24*time.Hour {
		t.Fatalf("default window = %v", fake.to.Sub(fake.from))
	}

	if rec := get(t, h, cookie, "/admin/api/v1/history/playbacks?user_id=u1&q=pilot&limit=20"); rec.Code != 200 || fake.pq.UserID != "u1" || fake.pq.Search != "pilot" || fake.pq.Limit != 20 {
		t.Fatalf("playbacks code=%d q=%+v", rec.Code, fake.pq)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/playbacks?q="+strings.Repeat("x", 300)); rec.Code != 400 {
		t.Fatalf("long filter code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/playbacks/missing"); rec.Code != 404 {
		t.Fatalf("missing playback code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/streams?outcome=errors"); rec.Code != 200 || fake.sq.Outcome != "errors" {
		t.Fatalf("streams code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/streams?outcome=bogus"); rec.Code != 400 {
		t.Fatalf("bad outcome code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/summary"); rec.Code != 200 || fake.to.Sub(fake.from) != 7*24*time.Hour {
		t.Fatalf("summary code=%d", rec.Code)
	}
	fake.err = history.ErrInvalidCursor
	if rec := get(t, h, cookie, "/admin/api/v1/history/playbacks?cursor=x"); rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_cursor") {
		t.Fatalf("cursor error code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/status"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"running":true`) {
		t.Fatalf("status code=%d", rec.Code)
	}
}

func TestHistoryRoutesRequireSessionAndConfiguredHistory(t *testing.T) {
	h, cookie, _ := historyHandler(t, nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/api/v1/history/metrics", nil))
	if rec.Code != 401 {
		t.Fatalf("anonymous code=%d", rec.Code)
	}
	if rec := get(t, h, cookie, "/admin/api/v1/history/metrics"); rec.Code != 503 {
		t.Fatalf("unconfigured code=%d", rec.Code)
	}
}

func TestHistoryMetricsSeriesContract(t *testing.T) {
	reader := history.NewReader(newTestApp(t), history.DefaultRetention())
	handler, cookie, _ := historyHandler(t, reader, nil)
	rec := get(t, handler, cookie, "/admin/api/v1/history/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var result history.MetricsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.T) == 0 || len(result.Series["rps"]) != len(result.T) {
		t.Fatalf("metrics response missing request series: %s", rec.Body.String())
	}
	for _, name := range []string{"userdata_fails_per_min", "overlay_fails_per_min"} {
		if _, present := result.Series[name]; present {
			t.Errorf("metrics response contains retired series %q", name)
		}
	}
}

func TestLiveStreamFramesCarryPlaybacksWithoutSeries(t *testing.T) {
	reg := telemetry.New(nil)
	h, cookie, sessions := historyHandler(t, nil, reg)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/admin/api/v1/live", nil).WithContext(ctx)
	req.AddCookie(cookie)
	w := newFirstSSEWriter()
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, req) }()
	frame := <-w.firstFrame
	cancel()
	<-done
	var live struct {
		Overview  map[string]json.RawMessage `json:"overview"`
		Playbacks []any                      `json:"playbacks"`
		Transfers []any                      `json:"transfers"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: "))), &live); err != nil {
		t.Fatalf("frame %q: %v", frame, err)
	}
	if live.Playbacks == nil || live.Transfers == nil || live.Overview["capacity"] == nil {
		t.Fatalf("frame = %s", frame)
	}
	var reliability map[string]int64
	if err := json.Unmarshal(live.Overview["reliability"], &reliability); err != nil {
		t.Fatalf("decode live reliability: %v", err)
	}
	for _, name := range []string{"userdata_write_fail_5m", "overlay_fail_5m"} {
		if _, present := reliability[name]; !present {
			t.Errorf("live response missing reliability counter %q", name)
		}
	}
	var series struct {
		RPS []any `json:"rps"`
	}
	_ = json.Unmarshal(live.Overview["series"], &series)
	if len(series.RPS) != 0 {
		t.Fatal("live frame must not carry chart series")
	}
	if w.header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type = %q", w.header.Get("Content-Type"))
	}
	_ = sessions
}
