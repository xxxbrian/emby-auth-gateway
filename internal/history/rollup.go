package history

import "github.com/pocketbase/pocketbase/core"

// rollupRow mirrors one metric_rollups record. Counters are sums over the
// bucket; *Peak fields and BufferBudgetBytes are maxima.
type rollupRow struct {
	BootID                    string
	Samples                   int64
	Requests                  int64
	Errors                    int64
	Rejects                   int64
	UserdataFails             int64
	OverlayFails              int64
	BytesIn                   int64
	BytesOut                  int64
	MbpsInPeak                float64
	MbpsOutPeak               float64
	UpstreamRequests          int64
	UpstreamErrors            int64
	UpstreamLatencySumMS      int64
	UpstreamLatencyMaxMS      int64
	PlaybacksPeak             int64
	SessionsPeak              int64
	TransfersPeak             int64
	TranscodesPeak            int64
	BufferBudgetBytes         int64
	BufferOwnedPeakBytes      int64
	BufferActivePeak          int64
	BufferWarningPeak         int64
	BufferCriticalPeak        int64
	BufferUpstreamStallPeak   int64
	BufferDownstreamStallPeak int64
	BufferContentionPeak      int64
	BufferStarvationPeak      int64
	BufferHealth              string
}

func (row rollupRow) apply(rec *core.Record) {
	rec.Set("boot_id", clip(row.BootID, 64))
	for field, value := range map[string]int64{
		"samples": row.Samples, "requests": row.Requests, "errors": row.Errors, "rejects": row.Rejects,
		"userdata_fails": row.UserdataFails, "overlay_fails": row.OverlayFails, "bytes_in": row.BytesIn, "bytes_out": row.BytesOut,
		"upstream_requests": row.UpstreamRequests, "upstream_errors": row.UpstreamErrors,
		"upstream_latency_sum_ms": row.UpstreamLatencySumMS, "upstream_latency_max_ms": row.UpstreamLatencyMaxMS,
		"playbacks_peak": row.PlaybacksPeak, "sessions_peak": row.SessionsPeak, "transfers_peak": row.TransfersPeak, "transcodes_peak": row.TranscodesPeak,
		"buffer_budget_bytes": row.BufferBudgetBytes, "buffer_owned_peak_bytes": row.BufferOwnedPeakBytes,
		"buffer_active_peak": row.BufferActivePeak, "buffer_warning_peak": row.BufferWarningPeak, "buffer_critical_peak": row.BufferCriticalPeak,
		"buffer_upstream_stall_peak": row.BufferUpstreamStallPeak, "buffer_downstream_stall_peak": row.BufferDownstreamStallPeak,
		"buffer_contention_peak": row.BufferContentionPeak, "buffer_starvation_peak": row.BufferStarvationPeak,
	} {
		rec.Set(field, value)
	}
	rec.Set("mbps_in_peak", row.MbpsInPeak)
	rec.Set("mbps_out_peak", row.MbpsOutPeak)
	rec.Set("buffer_health", row.BufferHealth)
}

func rowFromRecord(rec *core.Record) rollupRow {
	i := func(f string) int64 { return int64(rec.GetFloat(f)) }
	return rollupRow{
		BootID: rec.GetString("boot_id"), Samples: i("samples"),
		Requests: i("requests"), Errors: i("errors"), Rejects: i("rejects"), UserdataFails: i("userdata_fails"), OverlayFails: i("overlay_fails"),
		BytesIn: i("bytes_in"), BytesOut: i("bytes_out"), MbpsInPeak: rec.GetFloat("mbps_in_peak"), MbpsOutPeak: rec.GetFloat("mbps_out_peak"),
		UpstreamRequests: i("upstream_requests"), UpstreamErrors: i("upstream_errors"),
		UpstreamLatencySumMS: i("upstream_latency_sum_ms"), UpstreamLatencyMaxMS: i("upstream_latency_max_ms"),
		PlaybacksPeak: i("playbacks_peak"), SessionsPeak: i("sessions_peak"), TransfersPeak: i("transfers_peak"), TranscodesPeak: i("transcodes_peak"),
		BufferBudgetBytes: i("buffer_budget_bytes"), BufferOwnedPeakBytes: i("buffer_owned_peak_bytes"),
		BufferActivePeak: i("buffer_active_peak"), BufferWarningPeak: i("buffer_warning_peak"), BufferCriticalPeak: i("buffer_critical_peak"),
		BufferUpstreamStallPeak: i("buffer_upstream_stall_peak"), BufferDownstreamStallPeak: i("buffer_downstream_stall_peak"),
		BufferContentionPeak: i("buffer_contention_peak"), BufferStarvationPeak: i("buffer_starvation_peak"),
		BufferHealth: rec.GetString("buffer_health"),
	}
}

// mergeRows folds two partial rows for the same bucket (two boots in one
// minute): counters add, peaks take the maximum, samples stay one minute.
func mergeRows(a, b rollupRow) rollupRow {
	out := b
	out.Samples = max(a.Samples, b.Samples)
	out.Requests += a.Requests
	out.Errors += a.Errors
	out.Rejects += a.Rejects
	out.UserdataFails += a.UserdataFails
	out.OverlayFails += a.OverlayFails
	out.BytesIn += a.BytesIn
	out.BytesOut += a.BytesOut
	out.UpstreamRequests += a.UpstreamRequests
	out.UpstreamErrors += a.UpstreamErrors
	out.UpstreamLatencySumMS += a.UpstreamLatencySumMS
	out.MbpsInPeak = max(a.MbpsInPeak, b.MbpsInPeak)
	out.MbpsOutPeak = max(a.MbpsOutPeak, b.MbpsOutPeak)
	out.UpstreamLatencyMaxMS = max(a.UpstreamLatencyMaxMS, b.UpstreamLatencyMaxMS)
	out.PlaybacksPeak = max(a.PlaybacksPeak, b.PlaybacksPeak)
	out.SessionsPeak = max(a.SessionsPeak, b.SessionsPeak)
	out.TransfersPeak = max(a.TransfersPeak, b.TransfersPeak)
	out.TranscodesPeak = max(a.TranscodesPeak, b.TranscodesPeak)
	out.BufferBudgetBytes = max(a.BufferBudgetBytes, b.BufferBudgetBytes)
	out.BufferOwnedPeakBytes = max(a.BufferOwnedPeakBytes, b.BufferOwnedPeakBytes)
	out.BufferActivePeak = max(a.BufferActivePeak, b.BufferActivePeak)
	out.BufferWarningPeak = max(a.BufferWarningPeak, b.BufferWarningPeak)
	out.BufferCriticalPeak = max(a.BufferCriticalPeak, b.BufferCriticalPeak)
	out.BufferUpstreamStallPeak = max(a.BufferUpstreamStallPeak, b.BufferUpstreamStallPeak)
	out.BufferDownstreamStallPeak = max(a.BufferDownstreamStallPeak, b.BufferDownstreamStallPeak)
	out.BufferContentionPeak = max(a.BufferContentionPeak, b.BufferContentionPeak)
	out.BufferStarvationPeak = max(a.BufferStarvationPeak, b.BufferStarvationPeak)
	if healthRank(a.BufferHealth) > healthRank(b.BufferHealth) {
		out.BufferHealth = a.BufferHealth
	}
	return out
}

// aggregateColumns aggregates metric_rollups rows: sums for counters, maxima
// for peaks, and the worst buffer health as a rank.
const aggregateColumns = `count(*) AS rows_count,
	coalesce(sum(samples), 0) AS samples,
	coalesce(sum(requests), 0) AS requests, coalesce(sum(errors), 0) AS errors, coalesce(sum(rejects), 0) AS rejects,
	coalesce(sum(userdata_fails), 0) AS userdata_fails, coalesce(sum(overlay_fails), 0) AS overlay_fails,
	coalesce(sum(bytes_in), 0) AS bytes_in, coalesce(sum(bytes_out), 0) AS bytes_out,
	coalesce(max(mbps_in_peak), 0) AS mbps_in_peak, coalesce(max(mbps_out_peak), 0) AS mbps_out_peak,
	coalesce(sum(upstream_requests), 0) AS upstream_requests, coalesce(sum(upstream_errors), 0) AS upstream_errors,
	coalesce(sum(upstream_latency_sum_ms), 0) AS upstream_latency_sum_ms, coalesce(max(upstream_latency_max_ms), 0) AS upstream_latency_max_ms,
	coalesce(max(playbacks_peak), 0) AS playbacks_peak, coalesce(max(sessions_peak), 0) AS sessions_peak,
	coalesce(max(transfers_peak), 0) AS transfers_peak, coalesce(max(transcodes_peak), 0) AS transcodes_peak,
	coalesce(max(buffer_budget_bytes), 0) AS buffer_budget_bytes, coalesce(max(buffer_owned_peak_bytes), 0) AS buffer_owned_peak_bytes,
	coalesce(max(buffer_active_peak), 0) AS buffer_active_peak, coalesce(max(buffer_warning_peak), 0) AS buffer_warning_peak,
	coalesce(max(buffer_critical_peak), 0) AS buffer_critical_peak, coalesce(max(buffer_upstream_stall_peak), 0) AS buffer_upstream_stall_peak,
	coalesce(max(buffer_downstream_stall_peak), 0) AS buffer_downstream_stall_peak, coalesce(max(buffer_contention_peak), 0) AS buffer_contention_peak,
	coalesce(max(buffer_starvation_peak), 0) AS buffer_starvation_peak,
	coalesce(max(CASE buffer_health WHEN 'critical' THEN 5 WHEN 'warning' THEN 4 WHEN 'healthy' THEN 3 WHEN 'idle' THEN 2 WHEN 'disabled' THEN 1 ELSE 0 END), 0) AS buffer_health_rank`

type aggregateRow struct {
	Rows                      int64   `db:"rows_count"`
	Samples                   int64   `db:"samples"`
	Requests                  int64   `db:"requests"`
	Errors                    int64   `db:"errors"`
	Rejects                   int64   `db:"rejects"`
	UserdataFails             int64   `db:"userdata_fails"`
	OverlayFails              int64   `db:"overlay_fails"`
	BytesIn                   int64   `db:"bytes_in"`
	BytesOut                  int64   `db:"bytes_out"`
	MbpsInPeak                float64 `db:"mbps_in_peak"`
	MbpsOutPeak               float64 `db:"mbps_out_peak"`
	UpstreamRequests          int64   `db:"upstream_requests"`
	UpstreamErrors            int64   `db:"upstream_errors"`
	UpstreamLatencySumMS      int64   `db:"upstream_latency_sum_ms"`
	UpstreamLatencyMaxMS      int64   `db:"upstream_latency_max_ms"`
	PlaybacksPeak             int64   `db:"playbacks_peak"`
	SessionsPeak              int64   `db:"sessions_peak"`
	TransfersPeak             int64   `db:"transfers_peak"`
	TranscodesPeak            int64   `db:"transcodes_peak"`
	BufferBudgetBytes         int64   `db:"buffer_budget_bytes"`
	BufferOwnedPeakBytes      int64   `db:"buffer_owned_peak_bytes"`
	BufferActivePeak          int64   `db:"buffer_active_peak"`
	BufferWarningPeak         int64   `db:"buffer_warning_peak"`
	BufferCriticalPeak        int64   `db:"buffer_critical_peak"`
	BufferUpstreamStallPeak   int64   `db:"buffer_upstream_stall_peak"`
	BufferDownstreamStallPeak int64   `db:"buffer_downstream_stall_peak"`
	BufferContentionPeak      int64   `db:"buffer_contention_peak"`
	BufferStarvationPeak      int64   `db:"buffer_starvation_peak"`
	BufferHealthRank          int     `db:"buffer_health_rank"`
}

func (a aggregateRow) row() rollupRow {
	return rollupRow{
		Samples: a.Samples, Requests: a.Requests, Errors: a.Errors, Rejects: a.Rejects, UserdataFails: a.UserdataFails, OverlayFails: a.OverlayFails,
		BytesIn: a.BytesIn, BytesOut: a.BytesOut, MbpsInPeak: a.MbpsInPeak, MbpsOutPeak: a.MbpsOutPeak,
		UpstreamRequests: a.UpstreamRequests, UpstreamErrors: a.UpstreamErrors, UpstreamLatencySumMS: a.UpstreamLatencySumMS, UpstreamLatencyMaxMS: a.UpstreamLatencyMaxMS,
		PlaybacksPeak: a.PlaybacksPeak, SessionsPeak: a.SessionsPeak, TransfersPeak: a.TransfersPeak, TranscodesPeak: a.TranscodesPeak,
		BufferBudgetBytes: a.BufferBudgetBytes, BufferOwnedPeakBytes: a.BufferOwnedPeakBytes, BufferActivePeak: a.BufferActivePeak,
		BufferWarningPeak: a.BufferWarningPeak, BufferCriticalPeak: a.BufferCriticalPeak, BufferUpstreamStallPeak: a.BufferUpstreamStallPeak,
		BufferDownstreamStallPeak: a.BufferDownstreamStallPeak, BufferContentionPeak: a.BufferContentionPeak, BufferStarvationPeak: a.BufferStarvationPeak,
		BufferHealth: healthName(a.BufferHealthRank),
	}
}
