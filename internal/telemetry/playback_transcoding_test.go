package telemetry

import (
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// playbackReportEvent mirrors the playback observation the gateway emits for
// one client report: PlaySessionID carries the gateway conversion id only
// when the client reported it and it is recognized; a report that omits the
// optional field arrives with PlaySessionID empty.
func playbackReportEvent(sessionID, itemID, eventName, playSessionID string) observe.Event {
	return observe.Event{
		Kind:          observe.KindPlayback,
		Outcome:       observe.OutcomeOK,
		RouteClass:    observe.RoutePlayback,
		SessionID:     sessionID,
		UserID:        "u1",
		Username:      "alice",
		Device:        "web",
		ItemID:        itemID,
		PlaybackEvent: eventName,
		PlaySessionID: playSessionID,
	}
}

func playbackTranscoding(t *testing.T, r *Registry, sessionID, itemID string) *TranscodingReference {
	t.Helper()
	for _, p := range r.ActivePlaybacks() {
		if p.SessionID == sessionID && p.ItemID == itemID {
			return p.Transcoding
		}
	}
	return nil
}

func TestTranscodingReferenceAcrossPlaybackReports(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	const session, item = "token-hash", "item-1"
	report := func(eventName, playSessionID string) {
		ev := playbackReportEvent(session, item, eventName, playSessionID)
		ev.At = r.now()
		r.handle(ev)
	}
	job := func() string {
		if ref := playbackTranscoding(t, r, session, item); ref != nil {
			return ref.JobID
		}
		return ""
	}

	// The first report of a converted playback carries the conversion id.
	report(observe.PlaybackPlaying, "eag-a")
	if got := job(); got != "eag-a" {
		t.Fatalf("initial reference = %q, want eag-a", got)
	}
	if ref := playbackTranscoding(t, r, session, item); ref == nil || ref.BootID != r.BootID() {
		t.Fatalf("reference boot = %+v, want %q", ref, r.BootID())
	}

	// Ordinary progress reports may omit the optional PlaySessionId; the
	// reference must survive them instead of flickering off.
	report(observe.PlaybackProgress, "")
	if got := job(); got != "eag-a" {
		t.Fatalf("omitted-id progress cleared the reference: job = %q, want eag-a", got)
	}
	report(observe.PlaybackProgress, "eag-a")
	if got := job(); got != "eag-a" {
		t.Fatalf("same-id progress job = %q, want eag-a", got)
	}

	// A different conversion id replaces the reference.
	report(observe.PlaybackProgress, "eag-b")
	if got := job(); got != "eag-b" {
		t.Fatalf("replacement job = %q, want eag-b", got)
	}

	// A stop ends the whole playback, reference included.
	report(observe.PlaybackStopped, "eag-b")
	if playbackTranscoding(t, r, session, item) != nil {
		t.Fatal("stopped playback kept a transcoding reference")
	}

	// A new playing report without a conversion id is a fresh,
	// non-converted session: no stale reference may survive into it.
	report(observe.PlaybackPlaying, "eag-c")
	if got := job(); got != "eag-c" {
		t.Fatalf("restarted conversion job = %q, want eag-c", got)
	}
	report(observe.PlaybackPlaying, "")
	if playbackTranscoding(t, r, session, item) != nil {
		t.Fatal("fresh playing report without a conversion id kept the previous reference")
	}

	// Stopped without an id still ends the playback.
	report(observe.PlaybackPlaying, "eag-d")
	report(observe.PlaybackStopped, "")
	if playbackTranscoding(t, r, session, item) != nil {
		t.Fatal("stopped without id kept a reference")
	}
}
