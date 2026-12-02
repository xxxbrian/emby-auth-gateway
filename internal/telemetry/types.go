package telemetry

import (
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"time"
)

// Snapshot is a JSON-friendly operational metrics view.
type Snapshot struct {
	TS        time.Time `json:"ts"`
	BootID    string    `json:"boot_id"`
	UptimeSec int64     `json:"uptime_sec"`

	Upstream    UpstreamStatus      `json:"upstream"`
	Capacity    CapacityStatus      `json:"capacity"`
	Traffic     TrafficStatus       `json:"traffic"`
	Reliability ReliabilityStatus   `json:"reliability"`
	Runtime     RuntimeStatus       `json:"runtime"`
	Series      SeriesData          `json:"series"`
	MediaBuffer MediaBufferStatus   `json:"media_buffer"`
	Transcoding transcode.Aggregate `json:"transcoding"`
}

// MediaBufferStatus is the bounded aggregate state of adaptive media buffering.
type MediaBufferStatus struct {
	Enabled          bool  `json:"enabled"`
	HardBudgetBytes  int64 `json:"hard_budget_bytes"`
	AllocatedBytes   int64 `json:"allocated_bytes"`
	OwnedBytes       int64 `json:"owned_bytes"`
	FreeBytes        int64 `json:"free_bytes"`
	ActiveRequests   int   `json:"active_requests"`
	BaseOnlyRequests int   `json:"base_only_requests"`
	IndebtedRequests int   `json:"indebted_requests"`
	RequestDebtBytes int64 `json:"request_debt_bytes"`
}

// Backend auth wire values for UpstreamStatus.AuthState.
//
// Meaning: current best-known runtime evidence that the configured managed
// backend identity was accepted by the active Emby upstream.
// Startup/restart is unknown; only confirmed auth success/2xx or confirmed
// auth failure transitions the state (no stale timer).
const (
	AuthStateUnknown = "unknown"
	AuthStateHealthy = "healthy"
	AuthStateFailing = "failing"
)

// Stable last_auth_error codes (bounded; never raw error strings).
const (
	AuthErrorRefreshFailed   = "refresh_failed"
	AuthErrorAuthUnavailable = "auth_unavailable"
)

// UpstreamStatus summarizes recent upstream health.
type UpstreamStatus struct {
	LastOKAt        *time.Time `json:"last_ok_at,omitempty"`
	LastErrorAt     *time.Time `json:"last_error_at,omitempty"`
	LastStatusClass string     `json:"last_status_class,omitempty"`
	LastErrorKind   string     `json:"last_error_kind,omitempty"`
	LastLatencyMS   int64      `json:"last_latency_ms,omitempty"`
	AuthState       string     `json:"auth_state"`
	LastAuthAt      *time.Time `json:"last_auth_at,omitempty"`
	LastAuthError   string     `json:"last_auth_error,omitempty"`
}

// CapacityStatus tracks shared-account load.
type CapacityStatus struct {
	ActivePlaybacks      int     `json:"active_playbacks"`
	ActiveMediaTransfers int     `json:"active_media_transfers"`
	ActiveSessions       int     `json:"active_sessions"`
	RejectRate5m         float64 `json:"reject_rate_5m"`
	Rejects5m            int64   `json:"rejects_5m"`
}

// TrafficStatus is short-window traffic rates.
type TrafficStatus struct {
	RPS          float64 `json:"rps"`
	MbpsIn       float64 `json:"mbps_in"`
	MbpsOut      float64 `json:"mbps_out"`
	ErrorRate15m float64 `json:"error_rate_15m"`
}

// ReliabilityStatus tracks local userdata/overlay health and telemetry drops.
type ReliabilityStatus struct {
	UserdataWriteFail5m int64  `json:"userdata_write_fail_5m"`
	OverlayFail5m       int64  `json:"overlay_fail_5m"`
	TelemetryDrops      uint64 `json:"telemetry_drops"`
}

// RuntimeStatus is process runtime stats sampled at snapshot time.
type RuntimeStatus struct {
	Goroutines int    `json:"goroutines"`
	HeapBytes  uint64 `json:"heap_bytes"`
}

// SeriesWindow selects historical chart coverage for Snapshot.Series.
type SeriesWindow string

const (
	Window15m SeriesWindow = "15m"
	Window1h  SeriesWindow = "1h"
	Window6h  SeriesWindow = "6h"
	Window24h SeriesWindow = "24h"
)

// SeriesData holds recent chart points (low-cardinality values only).
//
// Metric semantics per bucket:
//   - rps: average requests per second over the bucket
//   - mbps_in / mbps_out: average megabits per second over the bucket
//   - errors: error count in the bucket (not a rate)
//   - playbacks: max active playbacks observed in the bucket
type SeriesData struct {
	Window    string        `json:"window"`             // 15m|1h|6h|24h
	Interval  string        `json:"interval,omitempty"` // 1s|1m bucket size
	RPS       []SeriesPoint `json:"rps"`
	MbpsIn    []SeriesPoint `json:"mbps_in"`
	MbpsOut   []SeriesPoint `json:"mbps_out"`
	Errors    []SeriesPoint `json:"errors"`
	Playbacks []SeriesPoint `json:"playbacks"`
}

// SeriesPoint is a single chart sample.
type SeriesPoint struct {
	T time.Time `json:"t"`
	V float64   `json:"v"`
}

// Playback is an active playback session (current-state map entry).
type Playback struct {
	SourceRef     string                `json:"source_ref,omitempty"`
	Transcoding   *TranscodingReference `json:"transcoding,omitempty"`
	SessionID     string                `json:"session_id"`
	UserID        string                `json:"user_id"`
	Username      string                `json:"username"`
	Device        string                `json:"device"`
	ItemID        string                `json:"item_id"`
	ItemName      string                `json:"item_name,omitempty"`
	PositionTicks int64                 `json:"position_ticks"`
	// StartPositionTicks is the position of the first report; history
	// records it as where the playback started.
	StartPositionTicks int64     `json:"-"`
	RunTimeTicks       int64     `json:"runtime_ticks,omitempty"`
	PlayMethod         string    `json:"play_method,omitempty"`
	IsPaused           bool      `json:"is_paused"`
	LastSeen           time.Time `json:"last_seen"`
	StartedAt          time.Time `json:"started_at"`
}

type TranscodingReference struct {
	BootID string `json:"boot_id"`
	JobID  string `json:"job_id"`
}

// Transfer is an open media transfer (current-state map entry).
type Transfer struct {
	// ID is the process-local meter handle id; it pairs a live transfer with
	// its TransferEnd record and is never serialized.
	ID          uint64                `json:"-"`
	SourceRef   string                `json:"source_ref,omitempty"`
	SessionID   string                `json:"session_id"`
	UserID      string                `json:"user_id"`
	Username    string                `json:"username"`
	Device      string                `json:"device"`
	ItemID      string                `json:"item_id"`
	MediaMode   string                `json:"media_mode"`
	BytesIn     int64                 `json:"bytes_in"`
	BytesOut    int64                 `json:"bytes_out"`
	StartedAt   time.Time             `json:"started_at"`
	LastSeen    time.Time             `json:"last_seen"`
	MediaBuffer *MediaBufferReference `json:"media_buffer,omitempty"`
}

// MediaBufferReference is identity-only linkage to an observed buffered stream.
type MediaBufferReference struct {
	BootID   string `json:"boot_id"`
	StreamID uint64 `json:"stream_id,string"`
}

type sessionState struct {
	SessionID string
	UserID    string
	Username  string
	Device    string
	IP        string
	LastSeen  time.Time
}

type playbackState struct {
	Playback
}

type upstreamState struct {
	LastOKAt        time.Time
	HasLastOK       bool
	LastErrorAt     time.Time
	HasLastError    bool
	LastStatusClass string
	LastErrorKind   string
	LastLatencyMS   int64
	// AuthState is one of AuthStateUnknown/Healthy/Failing; empty means unknown.
	AuthState     string
	LastAuthAt    time.Time
	HasLastAuth   bool
	LastAuthError string
}
