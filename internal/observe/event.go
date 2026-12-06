// Package observe provides a non-blocking event emitter for gateway telemetry.
package observe

import "time"

// Kind is a low-cardinality event category.
type Kind string

const (
	// KindRequest is emitted exactly once per client request when the gateway
	// handler finishes, carrying the final status class. It is the only kind
	// that counts toward requests and errors.
	KindRequest Kind = "request"
	// KindSession refreshes session liveness for an authenticated request as
	// soon as the session is resolved; it is not a request count.
	KindSession             Kind = "session"
	KindAuthLogin           Kind = "auth_login"
	KindUpstreamRequest     Kind = "upstream_request"
	KindUpstreamAuthRefresh Kind = "upstream_auth_refresh"
	KindCapacityReject      Kind = "capacity_reject"
	KindPlayback            Kind = "playback"
	// KindReliability reports a degraded gateway-local UserData operation;
	// ErrorKind is one of the Reliability* values.
	KindReliability Kind = "reliability"
)

// Reliability ErrorKind values.
const (
	ReliabilityUserdataWrite = "userdata_write" // a personal-state save failed
	ReliabilityOverlay       = "overlay"        // local UserData could not be merged into a response
)

// Route class values (low cardinality).
const (
	RouteAuth     = "auth"
	RouteMetadata = "metadata"
	RouteUserdata = "userdata"
	RouteMedia    = "media"
	RoutePlayback = "playback"
	RouteOther    = "other"
)

// Outcome values (low cardinality).
const (
	OutcomeOK      = "ok"
	OutcomeError   = "error"
	OutcomeDenied  = "denied"
	OutcomeTimeout = "timeout"
	// OutcomeCanceled marks a request the client abandoned; it is not an error.
	OutcomeCanceled = "canceled"
)

// Status class values (low cardinality).
const (
	Status2xx = "2xx"
	Status3xx = "3xx"
	Status4xx = "4xx"
	Status5xx = "5xx"
	Status0   = "0"
)

// Media mode values (low cardinality).
const (
	MediaDirect  = "direct"
	MediaHLS     = "hls"
	MediaRange   = "range"
	MediaUnknown = "unknown"
)

// Direction values (low cardinality).
const (
	DirectionUpstream   = "upstream"
	DirectionDownstream = "downstream"
)

// Playback event values.
const (
	PlaybackPlaying  = "playing"
	PlaybackProgress = "progress"
	PlaybackStopped  = "stopped"
)

// Event is a fixed-schema observation. Series labels must stay low-cardinality;
// identity fields (UserID, ItemName, etc.) are for current-state maps only.
type Event struct {
	Kind Kind
	At   time.Time

	// Fixed low-cardinality fields only.
	RouteClass  string // auth|metadata|userdata|media|playback|other
	Outcome     string // ok|error|denied|timeout
	StatusClass string // 2xx|3xx|4xx|5xx|0
	ErrorKind   string
	MediaMode   string // direct|hls|range|unknown
	Direction   string // upstream|downstream|""
	Method      string

	// Identity for current-state maps only (not time-series labels).
	UserID    string
	Username  string
	SessionID string
	Device    string
	ItemID    string
	SourceRef string // immutable, credential-free media source identity
	ItemName  string // optional; telemetry must not put this in series labels

	BytesIn       int64
	BytesOut      int64
	DurationMS    int64
	PositionTicks int64
	IsPaused      bool
	PlaybackEvent string // playing|progress|stopped
	PlaySessionID string // verified local conversion playback identity, never a token
	// UpstreamPlayback marks a report that explicitly carries playback identity
	// owned upstream rather than a local conversion. It is a bounded boolean:
	// the raw upstream identifier is never stored or emitted.
	UpstreamPlayback bool
	PlayMethod       string // DirectPlay|DirectStream|Transcode reported by the client; empty when unknown
	RunTimeTicks     int64  // item runtime reported with playback, 0 when unknown
}
