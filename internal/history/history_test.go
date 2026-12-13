package history

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

type fakeSource struct {
	boot        string
	minutes     map[int64]telemetry.MinuteSample
	playbacks   []telemetry.Playback
	transfers   []telemetry.Transfer
	stopped     []telemetry.Playback
	ended       []telemetry.TransferEnd
	sessions    int
	completions []telemetry.MediaBufferCompletionDTO
}

func (f *fakeSource) DrainStoppedPlaybacks(int) []telemetry.Playback {
	out := f.stopped
	f.stopped = nil
	return out
}
func (f *fakeSource) DrainEndedTransfers(int) []telemetry.TransferEnd {
	out := f.ended
	f.ended = nil
	return out
}
func (f *fakeSource) HandoffDrops() uint64 { return 0 }

func (f *fakeSource) BootID() string { return f.boot }
func (f *fakeSource) MinuteSample(t time.Time) (telemetry.MinuteSample, bool) {
	s, ok := f.minutes[t.Unix()]
	return s, ok
}
func (f *fakeSource) FinalMinuteSample(t time.Time) (telemetry.MinuteSample, bool) {
	return f.MinuteSample(t)
}
func (f *fakeSource) ActivePlaybacks() []telemetry.Playback { return f.playbacks }
func (f *fakeSource) ActiveTransfers() []telemetry.Transfer { return f.transfers }
func (f *fakeSource) ActiveSessionCount() int               { return f.sessions }
func (f *fakeSource) ActiveTransferCount() int              { return len(f.transfers) }
func (f *fakeSource) ActiveTranscodes() int                 { return 0 }
func (f *fakeSource) MediaBufferCompletionsAfter(after uint64, limit int) ([]telemetry.MediaBufferCompletionDTO, uint64, bool) {
	var out []telemetry.MediaBufferCompletionDTO
	last := after
	for i, c := range f.completions {
		seq := uint64(i + 1)
		if seq > after && len(out) < limit {
			out = append(out, c)
			last = seq
		}
	}
	return out, last, false
}

func historyApp(t *testing.T) core.App {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{DataDir: t.TempDir(), EncryptionEnv: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatal(err)
	}
	return app
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newTestRecorder(app core.App, src Source, now *time.Time) *Recorder {
	r := NewRecorder(app, src, DefaultRetention())
	r.now = func() time.Time { return *now }
	r.nextMinute = now.Truncate(time.Minute)
	return r
}

func countRows(t *testing.T, app core.App, collection, where string) int {
	t.Helper()
	var n int
	if err := app.DB().NewQuery("SELECT count(*) FROM " + collection + " WHERE " + where).Row(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRecorderFlushesClosedMinutesWithGauges(t *testing.T) {
	app := historyApp(t)
	src := &fakeSource{boot: "boot-a", sessions: 3, minutes: map[int64]telemetry.MinuteSample{
		t0.Unix(): {Start: t0, BootID: "boot-a", Requests: 120, Errors: 6, BytesOut: 75_000_000, PeakMbpsOut: 40, UpstreamRequests: 10, UpstreamLatencySumMS: 2000, UpstreamLatencyMaxMS: 600, PlaybacksPeak: 2,
			Buffer: &telemetry.MinuteBufferSample{Health: telemetry.MediaBufferHealthWarning, BudgetBytes: 1 << 30, OwnedBytesPeak: 1 << 20, ActivePeak: 2, WarningPeak: 1, UpstreamStallPeak: 1}},
	}}
	now := t0.Add(10 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)
	if n := countRows(t, app, collectionRollups, "1=1"); n != 0 {
		t.Fatalf("open minute flushed: %d rows", n)
	}
	src.sessions = 5
	now = t0.Add(50 * time.Second)
	r.Step(now)
	now = t0.Add(66 * time.Second)
	r.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionRollups, "resolution = '1m'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetInt("requests") != 120 || rec.GetInt("sessions_peak") != 5 || rec.GetString("buffer_health") != "warning" || rec.GetInt("samples") != 1 {
		t.Fatalf("row = %v", rec.FieldsData())
	}
	if !rec.GetDateTime("bucket").Time().Equal(t0) {
		t.Fatalf("bucket = %v", rec.GetDateTime("bucket"))
	}
	if st := r.Status(); st.LastMinute == nil || !st.LastMinute.Equal(t0) || st.WriteErrors != 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestSameMinuteFromTwoBootsIsMerged(t *testing.T) {
	app := historyApp(t)
	now := t0.Add(70 * time.Second)
	first := newTestRecorder(app, &fakeSource{boot: "boot-a", minutes: map[int64]telemetry.MinuteSample{t0.Unix(): {Start: t0, BootID: "boot-a", Requests: 10, PeakMbpsOut: 5}}}, &now)
	first.nextMinute, first.started, first.nextMaintain = t0, true, now.Add(time.Hour)
	first.Step(now)
	second := newTestRecorder(app, &fakeSource{boot: "boot-b", minutes: map[int64]telemetry.MinuteSample{t0.Unix(): {Start: t0, BootID: "boot-b", Requests: 7, PeakMbpsOut: 9}}}, &now)
	second.nextMinute, second.started, second.nextMaintain = t0, true, now.Add(time.Hour)
	second.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionRollups, "resolution = '1m'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetInt("requests") != 17 || rec.GetFloat("mbps_out_peak") != 9 || rec.GetInt("samples") != 1 {
		t.Fatalf("merged = %v", rec.FieldsData())
	}
}

func seedMinutes(t *testing.T, app core.App, from time.Time, n int, boot string, requests int64) {
	t.Helper()
	r := NewRecorder(app, &fakeSource{boot: boot}, DefaultRetention())
	for i := 0; i < n; i++ {
		row := rollupRow{BootID: boot, Samples: 1, Requests: requests, Errors: 1, BytesOut: 60 * 1_000_000 / 8, MbpsOutPeak: float64(i), UpstreamRequests: 2, UpstreamLatencySumMS: 200, UpstreamLatencyMaxMS: 150, PlaybacksPeak: int64(i % 3)}
		if err := r.upsertRollup(ctxDB{app.DB(), t.Context()}, resolutionMinute, from.Add(time.Duration(i)*time.Minute), row); err != nil {
			t.Fatal(err)
		}
	}
}

func dropMinutes(t *testing.T, app core.App, from, to time.Time) {
	t.Helper()
	if _, err := app.DB().NewQuery("DELETE FROM " + collectionRollups + " WHERE resolution = '1m' AND bucket >= {:from} AND bucket < {:to}").
		Bind(dbx.Params{"from": dateString(from), "to": dateString(to)}).Execute(); err != nil {
		t.Fatal(err)
	}
}

func queryMetrics(t *testing.T, app core.App, now, from, to time.Time) MetricsResult {
	t.Helper()
	q := NewReader(app, DefaultRetention())
	q.now = func() time.Time { return now }
	res, err := q.Metrics(t.Context(), from, to, 0)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func wantBoots(t *testing.T, got []BootMarker, want ...BootMarker) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("boots = %+v, want %+v", got, want)
	}
}

func TestHourRollupAggregatesClosedHours(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0, 60, "boot-a", 30)
	seedMinutes(t, app, t0.Add(time.Hour), 10, "boot-b", 30)
	now := t0.Add(time.Hour + 3*time.Minute)
	r := newTestRecorder(app, &fakeSource{boot: "boot-b"}, &now)
	r.Step(now)
	rec, err := app.FindFirstRecordByFilter(collectionRollups, "resolution = '1h'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetInt("samples") != 60 || rec.GetInt("requests") != 1800 || rec.GetFloat("mbps_out_peak") != 59 || rec.GetString("boot_id") != "boot-a" {
		t.Fatalf("hour row = %v", rec.FieldsData())
	}
	if n := countRows(t, app, collectionRollups, "resolution = '1h'"); n != 1 {
		t.Fatalf("open hour rolled up: %d", n)
	}
}

func TestMetricsQueryDerivesRatesGapsAndBoots(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0, 30, "boot-a", 60)
	seedMinutes(t, app, t0.Add(40*time.Minute), 20, "boot-b", 120)
	q := NewReader(app, DefaultRetention())
	q.now = func() time.Time { return t0.Add(time.Hour) }
	res, err := q.Metrics(context.Background(), t0, t0.Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.StepSeconds != 60 || len(res.T) != 60 || res.Resolution != "1m" {
		t.Fatalf("shape = step %d len %d res %s", res.StepSeconds, len(res.T), res.Resolution)
	}
	if v := res.Series["rps"][0]; v == nil || *v != 1 {
		t.Fatalf("rps[0] = %v", v)
	}
	if v := res.Series["mbps_out"][0]; v == nil || *v != 1 {
		t.Fatalf("mbps_out[0] = %v", v)
	}
	if res.Series["rps"][35] != nil {
		t.Fatal("gap minute must be null")
	}
	if v := res.Series["upstream_latency_avg_ms"][0]; v == nil || *v != 100 {
		t.Fatalf("latency = %v", v)
	}
	if res.Series["buffer_owned_bytes"][0] != nil {
		t.Fatal("buffer series must be null without buffer samples")
	}
	if len(res.Boots) != 2 || res.Boots[1].BootID != "boot-b" || res.Boots[1].T != t0.Add(40*time.Minute).Unix() {
		t.Fatalf("boots = %+v", res.Boots)
	}
	if res.Totals.CoveredMinutes != 50 || res.Totals.Requests != 30*60+20*120 {
		t.Fatalf("totals = %+v", res.Totals)
	}

	week, err := q.Metrics(context.Background(), t0.Add(-7*24*time.Hour), t0.Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if week.StepSeconds != 1800 || len(week.T) > maxPoints+1 {
		t.Fatalf("week step = %d points = %d", week.StepSeconds, len(week.T))
	}
	if _, err := q.Metrics(context.Background(), t0, t0, 0); err == nil {
		t.Fatal("empty range accepted")
	}
}

func TestMetricsQueryUsesHourRowsBeyondMinuteRetention(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0, 60, "boot-a", 60)
	now := t0.Add(time.Hour + 3*time.Minute)
	r := newTestRecorder(app, &fakeSource{boot: "boot-a"}, &now)
	r.Step(now)
	if _, err := app.DB().NewQuery("DELETE FROM metric_rollups WHERE resolution = '1m'").Execute(); err != nil {
		t.Fatal(err)
	}
	recent := t0.Add(29*24*time.Hour + 7*time.Minute)
	seedMinutes(t, app, recent, 1, "boot-b", 15)
	q := NewReader(app, Retention{Minute: 24 * time.Hour})
	q.now = func() time.Time { return t0.Add(30 * 24 * time.Hour) }
	res, err := q.Metrics(context.Background(), t0.Add(-24*time.Hour), t0.Add(30*24*time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Resolution != "1h" || res.StepSeconds < 3600 {
		t.Fatalf("resolution = %s step = %d", res.Resolution, res.StepSeconds)
	}
	if res.Totals.Requests != 3615 || res.Totals.CoveredMinutes != 61 {
		t.Fatalf("totals = %+v", res.Totals)
	}
	wantBoots(t, res.Boots,
		BootMarker{T: t0.Unix(), BootID: "boot-a", Resolution: resolutionHour},
		BootMarker{T: recent.Unix(), BootID: "boot-b", Resolution: resolutionMinute})
}

func TestBootMarkersPickEvidencePerHour(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0, 10, "boot-a", 60)
	seedMinutes(t, app, t0.Add(time.Hour), 30, "boot-b", 60)
	seedMinutes(t, app, t0.Add(2*time.Hour), 20, "boot-c", 60)
	rollNow := t0.Add(3*time.Hour + 3*time.Minute)
	roll := newTestRecorder(app, &fakeSource{boot: "boot-c"}, &rollNow)
	roll.Step(rollNow)
	// 11:00 keeps only its hour row, between two hours that still have minutes.
	dropMinutes(t, app, t0.Add(time.Hour), t0.Add(2*time.Hour))

	res := queryMetrics(t, app, t0.Add(40*24*time.Hour), t0.Add(-time.Hour), t0.Add(4*time.Hour))
	wantBoots(t, res.Boots,
		BootMarker{T: t0.Unix(), BootID: "boot-a", Resolution: resolutionMinute},
		BootMarker{T: t0.Add(time.Hour).Unix(), BootID: "boot-b", Resolution: resolutionHour},
		BootMarker{T: t0.Add(2 * time.Hour).Unix(), BootID: "boot-c", Resolution: resolutionMinute})
	if res.Totals.CoveredMinutes != 60 || res.Totals.Requests != 3600 {
		t.Fatalf("totals = %+v", res.Totals)
	}
}

// Retained minutes keep every restart inside one hour; once only the hour row
// survives it can name just that hour's last boot, at the hour start.
func TestBootMarkersRestartsWithinOneHour(t *testing.T) {
	app := historyApp(t)
	hour := t0
	seedMinutes(t, app, hour, 20, "boot-a", 60)
	seedMinutes(t, app, hour.Add(20*time.Minute), 20, "boot-x", 60)
	seedMinutes(t, app, hour.Add(40*time.Minute), 20, "boot-y", 60)
	rollNow := hour.Add(time.Hour + 3*time.Minute)
	roll := newTestRecorder(app, &fakeSource{boot: "boot-y"}, &rollNow)
	roll.Step(rollNow)
	now := hour.Add(40 * 24 * time.Hour)

	res := queryMetrics(t, app, now, hour.Add(-time.Hour), hour.Add(2*time.Hour))
	wantBoots(t, res.Boots,
		BootMarker{T: hour.Unix(), BootID: "boot-a", Resolution: resolutionMinute},
		BootMarker{T: hour.Add(20 * time.Minute).Unix(), BootID: "boot-x", Resolution: resolutionMinute},
		BootMarker{T: hour.Add(40 * time.Minute).Unix(), BootID: "boot-y", Resolution: resolutionMinute})
	if res.Totals.CoveredMinutes != 60 || res.Totals.Requests != 3600 {
		t.Fatalf("minute totals = %+v", res.Totals)
	}

	dropMinutes(t, app, hour, hour.Add(20*time.Minute))
	partial := queryMetrics(t, app, now, hour.Add(-time.Hour), hour.Add(2*time.Hour))
	wantBoots(t, partial.Boots, res.Boots[1:]...)
	if partial.Totals != res.Totals {
		t.Fatalf("totals after partial expiry = %+v, want %+v", partial.Totals, res.Totals)
	}

	dropMinutes(t, app, hour, hour.Add(time.Hour))
	archived := queryMetrics(t, app, now, hour.Add(-time.Hour), hour.Add(2*time.Hour))
	wantBoots(t, archived.Boots, BootMarker{T: hour.Unix(), BootID: "boot-y", Resolution: resolutionHour})
	if archived.Totals.CoveredMinutes != 60 || archived.Totals.Requests != 3600 {
		t.Fatalf("archived totals = %+v", archived.Totals)
	}
}

// An archived hour row can be a boot's first appearance while the same boot
// also has minutes later; the marker stays at the first record, once.
func TestBootMarkersKeepFirstArchivedRecord(t *testing.T) {
	app := historyApp(t)
	hour := t0
	seedMinutes(t, app, hour, 20, "boot-a", 60)
	seedMinutes(t, app, hour.Add(20*time.Minute), 20, "boot-y", 60)
	seedMinutes(t, app, hour.Add(time.Hour), 5, "boot-y", 60)
	rollNow := hour.Add(2*time.Hour + 3*time.Minute)
	roll := newTestRecorder(app, &fakeSource{boot: "boot-y"}, &rollNow)
	roll.Step(rollNow)
	dropMinutes(t, app, hour, hour.Add(time.Hour))

	res := queryMetrics(t, app, hour.Add(40*24*time.Hour), hour.Add(-time.Hour), hour.Add(3*time.Hour))
	wantBoots(t, res.Boots, BootMarker{T: hour.Unix(), BootID: "boot-y", Resolution: resolutionHour})
	if res.Totals.CoveredMinutes != 45 || res.Totals.Requests != 45*60 {
		t.Fatalf("totals = %+v", res.Totals)
	}
}

// An hour row speaks for the whole hour, so it cannot stand in for an hour the
// range clips: minutes after to would leak a restart before its time.
func TestBootMarkersNeedCompleteHourForHourFallback(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0.Add(-time.Hour), 60, "boot-prev", 60)
	seedMinutes(t, app, t0.Add(30*time.Minute), 30, "boot-late", 60)
	rollNow := t0.Add(time.Hour + 3*time.Minute)
	roll := newTestRecorder(app, &fakeSource{boot: "boot-late"}, &rollNow)
	roll.Step(rollNow)
	// 10:00 keeps only its hour row, whose last boot began at 10:30.
	dropMinutes(t, app, t0, t0.Add(time.Hour))
	now := t0.Add(40 * 24 * time.Hour)

	clipped := queryMetrics(t, app, now, t0.Add(-time.Hour), t0.Add(30*time.Minute))
	wantBoots(t, clipped.Boots, BootMarker{T: t0.Add(-time.Hour).Unix(), BootID: "boot-prev", Resolution: resolutionMinute})

	// The same archive is usable once the range covers all of 10:00.
	whole := queryMetrics(t, app, now, t0.Add(-time.Hour), t0.Add(2*time.Hour))
	wantBoots(t, whole.Boots,
		BootMarker{T: t0.Add(-time.Hour).Unix(), BootID: "boot-prev", Resolution: resolutionMinute},
		BootMarker{T: t0.Unix(), BootID: "boot-late", Resolution: resolutionHour})
}

func TestRecorderTracksPlaybackLifecycleAndBytes(t *testing.T) {
	app := historyApp(t)
	// A playback left open by a previous boot is closed as interrupted.
	col, _ := app.FindCollectionByNameOrId(collectionPlaybacks)
	stale := core.NewRecord(col)
	stale.Set("key", "old:1")
	stale.Set("boot_id", "boot-old")
	stale.Set("item_id", "old-item")
	stale.Set("started_at", t0.Add(-time.Hour))
	stale.Set("last_seen_at", t0.Add(-30*time.Minute))
	if err := app.Save(stale); err != nil {
		t.Fatal(err)
	}

	p := telemetry.Playback{SessionID: "s1", UserID: "u1", Username: "alice", Device: "TV", ItemID: "item-1", ItemName: "Pilot", SourceRef: "src", PositionTicks: 100, StartPositionTicks: 100, RunTimeTicks: 1000, PlayMethod: "DirectPlay", StartedAt: t0, LastSeen: t0}
	src := &fakeSource{boot: "boot-a", playbacks: []telemetry.Playback{p}, transfers: []telemetry.Transfer{{SessionID: "s1", UserID: "u1", ItemID: "item-1", BytesOut: 1000, StartedAt: t0}}}
	now := t0.Add(5 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)
	if got := countRows(t, app, collectionPlaybacks, "end_reason = 'interrupted'"); got != 1 {
		t.Fatalf("interrupted rows = %d", got)
	}
	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetString("username") != "alice" || rec.GetString("play_method") != "DirectPlay" || rec.GetInt("start_position_ticks") != 100 {
		t.Fatalf("created = %v", rec.FieldsData())
	}

	src.playbacks[0].PositionTicks, src.playbacks[0].LastSeen = 600, t0.Add(70*time.Second)
	src.transfers[0].BytesOut = 5000
	now = t0.Add(75 * time.Second)
	r.Step(now)
	rec, _ = app.FindRecordById(collectionPlaybacks, rec.Id)
	if rec.GetInt("position_ticks") != 600 || rec.GetInt("bytes_out") != 5000 {
		t.Fatalf("updated = %v", rec.FieldsData())
	}

	src.playbacks, src.transfers = nil, nil
	now = t0.Add(90 * time.Second)
	r.Step(now)
	rec, _ = app.FindRecordById(collectionPlaybacks, rec.Id)
	if rec.GetString("end_reason") != "ended" || !rec.GetDateTime("ended_at").Time().Equal(t0.Add(70*time.Second)) {
		t.Fatalf("ended = %v", rec.FieldsData())
	}

	q := NewReader(app, DefaultRetention())
	q.now = func() time.Time { return now }
	page, err := q.Playbacks(context.Background(), PlaybackQuery{Search: "pil"})
	if err != nil || len(page.Items) != 1 || page.Items[0].Active || page.Items[0].ItemName != "Pilot" {
		t.Fatalf("search page = %+v, %v", page, err)
	}
	sum, err := q.PlaybackSummary(context.Background(), t0.Add(-2*time.Hour), t0.Add(time.Hour))
	if err != nil || sum.Playbacks != 2 || sum.SpanSeconds != 70+1800 || len(sum.TopUsers) != 2 {
		t.Fatalf("summary = %+v, %v", sum, err)
	}
}

func TestRecorderPersistsStreamsAndDetailJoinsThem(t *testing.T) {
	app := historyApp(t)
	str := func(s string) *string { return &s }
	src := &fakeSource{boot: "boot-a", playbacks: []telemetry.Playback{{SessionID: "s1", UserID: "u1", ItemID: "item-1", StartedAt: t0, LastSeen: t0}}}
	for i := 0; i < 3; i++ {
		src.completions = append(src.completions, telemetry.MediaBufferCompletionDTO{BootID: "boot-a", StreamID: strconv.Itoa(i + 1), UserID: str("u1"), ItemID: str("item-1"), Outcome: telemetry.OutcomeSuccess, StartedAt: t0, CompletedAt: t0.Add(time.Duration(i) * time.Second), BytesWritten: 100})
	}
	src.completions[2].Outcome = telemetry.OutcomeUpstreamError
	// A client disconnect with long ordinary reads is not a problem; a
	// consumer starvation past its threshold is.
	src.completions[0].Outcome = telemetry.OutcomeDownstreamError
	src.completions[0].WaitsMS = telemetry.MediaBufferWaits{UpstreamStall: telemetry.MediaBufferWaitStat{TotalMS: 60000, MaxMS: 900}}
	src.completions[1].WaitsMS = telemetry.MediaBufferWaits{ConsumerStarvation: telemetry.MediaBufferWaitStat{TotalMS: 3000, MaxMS: 2500}}
	now := t0.Add(5 * time.Second)
	r := newTestRecorder(app, src, &now)
	r.Step(now)
	r.Step(now)
	// Only problem streams are stored.
	if n := countRows(t, app, collectionStreams, "1=1"); n != 2 {
		t.Fatalf("streams = %d", n)
	}
	q := NewReader(app, DefaultRetention())
	q.now = func() time.Time { return now }
	errs, err := q.Streams(context.Background(), StreamQuery{Outcome: "errors"})
	if err != nil || len(errs.Items) != 2 || errs.Items[0].StreamID != "3" || errs.Items[1].StreamID != "2" {
		t.Fatalf("problem streams = %+v, %v", errs, err)
	}
	pageOne, err := q.Streams(context.Background(), StreamQuery{Limit: 1})
	if err != nil || len(pageOne.Items) != 1 || !pageOne.HasMore {
		t.Fatalf("page one = %+v, %v", pageOne, err)
	}
	pageTwo, err := q.Streams(context.Background(), StreamQuery{Limit: 1, Cursor: pageOne.NextCursor})
	if err != nil || len(pageTwo.Items) != 1 || pageTwo.Items[0].StreamID != "2" || pageTwo.HasMore {
		t.Fatalf("page two = %+v, %v", pageTwo, err)
	}
	rec, err := app.FindFirstRecordByFilter(collectionPlaybacks, "item_id = 'item-1'")
	if err != nil {
		t.Fatal(err)
	}
	detail, err := q.Playback(context.Background(), rec.Id)
	if err != nil || len(detail.Streams) != 2 || !detail.Playback.Active {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	if _, err := q.Playback(context.Background(), "missing"); err != ErrNotFound {
		t.Fatalf("missing = %v", err)
	}
}

func TestRetentionDeletesExpiredRows(t *testing.T) {
	app := historyApp(t)
	seedMinutes(t, app, t0, 2, "boot-a", 1)
	now := t0.Add(31 * 24 * time.Hour)
	r := newTestRecorder(app, &fakeSource{boot: "boot-a"}, &now)
	r.Step(now)
	if n := countRows(t, app, collectionRollups, "resolution = '1m'"); n != 0 {
		t.Fatalf("expired minute rows kept: %d", n)
	}
	if n := countRows(t, app, collectionRollups, "resolution = '1h'"); n != 1 {
		t.Fatalf("hour rows = %d (rollup must precede minute retention)", n)
	}
	_ = dbx.Params{}
}
