package history

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	maxPoints       = 360
	maxExplicitPts  = 2000
	maxRangeSpan    = 10 * 366 * 24 * time.Hour
	queryTimeout    = 5 * time.Second
	defaultPageSize = 50
	maxPageSize     = 100
	maxDetailItems  = 200
)

var (
	ErrInvalidRange  = errors.New("invalid time range")
	ErrInvalidCursor = errors.New("invalid cursor")
	ErrNotFound      = errors.New("not found")
)

var steps = []time.Duration{
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 2 * 24 * time.Hour, 7 * 24 * time.Hour,
}

// Reader answers bounded admin history queries.
type Reader struct {
	app core.App
	ret Retention
	now func() time.Time
}

func NewReader(app core.App, ret Retention) *Reader {
	return &Reader{app: app, ret: ret, now: func() time.Time { return time.Now().UTC() }}
}

// MetricsResult is columnar so charts can consume it directly. T holds bucket
// start times (unix seconds); every series has len(T) values and null marks a
// bucket with no recorded minute (gateway not running or no history yet).
type MetricsResult struct {
	From        time.Time             `json:"from"`
	To          time.Time             `json:"to"`
	StepSeconds int64                 `json:"step_seconds"`
	Resolution  string                `json:"resolution"`
	T           []int64               `json:"t"`
	Series      map[string][]*float64 `json:"series"`
	Totals      MetricTotals          `json:"totals"`
	Boots       []BootMarker          `json:"boots"`
	Earliest    *time.Time            `json:"earliest,omitempty"`
}

type MetricTotals struct {
	CoveredMinutes   int64   `json:"covered_minutes"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	Rejects          int64   `json:"rejects"`
	BytesIn          int64   `json:"bytes_in"`
	BytesOut         int64   `json:"bytes_out"`
	UpstreamRequests int64   `json:"upstream_requests"`
	UpstreamErrors   int64   `json:"upstream_errors"`
	UpstreamAvgMS    float64 `json:"upstream_latency_avg_ms"`
	UpstreamMaxMS    int64   `json:"upstream_latency_max_ms"`
	PlaybacksPeak    int64   `json:"playbacks_peak"`
	MbpsOutPeak      float64 `json:"mbps_out_peak"`
	BufferWarnPeak   int64   `json:"buffer_warning_peak"`
	BufferCritPeak   int64   `json:"buffer_critical_peak"`
}

type BootMarker struct {
	T          int64  `json:"t"`
	BootID     string `json:"boot_id"`
	Resolution string `json:"resolution"`
}

// SeriesNames lists every series returned by Metrics.
var SeriesNames = []string{
	"rps", "errors_per_min", "error_rate", "rejects_per_min", "mbps_in", "mbps_out", "mbps_in_peak", "mbps_out_peak",
	"upstream_latency_avg_ms", "upstream_latency_max_ms", "upstream_error_rate",
	"playbacks", "sessions", "transfers", "transcodes",
	"buffer_budget_bytes", "buffer_owned_bytes", "buffer_active", "buffer_warning", "buffer_critical",
	"buffer_upstream_stalls", "buffer_downstream_stalls", "buffer_contention", "buffer_starvation", "buffer_health",
}

func chooseStep(span, floor time.Duration, requested time.Duration) (time.Duration, error) {
	if requested > 0 {
		if requested < floor || requested%time.Minute != 0 || span/requested > maxExplicitPts {
			return 0, ErrInvalidRange
		}
		return requested, nil
	}
	for _, s := range steps {
		if s >= floor && span/s <= maxPoints {
			return s, nil
		}
	}
	return steps[len(steps)-1], nil
}

// Metrics aggregates rollups between from and to (to exclusive).
func (q *Reader) Metrics(ctx context.Context, from, to time.Time, requested time.Duration) (MetricsResult, error) {
	from, to = from.UTC(), to.UTC()
	now := q.now()
	if to.After(now.Add(time.Minute)) {
		to = now.Add(time.Minute)
	}
	span := to.Sub(from)
	if span < time.Minute || span > maxRangeSpan {
		return MetricsResult{}, ErrInvalidRange
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	db := ctxDB{q.app.DB(), ctx}

	useHour := q.ret.Minute > 0 && from.Before(now.Add(-q.ret.Minute))
	floor := time.Minute
	if useHour {
		floor = time.Hour
	}
	step, err := chooseStep(span, floor, requested)
	if err != nil {
		return MetricsResult{}, err
	}
	stepSec := int64(step / time.Second)
	origin := from.Unix() / stepSec * stepSec
	n := int((to.Unix() - origin + stepSec - 1) / stepSec)
	res := MetricsResult{From: from, To: to, StepSeconds: stepSec, Resolution: resolutionMinute, T: make([]int64, n), Series: map[string][]*float64{}}
	for i := range res.T {
		res.T[i] = origin + int64(i)*stepSec
	}
	buckets := make([]rollupRow, n)
	present := make([]bool, n)

	split := from
	if useHour {
		res.Resolution = resolutionHour
		var latest struct {
			Bucket string `db:"bucket"`
		}
		_ = db.NewQuery("SELECT coalesce(max(bucket), '') AS bucket FROM " + collectionRollups + " WHERE resolution = '1h'").One(&latest)
		if t, ok := parseDate(latest.Bucket); ok {
			split = t.Add(time.Hour)
			if split.Before(from) {
				split = from
			}
			if split.After(to) {
				split = to
			}
			if err := q.accumulate(db, resolutionHour, from, split, origin, stepSec, buckets, present); err != nil {
				return MetricsResult{}, err
			}
		}
	}
	if err := q.accumulate(db, resolutionMinute, split, to, origin, stepSec, buckets, present); err != nil {
		return MetricsResult{}, err
	}

	for _, name := range SeriesNames {
		res.Series[name] = make([]*float64, n)
	}
	var totals rollupRow
	for i := range buckets {
		if !present[i] {
			continue
		}
		b := buckets[i]
		totals = mergeTotals(totals, b)
		derive(res.Series, i, b)
	}
	res.Totals = MetricTotals{
		CoveredMinutes: totals.Samples, Requests: totals.Requests, Errors: totals.Errors, Rejects: totals.Rejects,
		BytesIn: totals.BytesIn, BytesOut: totals.BytesOut, UpstreamRequests: totals.UpstreamRequests, UpstreamErrors: totals.UpstreamErrors,
		UpstreamMaxMS: totals.UpstreamLatencyMaxMS, PlaybacksPeak: totals.PlaybacksPeak, MbpsOutPeak: totals.MbpsOutPeak,
		BufferWarnPeak: totals.BufferWarningPeak, BufferCritPeak: totals.BufferCriticalPeak,
	}
	if totals.UpstreamRequests > 0 {
		res.Totals.UpstreamAvgMS = float64(totals.UpstreamLatencySumMS) / float64(totals.UpstreamRequests)
	}

	if res.Boots, err = bootMarkers(db, from, to); err != nil {
		return MetricsResult{}, err
	}
	var earliest struct {
		Bucket string `db:"bucket"`
	}
	_ = db.NewQuery("SELECT coalesce(min(bucket), '') AS bucket FROM " + collectionRollups).One(&earliest)
	if t, ok := parseDate(earliest.Bucket); ok {
		res.Earliest = &t
	}
	return res, nil
}

// An hour identifies only its last boot. Use it only for a complete hour
// without minute evidence, so a later restart cannot appear before its time.
func bootMarkers(db ctxDB, from, to time.Time) ([]BootMarker, error) {
	var rows []struct {
		BootID     string `db:"boot_id"`
		First      string `db:"first"`
		Resolution string `db:"resolution"`
	}
	// With one min() SQLite takes resolution from the same row. Bucket times
	// are unique within each resolution and the two sets are disjoint.
	err := db.NewQuery(`SELECT boot_id, min(bucket) AS first, resolution FROM (
		SELECT boot_id, bucket, resolution FROM metric_rollups
		WHERE resolution = '1m' AND bucket >= {:from} AND bucket < {:to}
		UNION ALL
		SELECT h.boot_id, h.bucket, h.resolution FROM metric_rollups h
		WHERE h.resolution = '1h' AND h.bucket >= {:from} AND h.bucket < {:hourEnd}
		AND NOT EXISTS (
			SELECT 1 FROM metric_rollups m WHERE m.resolution = '1m'
			AND m.bucket >= h.bucket AND m.bucket < strftime('%Y-%m-%d %H:00:00.000Z', h.bucket, '+1 hour')
		)
	) GROUP BY boot_id ORDER BY first, boot_id`).Bind(dbx.Params{
		"from": dateString(from), "to": dateString(to), "hourEnd": dateString(to.Truncate(time.Hour)),
	}).All(&rows)
	if err != nil {
		return nil, err
	}
	markers := make([]BootMarker, 0, len(rows))
	for _, row := range rows {
		if t, ok := parseDate(row.First); ok {
			markers = append(markers, BootMarker{T: t.Unix(), BootID: row.BootID, Resolution: row.Resolution})
		}
	}
	return markers, nil
}

// ctxDB applies one context to every raw query.
type ctxDB struct {
	db  dbx.Builder
	ctx context.Context
}

func (c ctxDB) NewQuery(sql string) *dbx.Query { return c.db.NewQuery(sql).WithContext(c.ctx) }

type bucketAggregate struct {
	Idx int64 `db:"idx"`
	aggregateRow
}

func (q *Reader) accumulate(db ctxDB, resolution string, from, to time.Time, origin, stepSec int64, buckets []rollupRow, present []bool) error {
	if !from.Before(to) {
		return nil
	}
	var rows []bucketAggregate
	err := db.NewQuery("SELECT (CAST(strftime('%s', bucket) AS INTEGER) - {:origin}) / {:step} AS idx, " + aggregateColumns +
		" FROM " + collectionRollups + " WHERE resolution = {:res} AND bucket >= {:from} AND bucket < {:to} GROUP BY idx").
		Bind(dbx.Params{"origin": origin, "step": stepSec, "res": resolution, "from": dateString(from), "to": dateString(to)}).All(&rows)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Idx < 0 || int(r.Idx) >= len(buckets) || r.Rows == 0 {
			continue
		}
		row := r.row()
		if present[r.Idx] {
			row = mergeTotals(buckets[r.Idx], row)
		}
		buckets[r.Idx], present[r.Idx] = row, true
	}
	return nil
}

// mergeTotals combines buckets across time (unlike mergeRows, samples add).
func mergeTotals(a, b rollupRow) rollupRow {
	out := mergeRows(a, b)
	out.Samples = a.Samples + b.Samples
	return out
}

func derive(series map[string][]*float64, i int, b rollupRow) {
	set := func(name string, v float64) { series[name][i] = &v }
	seconds := float64(max(b.Samples, 1) * 60)
	minutes := float64(max(b.Samples, 1))
	set("rps", float64(b.Requests)/seconds)
	set("errors_per_min", float64(b.Errors)/minutes)
	set("rejects_per_min", float64(b.Rejects)/minutes)
	if b.Requests > 0 {
		set("error_rate", min(1, float64(b.Errors)/float64(b.Requests)))
	} else {
		set("error_rate", 0)
	}
	set("mbps_in", float64(b.BytesIn)*8/1e6/seconds)
	set("mbps_out", float64(b.BytesOut)*8/1e6/seconds)
	set("mbps_in_peak", b.MbpsInPeak)
	set("mbps_out_peak", b.MbpsOutPeak)
	if b.UpstreamRequests > 0 {
		set("upstream_latency_avg_ms", float64(b.UpstreamLatencySumMS)/float64(b.UpstreamRequests))
		set("upstream_latency_max_ms", float64(b.UpstreamLatencyMaxMS))
		set("upstream_error_rate", float64(b.UpstreamErrors)/float64(b.UpstreamRequests))
	}
	set("playbacks", float64(b.PlaybacksPeak))
	set("sessions", float64(b.SessionsPeak))
	set("transfers", float64(b.TransfersPeak))
	set("transcodes", float64(b.TranscodesPeak))
	if rank := healthRank(b.BufferHealth); rank > 0 {
		set("buffer_health", float64(rank))
		set("buffer_budget_bytes", float64(b.BufferBudgetBytes))
		set("buffer_owned_bytes", float64(b.BufferOwnedPeakBytes))
		set("buffer_active", float64(b.BufferActivePeak))
		set("buffer_warning", float64(b.BufferWarningPeak))
		set("buffer_critical", float64(b.BufferCriticalPeak))
		set("buffer_upstream_stalls", float64(b.BufferUpstreamStallPeak))
		set("buffer_downstream_stalls", float64(b.BufferDownstreamStallPeak))
		set("buffer_contention", float64(b.BufferContentionPeak))
		set("buffer_starvation", float64(b.BufferStarvationPeak))
	}
}

// PlaybackRow is one persisted playback session.
type PlaybackRow struct {
	ID                 string     `json:"id"`
	UserID             string     `json:"user_id"`
	Username           string     `json:"username"`
	Device             string     `json:"device"`
	ItemID             string     `json:"item_id"`
	ItemName           string     `json:"item_name"`
	SourceRef          string     `json:"source_ref"`
	PlayMethod         string     `json:"play_method"`
	AudioConversion    bool       `json:"audio_conversion"`
	StartedAt          time.Time  `json:"started_at"`
	LastSeenAt         time.Time  `json:"last_seen_at"`
	EndedAt            *time.Time `json:"ended_at"`
	EndReason          string     `json:"end_reason"`
	Active             bool       `json:"active"`
	StartPositionTicks int64      `json:"start_position_ticks"`
	PositionTicks      int64      `json:"position_ticks"`
	RuntimeTicks       int64      `json:"runtime_ticks"`
	BytesOut           int64      `json:"bytes_out"`
	Paused             bool       `json:"paused"`
	BootID             string     `json:"boot_id"`
}

type playbackDB struct {
	ID                 string  `db:"id"`
	UserID             string  `db:"user_id"`
	Username           string  `db:"username"`
	Device             string  `db:"device"`
	ItemID             string  `db:"item_id"`
	ItemName           string  `db:"item_name"`
	SourceRef          string  `db:"source_ref"`
	PlayMethod         string  `db:"play_method"`
	AudioConversion    bool    `db:"audio_conversion"`
	StartedAt          string  `db:"started_at"`
	LastSeenAt         string  `db:"last_seen_at"`
	EndedAt            string  `db:"ended_at"`
	EndReason          string  `db:"end_reason"`
	StartPositionTicks float64 `db:"start_position_ticks"`
	PositionTicks      float64 `db:"position_ticks"`
	RuntimeTicks       float64 `db:"runtime_ticks"`
	BytesOut           float64 `db:"bytes_out"`
	Paused             bool    `db:"paused"`
	BootID             string  `db:"boot_id"`
}

func (p playbackDB) row() PlaybackRow {
	out := PlaybackRow{ID: p.ID, UserID: p.UserID, Username: p.Username, Device: p.Device, ItemID: p.ItemID, ItemName: p.ItemName,
		SourceRef: p.SourceRef, PlayMethod: p.PlayMethod, AudioConversion: p.AudioConversion, EndReason: p.EndReason, Active: p.EndReason == "",
		StartPositionTicks: int64(p.StartPositionTicks), PositionTicks: int64(p.PositionTicks), RuntimeTicks: int64(p.RuntimeTicks),
		BytesOut: int64(p.BytesOut), Paused: p.Paused, BootID: p.BootID}
	out.StartedAt, _ = parseDate(p.StartedAt)
	out.LastSeenAt, _ = parseDate(p.LastSeenAt)
	if t, ok := parseDate(p.EndedAt); ok {
		out.EndedAt = &t
	}
	return out
}

type PlaybackQuery struct {
	From, To time.Time
	UserID   string
	ItemID   string
	Search   string
	Cursor   string
	Limit    int
}

type PlaybackPage struct {
	Items      []PlaybackRow `json:"items"`
	NextCursor string        `json:"next_cursor"`
	HasMore    bool          `json:"has_more"`
}

type pageCursor struct {
	At string `json:"t"`
	ID string `json:"id"`
}

func encodeCursor(at, id string) string {
	b, _ := json.Marshal(pageCursor{At: at, ID: id})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (pageCursor, error) {
	var c pageCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(s) > 512 || json.Unmarshal(b, &c) != nil || c.ID == "" || c.At == "" {
		return c, ErrInvalidCursor
	}
	if _, ok := parseDate(c.At); !ok {
		return c, ErrInvalidCursor
	}
	return c, nil
}

func pageLimit(n int) int {
	if n <= 0 {
		return defaultPageSize
	}
	return min(n, maxPageSize)
}

func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

// Playbacks pages persisted playback sessions newest first.
func (q *Reader) Playbacks(ctx context.Context, f PlaybackQuery) (PlaybackPage, error) {
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return PlaybackPage{}, ErrInvalidRange
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	limit := pageLimit(f.Limit)
	where := dbx.And(dbx.NewExp("1 = 1"))
	conds := []dbx.Expression{}
	if !f.From.IsZero() {
		conds = append(conds, dbx.NewExp("started_at >= {:from}", dbx.Params{"from": dateString(f.From)}))
	}
	if !f.To.IsZero() {
		conds = append(conds, dbx.NewExp("started_at < {:to}", dbx.Params{"to": dateString(f.To)}))
	}
	if f.UserID != "" {
		conds = append(conds, dbx.HashExp{"user_id": f.UserID})
	}
	if f.ItemID != "" {
		conds = append(conds, dbx.HashExp{"item_id": f.ItemID})
	}
	if s := strings.TrimSpace(f.Search); s != "" {
		p := likePattern(s)
		conds = append(conds, dbx.NewExp(`(item_name LIKE {:q} ESCAPE '\' OR username LIKE {:q} ESCAPE '\' OR device LIKE {:q} ESCAPE '\')`, dbx.Params{"q": p}))
	}
	if f.Cursor != "" {
		c, err := decodeCursor(f.Cursor)
		if err != nil {
			return PlaybackPage{}, err
		}
		conds = append(conds, dbx.NewExp("(started_at < {:ct} OR (started_at = {:ct} AND id < {:cid}))", dbx.Params{"ct": c.At, "cid": c.ID}))
	}
	if len(conds) > 0 {
		where = dbx.And(conds...)
	}
	var rows []playbackDB
	if err := q.app.DB().Select("*").WithContext(ctx).From(collectionPlaybacks).Where(where).OrderBy("started_at DESC", "id DESC").Limit(int64(limit + 1)).All(&rows); err != nil {
		return PlaybackPage{}, err
	}
	page := PlaybackPage{Items: make([]PlaybackRow, 0, min(len(rows), limit))}
	for i, r := range rows {
		if i == limit {
			page.HasMore = true
			last := rows[limit-1]
			page.NextCursor = encodeCursor(last.StartedAt, last.ID)
			break
		}
		page.Items = append(page.Items, r.row())
	}
	return page, nil
}

// StreamRow is one completed buffered media stream.
type StreamRow struct {
	ID                string          `json:"id"`
	BootID            string          `json:"boot_id"`
	StreamID          string          `json:"stream_id"`
	UserID            string          `json:"user_id"`
	Username          string          `json:"username"`
	Device            string          `json:"device"`
	ItemID            string          `json:"item_id"`
	SourceRef         string          `json:"source_ref"`
	MediaMode         string          `json:"media_mode"`
	Outcome           string          `json:"outcome"`
	StartedAt         *time.Time      `json:"started_at"`
	CompletedAt       time.Time       `json:"completed_at"`
	DurationMS        int64           `json:"duration_ms"`
	BytesRead         int64           `json:"bytes_read"`
	BytesWritten      int64           `json:"bytes_written"`
	PeakOwnedBytes    int64           `json:"peak_owned_bytes"`
	PeakDebtBytes     int64           `json:"peak_debt_bytes"`
	PeakQueuedBytes   int64           `json:"peak_queued_bytes"`
	PeakWritingBytes  int64           `json:"peak_writing_bytes"`
	Waits             json.RawMessage `json:"waits_ms"`
	InvariantObserved bool            `json:"invariant_observed"`
}

type streamDB struct {
	ID                string  `db:"id"`
	BootID            string  `db:"boot_id"`
	StreamID          string  `db:"stream_id"`
	UserID            string  `db:"user_id"`
	Username          string  `db:"username"`
	Device            string  `db:"device"`
	ItemID            string  `db:"item_id"`
	SourceRef         string  `db:"source_ref"`
	MediaMode         string  `db:"media_mode"`
	Outcome           string  `db:"outcome"`
	StartedAt         string  `db:"started_at"`
	CompletedAt       string  `db:"completed_at"`
	DurationMS        float64 `db:"duration_ms"`
	BytesRead         float64 `db:"bytes_read"`
	BytesWritten      float64 `db:"bytes_written"`
	PeakOwnedBytes    float64 `db:"peak_owned_bytes"`
	PeakDebtBytes     float64 `db:"peak_debt_bytes"`
	PeakQueuedBytes   float64 `db:"peak_queued_bytes"`
	PeakWritingBytes  float64 `db:"peak_writing_bytes"`
	Waits             string  `db:"waits"`
	InvariantObserved bool    `db:"invariant_observed"`
}

func (s streamDB) row() StreamRow {
	out := StreamRow{ID: s.ID, BootID: s.BootID, StreamID: s.StreamID, UserID: s.UserID, Username: s.Username, Device: s.Device, ItemID: s.ItemID,
		SourceRef: s.SourceRef, MediaMode: s.MediaMode, Outcome: s.Outcome, DurationMS: int64(s.DurationMS), BytesRead: int64(s.BytesRead),
		BytesWritten: int64(s.BytesWritten), PeakOwnedBytes: int64(s.PeakOwnedBytes), PeakDebtBytes: int64(s.PeakDebtBytes),
		PeakQueuedBytes: int64(s.PeakQueuedBytes), PeakWritingBytes: int64(s.PeakWritingBytes), InvariantObserved: s.InvariantObserved}
	if t, ok := parseDate(s.StartedAt); ok {
		out.StartedAt = &t
	}
	out.CompletedAt, _ = parseDate(s.CompletedAt)
	if json.Valid([]byte(s.Waits)) && s.Waits != "" && s.Waits != "null" {
		out.Waits = json.RawMessage(s.Waits)
	} else {
		out.Waits = json.RawMessage("{}")
	}
	return out
}

type StreamQuery struct {
	From, To time.Time
	UserID   string
	ItemID   string
	Outcome  string // exact outcome, or "errors"
	Cursor   string
	Limit    int
}

type StreamPage struct {
	Items      []StreamRow `json:"items"`
	NextCursor string      `json:"next_cursor"`
	HasMore    bool        `json:"has_more"`
}

// Streams pages completed media streams newest first.
func (q *Reader) Streams(ctx context.Context, f StreamQuery) (StreamPage, error) {
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return StreamPage{}, ErrInvalidRange
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	limit := pageLimit(f.Limit)
	conds := []dbx.Expression{dbx.NewExp("1 = 1")}
	if !f.From.IsZero() {
		conds = append(conds, dbx.NewExp("completed_at >= {:from}", dbx.Params{"from": dateString(f.From)}))
	}
	if !f.To.IsZero() {
		conds = append(conds, dbx.NewExp("completed_at < {:to}", dbx.Params{"to": dateString(f.To)}))
	}
	if f.UserID != "" {
		conds = append(conds, dbx.HashExp{"user_id": f.UserID})
	}
	if f.ItemID != "" {
		conds = append(conds, dbx.HashExp{"item_id": f.ItemID})
	}
	switch f.Outcome {
	case "":
	case "errors":
		conds = append(conds, dbx.NewExp(problemStreams))
	default:
		conds = append(conds, dbx.HashExp{"outcome": f.Outcome})
	}
	if f.Cursor != "" {
		c, err := decodeCursor(f.Cursor)
		if err != nil {
			return StreamPage{}, err
		}
		conds = append(conds, dbx.NewExp("(completed_at < {:ct} OR (completed_at = {:ct} AND id < {:cid}))", dbx.Params{"ct": c.At, "cid": c.ID}))
	}
	var rows []streamDB
	if err := q.app.DB().Select("*").WithContext(ctx).From(collectionStreams).Where(dbx.And(conds...)).OrderBy("completed_at DESC", "id DESC").Limit(int64(limit + 1)).All(&rows); err != nil {
		return StreamPage{}, err
	}
	page := StreamPage{Items: make([]StreamRow, 0, min(len(rows), limit))}
	for i, r := range rows {
		if i == limit {
			page.HasMore = true
			last := rows[limit-1]
			page.NextCursor = encodeCursor(last.CompletedAt, last.ID)
			break
		}
		page.Items = append(page.Items, r.row())
	}
	return page, nil
}

// PlaybackDetail is a playback plus the media streams that served it.
type PlaybackDetail struct {
	Playback PlaybackRow `json:"playback"`
	Streams  []StreamRow `json:"streams"`
}

// Playback returns one playback session with its overlapping media streams.
func (q *Reader) Playback(ctx context.Context, id string) (PlaybackDetail, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var row playbackDB
	err := q.app.DB().Select("*").WithContext(ctx).From(collectionPlaybacks).Where(dbx.HashExp{"id": id}).One(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return PlaybackDetail{}, ErrNotFound
	}
	if err != nil {
		return PlaybackDetail{}, err
	}
	detail := PlaybackDetail{Playback: row.row(), Streams: []StreamRow{}}
	end := detail.Playback.LastSeenAt
	if detail.Playback.EndedAt != nil {
		end = *detail.Playback.EndedAt
	}
	if detail.Playback.Active {
		end = q.now()
	}
	var streams []streamDB
	err = q.app.DB().Select("*").WithContext(ctx).From(collectionStreams).Where(dbx.And(
		dbx.HashExp{"item_id": detail.Playback.ItemID, "user_id": detail.Playback.UserID},
		// A stream serves this playback if it finished after the playback
		// began; the last stream may finish shortly after the last report.
		dbx.NewExp("completed_at >= {:from} AND completed_at <= {:to}", dbx.Params{"from": dateString(detail.Playback.StartedAt.Add(-5 * time.Second)), "to": dateString(end.Add(2 * time.Minute))}),
	)).OrderBy("completed_at ASC").Limit(maxDetailItems).All(&streams)
	if err != nil {
		return PlaybackDetail{}, err
	}
	for _, s := range streams {
		detail.Streams = append(detail.Streams, s.row())
	}
	return detail, nil
}

// PlaybackSummary aggregates playback history inside a window.
type PlaybackSummary struct {
	Playbacks   int64          `json:"playbacks"`
	Users       int64          `json:"users"`
	Items       int64          `json:"items"`
	SpanSeconds int64          `json:"span_seconds"`
	BytesOut    int64          `json:"bytes_out"`
	TopUsers    []SummaryEntry `json:"top_users"`
	TopItems    []SummaryEntry `json:"top_items"`
}

type SummaryEntry struct {
	ID          string `json:"id" db:"id"`
	Label       string `json:"label" db:"label"`
	SourceRef   string `json:"source_ref,omitempty" db:"source_ref"`
	Playbacks   int64  `json:"playbacks" db:"playbacks"`
	SpanSeconds int64  `json:"span_seconds" db:"span_seconds"`
}

// spanExpr is a playback's session span: from its first to its last report,
// pauses included. It is not time spent watching.
const spanExpr = "max(0, CAST(strftime('%s', last_seen_at) AS INTEGER) - CAST(strftime('%s', started_at) AS INTEGER))"

func (q *Reader) PlaybackSummary(ctx context.Context, from, to time.Time) (PlaybackSummary, error) {
	if !from.Before(to) {
		return PlaybackSummary{}, ErrInvalidRange
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	db := ctxDB{q.app.DB(), ctx}
	params := dbx.Params{"from": dateString(from), "to": dateString(to)}
	window := " FROM " + collectionPlaybacks + " WHERE started_at >= {:from} AND started_at < {:to}"
	var s struct {
		Playbacks   int64 `db:"playbacks"`
		Users       int64 `db:"users"`
		Items       int64 `db:"items"`
		SpanSeconds int64 `db:"span_seconds"`
		BytesOut    int64 `db:"bytes_out"`
	}
	if err := db.NewQuery("SELECT count(*) AS playbacks, count(DISTINCT user_id) AS users, count(DISTINCT item_id) AS items, coalesce(sum(" + spanExpr + "), 0) AS span_seconds, coalesce(sum(bytes_out), 0) AS bytes_out" + window).Bind(params).One(&s); err != nil {
		return PlaybackSummary{}, err
	}
	out := PlaybackSummary{Playbacks: s.Playbacks, Users: s.Users, Items: s.Items, SpanSeconds: s.SpanSeconds, BytesOut: s.BytesOut, TopUsers: []SummaryEntry{}, TopItems: []SummaryEntry{}}
	if err := db.NewQuery("SELECT user_id AS id, max(username) AS label, '' AS source_ref, count(*) AS playbacks, coalesce(sum(" + spanExpr + "), 0) AS span_seconds" + window + " GROUP BY user_id ORDER BY span_seconds DESC, playbacks DESC LIMIT 5").Bind(params).All(&out.TopUsers); err != nil {
		return PlaybackSummary{}, err
	}
	if err := db.NewQuery("SELECT item_id AS id, max(item_name) AS label, max(source_ref) AS source_ref, count(*) AS playbacks, coalesce(sum(" + spanExpr + "), 0) AS span_seconds" + window + " GROUP BY item_id ORDER BY playbacks DESC, span_seconds DESC LIMIT 5").Bind(params).All(&out.TopItems); err != nil {
		return PlaybackSummary{}, err
	}
	return out, nil
}
