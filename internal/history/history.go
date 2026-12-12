// Package history persists bounded admin history in PocketBase: per-minute
// and per-hour metric rollups, playback sessions, and problem media streams.
//
// The Recorder only reads telemetry snapshots on its own goroutine and writes
// to PocketBase. Rollbacks retain bounded telemetry for retry, independently
// of buffering and proxying (ADR 0006).
package history

import (
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

const (
	collectionRollups   = "metric_rollups"
	collectionPlaybacks = "playback_sessions"
	collectionStreams   = "media_streams"

	resolutionMinute = "1m"
	resolutionHour   = "1h"
)

// Source is the read-only telemetry surface the Recorder samples.
// *telemetry.Registry implements it.
type Source interface {
	BootID() string
	MinuteSample(time.Time) (telemetry.MinuteSample, bool)
	FinalMinuteSample(time.Time) (telemetry.MinuteSample, bool)
	ActivePlaybacks() []telemetry.Playback
	ActiveTransfers() []telemetry.Transfer
	// DrainStoppedPlaybacks and DrainEndedTransfers hand over final records
	// of playbacks that stopped and transfers that ended since the last call.
	DrainStoppedPlaybacks(limit int) []telemetry.Playback
	DrainEndedTransfers(limit int) []telemetry.TransferEnd
	HandoffDrops() uint64
	ActiveSessionCount() int
	ActiveTransferCount() int
	ActiveTranscodes() int
	MediaBufferCompletionsAfter(after uint64, limit int) ([]telemetry.MediaBufferCompletionDTO, uint64, bool)
}

// Retention bounds stored history. A zero duration keeps rows forever.
type Retention struct {
	Minute   time.Duration
	Hour     time.Duration
	Playback time.Duration
	Stream   time.Duration
}

// DefaultRetention keeps minute detail for 30 days, hourly trends and playback
// history forever, and per-stream diagnostics for 90 days.
func DefaultRetention() Retention {
	return Retention{Minute: 30 * 24 * time.Hour, Stream: 90 * 24 * time.Hour}
}

func healthRank(h string) int {
	switch h {
	case "critical":
		return 5
	case "warning":
		return 4
	case "healthy":
		return 3
	case "idle":
		return 2
	case "disabled":
		return 1
	default:
		return 0
	}
}

func healthName(rank int) string {
	switch rank {
	case 5:
		return "critical"
	case 4:
		return "warning"
	case 3:
		return "healthy"
	case 2:
		return "idle"
	case 1:
		return "disabled"
	default:
		return ""
	}
}
