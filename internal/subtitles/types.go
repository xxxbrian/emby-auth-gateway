// Package subtitles provides bounded, optional subtitle preparation for an
// already authenticated first-party Web playback. Native requests never enter it.
package subtitles

import (
	"context"
	"errors"
	"time"
)

var (
	ErrUnavailable = errors.New("subtitle unavailable")
	ErrCapacity    = errors.New("subtitle capacity exhausted")
	ErrClosed      = errors.New("subtitle manager closed")
)

type Config struct {
	Dir            string
	CacheBytes     int64
	Workers        int
	PrepareTimeout time.Duration
	WorkTimeout    time.Duration
	BootID         string
}

type Track struct {
	Index    int
	Codec    string
	Language string
	Name     string
	External bool
}

type Input struct {
	Owner      string
	PlaybackID string
	ItemID     string
	SourceID   string
	SourceKey  string
	SourceName string
	Size       int64
	Tracks     []Track
	Fetch      func(context.Context, Track) (data []byte, format string, err error)
	Valid      func(context.Context) bool
	// ValidTrack rechecks current delivery policy without probing the origin.
	// It is called for ready metadata and cached grants, outside manager locks.
	ValidTrack func(context.Context, Track) bool
}

// Authority answers this projection's authorization questions with checks
// already performed for the same request, so one response does not repeat the
// same session, runtime and route lookups for every source and track.
//
// A manager never stores it: jobs, workers, source reads and cached grants keep
// calling Input's own checks, which verify the current session, upstream
// generation and delivery policy. Callers drop it when the request ends.
type Authority struct {
	Valid      func(context.Context) bool
	ValidTrack func(context.Context, Track) bool
}

type Selection struct {
	Playback bool
	// Recover allows small indexed preparation for an explicitly selected
	// first-party Web detail preview. It never permits a source scan.
	Recover bool
	// Probe permits bounded upstream subtitle requests. False only projects
	// already-ready artifacts, as required for catalog/list responses.
	Probe bool
	Index *int
	// Authority is optional and valid only for this call.
	Authority *Authority
}

type Ready struct {
	Index  int
	ID     string
	Format string
}

type TrackView struct {
	Index      int    `json:"index"`
	Language   string `json:"language"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Format     string `json:"format,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Persistent bool   `json:"persistent"`
	Bytes      int64  `json:"bytes"`
	Cues       int    `json:"cues"`
	ReadBytes  int64  `json:"read_bytes"`
	Requests   int    `json:"requests"`
	Reason     string `json:"reason,omitempty"`
}

type JobView struct {
	ID         string      `json:"id"`
	ItemID     string      `json:"item_id"`
	SourceID   string      `json:"source_id"`
	SourceName string      `json:"source_name"`
	SourceSize int64       `json:"source_size"`
	State      string      `json:"state"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
	Viewers    int         `json:"viewers"`
	Tracks     []TrackView `json:"tracks"`
}

type Snapshot struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
	// PendingTracks counts tracks still waiting for preparation and ReadyTracks
	// counts tracks whose artifact is on disk and still current. Both come from
	// the manager's own state, never from one request's policy decision.
	PendingTracks int       `json:"pending_tracks"`
	ReadyTracks   int       `json:"ready_tracks"`
	BootID        string    `json:"boot_id"`
	Workers       int       `json:"workers"`
	Active        int       `json:"active"`
	CacheBytes    int64     `json:"cache_bytes"`
	CacheBudget   int64     `json:"cache_budget"`
	Grants        int       `json:"grants"`
	Jobs          []JobView `json:"jobs"`
}
