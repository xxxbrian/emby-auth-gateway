package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

const (
	tickInterval        = 10 * time.Second
	minuteGrace         = 5 * time.Second
	maxMinutesPerStep   = 1440
	playbackWriteEvery  = time.Minute
	endedGrace          = 30 * time.Second
	streamBatch         = 256
	maintenanceInterval = 10 * time.Minute
	hourRollupGrace     = 2 * time.Minute
	maxHoursPerRollup   = 24 * 400
)

// Status is the recorder's self-report for the admin System page.
type Status struct {
	Running           bool       `json:"running"`
	BootID            string     `json:"boot_id"`
	StartedAt         time.Time  `json:"started_at"`
	LastMinute        *time.Time `json:"last_minute,omitempty"`
	LastMaintenanceAt *time.Time `json:"last_maintenance_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	LastErrorAt       *time.Time `json:"last_error_at,omitempty"`
	WriteErrors       uint64     `json:"write_errors"`
	StreamGaps        uint64     `json:"stream_gaps"`
	// HandoffDrops counts ended transfers and stopped playbacks telemetry
	// dropped because the recorder did not drain them in time.
	HandoffDrops uint64 `json:"handoff_drops"`
	Retention    struct {
		MinuteDays   int `json:"minute_days"`
		HourDays     int `json:"hour_days"`
		PlaybackDays int `json:"playback_days"`
		StreamDays   int `json:"stream_days"`
	} `json:"retention"`
}

// Recorder samples telemetry every 10 seconds and persists closed minutes,
// playback sessions, and problem media streams. Each cycle's rows are written
// in one transaction. All state below mu is owned by the single Run goroutine
// except status.
type Recorder struct {
	app core.App
	src Source
	ret Retention
	now func() time.Time
	log *slog.Logger

	mu     sync.Mutex
	status Status

	gauges         map[int64]*gaugePeaks
	nextMinute     time.Time
	pendingMinutes []minuteRow
	playbacks      map[string]*trackedPlayback
	// transferBytes is the BytesOut of each live transfer (by meter id)
	// already added to a playback.
	transferBytes map[uint64]int64
	streamCursor  uint64
	nextMaintain  time.Time
	started       bool
}

type gaugePeaks struct{ sessions, transfers, transcodes int }

type minuteRow struct {
	bucket time.Time
	row    rollupRow
}

type trackedPlayback struct {
	key       string
	record    *core.Record
	sessionID string
	userID    string
	itemID    string
	startedAt time.Time
	lastWrite time.Time
	dirty     bool
	urgent    bool // first write or pause change: do not wait for the cadence
	// closedAt is when the recorder ended the playback; it stays tracked
	// for endedGrace so bytes of transfers that finish after the stop
	// report are still added.
	closedAt time.Time
}

func (t *trackedPlayback) ended() bool { return !t.closedAt.IsZero() }

// cycle collects one Step's writes so they commit in one transaction.
type cycle struct {
	minutes   []minuteRow
	playbacks []*trackedPlayback
	streams   []*core.Record
}

func (c *cycle) empty() bool {
	return len(c.minutes) == 0 && len(c.playbacks) == 0 && len(c.streams) == 0
}

// NewRecorder builds a recorder. Call Run on its own goroutine.
func NewRecorder(app core.App, src Source, ret Retention) *Recorder {
	r := &Recorder{
		app:           app,
		src:           src,
		ret:           ret,
		now:           func() time.Time { return time.Now().UTC() },
		log:           app.Logger(),
		gauges:        map[int64]*gaugePeaks{},
		playbacks:     map[string]*trackedPlayback{},
		transferBytes: map[uint64]int64{},
	}
	r.status.Retention.MinuteDays = days(ret.Minute)
	r.status.Retention.HourDays = days(ret.Hour)
	r.status.Retention.PlaybackDays = days(ret.Playback)
	r.status.Retention.StreamDays = days(ret.Stream)
	return r
}

func days(d time.Duration) int { return int(d / (24 * time.Hour)) }

// Status returns a copy of the recorder self-report.
func (r *Recorder) Status() Status {
	if r == nil {
		return Status{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Run records until ctx is done.
func (r *Recorder) Run(ctx context.Context) {
	r.Step(r.now())
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			r.mu.Lock()
			r.status.Running = false
			r.mu.Unlock()
			return
		case <-ticker.C:
			r.Step(r.now())
		}
	}
}

// Step performs one sampling cycle at now. It is exported for tests.
func (r *Recorder) Step(now time.Time) {
	// History is best-effort: an unavailable database (startup or shutdown)
	// skips the cycle, and a failure can never take the gateway down.
	if !r.app.IsBootstrapped() {
		return
	}
	defer func() {
		if v := recover(); v != nil {
			r.noteError("history step", fmt.Errorf("panic: %v", v))
		}
	}()
	now = now.UTC()
	if !r.started {
		r.start(now)
	}
	r.sampleGauges(now)
	c := &cycle{}
	r.collectMinutes(now, c)
	r.trackPlaybacks(now, c)
	r.collectStreams(c)
	r.commit(now, c)
	r.pruneEnded(now)
	drops := r.src.HandoffDrops()
	r.mu.Lock()
	r.status.HandoffDrops = drops
	r.mu.Unlock()
	if !now.Before(r.nextMaintain) {
		r.nextMaintain = now.Add(maintenanceInterval)
		r.maintain(now)
	}
}

func (r *Recorder) start(now time.Time) {
	r.started = true
	r.nextMinute = now.Truncate(time.Minute)
	r.nextMaintain = now
	boot := r.src.BootID()
	r.mu.Lock()
	r.status.Running, r.status.BootID, r.status.StartedAt = true, boot, now
	r.mu.Unlock()
	// Playbacks that were open when a previous process stopped can never be
	// observed again; close them at their last report.
	_, err := r.app.DB().NewQuery("UPDATE " + collectionPlaybacks + " SET end_reason = 'interrupted', ended_at = last_seen_at WHERE end_reason = '' AND boot_id != {:boot}").Bind(dbx.Params{"boot": boot}).Execute()
	r.noteError("close interrupted playbacks", err)
}

func (r *Recorder) noteError(op string, err error) {
	if err == nil {
		return
	}
	now := r.now()
	r.mu.Lock()
	r.status.WriteErrors++
	r.status.LastError = op + ": " + err.Error()
	r.status.LastErrorAt = &now
	r.mu.Unlock()
	r.log.Warn("Admin history write failed", "op", op, "error", err)
}

func (r *Recorder) sampleGauges(now time.Time) {
	key := now.Truncate(time.Minute).Unix()
	g := r.gauges[key]
	if g == nil {
		g = &gaugePeaks{}
		r.gauges[key] = g
	}
	g.sessions = max(g.sessions, r.src.ActiveSessionCount())
	g.transfers = max(g.transfers, r.src.ActiveTransferCount())
	g.transcodes = max(g.transcodes, r.src.ActiveTranscodes())
}

// collectMinutes queues every closed minute, after any minute rows whose
// previous commit failed.
func (r *Recorder) collectMinutes(now time.Time, c *cycle) {
	c.minutes = append(c.minutes, r.pendingMinutes...)
	r.pendingMinutes = nil
	for i := 0; i < maxMinutesPerStep && !r.nextMinute.Add(time.Minute+minuteGrace).After(now); i++ {
		minute := r.nextMinute
		sample, ok := r.src.MinuteSample(minute)
		gauges := r.gauges[minute.Unix()]
		delete(r.gauges, minute.Unix())
		r.nextMinute = minute.Add(time.Minute)
		if !ok && gauges == nil {
			continue
		}
		if !ok {
			sample = telemetry.MinuteSample{Start: minute, BootID: r.src.BootID()}
		}
		c.minutes = append(c.minutes, minuteRow{bucket: minute, row: rowFromSample(sample, gauges)})
	}
	// Drop gauge buckets that can no longer be flushed.
	for key := range r.gauges {
		if key < r.nextMinute.Unix() {
			delete(r.gauges, key)
		}
	}
}

// commit writes the cycle in one transaction. A row that fails is logged and
// skipped; a failed transaction leaves playbacks dirty and minute rows
// pending so the next cycle retries them.
func (r *Recorder) commit(now time.Time, c *cycle) {
	if c.empty() {
		return
	}
	wasNew := make([]bool, len(c.playbacks))
	for i, t := range c.playbacks {
		wasNew[i] = t.record.IsNew()
	}
	saved := make([]bool, len(c.playbacks))
	var lastMinute *time.Time
	err := r.app.RunInTransaction(func(tx core.App) error {
		for _, m := range c.minutes {
			if err := upsertRollup(tx, resolutionMinute, m.bucket, m.row); err != nil {
				r.noteError("write minute rollup", err)
				continue
			}
			b := m.bucket
			lastMinute = &b
		}
		for i, t := range c.playbacks {
			if err := tx.Save(t.record); err != nil {
				r.noteError("write playback", err)
				continue
			}
			saved[i] = true
		}
		for _, rec := range c.streams {
			if err := tx.Save(rec); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
				r.noteError("write media stream", err)
			}
		}
		return nil
	})
	if err != nil {
		r.noteError("write history cycle", err)
		for i, t := range c.playbacks {
			t.dirty = true
			if wasNew[i] {
				t.record.MarkAsNew()
			}
		}
		r.pendingMinutes = append(c.minutes, r.pendingMinutes...)
		if len(r.pendingMinutes) > maxMinutesPerStep {
			r.pendingMinutes = r.pendingMinutes[len(r.pendingMinutes)-maxMinutesPerStep:]
		}
		return
	}
	for i, t := range c.playbacks {
		if saved[i] {
			t.dirty, t.urgent, t.lastWrite = false, false, now
		}
	}
	if lastMinute != nil {
		r.mu.Lock()
		r.status.LastMinute = lastMinute
		r.mu.Unlock()
	}
}

func rowFromSample(s telemetry.MinuteSample, g *gaugePeaks) rollupRow {
	row := rollupRow{
		BootID: s.BootID, Samples: 1,
		Requests: s.Requests, Errors: s.Errors, Rejects: s.Rejects, UserdataFails: s.UserdataFails, OverlayFails: s.OverlayFails,
		BytesIn: s.BytesIn, BytesOut: s.BytesOut, MbpsInPeak: s.PeakMbpsIn, MbpsOutPeak: s.PeakMbpsOut,
		UpstreamRequests: s.UpstreamRequests, UpstreamErrors: s.UpstreamErrors, UpstreamLatencySumMS: s.UpstreamLatencySumMS, UpstreamLatencyMaxMS: s.UpstreamLatencyMaxMS,
		PlaybacksPeak: s.PlaybacksPeak,
	}
	if g != nil {
		row.SessionsPeak, row.TransfersPeak, row.TranscodesPeak = int64(g.sessions), int64(g.transfers), int64(g.transcodes)
	}
	if b := s.Buffer; b != nil {
		row.BufferHealth = string(b.Health)
		row.BufferBudgetBytes, row.BufferOwnedPeakBytes = b.BudgetBytes, b.OwnedBytesPeak
		row.BufferActivePeak, row.BufferWarningPeak, row.BufferCriticalPeak = int64(b.ActivePeak), int64(b.WarningPeak), int64(b.CriticalPeak)
		row.BufferUpstreamStallPeak, row.BufferDownstreamStallPeak = int64(b.UpstreamStallPeak), int64(b.DownstreamStallPeak)
		row.BufferContentionPeak, row.BufferStarvationPeak = int64(b.ContentionPeak), int64(b.StarvationPeak)
	}
	return row
}

// upsertRollup writes one bucket through app (the recorder's app or a
// transaction). A bucket already written by another boot (two processes
// inside one minute) is merged rather than overwritten.
func upsertRollup(app core.App, resolution string, bucket time.Time, row rollupRow) error {
	existing, err := app.FindFirstRecordByFilter(collectionRollups, "resolution = {:r} && bucket = {:b}", dbx.Params{"r": resolution, "b": dateString(bucket)})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if existing != nil {
		if resolution == resolutionMinute && existing.GetString("boot_id") != row.BootID {
			row = mergeRows(rowFromRecord(existing), row)
		}
		row.apply(existing)
		return app.Save(existing)
	}
	collection, err := app.FindCachedCollectionByNameOrId(collectionRollups)
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	record.Set("resolution", resolution)
	record.Set("bucket", bucket)
	row.apply(record)
	return app.Save(record)
}

// trackPlaybacks follows active playbacks, finalizes the ones telemetry
// reports as stopped (with their final position, even when they were shorter
// than one cycle), adds transfer bytes, and queues the writes that are due.
//
// Ordering matters: telemetry moves a playback from the active set to the
// stopped queue, and a transfer from the active set to the ended queue,
// atomically, so reading each active set before draining its queue sees
// every playback and transfer at least once.
func (r *Recorder) trackPlaybacks(now time.Time, c *cycle) {
	boot := r.src.BootID()
	seen := map[string]bool{}
	for _, p := range r.src.ActivePlaybacks() {
		if p.ItemID == "" {
			continue
		}
		t := r.track(boot, p)
		if t == nil || t.ended() {
			continue
		}
		seen[t.key] = true
		r.applyPlayback(t, p)
	}
	for _, p := range r.src.DrainStoppedPlaybacks(0) {
		if p.ItemID == "" {
			continue
		}
		t := r.track(boot, p)
		if t == nil || t.ended() {
			continue
		}
		r.applyPlayback(t, p)
		r.endPlayback(t, now)
		delete(seen, t.key)
	}
	r.attributeTransfers()
	for _, t := range r.playbacks {
		switch {
		case t.ended():
		case seen[t.key]:
			if !t.dirty || (!t.urgent && now.Sub(t.lastWrite) < playbackWriteEvery) {
				continue
			}
		default:
			// Gone without a stop report (telemetry expired it).
			r.endPlayback(t, now)
		}
		if t.dirty {
			c.playbacks = append(c.playbacks, t)
		}
	}
}

// track returns the tracked playback for p, creating it when new.
func (r *Recorder) track(boot string, p telemetry.Playback) *trackedPlayback {
	key := playbackKey(boot, p)
	if t := r.playbacks[key]; t != nil {
		return t
	}
	record, err := r.newPlaybackRecord(key, boot, p)
	if err != nil {
		r.noteError("create playback", err)
		return nil
	}
	t := &trackedPlayback{key: key, record: record, sessionID: p.SessionID, userID: p.UserID, itemID: p.ItemID, startedAt: p.StartedAt, dirty: true}
	r.playbacks[key] = t
	return t
}

func (r *Recorder) applyPlayback(t *trackedPlayback, p telemetry.Playback) {
	rec := t.record
	pausedChanged := rec.GetBool("paused") != p.IsPaused
	if rec.GetInt("position_ticks") != int(p.PositionTicks) || pausedChanged || !rec.GetDateTime("last_seen_at").Time().Equal(p.LastSeen.UTC().Truncate(time.Millisecond)) {
		t.dirty = true
	}
	rec.Set("position_ticks", max(0, p.PositionTicks))
	rec.Set("paused", p.IsPaused)
	rec.Set("last_seen_at", p.LastSeen)
	if p.PlayMethod != "" {
		rec.Set("play_method", p.PlayMethod)
	}
	if p.RunTimeTicks > 0 {
		rec.Set("runtime_ticks", p.RunTimeTicks)
	}
	if p.ItemName != "" {
		rec.Set("item_name", clip(p.ItemName, 500))
	}
	if p.SourceRef != "" {
		rec.Set("source_ref", clip(p.SourceRef, 64))
	}
	if p.Transcoding != nil {
		rec.Set("audio_conversion", true)
	}
	t.urgent = t.urgent || pausedChanged || rec.IsNew()
}

// endPlayback closes t at its last report and keeps it tracked for
// endedGrace to collect tail bytes.
func (r *Recorder) endPlayback(t *trackedPlayback, now time.Time) {
	t.record.Set("ended_at", t.record.GetDateTime("last_seen_at"))
	t.record.Set("end_reason", "ended")
	t.dirty, t.urgent, t.closedAt = true, true, now
}

// pruneEnded forgets ended playbacks whose grace period passed and whose
// final row is written.
func (r *Recorder) pruneEnded(now time.Time) {
	for key, t := range r.playbacks {
		if t.ended() && !t.dirty && now.Sub(t.closedAt) >= endedGrace {
			delete(r.playbacks, key)
		}
	}
}

func (r *Recorder) newPlaybackRecord(key, boot string, p telemetry.Playback) (*core.Record, error) {
	collection, err := r.app.FindCachedCollectionByNameOrId(collectionPlaybacks)
	if err != nil {
		return nil, err
	}
	rec := core.NewRecord(collection)
	rec.Set("key", key)
	rec.Set("boot_id", boot)
	rec.Set("user_id", clip(p.UserID, 80))
	rec.Set("username", clip(p.Username, 255))
	rec.Set("device", clip(p.Device, 255))
	rec.Set("item_id", clip(p.ItemID, 80))
	rec.Set("started_at", p.StartedAt)
	rec.Set("last_seen_at", p.LastSeen)
	rec.Set("start_position_ticks", max(0, p.StartPositionTicks))
	return rec, nil
}

// attributeTransfers adds forwarded bytes to the playback a transfer served:
// growth of live transfers since the last cycle, and the remainder of
// transfers that ended (their exact final count). A transfer's bytes wait
// until a matching playback is tracked, so bytes sent before the first
// playback report are not lost.
func (r *Recorder) attributeTransfers() {
	live := map[uint64]bool{}
	for _, tr := range r.src.ActiveTransfers() {
		live[tr.ID] = true
		if tr.ItemID == "" {
			continue
		}
		delta := tr.BytesOut - r.transferBytes[tr.ID]
		if delta <= 0 {
			continue
		}
		if r.addBytes(tr.SessionID, tr.UserID, tr.ItemID, delta) {
			r.transferBytes[tr.ID] = tr.BytesOut
		}
	}
	for _, e := range r.src.DrainEndedTransfers(0) {
		delta := e.BytesOut - r.transferBytes[e.ID]
		delete(r.transferBytes, e.ID)
		if delta > 0 {
			r.addBytes(e.SessionID, e.UserID, e.ItemID, delta)
		}
	}
	for id := range r.transferBytes {
		if !live[id] {
			delete(r.transferBytes, id)
		}
	}
}

// addBytes credits delta to the playback of the same client session and
// item, falling back to the same user and item. Among several candidates the
// most recently started playback wins, so the choice is deterministic.
func (r *Recorder) addBytes(sessionID, userID, itemID string, delta int64) bool {
	var bySession, byUser *trackedPlayback
	later := func(a, b *trackedPlayback) bool {
		if b == nil {
			return true
		}
		if !a.startedAt.Equal(b.startedAt) {
			return a.startedAt.After(b.startedAt)
		}
		return a.key > b.key
	}
	for _, t := range r.playbacks {
		if t.itemID != itemID {
			continue
		}
		if sessionID != "" && t.sessionID == sessionID && later(t, bySession) {
			bySession = t
		}
		if userID != "" && t.userID == userID && later(t, byUser) {
			byUser = t
		}
	}
	match := bySession
	if match == nil {
		match = byUser
	}
	if match == nil {
		return false
	}
	match.record.Set("bytes_out", match.record.GetInt("bytes_out")+int(delta))
	match.dirty = true
	if match.ended() {
		match.urgent = true
	}
	return true
}

// collectStreams queues completed media streams that are problems (see
// problem.go). Normal streams are not stored; their bytes already reach the
// playback through the transfer that carried them.
func (r *Recorder) collectStreams(c *cycle) {
	items, last, gap := r.src.MediaBufferCompletionsAfter(r.streamCursor, streamBatch)
	if gap {
		r.mu.Lock()
		r.status.StreamGaps++
		r.mu.Unlock()
	}
	r.streamCursor = last
	var collection *core.Collection
	for _, s := range items {
		if !isProblemStream(s) {
			continue
		}
		if collection == nil {
			var err error
			if collection, err = r.app.FindCachedCollectionByNameOrId(collectionStreams); err != nil {
				r.noteError("load media_streams", err)
				return
			}
		}
		rec := core.NewRecord(collection)
		rec.Set("boot_id", clip(s.BootID, 64))
		rec.Set("stream_id", clip(s.StreamID, 32))
		rec.Set("user_id", clip(deref(s.UserID), 80))
		rec.Set("username", clip(deref(s.Username), 255))
		rec.Set("device", clip(deref(s.Device), 255))
		rec.Set("item_id", clip(deref(s.ItemID), 80))
		rec.Set("source_ref", clip(deref(s.SourceRef), 64))
		rec.Set("media_mode", clip(string(s.MediaMode), 16))
		rec.Set("outcome", clip(string(s.Outcome), 40))
		rec.Set("started_at", s.StartedAt)
		rec.Set("completed_at", s.CompletedAt)
		rec.Set("duration_ms", s.DurationMS)
		rec.Set("bytes_read", s.BytesRead)
		rec.Set("bytes_written", s.BytesWritten)
		rec.Set("peak_owned_bytes", s.PeakOwnedBytes)
		rec.Set("peak_debt_bytes", s.PeakDebtBytes)
		rec.Set("peak_queued_bytes", s.PeakQueuedBytes)
		rec.Set("peak_writing_bytes", s.PeakWritingBytes)
		if waits, err := json.Marshal(s.WaitsMS); err == nil {
			rec.Set("waits", types.JSONRaw(waits))
		}
		rec.Set("invariant_observed", s.InvariantObserved)
		c.streams = append(c.streams, rec)
	}
}

func (r *Recorder) maintain(now time.Time) {
	if err := r.rollupHours(now); err != nil {
		r.noteError("hour rollup", err)
	}
	for _, d := range []struct {
		age   time.Duration
		query string
	}{
		{r.ret.Minute, "DELETE FROM " + collectionRollups + " WHERE resolution = '1m' AND bucket < {:cut}"},
		{r.ret.Hour, "DELETE FROM " + collectionRollups + " WHERE resolution = '1h' AND bucket < {:cut}"},
		{r.ret.Playback, "DELETE FROM " + collectionPlaybacks + " WHERE started_at < {:cut} AND end_reason != ''"},
		{r.ret.Stream, "DELETE FROM " + collectionStreams + " WHERE completed_at < {:cut}"},
	} {
		if d.age <= 0 {
			continue
		}
		_, err := r.app.DB().NewQuery(d.query).Bind(dbx.Params{"cut": dateString(now.Add(-d.age))}).Execute()
		r.noteError("retention", err)
	}
	r.mu.Lock()
	r.status.LastMaintenanceAt = &now
	r.mu.Unlock()
}

// rollupHours (re)computes hourly rows for every closed hour since the latest
// hourly row, including that hour so late minute rows are folded in.
func (r *Recorder) rollupHours(now time.Time) error {
	var latest, earliest struct {
		Bucket string `db:"bucket"`
	}
	_ = r.app.DB().NewQuery("SELECT coalesce(max(bucket), '') AS bucket FROM " + collectionRollups + " WHERE resolution = '1h'").One(&latest)
	start, ok := parseDate(latest.Bucket)
	if !ok {
		if err := r.app.DB().NewQuery("SELECT coalesce(min(bucket), '') AS bucket FROM " + collectionRollups + " WHERE resolution = '1m'").One(&earliest); err != nil {
			return err
		}
		if start, ok = parseDate(earliest.Bucket); !ok {
			return nil
		}
	}
	start = start.Truncate(time.Hour)
	for i, hour := 0, start; i < maxHoursPerRollup && !hour.Add(time.Hour+hourRollupGrace).After(now); i, hour = i+1, hour.Add(time.Hour) {
		row, found, err := r.aggregateMinutes(hour, hour.Add(time.Hour))
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if err := upsertRollup(r.app, resolutionHour, hour, row); err != nil {
			return err
		}
	}
	return nil
}

func (r *Recorder) aggregateMinutes(from, to time.Time) (rollupRow, bool, error) {
	var agg aggregateRow
	err := r.app.DB().NewQuery("SELECT " + aggregateColumns + " FROM " + collectionRollups + " WHERE resolution = '1m' AND bucket >= {:from} AND bucket < {:to}").
		Bind(dbx.Params{"from": dateString(from), "to": dateString(to)}).One(&agg)
	if err != nil {
		return rollupRow{}, false, err
	}
	if agg.Rows == 0 {
		return rollupRow{}, false, nil
	}
	var boot struct {
		BootID string `db:"boot_id"`
	}
	_ = r.app.DB().NewQuery("SELECT boot_id FROM " + collectionRollups + " WHERE resolution = '1m' AND bucket >= {:from} AND bucket < {:to} ORDER BY bucket DESC LIMIT 1").
		Bind(dbx.Params{"from": dateString(from), "to": dateString(to)}).One(&boot)
	row := agg.row()
	row.BootID = boot.BootID
	return row, true, nil
}

func playbackKey(boot string, p telemetry.Playback) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{p.SessionID, p.UserID, p.ItemID, strconv.FormatInt(p.StartedAt.UnixNano(), 10)}, "\x00")))
	return clip(boot, 64) + ":" + hex.EncodeToString(sum[:12])
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func dateString(t time.Time) string {
	d, _ := types.ParseDateTime(t.UTC())
	return d.String()
}

func parseDate(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	d, err := types.ParseDateTime(s)
	if err != nil || d.IsZero() {
		return time.Time{}, false
	}
	return d.Time().UTC(), true
}
